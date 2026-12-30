// Package queue keeps jobs, their attempts, runners and attempt events in one
// SQLite file.
//
// A job is a requested turn. An attempt is one execution of it, and the
// attempt is the turn: its id is the turn's id. A retry adds an attempt and
// never overwrites an earlier one. A turn job's session is named when the job
// is made, so its first turn opens that session. Every call a runner makes after
// take names its attempt id and number, and a call for an attempt that is not
// the job's current one is refused (fencing). Lease expiry is decided on this
// process's clock, and the time control was away, from a restart or a gap in
// its run, is no runner's fault (RenewLeases, ExtendLeasesWhenAway).
//
// The lost-runner rule: a lease that expires while the attempt is taken puts
// the job back in the queue, and the next take makes a new attempt. A lease
// that expires while it is running fails the job with reason runner_lost. It
// is never retried by itself.
package queue

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/workspace"
)

// Job states.
const (
	Queued    = "queued"
	Taken     = "taken"
	Running   = "running"
	Finished  = "finished"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Turn states: what the API says of a turn. They are A2A's TaskState names
// (a2a.proto, enum TaskState): our turn is A2A's task, and a session is the
// context that groups them. A session has no state of its own; a view shows
// its latest turn's (0.6.14, his rule: one owner). AgentBus alone sets each
// one, from its queue and the record: no agent sets a state,
// and an agent with a question asks it in its reply (his call, 2026-12-08).
// A2A's input-required and auth-required are not among them: no call waits for
// a person.
const (
	TurnSubmitted = "submitted" // asked for; no runner has started it
	TurnWorking   = "working"   // its agent runs
	TurnCompleted = "completed"
	TurnFailed    = "failed"
	TurnCanceled  = "canceled" // someone stopped it
)

// TurnState is the state of a turn whose job is in state: submitted until a
// runner starts it, working while it runs, canceled when it was stopped.
func TurnState(state string) string {
	switch state {
	case Queued, Taken:
		return TurnSubmitted
	case Running:
		return TurnWorking
	case Finished:
		return TurnCompleted
	case Cancelled:
		return TurnCanceled
	}
	return state
}

// Attempt states, besides Taken, Running, Finished, Failed and Cancelled.
const (
	// Lost: the attempt's lease expired. Its job went back to the queue
	// (while taken) or failed with runner_lost (while running).
	Lost = "lost"
)

// Job kinds. B15: there is no review kind — a review is a normal turn, asked
// with ask_agent and a prompt that names what to review.
const (
	KindTurn = "turn"
	// The kinds apply, preview, discard, close, put_away and update worked on a
	// copy. Copy is retired (0.7.7): nothing makes one, and one an earlier
	// version left queued ends undone (oldkinds.go).
	// A "snapshot" job (a folder's snapshot, for a runner that built a copy
	// from it before 0.5) is retired in 0.5.1: a session runs on its
	// folder's machine, so nothing asks for one. One stored before is read
	// as it is, and a runner refuses one, as any kind it
	// does not run.
	// KindFolder checks a folder a person typed, on the runner of the machine
	// named, and registers it there: its result is the folder's reference
	// (folder.go). It starts no turn.
	KindFolder = "folder"
	// KindHome lists which of the usual config files (settings.UsualHomeFiles)
	// are in the home of the machine named, on its runner: names, kinds and
	// sizes, never contents (folder.go). It starts no turn and records no
	// event, and is removed once read.
	KindHome = "home"
	// KindProcesses lists the processes that still carry one turn's tag
	// (proctag, Spec.ProcessesOf) on the machine named, on its runner
	// (processes.go). It starts no turn and records no event, its answer is
	// held in control's memory only, and it is removed once read. A runner
	// of a build before it refuses it, as any kind it does not run.
	KindProcesses = "processes"
	// A "command" job (the person's "!" in 0.4) is retired: a "!" is now a
	// message to the session's agent. One stored before is read as it is,
	// and a runner refuses to run it.
	// KindExec runs one shell command an agent's turn handed to AgentBus
	// (POST /api/v0/commands, the run_command tool), in that turn's workspace,
	// on the runner that holds it, so the turn can end while the command runs
	// (H1). The job's turn column holds the command's id (c_ and 16 hex
	// digits), the key its delivery on watches; JobByTurn never returns it.
	// It waits in the workspace's lane behind the work made before it, so it
	// starts once the asking turn has ended; while it runs, a turn the person
	// sends does not wait for it, but a removal does (laneTake). Its end is
	// command.ended in the record, and its on delivers its exit code and the end
	// of its output to the asking session.
	KindExec = "exec"
)

// Failure reasons.
const (
	ReasonSetup      = "setup"       // the runner could not start the work
	ReasonAgent      = "agent"       // the agent's turn ended in failure
	ReasonRunnerLost = "runner_lost" // the runner's lease expired while running
	ReasonTimeout    = "timeout"
	ReasonExit       = "exit"    // a command (an exec job) exited with a code other than 0
	ReasonRevoked    = "revoked" // the key it acts with ended before it was taken (live.go)
	ReasonNoBox      = "box"     // its agent asks for no box, and the agent's key does not allow it (box.go)
)

// DefaultTeam is the one team every job and runner belongs to for now. The id
// is on every row from the start, so teams do not need a migration later.
const DefaultTeam = "team_default"

// MaxQueued bounds a team's jobs that have not ended. A removal is not
// counted: a machine that is off for long may have many waiting (remove.go),
// and they must not keep the person's turns out.
const MaxQueued = 1000

// openJobsSQL counts the jobs MaxQueued bounds.
const openJobsSQL = `SELECT COUNT(*) FROM jobs WHERE team = ? AND state IN ('queued','taken','running') AND kind != 'remove'`

const schema = `
CREATE TABLE IF NOT EXISTS teams (
	id      TEXT PRIMARY KEY,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS runners (
	id         TEXT PRIMARY KEY,
	team       TEXT NOT NULL REFERENCES teams(id),
	name       TEXT NOT NULL,
	labels     TEXT NOT NULL,
	capacity   INTEGER NOT NULL,
	token_hash TEXT NOT NULL UNIQUE,
	created    INTEGER NOT NULL,
	seen       INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS jobs (
	id           TEXT PRIMARY KEY,
	team         TEXT NOT NULL REFERENCES teams(id),
	kind         TEXT NOT NULL,
	state        TEXT NOT NULL,
	idem_key     TEXT,
	request_hash TEXT NOT NULL,
	spec         TEXT NOT NULL,
	links        TEXT NOT NULL,
	attempt      TEXT,
	turn         TEXT,
	session      TEXT,
	cancel       INTEGER NOT NULL DEFAULT 0,
	reason       TEXT NOT NULL DEFAULT '',
	result       TEXT,
	created      INTEGER NOT NULL,
	updated      INTEGER NOT NULL,
	ended        INTEGER,
	tree         TEXT,
	not_before   INTEGER,
	idem_scope   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS jobs_queue ON jobs(team, state, created);
CREATE INDEX IF NOT EXISTS jobs_session ON jobs(session, state);
CREATE INDEX IF NOT EXISTS jobs_reviews ON jobs(json_extract(links, '$.reviews_job')) WHERE kind = 'review';
-- A session's workspace lives on one runner: the session's later jobs go to
-- it. Written by the finish of the session's first job.
CREATE TABLE IF NOT EXISTS copies (
	id      TEXT PRIMARY KEY,
	team    TEXT NOT NULL REFERENCES teams(id),
	runner  TEXT NOT NULL REFERENCES runners(id),
	kind    TEXT NOT NULL,
	folder  TEXT NOT NULL,
	repo    TEXT NOT NULL DEFAULT '',
	base    TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	closed  INTEGER,
	removed INTEGER,
	removal_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS copies_runner ON copies(runner, closed, removed);
CREATE TABLE IF NOT EXISTS attempts (
	id          TEXT PRIMARY KEY,
	job         TEXT NOT NULL REFERENCES jobs(id),
	number      INTEGER NOT NULL,
	runner      TEXT NOT NULL REFERENCES runners(id),
	state       TEXT NOT NULL,
	lease_until INTEGER NOT NULL,
	taken       INTEGER NOT NULL,
	started     INTEGER,
	ended       INTEGER,
	reason      TEXT NOT NULL DEFAULT '',
	finish_hash TEXT,
	result      TEXT,
	last_seq    INTEGER NOT NULL DEFAULT 0,
	expected_seq INTEGER,
	rules       TEXT,
	settings    TEXT,
	own_login   INTEGER,
	home_login  INTEGER,
	login_refused TEXT,
	lines       TEXT,
	UNIQUE(job, number)
);
CREATE INDEX IF NOT EXISTS attempts_runner ON attempts(runner, state);
CREATE INDEX IF NOT EXISTS attempts_lease ON attempts(state, lease_until);
-- One row per asked job whose result was delivered (asked.go): the turn job
-- that carries it, or why none could be made.
CREATE TABLE IF NOT EXISTS deliveries (
	job      TEXT PRIMARY KEY REFERENCES jobs(id),
	delivery TEXT NOT NULL DEFAULT '',
	error    TEXT NOT NULL DEFAULT '',
	created  INTEGER NOT NULL
);
-- An on: a standing instruction on control, "when this event happens, do
-- this" (on.go). B13 has one event (a turn completes) and one action (start a
-- turn in session with the subject turn's reply). It is a row plus the
-- control loop's check; nothing waits. off is set when it is removed or, for a
-- one-shot, once it has fired. asked was set, before 0.6.8, on an on a turn
-- token registered, which then counted as asked work; ons no longer count and
-- it is no longer read. filter, on an on over a session (watchon.go), is the
-- session whose turns it watches, with subject empty and cursor the record seq
-- it has read to; it does not go off when it fires. limits held the
-- caps of the turn that made the on before 0.7.4; it is no longer written or
-- read. chain held a copy of
-- the maker's tree before 0.6.x; it is no longer written or read. report,
-- on an on over a session, is when it delivers: '' or done, once the session
-- has nothing in flight; every, each turn. held is the turn whose result a done
-- on keeps until then (watchon.go). timer, due and skipped are a timer's
-- (timer.go): its schedule, key and turn; its next due time, in UTC; and the
-- last due time it skipped, NULL once it starts a turn.
CREATE TABLE IF NOT EXISTS ons (
	id       TEXT PRIMARY KEY,
	team     TEXT NOT NULL REFERENCES teams(id),
	event    TEXT NOT NULL,
	subject  TEXT NOT NULL,
	session  TEXT NOT NULL,
	maker    TEXT NOT NULL,
	idem_key TEXT NOT NULL DEFAULT '',
	off      INTEGER,
	created  INTEGER NOT NULL,
	chain    TEXT,
	asked    INTEGER,
	limits   TEXT,
	action   TEXT,
	cursor   INTEGER,
	filter   TEXT,
	report   TEXT,
	held     TEXT,
	timer    TEXT,
	due      INTEGER,
	skipped  TEXT
);
CREATE INDEX IF NOT EXISTS ons_live ON ons(team, event, off);
-- B15 (his call, 2026-11-19): an on is deduped by its idempotency_key ONLY, the
-- one mechanism POST /api/v0/turns uses — several ons may watch one turn, the
-- same key returns the same on, a reused key with other fields is a conflict.
-- The pre-B15 one-on-per-subject uniqueness is dropped (addColumns drops the
-- ons_subject index for an older queue); the idem_key column and its ons_idem
-- unique index are added there too, after the ALTER that gives the column.
-- One row per time an on fired, keyed so a fire happens exactly once even
-- across a control restart: the same role the deliveries table plays for the
-- old delivery. For a one-shot turn.completed on, key is the subject turn; for
-- a timer, the due time.
-- An idempotency key sent with an on that returned an on already live (an on
-- over a session, watchon.go), bound to it so the key always names that on:
-- a reuse with other fields is a conflict, and a retry after the on was
-- removed returns it rather than make another. The on's own first key stays
-- in ons.idem_key; onByKey reads both.
CREATE TABLE IF NOT EXISTS on_keys (
	team  TEXT NOT NULL,
	key   TEXT NOT NULL,
	on_id TEXT NOT NULL REFERENCES ons(id),
	PRIMARY KEY (team, key)
);
CREATE TABLE IF NOT EXISTS on_fires (
	on_id   TEXT NOT NULL REFERENCES ons(id),
	key     TEXT NOT NULL,
	job     TEXT NOT NULL DEFAULT '',
	error   TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	PRIMARY KEY (on_id, key)
);
-- One position in the record per team and record kind, read by every on over a
-- session (watchon.go, FireWatchOns): the seq the check has read to. The tick
-- reads the record once from here and hands each event to the ons that watch
-- its session, so its work follows the events and the ons holding a result,
-- not the number of ons (#219). An on's own cursor stays the seq it starts
-- reading after.
CREATE TABLE IF NOT EXISTS watch_cursors (
	team TEXT NOT NULL,
	kind TEXT NOT NULL,
	seq  INTEGER NOT NULL,
	PRIMARY KEY (team, kind)
);
CREATE TABLE IF NOT EXISTS attempt_events (
	attempt TEXT NOT NULL REFERENCES attempts(id),
	seq     INTEGER NOT NULL,
	time    INTEGER NOT NULL,
	kind    TEXT NOT NULL,
	data    TEXT NOT NULL,
	PRIMARY KEY (attempt, seq)
);
`

// Errors the protocol answers with.
var (
	// ErrNotFound: no such job, attempt or runner for this caller. An
	// attempt of another runner, or a job of another team, is not found.
	ErrNotFound = errors.New("queue: not found")
	// ErrStale: the attempt is no longer the job's current one, its lease
	// expired, or its number is wrong. The runner must stop its work.
	ErrStale = errors.New("queue: the attempt is not current")
	// ErrKeyConflict: an idempotency key already names a job with other
	// fields.
	ErrKeyConflict = errors.New("queue: the idempotency key names another job")
	// ErrFinishConflict: the attempt already finished with another result.
	ErrFinishConflict = errors.New("queue: the attempt already finished with another result")
	// ErrFull: the team has MaxQueued jobs that have not ended.
	ErrFull = errors.New("queue: too many jobs waiting")
	// ErrBadState: the request does not fit the attempt's state, such as
	// finishing with a status that is not an end.
	ErrBadState = errors.New("queue: not allowed in this state")
	// ErrSessionClosed: the session was closed; it takes no more jobs.
	ErrSessionClosed = errors.New("queue: the session is closed")
)

// GapError: an events batch starts after the next expected sequence number.
type GapError struct{ Next int64 }

func (e *GapError) Error() string { return fmt.Sprintf("queue: events must start at %d", e.Next) }

// HomeAgent is Spec.AgentHome for a turn in its agent's own home
// (agents.HomeAgent; queue imports nothing of agents).
const HomeAgent = "agent"

// Spec is what a turn job asks for. It is frozen when the job is made. A
// session's first job names its workspace: Folder, used as it is. (Repo,
// a git worktree the runner made, Isolate and Fork, a copy, and several Folders
// are an older build's, and refused: WorksInCopy.) A later job names Session, and may name an
// agent: its turn then runs on that agent, in the session's workspace.
//
// Harness is the harness, the program that runs the turn, such as claude; its
// JSON name is agent, as the runner protocol has always named it. AgentID, Access
// and KeyEnv come from the saved agent the job was made for; the API fills
// them, never the caller.
type Spec struct {
	Harness string      `json:"agent,omitempty"`
	AgentID ids.AgentID `json:"agent_id,omitempty"`
	Access  string      `json:"access,omitempty"`
	KeyEnv  string      `json:"key_env,omitempty"`
	// Folder and Repo are paths, as a request names them. The control
	// plane never keeps them: the folder's machine gives it a reference
	// (FolderRef, RepoRef, and Machine, the machine that owns it), and
	// only the reference is stored. A job stored before references may
	// still hold a path; the runner that takes it registers it.
	Folder    string `json:"folder,omitempty"`
	FolderRef string `json:"folder_ref,omitempty"`
	// Folders, in place of FolderRef, for a workspace with several folders:
	// each folder's reference and name, as the workspace record holds them.
	// A workspace with one folder names it in FolderRef, as always.
	Folders []workspace.Place `json:"folders,omitempty"`
	Isolate bool              `json:"isolate,omitempty"`
	Repo    string            `json:"repo,omitempty"`
	RepoRef string            `json:"repo_ref,omitempty"`
	// Machine is the id of the machine whose runner takes the job.
	Machine string `json:"machine,omitempty"`
	// Labels: a runner takes the job only if it has every one.
	Labels  []string      `json:"labels,omitempty"`
	Session ids.SessionID `json:"session,omitempty"`
	// Workspace is where the turn runs: the runner opens or loads its copy at
	// <workdir>/<workspace>. It is the session's workspace, filled by the
	// control plane from the record, never by the caller, so it is stripped
	// for the idempotency hash (asked). An asked turn runs in the asker's
	// workspace, so its workspace is not its own session's id.
	Workspace ids.WorkspaceID `json:"workspace,omitempty"`
	// Scratch, on a turn of a session with no working folder, is the session
	// whose scratch folder it runs in: its own, or the one whose line it was
	// opened in by asking (store.ScratchOf). Control fills it, never a caller.
	// Workspace is then that session's id, so the turns that share a scratch
	// share a line and a machine as a workspace's turns do (scratch.go).
	Scratch ids.SessionID `json:"scratch,omitempty"`
	// ScratchOwn, on a job in a scratch: its session was asked for with
	// scratch own (event.Event.ScratchOwn). Control fills it from the record,
	// never a caller; only the first start in the scratch reads it, to mark
	// the scratch (scratchBoxed).
	ScratchOwn bool `json:"scratch_own,omitempty"`
	// ScratchBoxed: the job works in a boxed scratch (scratchBoxed), read
	// with the job every time, never stored. Everything in such a scratch
	// runs in the box (NoBox), what cannot is refused at its start
	// (refuseScratchBoxed), and its runner starts the wall in the wall's own
	// folder, so git works there (run.Request.BoxedScratch).
	ScratchBoxed bool   `json:"scratch_boxed,omitempty"`
	Prompt       string `json:"prompt"`
	Model        string `json:"model,omitempty"`
	// ModelFromAgent: Model came from the saved agent, not the request. It
	// is never stored; it only keeps the request's hash what was asked.
	ModelFromAgent bool `json:"-"`
	// AgentModel: a session's next turn that names no model gets its named
	// agent's model here, filled by the control plane when it read the
	// agent, and runs with it.
	AgentModel string `json:"agent_model,omitempty"`
	// AgentMode: the mode of the saved agent the turn runs on, filled by the
	// control plane when it read the agent, never by the caller. A turn whose
	// workspace gives it more room than this is never made (ModeRefusal).
	// Empty for a command: it runs in its workspace's mode.
	AgentMode string `json:"agent_mode,omitempty"`
	// AgentBox is policy.BoxNone for a turn that asks for no box, else empty:
	// the box. The control plane fills it with AgentMode from the saved agent
	// (agents.Agent.Box), never the caller; for a command, and an agent of box:
	// asker, the write that makes the job settles it (askedBox). It is an ask: Start
	// decides it by the agent's key (box.go), and only a turn it lets start
	// runs. A runner that reads no such field, or another word, builds the box.
	AgentBox string `json:"agent_box,omitempty"`
	// AgentHome: the home of the saved agent the turn runs on (agents.Agent.Home),
	// filled by the control plane with AgentMode, never by the caller. "agent"
	// runs the turn's harness in the agent's own home on the runner
	// (run.Request.AgentHome); empty or "person" runs it as before.
	AgentHome string `json:"agent_home,omitempty"`
	// AgentKey is the id of the key the turn acts with: its agent's
	// (agents.go), and one of those it belongs to (jobKeys). Filled by the one
	// write that makes the job (createAt), never by a caller, and not part of the request's hash. Never
	// a value: an agent's key has none.
	AgentKey string `json:"agent_key,omitempty"`
	// AgentName: the name of the saved agent the turn runs on, as a policy's
	// line names it. Never stored: it is read where the turn of an on is
	// decided (onMayStart).
	AgentName string `json:"-"`
	// Typed and TypedMachine: a new session's folder as the request typed
	// it, and the machine it named. They are never stored; they only keep
	// the request's hash what was asked, so a retry with the same key gets
	// its turn without its folder being checked again.
	Typed        string `json:"-"`
	TypedMachine string `json:"-"`
	// TypedFolders, for a folder job of several typed folders: their paths,
	// in order, handed to the runner that takes it and never stored (Folder
	// holds the path of a job of one).
	TypedFolders []string `json:"typed_folders,omitempty"`
	// FolderOp, on a folder job: FolderList lists the folders inside one
	// folder of the machine, FolderMake makes a new folder in one; empty
	// checks and registers typed folders. The folder (and a make's name) ride
	// FolderArgs, handed to the runner that takes the job and never stored,
	// as typed paths are (folder.go). A runner of a build before it reads
	// neither Folder nor TypedFolders on such a job, so it refuses the job
	// rather than register the folder.
	FolderOp   string   `json:"folder_op,omitempty"`
	FolderArgs []string `json:"folder_args,omitempty"`
	// ProcessesOf, for a processes job: the turn whose processes the
	// machine's runner lists (t_ and 16 hex digits).
	ProcessesOf string `json:"processes_of,omitempty"`
	// MakeWorkspace, on a folder job: the workspace.created a request asked
	// for on the typed folders, which control's finisher writes once the
	// job succeeds, with each typed folder's reference filled in
	// (jobs.keepOutcomes). Its folder references for typed folders are
	// empty, and it names no path.
	// It is an event.Event as JSON: the queue's types reach the folder side
	// (connector), which uses nothing of the record.
	MakeWorkspace json.RawMessage `json:"make_workspace,omitempty"`
	// MakeHash: the hash of the request that asked for MakeWorkspace
	// (FolderRequest.Hash). A retry is matched by it, not by
	// MakeWorkspace (asked).
	MakeHash string `json:"make_hash,omitempty"`
	// Awaits, on a turn job: the folder check (a folder job with
	// MakeWorkspace) that makes the turn's workspace, which the record does
	// not hold yet. No runner takes the job while it is set; settleAwaitsTx
	// fills in the workspace's folders and clears it once the check made the
	// workspace, or ends the turn failed with the check's reason
	// (awaits.go). Filled by control, never by a caller.
	Awaits string `json:"awaits,omitempty"`
	// Awaited: the folder check a turn waited for, kept once it is settled
	// (Awaits cleared). A retry of the request sent while the workspace was
	// still being made then hashes as that request did (createAt).
	Awaited string `json:"awaited,omitempty"`
	// Command and CommandTimeout, for an exec job: the shell command line
	// (run by /bin/sh -c in the workspace's folder) and the most seconds it
	// may run before the runner stops it.
	Command        string `json:"command,omitempty"`
	CommandTimeout int64  `json:"command_timeout,omitempty"`
	// Wall is the wall the turn's processes run in (package wall on the
	// runner), filled by control, never by a caller: WallCopy for every turn
	// but one in the folder as it is that asks for no box (WallOf). A job with
	// one goes only to a runner that reports it can build it (wallTake), and
	// any other runner refuses it. It is not part of the request's hash.
	Wall string `json:"wall,omitempty"`
	// Fork, on a job of a workspace made from another workspace's copy: the
	// source and the checkpoint its copy was made from. Only a job from before
	// 0.7.7 has one, and it is refused (WorksInCopy).
	Fork *Fork `json:"fork,omitempty"`
	// TimeLimit, for a turn: the most seconds it may run before its runner
	// stops it, as a stop does, and it ends failed with reason timeout. 0 is
	// no limit.
	TimeLimit int64 `json:"time_limit,omitempty"`
	// Made, on a turn job in an existing session: AgentBus made the session
	// (POST /api/v0/sessions), as control's record says (ReadMadeWith). Only
	// control's record holds that, so control puts it on every turn job it
	// makes (createAt), the person's and a delivered result's alike, and the
	// runner's engine reads it: a session AgentBus did not make continues
	// only by its vendor's resume id (run.Request.Made). Never a caller's,
	// and not part of the request's hash.
	Made bool `json:"made,omitempty"`
	// Remove, on a remove job: what its machine removes, and by which event
	// of the record (remove.go). Control's only.
	Remove *Removal `json:"remove,omitempty"`
	// RecordSeq, on a turn job: the record's last event when the job was made
	// (Lifecycle.At). The runner keeps the latest one that ran in each home
	// and copy, and a removal decided before it removes nothing (remove.go).
	// Never a caller's, and not part of the request's hash.
	RecordSeq int64 `json:"record_seq,omitempty"`
}

// Fork is where a workspace made from another workspace's copy comes from:
// the source workspace and the checkpoint of its copy.
type Fork struct {
	Workspace  ids.WorkspaceID `json:"workspace"`
	Checkpoint string          `json:"checkpoint"`
}

// Places are the workspace's folders as the job names them: each of Folders,
// or the one FolderRef as a place with no name (its copy is the folder
// itself), or none.
func (spec Spec) Places() []workspace.Place {
	if len(spec.Folders) > 0 {
		return spec.Folders
	}
	if spec.FolderRef != "" {
		return []workspace.Place{{Ref: spec.FolderRef}}
	}
	return nil
}

// asked is spec as the request named it, for the idempotency hash: the
// saved agent by its id, without what the control plane filled in from it.
// A retry after the agent was edited then still matches, and gets the job
// the first request made, with what was frozen then.
func (spec Spec) asked() Spec {
	a := spec
	if a.AgentID != "" {
		a.Harness = string(a.AgentID)
	}
	a.AgentID, a.Access, a.KeyEnv, a.AgentModel, a.AgentMode, a.AgentBox, a.AgentHome, a.Wall, a.AgentKey = "", "", "", "", "", "", "", "", ""
	a.AgentName = ""
	a.Made, a.RecordSeq = false, 0
	// Workspace is derived from the session by the control plane, so it is not
	// part of what the caller asked: a retry matches whatever the workspace is.
	a.Workspace, a.Scratch, a.ScratchOwn, a.ScratchBoxed = "", "", false, false
	// A turn that waited for its workspace was asked with no folders: its
	// folders are the workspace's, filled in once it is made (awaits.go).
	if a.Awaits != "" {
		a.FolderRef, a.Folders = "", nil
	}
	a.Awaits, a.Awaited = "", ""
	if a.Typed != "" {
		a.Folder, a.FolderRef, a.Machine = a.Typed, "", a.TypedMachine
	}
	if a.ModelFromAgent {
		a.Model = ""
	}
	if a.MakeHash != "" {
		a.MakeWorkspace = nil
	}
	return a
}

// Links ties a job to other work.
type Links struct {
	// ContinuesTurn: the framework turn this job's turn continues.
	ContinuesTurn string `json:"continues_turn,omitempty"`
	// RedoOf: the job this one does again.
	RedoOf string `json:"redo_of,omitempty"`
	// Chain: the request tree this job is in, and (for asked work) the turn
	// that asked for it (Chain.By/BySession). The result is delivered by an
	// on row registered for the job (on.go), not from here. Set on asked work
	// and on the turns that deliver its results.
	Chain *Chain `json:"chain,omitempty"`
	// ResultOf: this turn job delivers that job's result. AgentBus started
	// it, not the person.
	ResultOf *ResultOf `json:"result_of,omitempty"`
	// ApplyBy: who asked for a folder, home or processes job.
	ApplyBy *By `json:"apply_by,omitempty"`
	// Fired: a timer started this turn (timer.go). Control sets it as the job
	// is made (createAt).
	Fired *Fired `json:"fired,omitempty"`
	// Step: a step of an automation's run asked for this turn (runstep.go).
	// Control sets it as the job is made (createAt); a turn that continues one
	// (retry.go) keeps it.
	Step *Step `json:"step,omitempty"`
	// Retry: AgentBus made this turn job to continue its session after a
	// turn whose vendor could not be reached (retry.go).
	Retry *Retry `json:"retry,omitempty"`
	// KeyID and KeyName: the API key the person asked for this turn with,
	// from control's table (api, run.KeyGrant); on work below such a turn
	// (asked, delivered, retried), the same key, carried down when the job
	// is made (keyof.go). Control binds them to the turn's events
	// (jobs/record.go). Not part of the request's identity (hashLinks): a
	// retry through another of the person's keys finds the turn, which stays
	// the first key's.
	KeyID   string `json:"key_id,omitempty"`
	KeyName string `json:"key_name,omitempty"`
	// SignIn: the sign-in of KeyID the cockpit asked for this turn through,
	// for the record only; never carried down. Not part of the request's
	// identity, as KeyID is not.
	SignIn string `json:"signin,omitempty"`
	// MadeBy: for a turn an on delivered, the on's maker: the turn that
	// registered it, or the API key (Maker.Ref). That key, or the key of that
	// turn's agent, must be live for the delivery to be made (live.go). Not
	// part of the request's identity (hashLinks).
	MadeBy string `json:"made_by,omitempty"`
	// Message: the id of the message this turn job carries, made by control
	// when the job is made (createAt), never by a caller: every turn job has
	// one. A retry repeats the message of the turn it continues and keeps its
	// id. Not part of the request's identity (hashLinks).
	Message ids.MessageID `json:"message,omitempty"`
	// Answers: the id of the ask this turn's work answers, fixed when the
	// job is made (message.go, answersOf). Not part of the request's
	// identity either.
	Answers ids.MessageID `json:"answers,omitempty"`
	// Steer: what became of the message's note, when it was made in a
	// session with a turn not yet ended (notes.go, the Steer* words). Set
	// by control in the write that makes the job, never by a caller; not
	// part of the request's identity.
	Steer string `json:"steer,omitempty"`
	// From is what caused the work that no field above names: the on that
	// delivers it and the runs of who asked. It is kept as the runs the job
	// carries (carries.go), not here.
	From Cause `json:"-"`
}

// AskedBy and AskedIn are the turn that asked for the work and its session, ""
// for work no turn asked for.
func (l Links) AskedBy() string {
	if l.Chain == nil {
		return ""
	}
	return l.Chain.By
}

func (l Links) AskedIn() string {
	if l.Chain == nil {
		return ""
	}
	return l.Chain.BySession
}

// Job is one requested turn.
type Job struct {
	ID             string `json:"id"`
	Team           string `json:"team"`
	Kind           string `json:"kind"`
	State          string `json:"state"`
	IdempotencyKey string `json:"idempotency_key,omitempty"`
	Spec           Spec   `json:"spec"`
	Links          Links  `json:"links"`
	Attempt        string `json:"attempt,omitempty"`
	// Turn, for a turn or review job: the id of the turn it runs, named when
	// the job is made, so the turn is known while it waits. The runner
	// starts the turn with this id, whichever attempt runs it.
	Turn            string          `json:"turn,omitempty"`
	CancelRequested bool            `json:"cancel_requested,omitempty"`
	Reason          string          `json:"reason,omitempty"`
	Result          json.RawMessage `json:"result,omitempty"`
	// Session: the framework session the job's turn ran in, once known.
	Session string `json:"session,omitempty"`
	// Tree, for a turn job: the request tree the turn belongs to, recorded
	// once when the job is made (treeOf) and never changed.
	Tree string `json:"tree,omitempty"`
	// Owner is the owner whose authority the job acts with, written once by
	// the one door that makes jobs (createAt) from the queue's owner
	// (Open), and never changed. A job made before 0.6.15 was given the
	// queue's owner when it first opened (giveOwner).
	Owner   ids.OwnerID `json:"owner,omitempty"`
	Created time.Time   `json:"created"`
	Updated time.Time   `json:"updated"`
	Ended   *time.Time  `json:"ended,omitempty"`
	// EndSeq is the job's end number, once it ended: the queue's own order
	// of ends (endNumbers). 0 before. Control's only.
	EndSeq int64 `json:"-"`
	// Taken: a runner took the job at least once (it has an attempt). A
	// message offered as a note is a turn only once taken (Hidden).
	Taken bool `json:"-"`
	// NotBefore: no runner takes the job before this time (nil: at once).
	NotBefore *time.Time `json:"not_before,omitempty"`
	Attempts  []Attempt  `json:"attempts,omitempty"`
	// Workspace, for a job of a known session: where its runner keeps it.
	Workspace *Workspace `json:"workspace,omitempty"`
}

// InFolder says a job of kind with spec is a turn that works in a folder of the
// person's as it is, the one rule for it on control. One in scratch has no such
// folder, so it puts work only in its own line, and a job of a copy never runs. The
// turn's reach is read from it (jobs.TurnGrant); what it may do and its box are not
// (WallOf).
func InFolder(kind string, spec Spec) bool {
	return kind == KindTurn && spec.Scratch == "" && !WorksInCopy(spec, nil)
}

// ModeRefusal is why a turn job of kind with spec may not be made, or nil: the
// one rule that holds a turn to its agent's mode (spec.AgentMode, as the saved
// agent stores it). An agent saved in Copy mode never works in the folder as it
// is. A Direct agent works where it is pointed. A command is held to nothing
// here. Fixed wording: the API answers it, and a delivery or a retry that it
// stops names it.
func ModeRefusal(kind string, spec Spec) *ModeRefused {
	agent := policy.StoredMode(spec.AgentMode)
	switch {
	case kind != KindTurn || agent == "" || agent == policy.Direct:
		return nil
	case agent != policy.Copy:
		return &ModeRefused{Why: "the agent's mode is not one AgentBus knows, so its turn was not started"}
	case !InFolder(kind, spec):
		return nil
	}
	name := spec.AgentName
	if name == "" {
		name = string(spec.AgentID)
	}
	return &ModeRefused{Why: CopyAgentRetired(name), Gone: true}
}

// ModeRefused is a turn job create would not make (turnRefusal says why).
type ModeRefused struct {
	Why string
	// Gone: its workspace is a copy, or its agent was saved in Copy mode, which
	// is retired for good: a 410, not a 409.
	Gone bool
}

func (e *ModeRefused) Error() string { return e.Why }

// WallOf is the wall a job of kind with spec runs in, the one rule for it:
// "" for a job that is no turn, and for a turn that runs with no box
// (NoBox); WallCopy for every other turn.
// Control stamps it on the job and routes the job by it to a runner that can
// build it (caps.go, where wallOf is the same rule in SQL), and the runner
// builds what it says.
func WallOf(kind string, spec Spec) string {
	if kind != KindTurn || NoBox(kind, spec) {
		return ""
	}
	return WallCopy
}

// WallCopy is the one wall a turn runs in (Spec.Wall); the runner's package
// wall names it the same.
const WallCopy = "copy"

// Workspace kinds.
const (
	WorkspaceWorktree = "worktree" // a git worktree the runner made, and removes on close
	WorkspaceCopy     = "copy"     // a copy of the job's folder the runner made, and removes on close
	WorkspaceFolder   = "folder"   // a folder the job named, never removed
	WorkspaceScratch  = "scratch"  // a session's scratch folder, which goes with the session (scratch.go)
)

// Workspace is where a session's turns run, on its runner.
type Workspace struct {
	Session string `json:"session"`
	// Machine: the machine the copy is on (con_...), every sign-in of which
	// takes the workspace's turns; "" when the sign-in that made it named
	// none (copyMachine).
	Machine string `json:"machine,omitempty"`
	Kind    string `json:"kind"`
	// Space: a copy or worktree, by its id on its runner. FolderRef: a
	// folder used as it is, by its reference. Folder: a path on the
	// runner, kept only by a session made before these ids. The control
	// plane reads no file through any of them.
	Space     string     `json:"space,omitempty"`
	FolderRef string     `json:"folder_ref,omitempty"`
	Folder    string     `json:"folder,omitempty"`
	Created   time.Time  `json:"created"`
	Closed    *time.Time `json:"closed,omitempty"`
	Removed   *time.Time `json:"removed,omitempty"`
}

// Attempt is one execution of a job.
type Attempt struct {
	ID         string          `json:"id"`
	Job        string          `json:"job"`
	Number     int             `json:"number"`
	Runner     string          `json:"runner"`
	State      string          `json:"state"`
	LeaseUntil time.Time       `json:"lease_until"`
	Taken      time.Time       `json:"taken"`
	Started    *time.Time      `json:"started,omitempty"`
	Ended      *time.Time      `json:"ended,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	// LastSeq is the highest event sequence number stored.
	LastSeq int64 `json:"last_seq"`
	// ExpectedSeq is the last sequence number the runner said it sent, in
	// its finish. When it is above LastSeq, events are missing.
	ExpectedSeq *int64 `json:"expected_seq,omitempty"`
	// Rules is the version of the rules the attempt's turn took when it
	// started (PinRules): its commands, its tools and its calls to the API
	// are all decided by them. Empty for an attempt that is not a turn, or
	// one started before the rules were kept.
	Rules string `json:"rules,omitempty"`
	// TurnStarted: the runner reported the attempt's turn started. The
	// attempt id is then a turn in the record. Read from its events, never
	// kept.
	TurnStarted bool `json:"turn_started,omitempty"`
	// OwnLogin: the attempt's turn runs on its tool's own login on its
	// runner's machine, so the runner's gateway sends its calls to the vendor
	// and records them, and control's relay never sees them. Decided once,
	// when the attempt starts (PinLogin), and read from here by control and
	// the runner alike: nothing decides it again.
	OwnLogin bool `json:"own_login,omitempty"`
	// HomeLogin: the attempt's turn, on its tool's own login, runs on the
	// login in its agent's own home, not the one of the runner's user: true
	// for every such turn of an agent whose home is its own (jobs' loginOf).
	// This release's runner reads it from the job's agent; one of 0.7.6, of
	// the same protocol, runs on the person's login without it.
	HomeLogin bool `json:"home_login,omitempty"`
}

// Runner is one enrolled runner.
type Runner struct {
	ID     string   `json:"id"`
	Team   string   `json:"team"`
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
	// Capacity is the machine's turns at once (atonce.go): its row's value,
	// or its default from the CPUs it reported.
	Capacity int       `json:"capacity"`
	Created  time.Time `json:"created"`
	Seen     time.Time `json:"seen"`
	// Caps: what the runner reported it can do; nil before its first report.
	Caps *Capabilities `json:"capabilities,omitempty"`
	// The rest is control's own, stamped by control's clock as reports
	// arrive (report.go), never sent by a runner and never in a reply.
	//
	// Generation is the report generation control holds; 0 for none.
	Generation int64 `json:"-"`
	// Reported is when control last heard that Generation still stands: a
	// report, or a beat naming it. Zero before the first.
	Reported time.Time `json:"-"`
	// HomesReported is when control last heard a beat that carried a probe
	// of the runner's agent homes (Beat.HomesProbed): the age of the report's
	// logins rows, apart from its CLI rows' (HomeLogin). Zero before the first.
	HomesReported time.Time `json:"-"`
	// ProbeEvery is the probe interval control gave the runner, which its
	// report's age is measured in (Stale).
	ProbeEvery time.Duration `json:"-"`
	// Since is when each CLI row's login value last changed, by row name.
	Since map[string]time.Time `json:"-"`
	// Protocol is the runner protocol its last refused call named, and 0 both
	// when that call named none and when no call of its stands refused: on
	// its own it does not say that one does.
	Protocol int `json:"-"`
	// ProtocolAt is when control first saw the refusal that still stands, and
	// zero when none does. It alone says whether one is outstanding, and it
	// is what ReportState reads.
	ProtocolAt time.Time `json:"-"`
	// CapacitySet: Capacity is a value set on the row, not the machine's
	// default.
	CapacitySet bool `json:"-"`
	// FolderSince is when each folder of the report first appeared in it,
	// by reference, by control's clock.
	FolderSince map[string]time.Time `json:"-"`
	// Stranded, on the row a sign-in just let in, is how many open copies
	// of its machine's sessions another row still holds (adoptMachineTx):
	// their turns are never taken. Zero on every row read later.
	Stranded int `json:"-"`
}

// AttemptEvent is one runner event of an attempt.
type AttemptEvent struct {
	Seq  int64           `json:"seq"`
	Time time.Time       `json:"time"`
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Finish is how a runner ends an attempt.
type Finish struct {
	Status string          `json:"status"` // Finished, Failed or Cancelled
	Reason string          `json:"reason,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
	// LastSeq is the last event sequence the runner sent, so the record
	// shows whether it is complete.
	LastSeq int64 `json:"last_seq"`
	// Notes, for a turn: the ids of control's notes the turn was given (a
	// model call that carried them got a 2xx). End marks them delivered in
	// the write that ends the job, before its workspace's lane frees, so a
	// message given as a note never also runs (notes.go), even when the
	// turn's context.added reaches control after its end.
	Notes []int64 `json:"notes,omitempty"`
	// Session and Workspace, from a session's first job: the framework
	// session the turn opened, and where its workspace is. They tie the
	// session's later jobs to this runner.
	Session   string     `json:"session,omitempty"`
	Workspace *Workspace `json:"workspace,omitempty"`
	// Kept, when set, is the result the job keeps in place of Result: the
	// same result with its outcomes already in control's record and only
	// named here (the Result.*Event pointers). It is not part of the
	// finish's hash, so a finish sent again still matches the first.
	Kept json.RawMessage `json:"-"`
	// Unreached, set by control from its record and never by a runner: the
	// turn failed while its newest model call never reached the vendor.
	// End then continues the turn (retry.go). Not part of the hash either.
	Unreached bool `json:"-"`
}

// CheckFinish says whether f can end job j, before anything is written:
// End refuses the same finishes, with the same errors.
func CheckFinish(j Job, f Finish) error {
	if f.Status != Finished && f.Status != Failed && f.Status != Cancelled {
		return ErrBadState
	}
	if j.Kind == KindTurn && f.Session != "" && f.Session == j.Session && f.Workspace != nil {
		w := f.Workspace
		if w.Kind != WorkspaceWorktree && w.Kind != WorkspaceCopy && w.Kind != WorkspaceFolder {
			return ErrBadState
		}
		if w.Space != "" && !SpaceShape.MatchString(w.Space) || w.FolderRef != "" && !FolderRefShape.MatchString(w.FolderRef) {
			return ErrBadState
		}
	}
	return nil
}

// Queue is one jobs file. It is safe for concurrent use.
type Queue struct {
	// opened is when this process opened the queue, by its clock: a runner
	// is found gone only once control has been up RunnerFresh (MarkGone).
	opened time.Time
	// lifeMu keeps a turn's making and an archive's decision apart, and life
	// is how a turn reads its session's archive (remove.go).
	lifeMu sync.Mutex
	life   *Lifecycle
	// db is the one write connection, first come first served (writer.go).
	db *writer
	// rd reads for the lists (Closed, LatestTurns, Waiting, NeverStarted,
	// JobsByTurns): connections apart from db's one, which every write and
	// every periodic job's transaction holds while it runs. 2026-12-08: the
	// session list waited on db behind the tick's transactions.
	rd *sql.DB
	// wrStmts and rdStmts are the take's statements, prepared on db and on
	// rd (boundnow.go).
	wrStmts, rdStmts *stmtCache
	now              func() time.Time
	// owner is the owner every job is made for, named when it opens (Open):
	// control's one owner today.
	owner ids.OwnerID

	mu   sync.Mutex
	subs map[chan struct{}]struct{}
	told chan struct{} // a fact may have come due (due.go)
	// dueMu is held by the one pass that writes what is due (SettleDue).
	dueMu sync.Mutex
	// awayLease is the lease control asked the queue to cover its gaps for
	// (ExtendLeasesWhenAway); zero: not asked. touched is the wall time, in
	// nanoseconds, at which the last committed transaction began. Both are
	// under mu.
	awayLease time.Duration
	touched   int64
	// began is the time the transaction in progress began, for txNow; nil
	// between transactions. One connection means one transaction at a time.
	began *time.Time
	// sweptAt is when a sweep of the queue last committed (takeidle.go),
	// under mu.
	sweptAt time.Time
	// typed holds the paths of each folder job that waits, by job id: in
	// memory only, never in the file (folder.go).
	typedMu sync.Mutex
	typed   map[string]typedPaths
	// shown holds what each folder list or make answered, by job id: in
	// memory only, never in the file, for FolderKeep (folder.go).
	shownMu sync.Mutex
	shown   map[string]shownFolder
	// folderLimit is how long a folder, home or processes job waits for
	// its answer, in nanoseconds of the queue's clock (SetFolderLimit);
	// zero is FolderWait.
	folderLimit atomic.Int64
	// reply reads a turn's whole reply from the record (ReadReplyWith), in
	// place of a copy in the job result.
	reply ReplyReader
	// span reads a turn's start and end from the record (ReadSpanWith).
	span SpanReader
	// refused records a delivery an on refused (ReportRefusedWith).
	refused RefusedReporter
	// idleSeen, in tests only, runs once a held result's session is seen
	// idle and its latest turn read, before the delivery is written
	// (releaseHeld): where a turn queued concurrently lands.
	idleSeen func()
	// watchSeen, in tests only, runs for each on over a session the tick
	// looks at: one an event concerns, or one holding a result (FireWatchOns).
	watchSeen func(on string)
	// watchMu: one check of the ons over a session at a time, and no on
	// made or removed during one (FireWatchOns, RegisterWatchOn, RemoveOn).
	watchMu sync.Mutex
	// runStopped reads whether an automation's run was stopped
	// (ReadRunStoppedWith).
	runStopped RunStopped
	// runs starts the runs of automations that start by themselves (starts.go).
	runs RunHooks
	// made reads whether AgentBus made a session (ReadMadeWith), for a
	// turn job's Spec.Made.
	made MadeReader
	// retry is how a turn whose vendor could not be reached is continued
	// (retry.go).
	retry      RetryPolicy
	retryAgent AgentOf
}

// By says who asked for a job, by the kind of token it came with (the
// record's event.By). Never the token.
type By struct {
	Kind    string      `json:"kind"` // person or agent
	Session string      `json:"session,omitempty"`
	Turn    string      `json:"turn,omitempty"`
	Agent   ids.AgentID `json:"agent,omitempty"` // agent: the saved agent its token names
	// person: the API key the person asked with, from control's table, and
	// the sign-in of it the cockpit asked through, if one did.
	KeyID   string `json:"key_id,omitempty"`
	KeyName string `json:"key_name,omitempty"`
	SignIn  string `json:"signin,omitempty"`
	// from is what else caused what it asks for, such as the run a step is of.
	// Kept as what the job carries (carries.go), and set by PersonBy and AgentBy.
	from Cause
}

// PersonBy is a person who asks through API key keyID, as c caused it, through
// its sign-in signIn when the cockpit asks ("" for none), and AgentBy an
// agent's turn. They are the one way to a By outside this package.
func PersonBy(c Cause, keyID, keyName, signIn string) *By {
	return &By{Kind: SenderPerson, KeyID: keyID, KeyName: keyName, SignIn: signIn, from: c}
}

func AgentBy(c Cause, session, turn string, agent ids.AgentID) *By {
	return &By{Kind: SenderAgent, Session: session, Turn: turn, Agent: agent, from: c}
}

// Asks makes a *By the Asker of agentrow and integrationrow.
func (b *By) Asks() {}

// cause is all that caused what b asks for. A nil By is AgentBus itself, whom
// nothing caused.
func (b *By) cause() Cause {
	if b == nil {
		return Cause{}
	}
	return b.from.and(Cause{Turns: []string{b.Turn, b.KeyID}})
}

// ref is who b is, by id: its turn, else its key; "" for AgentBus itself, and for
// the person with no key.
func (b *By) ref() string {
	if b == nil {
		return ""
	}
	return cmp.Or(b.Turn, b.KeyID)
}

// ReplyReader reads the whole text of a turn's last reply from the record,
// by its session and turn. "" when there is none.
type ReplyReader func(session, turn string) (string, error)

// ReadReplyWith sets how the queue reads a turn's reply from the record, for
// a review prompt's author reply and an asked result's reply, in place of a
// copy in the job result. Set it before the queue is used.
func (q *Queue) ReadReplyWith(r ReplyReader) { q.reply = r }

// SpanReader reads a turn's start and end as the record holds them, by its
// session and turn: the started and ended GET /api/v0/turns/{id} shows. ok is
// false while the record holds no end.
type SpanReader func(session, turn string) (started, ended time.Time, ok bool, err error)

// ReadSpanWith sets how the queue reads a turn's start and end from the
// record, for how long a command line's turn ran in its delivered result.
// Set it before the queue is used.
func (q *Queue) ReadSpanWith(r SpanReader) { q.span = r }

// MadeReader says whether AgentBus made the session (a session.created that
// names a workspace, in control's record), rather than first seeing it from a
// terminal.
type MadeReader func(session string) (bool, error)

// ReadMadeWith sets how the queue reads whether AgentBus made a session, for
// the Made of every turn job it makes in an existing session (createAt). Set
// it before the queue is used. A queue without one marks no session made.
func (q *Queue) ReadMadeWith(r MadeReader) { q.made = r }

// replyOf is the whole text of job j's turn's last reply, read from the
// record. "" when no reader is set or the turn has no reply. A command answers
// with its output: the end of it, after a line that says so when it wrote more
// than is kept.
func (q *Queue) replyOf(j Job) (string, error) {
	if isCommand(j.Spec) {
		r, err := ReadResult(j.Result)
		if err != nil {
			return "", fmt.Errorf("queue: read a command's result: %w", err)
		}
		out, cut := commandOutput(r)
		if cut != "" {
			out = "[cut here: " + cut + ", and no more is kept. GET /api/v0/turns/" + j.Turn + " has these, and how it ended.]\n" + out
		}
		return out, nil
	}
	if q.reply == nil {
		return "", nil
	}
	session := resultSession(j)
	if session == "" {
		return "", nil
	}
	return q.reply(session, j.Turn)
}

// ranOf is how long turn job j ran, from its start to its end as the record
// holds them: 0 when it holds no end, or no reader is set. A turn tried on
// more than one attempt (a runner restarted under it) ran from its first
// start to its last end, whatever one attempt's runner measured.
func (q *Queue) ranOf(j Job) (time.Duration, error) {
	if q.span == nil || j.Kind != KindTurn {
		return 0, nil
	}
	session := resultSession(j)
	if session == "" {
		return 0, nil
	}
	started, ended, ok, err := q.span(session, j.Turn)
	if err != nil || !ok {
		return 0, err
	}
	return ended.Sub(started), nil
}

// Open opens or creates the queue at path on SQLite (openOn).
func Open(path string, now func() time.Time, owner ids.OwnerID) (*Queue, error) {
	return openOn("sqlite", path, now, owner)
}

// OpenFile opens a database file as the queue opens its own: to write, or, with
// readOnly, to read what it holds and change nothing.
func OpenFile(path string, readOnly bool) (*sql.DB, error) {
	return openFile("sqlite", path, readOnly)
}

func openFile(driver, path string, readOnly bool) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	} else {
		q.Add("_pragma", "journal_mode(WAL)")
		q.Add("_pragma", "synchronous(FULL)")
		q.Add("_pragma", "foreign_keys(1)")
		// A transaction takes the write lock as it begins, waiting for it as the
		// busy timeout says. One that read first and wrote later met another
		// process's commit in between and failed at once with "database is
		// locked" (SQLITE_BUSY_SNAPSHOT), which no busy timeout waits out: a
		// second process that writes to this file, as a cross-process test does
		// (TestXProcNoteLife, 2026-11-28 to 2026-12-03).
		q.Add("_txlock", "immediate")
	}
	db, err := sql.Open(driver, (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs), RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, fmt.Errorf("queue: open: %w", err)
	}
	return db, nil
}

// openOn opens or creates the queue at path through the database/sql driver
// named driver: sqlite, or a test's that records the queries the queue runs.
// now is the clock; nil is time.Now. owner is whose authority every job acts
// with: control's one owner (store.Owner). It is the queue's from the start,
// so no job is ever made without one, and the jobs made before 0.6.15, which
// name none, are given it here (giveOwner).
func openOn(driver, path string, now func() time.Time, owner ids.OwnerID) (*Queue, error) {
	if owner == "" {
		return nil, errNoOwner
	}
	if now == nil {
		now = time.Now
	}
	db, err := openFile(driver, path, false)
	if err != nil {
		return nil, err
	}
	// One connection: every transaction is serialised, so a claim and its
	// capacity check can never interleave with another.
	db.SetMaxOpenConns(1)
	if err := shape(db); err != nil {
		db.Close()
		return nil, err
	}
	// Migration (his call, 2026-11-21): the per-session copy table became a
	// per-workspace copies table, keyed by workspace id. Rename an existing
	// sessions table so its rows and their runner affinity survive; a fresh db
	// gets copies from the schema. No backward compatibility, so this one-way
	// rename is enough.
	var hasSessions, hasCopies int
	_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'sessions'`).Scan(&hasSessions)
	_ = db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'copies'`).Scan(&hasCopies)
	if hasSessions == 1 && hasCopies == 0 {
		if _, err := db.Exec(`ALTER TABLE sessions RENAME TO copies`); err != nil {
			db.Close()
			return nil, fmt.Errorf("queue: migrate sessions to copies: %w", err)
		}
	}
	if _, err := db.Exec(schema + loginsSchema + notesSchema + carriesSchema + keysSchema + signInsSchema + agentsSchema + integrationsSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("queue: create tables: %w", err)
	}
	if err := addColumns(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := markCopyTurns(db); err != nil {
		db.Close()
		return nil, err
	}
	if err := giveOwner(db, owner); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(`INSERT INTO teams(id, created) VALUES(?, ?) ON CONFLICT DO NOTHING`,
		DefaultTeam, now().UnixNano()); err != nil {
		db.Close()
		return nil, fmt.Errorf("queue: make the default team: %w", err)
	}
	// The lists' reads have connections of their own (rd), so a read never
	// waits for the one connection a periodic job's transaction holds: in
	// WAL a reader sees the last commit and never waits on the writer
	// (TestListReadsDoNotWaitForAWrite). So do the reads every API request
	// makes to check its key (key, Live) and the reads of POST
	// /api/v0/turns around its one write (HasKey, SessionHasWork,
	// TurnsAhead, Get): on the writer, each waited in one line with every
	// other call, so the line, and the answer, grew with the requests
	// sent (2026-12-19: one POST /api/v0/turns took over 300 s under a
	// polling storm). Now the route waits in that line once, for its own
	// write (TestTurnReadsDoNotWaitForAWrite). A turn token's check at the
	// door reads here too (CurrentAttempt), and takes the writer only to
	// settle a lease that ran out (TestTurnRouteDoesNotWaitForAWrite).
	rd, err := openFile(driver, path, true)
	if err != nil {
		db.Close()
		return nil, err
	}
	rd.SetMaxOpenConns(4)
	// Each reader stays open between reads, with the statements prepared on
	// it (rdStmts): one closed past database/sql's two idle had every one
	// prepared again on the next (2026-12-22, the take's).
	rd.SetMaxIdleConns(4)
	wr := &writer{db: db}
	return &Queue{opened: now(), db: wr, rd: rd, wrStmts: newStmtCache(wr.Prepare), rdStmts: newStmtCache(rd.Prepare), now: now, owner: owner, subs: map[chan struct{}]struct{}{}, told: make(chan struct{}, 1), retry: DefaultRetry}, nil
}

// Close closes the file.
func (q *Queue) Close() error {
	q.rdStmts.close()
	q.wrStmts.close()
	rerr := q.rd.Close()
	if err := q.db.Close(); err != nil {
		return err
	}
	return rerr
}

// Notify returns a channel that is signalled when a job may have become
// takeable. Call cancel when done.
func (q *Queue) Notify() (ch <-chan struct{}, cancel func()) {
	c := make(chan struct{}, 1)
	q.mu.Lock()
	q.subs[c] = struct{}{}
	q.mu.Unlock()
	return c, func() {
		q.mu.Lock()
		delete(q.subs, c)
		q.mu.Unlock()
	}
}

// Listeners is how many Notify channels are open: each take that waits for
// work holds one.
func (q *Queue) Listeners() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.subs)
}

func (q *Queue) wake() {
	q.tell()
	q.mu.Lock()
	defer q.mu.Unlock()
	for c := range q.subs {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

// NewID is a prefix and 16 random hex characters.
// NewMessageID is a new message's id (ids.MessageID): m_ and 16 hex digits.
func NewMessageID() ids.MessageID { return ids.MessageID(NewID("m_")) }

func NewID(prefix string) string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// HashToken is how a token is kept: its SHA-256, in hex.
func HashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func hashOf(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// nanos is t in unix nanoseconds. A time past what an int64 holds (the year
// 2262) is the last one, not a wrapped negative that reads as already due.
func nanos(t time.Time) int64 {
	if t.After(lastNano) {
		return math.MaxInt64
	}
	return t.UnixNano()
}

var lastNano = time.Unix(0, math.MaxInt64)

func fromNanos(n int64) time.Time { return time.Unix(0, n).UTC() }

func optTime(n sql.NullInt64) *time.Time {
	if !n.Valid {
		return nil
	}
	t := fromNanos(n.Int64)
	return &t
}

// committed is an error whose transaction still commits: the call is
// refused, but what it settled on the way (an expired lease) is kept.
type committed struct{ err error }

func (c committed) Error() string { return c.err.Error() }
func (c committed) Unwrap() error { return c.err }

// tx runs f in one transaction. An error rolls it back, except committed,
// which commits and then returns the error it wraps.
func (q *Queue) tx(f func(*sql.Tx) error) error {
	tx, err := q.db.Begin()
	if err != nil {
		return fmt.Errorf("queue: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	began := q.now()
	q.mu.Lock()
	q.began = &began
	q.mu.Unlock()
	defer func() {
		q.mu.Lock()
		if q.began == &began {
			q.began = nil
		}
		q.mu.Unlock()
	}()
	before, extended, err := q.extendIfAway(tx, began)
	if err != nil {
		q.touch(before)
		return err
	}
	// A transaction that extended the leases and then rolls back takes the
	// extension with it, so the next one measures the gap from where this one
	// found the queue. Any other transaction proves that control ran, whatever
	// became of it.
	done := false
	defer func() {
		if extended && !done {
			q.touch(before)
		}
	}()
	ferr := f(tx)
	var keep committed
	if ferr != nil && !errors.As(ferr, &keep) {
		return ferr
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: commit: %w", err)
	}
	done = true
	if ferr != nil {
		return keep.err
	}
	return nil
}

// ExtendLeasesWhenAway asks the queue to notice when control itself was not
// running, and to take that time off the leases, as RenewLeases does when
// control starts. Control calls it once, after RenewLeases, with the lease it
// serves, the longest it hands out. From then on a transaction that begins more
// than half a lease after the previous one began adds the gap to the lease of
// every taken or running attempt that had not run out by then (extendIfAway).
// Control touches the queue every second (its sweep, the runners' takes), so a
// gap that long is a machine that slept or a control that stalled, and no
// runner could heartbeat in it. A queue nobody asked judges every lease as it
// stands.
func (q *Queue) ExtendLeasesWhenAway(lease time.Duration) {
	at := nanos(q.now())
	q.mu.Lock()
	q.awayLease, q.touched = lease, at
	q.mu.Unlock()
}

// txNow is the time a transaction judges a lease by: the instant it checked
// control's gap at (extendIfAway), not a later reading of the clock, so a sleep
// between the two cannot run out a lease the check left alive. Outside a
// transaction, and on a queue nobody asked (ExtendLeasesWhenAway), which has no
// check, it is the clock.
// Now is the queue's clock: the one control stamps a runner's report by
// (RunnerBeat), so a reading of the report's age (Runner.HomeLogin,
// ReadCLI) takes its now from here.
func (q *Queue) Now() time.Time { return q.now() }

func (q *Queue) txNow() time.Time {
	q.mu.Lock()
	began, watching := q.began, q.awayLease != 0
	q.mu.Unlock()
	if began != nil && watching {
		return *began
	}
	return q.now()
}

// touch sets the wall time at which the last transaction began, in nanoseconds,
// as a lease is: the monotonic clock of time.Now stops while a machine sleeps on
// Linux and macOS, so Time.Sub would read no gap. A transaction that held the
// queue for long counts as time away too, as no runner's call could be heard
// meanwhile.
func (q *Queue) touch(at int64) {
	q.mu.Lock()
	q.touched = at
	q.mu.Unlock()
}

// extendIfAway is the head of every transaction (tx): when control was away
// (ExtendLeasesWhenAway) it adds the gap to the leases, in this same
// transaction, so no call finds a lease run out that only control's absence ran
// out. An attempt whose lease had run out when the last transaction began stays
// out: its runner was already silent. What an attempt keeps is what its lease
// had left then, a lease at most, so a runner that is gone loses its attempt when
// the time control ran has used that up, whatever the clock did meanwhile. A
// clock that stepped back is no gap. It says what the queue was touched at
// before, and whether it extended, for tx to put the time back if it rolls back.
func (q *Queue) extendIfAway(tx *sql.Tx, began time.Time) (before int64, extended bool, err error) {
	q.mu.Lock()
	lease, last := q.awayLease, q.touched
	q.touched = nanos(began)
	q.mu.Unlock()
	gap := nanos(began) - last
	if lease == 0 || gap <= int64(lease/2) {
		return last, false, nil
	}
	if _, err := tx.Exec(`UPDATE attempts SET lease_until = ? + MIN(lease_until - ?, ?) WHERE state IN ('taken','running') AND finish_hash IS NULL
		AND lease_until > ?`, nanos(began), last, int64(lease), last); err != nil {
		return last, false, fmt.Errorf("queue: write attempt: %w", err)
	}
	return last, true, nil
}

// RegisterRunner enrolls a runner in team, with the hash of its token and
// what it can do (nil: not reported yet). Its turns at once is its machine's
// default until someone sets it (atonce.go).
func (q *Queue) RegisterRunner(team, name string, labels []string, tokenHash string, caps *Capabilities) (Runner, error) {
	if labels == nil {
		labels = []string{}
	}
	now := q.now().UTC()
	r := Runner{ID: NewID("run_"), Team: team, Name: name, Labels: labels, Capacity: turnsAtOnce(sql.NullInt64{}, caps), Created: now, Seen: now, Caps: caps}
	lb, _ := json.Marshal(labels)
	var cb any
	if caps != nil {
		b, _ := json.Marshal(caps)
		cb = string(b)
	}
	// capacity is the column of the runners before 0.6.11, read by nothing
	// now: 0 for a row made since.
	err := q.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO runners(id, team, name, labels, capacity, token_hash, created, seen, caps) VALUES(?,?,?,?,0,?,?,?,?)`,
			r.ID, team, name, string(lb), tokenHash, nanos(now), nanos(now), cb); err != nil {
			return fmt.Errorf("queue: register runner: %w", err)
		}
		// The enrollment token is control's own: an enroll that names a
		// machine with a sign-in moves it to this one (machines.go), but
		// never from a runner seen within RunnerFresh. Only the person's
		// approval of a sign-in takes a live machine (ApproveLoginBy).
		if caps == nil || caps.Role != "" {
			return nil // a connector of a build before 0.5 holds no machine
		}
		if err := liveMachineTx(tx, team, r.ID, caps.Machine, now); err != nil {
			return err
		}
		stranded, err := adoptMachineTx(tx, team, r.ID, caps.Machine, nanos(now))
		if err != nil {
			return err
		}
		r, err = scanRunner(tx.QueryRow(`SELECT `+runnerCols+` FROM runners WHERE id = ?`, r.ID))
		r.Stranded = stranded
		return err
	})
	if err != nil {
		return Runner{}, err
	}
	return r, nil
}

// RunnerByToken finds the runner a token hash belongs to.
func (q *Queue) RunnerByToken(tokenHash string) (Runner, error) {
	// A removed runner's token works no more (RemoveRunner).
	return q.runner(`token_hash = ? AND removed IS NULL`, tokenHash)
}

// GetRunner reads one runner of team.
func (q *Queue) GetRunner(team, id string) (Runner, error) {
	r, err := q.runner(`id = ?`, id)
	if err == nil && r.Team != team {
		return Runner{}, ErrNotFound
	}
	return r, err
}

// runner reads a runner from the read connections: every runner call looks
// its token up first (RunnerByToken), and none of them waits for the write
// connection for it.
func (q *Queue) runner(where string, arg string) (Runner, error) {
	r, err := scanRunner(q.rd.QueryRow(`SELECT `+runnerCols+` FROM runners WHERE `+where, arg))
	if errors.Is(err, sql.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("queue: read runner: %w", err)
	}
	return r, nil
}

const runnerCols = `id, team, name, labels, at_once, created, seen, caps, generation, reported, probe_ms, since, protocol, protocol_at, folder_since, homes_reported`

func scanRunner(s scanner) (Runner, error) {
	var r Runner
	var labels string
	var caps, since, folderSince sql.NullString
	var created, seen, probeMS int64
	var reported, protocolAt, atOnce, homesReported sql.NullInt64
	if err := s.Scan(&r.ID, &r.Team, &r.Name, &labels, &atOnce, &created, &seen, &caps,
		&r.Generation, &reported, &probeMS, &since, &r.Protocol, &protocolAt, &folderSince, &homesReported); err != nil {
		return r, err
	}
	if reported.Valid {
		r.Reported = fromNanos(reported.Int64)
	}
	if homesReported.Valid {
		r.HomesReported = fromNanos(homesReported.Int64)
	}
	if protocolAt.Valid {
		r.ProtocolAt = fromNanos(protocolAt.Int64)
	}
	r.ProbeEvery = time.Duration(probeMS) * time.Millisecond
	r.Since = sinceOf(since)
	r.FolderSince = sinceOf(folderSince)
	_ = json.Unmarshal([]byte(labels), &r.Labels)
	if caps.Valid {
		var c Capabilities
		if json.Unmarshal([]byte(caps.String), &c) == nil {
			r.Caps = &c
		}
	}
	r.Capacity, r.CapacitySet = turnsAtOnce(atOnce, r.Caps), atOnce.Valid
	r.Created, r.Seen = fromNanos(created), fromNanos(seen)
	return r, nil
}

// Create makes a queued job. With a key, a second call with the same key and
// the same fields returns the first job and created false; other fields under
// the same key get ErrKeyConflict.
func (q *Queue) Create(team, kind, key string, spec Spec, links Links) (job Job, created bool, err error) {
	return q.create(team, kind, key, spec, links, string(spec.Session), nil)
}

// HasKey reports whether a job was already made with this idempotency key.
// An empty key is never known.
func (q *Queue) HasKey(team, key string) (bool, error) {
	return q.HasAskedKey(team, Asked{Key: key})
}

// HasAskedKey is HasKey for a key in its caller's scope (Asked).
func (q *Queue) HasAskedKey(team string, k Asked) (bool, error) {
	if k.Key == "" {
		return false, nil
	}
	var n int
	if err := q.rd.QueryRow(`SELECT COUNT(*) FROM jobs WHERE team = ? AND idem_scope = ? AND idem_key = ?`, team, k.Scope, k.Key).Scan(&n); err != nil {
		return false, fmt.Errorf("queue: read key: %w", err)
	}
	return n > 0, nil
}

// laneKinds are the job kinds that share a workspace's one ordered lane: its
// turns, and the removal of an archived session's files. They run one at a time
// on the runner of the workspace's machine. Folder jobs touch no workspace.
const laneKinds = `('turn','remove')`

// jobCopyKey is a job's workspace copy key in SQL, qualified by alias a (e.g.
// "j"): its workspace, or its session when it names none, exactly as CopyKey
// keys the copies row. It is the ONE expression wherever a job's copy is keyed,
// so no `session IS NULL` / `session != ”` proxy can diverge from it -- a
// session-less job is keyed by its workspace, never treated as needing no
// affinity.
func jobCopyKey(a string) string {
	return `COALESCE(NULLIF(json_extract(` + a + `.spec, '$.workspace'), ''), ` + a + `.session)`
}

// laneTake is Take's one rule of a WORKSPACE's lane, for a job j and another job
// o: j waits for o. A workspace's copy-changing jobs (laneKinds) share its one
// copy, so they run one at a time -- an asked session's turns share the
// asker's line, since both name the one workspace. j waits for any job of the
// lane that a runner holds (taken or running), and for each queued one that
// comes before it in the lane's order (laneOrder). The lane key is the
// workspace, or the session for a job with no workspace (its own workspace), as
// CopyKey keys the copy row. A queued job that is not due yet (not_before after
// now, in nanoseconds) holds no place.
//
// A command (a turn with a command, or an old KindExec job) an agent asked for
// stands in the same order as delegated work, so it is never ahead of the
// person's work (laneOrder class 1). A command waits for every lane job a
// runner holds, and for each queued one ahead of it, so it starts
// once the turn that asked for it has ended, never beside another command and
// never beside a turn of the person's. A barrier (a removal) waits for a
// command as for a turn, since it would remove the files under it. A turn does
// NOT wait for a command: the person can talk to
// the session while its long command runs. What a command is, and that one
// exception, are passes'. A queued turn held by a full disk
// holds no place (heldForDisk).
func laneTake() string {
	return jobCopyKey("o") + ` = ` + jobCopyKey("j") + `
	AND (o.state IN ('taken','running') OR (o.state = 'queued' AND ` + due("o") + ` AND NOT ` + heldForDisk("o") + `
		AND ` + laneOrder("o") + ` < ` + laneOrder("j") + `))
	AND (j.kind IN ` + laneKinds + ` OR j.kind = '` + KindExec + `') AND (o.kind IN ` + laneKinds + ` OR o.kind = '` + KindExec + `')
	AND NOT ` + passes("j", "o")
}

// due says the job of alias a may be taken now (nowParam): it has no
// not_before, or it has passed.
func due(a string) string {
	return `(` + a + `.not_before IS NULL OR ` + a + `.not_before <= ` + nowParam + `)`
}

// barrierKinds are the lane jobs that are not turns: an archive's removal. It
// keeps the order it was made in against every job of the lane, so it always runs
// after a turn queued before it, and before one made after it.
const barrierKinds = `('remove')`

// laneOrder is where the queued lane job of alias a stands in its workspace's
// order, as a row value compared with <: (segment, class, rowid).
//
//   - segment: how many due barriers (barrierKinds) of the workspace were made
//     before it. No job passes a barrier either way.
//   - class, within a segment: 0 for the person's work, 1 for delegated work
//     (a delegated turn, an agent's command among them, or an old KindExec
//     job), 2 for the barrier that closes
//     the segment. The person's work is a turn
//     that is not delegated (Job.Delegated), and a delegated turn of a session
//     the person has a later turn queued in, so a session's turns keep their
//     order and the person's message never waits for its own session's
//     earlier turn to be passed over. A queued delegated turn holds no copy, so
//     the person's turn goes ahead of it (his call, 2026-11-26: his messages
//     to his coordinator waited behind builders the coordinator had asked for
//     in the same workspace). A turn a runner holds still blocks everything.
//   - rowid: the order the jobs were made in, not their created time or id,
//     so two jobs made in the same clock tick still run in that order.
//
// It is a total order, so two jobs of one workspace never both see the lane
// free: of any two queued, exactly one comes first.
func laneOrder(a string) string {
	return `(` + barriersBefore(a) + `,
	CASE WHEN ` + a + `.kind IN ` + barrierKinds + ` THEN 2 WHEN ` + a + `.kind = 'turn' AND NOT ` + delegatedJob(a) + ` THEN 0
		WHEN EXISTS (SELECT 1 FROM jobs lp WHERE lp.team = ` + a + `.team AND lp.kind = 'turn' AND lp.state = 'queued'
			AND lp.session = ` + a + `.session AND lp.rowid > ` + a + `.rowid AND NOT ` + delegatedJob("lp") + `) THEN 0
		ELSE 1 END,
	` + a + `.rowid)`
}

// barriersBefore counts the barriers that stand before the queued lane job of
// alias a: the due barriers (barrierKinds) of its workspace, still queued,
// that were made before it. It is the job's segment in laneOrder, and the one
// count of it: no job passes a barrier, in a runner's take or as a note to
// the turn that works before the barrier (notes.go, givenSQL).
func barriersBefore(a string) string {
	return `(SELECT COUNT(*) FROM jobs lb WHERE lb.team = ` + a + `.team AND lb.kind IN ` + barrierKinds + `
		AND lb.state = 'queued' AND ` + due("lb") + ` AND ` + jobCopyKey("lb") + ` = ` + jobCopyKey(a) + ` AND lb.rowid < ` + a + `.rowid)`
}

// turnsAheadSQL is TurnsAhead's read, through boundNow: the job's id and team,
// then the time.
func turnsAheadSQL() string {
	return boundNow(`SELECT o.id FROM jobs o JOIN jobs j ON j.id = ? AND j.team = ?
		WHERE o.team = j.team AND o.id != j.id AND (` + laneTake() + `)
		ORDER BY o.rowid`)
}

// SessionHasWork says the SESSION has a turn job that has not ended. It is kept
// session-scoped (not the workspace lane): its callers ask about this one
// session -- archive, and the open-turn conflict check -- so a workspace id that
// names no turn's session answers false, never masquerading as a session, and a
// job of another session in the same workspace does not count. A workspace-lane
// predicate, if one is ever needed, is a distinct WorkspaceHasWork.
func (q *Queue) SessionHasWork(team, session string) (bool, error) {
	var n int
	err := q.rd.QueryRow(`SELECT COUNT(*) FROM jobs o, (SELECT ? AS session) j WHERE o.team = ? AND o.ended IS NULL
		AND o.kind = 'turn' AND o.session = j.session`, session, team).Scan(&n)
	if err != nil {
		return false, fmt.Errorf("queue: read session work: %w", err)
	}
	return n > 0, nil
}

// TurnsAhead are the ids of the jobs the job waits behind in its workspace's
// lane, oldest first: every job o for which laneTake says the job waits for o
// -- the one rule Take obeys, so what is shown waiting ahead is what Take
// waits for. An asked session's turn waits behind the asker's, since both
// name the one workspace. None for a job of no lane (laneKinds). One read:
// POST /api/v0/turns answers with how many, and reading each job too made
// its answer cost three reads per job ahead.
func (q *Queue) TurnsAhead(team, id string) ([]string, error) {
	rows, err := q.rd.Query(turnsAheadSQL(), id, team, nanos(q.now()))
	if err != nil {
		return nil, fmt.Errorf("queue: list turns ahead: %w", err)
	}
	var ids []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: list turns ahead: %w", err)
		}
		ids = append(ids, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list turns ahead: %w", err)
	}
	return ids, nil
}

// create is Create with the session the job is tied to: spec.Session for a
// turn, the reviewed job's session for a review. A turn job that opens a new
// session gets its id here. A session whose turn runs is never refused: Take
// starts its turn jobs one at a time, in the order they were made.
func (q *Queue) create(team, kind, key string, spec Spec, links Links, session string, deliver *Delivery) (job Job, created bool, err error) {
	return q.createAt(team, kind, key, spec, links, session, deliver, nil, nil, nil)
}

// createAt is create for a job no runner takes before notBefore (nil: at once).
// guard, when set, runs in the job's own transaction once the key names no
// job yet, before anything is written: an error from it makes nothing and is
// returned. A delivery that must still be due when it is made says so there
// (releaseHeld). opens, set only for a turn that opens its session
// (CreateOpeningTurn), names the request by what it sent (opening.sent, the
// key's fingerprint) and writes that session: its write runs in the same
// transaction last, once every refusal was checked and the job is written,
// and an error from it makes nothing and is returned. Such a session is
// AgentBus's own (Spec.Made), as its write records it.
//
// A turn in an archived session brings the session back before it is made
// (remove.go): the transaction finds it archived, writes nothing, and runs
// again once Lifecycle.Wake is done. No archive comes between, since both hold
// the lifecycle lock. A result AgentBus delivers is no message: it brings
// nothing back, and is refused (ErrSessionArchived).
func (q *Queue) createAt(team, kind, key string, spec Spec, links Links, session string, deliver *Delivery, notBefore *time.Time, guard func(*sql.Tx) error, opens *opening) (job Job, created bool, err error) {
	if kind == KindTurn {
		q.lifeMu.Lock()
		defer q.lifeMu.Unlock()
	}
	// Whether AgentBus made the session is control's record's, so it is read
	// here, where every turn job in an existing session is made: the
	// person's (POST /api/v0/turns) and a delivered result's alike.
	opensSession := opens != nil && opens.write != nil
	spec.Made = opensSession
	if kind == KindTurn && session != "" && q.made != nil && !opensSession {
		if spec.Made, err = q.made(session); err != nil {
			return job, false, err
		}
	}
	// delivery is part of the request's identity (found in review 2026-11-19):
	// a retry that names a different destination, or adds one, must not reuse the
	// turn — it gets 409. omitempty keeps a turn with no delivery hashing exactly
	// as before, so no pre-B15 turn's key changes meaning.
	deliverTo := ""
	if deliver != nil {
		deliverTo = deliver.Session
	}
	// A request named by what it sent is kept under its key in its caller's
	// scope (Asked); every other job's key is in the scope of none.
	var asked Asked
	if opens != nil {
		asked = opens.asked
	}
	sent, scope := asked.Sent, asked.Scope
	if f := asked.Fire; f != nil {
		links.Fired = &Fired{On: f.On, Due: f.Due}
	}
	if s := asked.Step; s != nil {
		links.Step, links.From = &s.Step, s.From
	}
	hash, err := requestHashOf(kind, spec, hashLinks(links), deliverTo, sent)
	if err != nil {
		return job, false, err
	}
	// The time limit of a turn no person started is filled in after the hash:
	// it is control's, not what the caller asked, so a retry of the request
	// matches whatever this build's limit is (timelimit.go).
	limit := timeLimitOf(kind, spec, links)
	write := func(tx *sql.Tx) error {
		if key != "" {
			id, err := keyedJob(tx, team, scope, key, kind, spec, links, deliverTo, sent)
			if err != nil || id != "" {
				job.ID = id
				return err
			}
		}
		// A new turn never works in a copy, and is held to its agent's mode
		// (turnRefusal). A retry of a key that made a job gets that job above,
		// whatever was retired or edited since, as the key promises. It comes
		// before the archive is asked about below, so a refused turn brings no
		// session back. Every job is made here but a retry's go-on turn, which
		// retry.go holds to the same rule.
		known := ids.SessionID(session)
		if opensSession {
			known = ""
		}
		if no, err := turnRefusal(tx, team, kind, spec, known); err != nil {
			return err
		} else if no != nil {
			return no
		}
		if guard != nil {
			if err := guard(tx); err != nil {
				return err
			}
		}
		if s := asked.Step; s != nil {
			if err := s.Open(); err != nil {
				return err
			}
		}
		below, err := q.runsFor(tx, team, links.cause())
		if err != nil {
			return err
		}
		// A job runs on the runner that holds its workspace's copy, so its
		// affinity is the workspace's, not the session's: an asked session goes to
		// the runner holding the asker's. Keyed by the copy key (CopyKey), so a
		// job with a workspace but no session still finds it.
		if copyID := CopyKey(spec.Workspace, session); copyID != "" {
			var closed sql.NullInt64
			var removed bool
			var machine string
			err := tx.QueryRow(`SELECT s.closed, `+copyMachineGone("s")+`, `+copyMachineName("s")+` FROM copies s
				WHERE s.id = ? AND s.team = ?`, string(copyID), team).Scan(&closed, &removed, &machine)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("queue: read session: %w", err)
			}
			if closed.Valid {
				return ErrSessionClosed
			}
			if removed && !folderKind(kind) {
				return &RunnerRemovedError{Machine: machine}
			}
			if errors.Is(err, sql.ErrNoRows) && kind == KindTurn {
				var ended bool
				if err := tx.QueryRow(`SELECT `+sessionEnded("?1"), session).Scan(&ended); err != nil {
					return fmt.Errorf("queue: read session: %w", err)
				}
				if ended {
					return ErrSessionEnded
				}
			}
		}
		if kind == KindTurn && session == "" {
			session = NewID("") // the new session its first turn opens
		}
		tree := treeOf(kind, links, session)
		// New work is made only with live keys: those of who asks (runsFor), and
		// the one it acts with itself, which it carries too.
		// What a turn asks of the box, and the wall that follows from it, are
		// control's to decide (box.go), never a caller's.
		switch {
		case kind == KindTurn && isCommand(spec):
			if spec, err = commandOf(tx, team, spec, links); err != nil {
				return err
			}
		case kind == KindTurn:
			if spec.AgentKey, err = keyOfAgent(tx, spec); err != nil {
				return err
			}
			if spec.AgentBox, err = askedBox(tx, team, spec, links); err != nil {
				return err
			}
		case kind == KindExec:
			// A command acts with the key of the turn that handed it over.
			if spec.AgentKey, err = keyOfTurn(tx, team, askerTurn(links)); err != nil {
				return err
			}
		}
		spec.Wall = WallOf(kind, spec)
		if err := live(tx, team, []string{spec.AgentKey}); err != nil {
			return err
		}
		if spec.AgentKey != "" {
			below = below.and(spec.AgentKey)
		}
		if c := links.Chain; c != nil && c.By != "" && c.Depth < 1 {
			return ErrBadState // asked work is at least one level below the person's turn
		}
		// The key that asked first is named down the tree (keyof.go): after the hash, so
		// it never changes what a retry of the request matches.
		if links.KeyID, links.KeyName, err = keyOf(tx, team, links); err != nil {
			return err
		}
		var open int
		if err := tx.QueryRow(openJobsSQL, team).Scan(&open); err != nil {
			return fmt.Errorf("queue: count jobs: %w", err)
		}
		if open >= MaxQueued && kind != KindRemove {
			return ErrFull
		}
		if kind == KindTurn && q.life != nil {
			if !opensSession {
				archived, err := q.life.Archived(session)
				if err != nil {
					return err
				}
				if archived && links.ResultOf != nil {
					return ErrSessionArchived
				}
				if archived {
					return errArchived
				}
			}
			spec.RecordSeq = q.life.At()
		}
		now := nanos(q.now())
		job.ID = NewID("job_")
		var turn any
		switch kind {
		case KindTurn:
			turn = NewID("t_")
			// Every turn's message gets its id here, once, when the job is
			// made, whatever links sent: a retry of the request finds this
			// job and its id. (A turn that repeats a message, retry.go, is
			// made there and keeps the id it repeats.)
			links.Message = NewMessageID()
			if links.Answers, err = answersOf(tx, team, session, links); err != nil {
				return err
			}
		case KindExec:
			turn = NewID("c_") // the command's id, which its on watches
		}
		// Before addSteer: a session with only a waiting continue is idle once
		// that ends, so the message is a turn, not a note for it (retry.go).
		if kind == KindTurn && session != "" {
			if err := supersedeContinues(tx, team, session, turn.(string), below.but(carryKey), now); err != nil {
				return err
			}
		}
		// A message to a session whose turn has not ended is also a note,
		// for that turn when it runs on the same agent (notes.go).
		// A step's turn is a turn of its own: its reply is the step's result.
		if kind == KindTurn && session != "" && turn != nil && links.Step == nil {
			if links.Steer, err = addSteer(tx, team, session, turn.(string), job.ID, below, spec, links, now); err != nil {
				return err
			}
		}
		kept := spec
		kept.TimeLimit = limit
		sb, _ := json.Marshal(kept)
		lb, _ := json.Marshal(stored(links))
		var k, sess, tr any
		if key != "" {
			k = key
		}
		if session != "" {
			sess = session
		}
		if tree != "" {
			tr = tree
		}
		var nb any
		if notBefore != nil {
			nb = nanos(*notBefore)
		}
		if _, err := makeWork(tx, job.ID, below, `INSERT INTO jobs(id, team, kind, state, idem_key, idem_scope, request_hash, spec, links, turn, session, created, updated, tree, not_before, owner)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, job.ID, team, kind, Queued, k, scope, hash, string(sb), string(lb), turn, sess, now, now, tr, nb, string(q.owner)); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		if asked.Fire != nil {
			if err := q.fireTx(tx, *asked.Fire, job.ID); err != nil {
				return err
			}
		}
		// A turn made after the check it waits for ended is settled now
		// (awaits.go).
		if spec.Awaits != "" {
			if err := settleAwaitsTx(tx, team, spec.Awaits, now); err != nil {
				return err
			}
		}
		// Atomic delivery (his call (a), 2026-11-19): record the on in the SAME
		// transaction as the turn, so start and deliver are one write under one
		// authorization — no separate, later step that a stop or a lost token can
		// drop. The on's key is the turn's key, namespaced (deliveryKey) so a retry
		// dedups both yet it cannot collide with a standalone POST /ons; a keyless
		// turn gives a keyless (always new) on.
		if deliver != nil && (kind == KindTurn || kind == KindExec) && turn != nil {
			event := OnTurnCompleted
			if kind == KindExec {
				event = OnCommandEnded
			}
			mk, err := json.Marshal(deliver.Maker)
			if err != nil {
				return fmt.Errorf("queue: delivery maker: %w", err)
			}
			below, err := q.runsFor(tx, team, deliver.Maker.cause())
			if err != nil {
				return err
			}
			on := NewID("on_")
			if _, err := makeWork(tx, on, below, `INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created) VALUES(?,?,?,?,?,?,?,?)
				ON CONFLICT(team, idem_key) WHERE idem_key != '' DO NOTHING`,
				on, team, event, turn, deliver.Session, string(mk), deliveryKey(key), now); err != nil {
				return fmt.Errorf("queue: write delivery on: %w", err)
			}
		}
		if opensSession {
			if err := opens.write(tx); err != nil {
				return err
			}
		}
		created = true
		return nil
	}
	if err = q.tx(write); errors.Is(err, errArchived) {
		if err = q.life.Wake(session); err == nil {
			err = q.tx(write)
		}
	}
	if err != nil {
		return Job{}, false, err
	}
	if created {
		q.wake()
	}
	job, err = q.Get(team, job.ID)
	return job, created, err
}

// requestHashOf is a request's hash. A request named by what it sent (sent,
// the caller's fingerprint of every field it sent: POST /api/v0/turns) is
// kind and sent, and nothing control filled in.
// Otherwise it is kind, spec as asked, links l (hashLinks(links)) and
// the session its result is delivered to.
func requestHashOf(kind string, spec Spec, l Links, deliverTo, sent string) (string, error) {
	if sent != "" {
		return hashOf(struct {
			Kind string `json:"kind"`
			Sent string `json:"sent"`
		}{kind, sent}), nil
	}
	specBytes, err := json.Marshal(spec.asked())
	if err != nil {
		return "", err
	}
	return hashOf(struct {
		Kind     string          `json:"kind"`
		Spec     json.RawMessage `json:"spec"`
		Links    Links           `json:"links"`
		Delivery string          `json:"delivery,omitempty"`
	}{kind, specBytes, l, deliverTo}), nil
}

// keyedJob is the one lookup of an idempotency key, key in scope (Asked):
// the id of the job key made, when the request is the one it was made for;
// "" when key made none; ErrKeyConflict when it made a job of another
// request. createAt and TurnOfKey both ask it. A request named by what it
// sent (sent) is matched on that alone, and spec is not read (TurnOfKey
// sends none): a job whose hash is of a spec is another request.
func keyedJob(tx *sql.Tx, team, scope, key, kind string, spec Spec, links Links, deliverTo, sent string) (string, error) {
	var id, h, awaited string
	err := tx.QueryRow(`SELECT id, request_hash, COALESCE(json_extract(spec, '$.awaited'), '') FROM jobs WHERE team = ? AND idem_scope = ? AND idem_key = ?`, team, scope, key).Scan(&id, &h, &awaited)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("queue: read job: %w", err)
	}
	if sent != "" {
		hash, err := requestHashOf(kind, Spec{}, Links{}, deliverTo, sent)
		if err != nil {
			return "", err
		}
		if h != hash {
			return "", ErrKeyConflict
		}
		return id, nil
	}
	hash, err := requestHashOf(kind, spec, hashLinks(links), deliverTo, "")
	if err != nil {
		return "", err
	}
	if h != hash && awaited != "" && spec.Awaits == "" {
		// The key's turn waited for its workspace, so it was asked
		// with no folders; this retry comes once the workspace is
		// made, and names them (awaits.go).
		was := spec
		was.Awaits = awaited
		if hash, err = requestHashOf(kind, was, hashLinks(links), deliverTo, ""); err != nil {
			return "", err
		}
	}
	if h != hash {
		return "", ErrKeyConflict
	}
	return id, nil
}

// Asked is a turn request's idempotency key as its caller sent it, in its
// caller's scope, and the request's fingerprint: every field it sent, as
// sent (the API's turnFingerprint). The job keeps Key as sent, the key every
// reader is shown; Scope is only where the queue indexes it, so the same key
// from two callers is two keys.
type Asked struct {
	Key   string
	Scope string
	Sent  string
	// Fire, for a turn a timer starts, is the firing the job's write records.
	Fire *Firing
	// Step, for a turn a step of an automation's run asks for (runstep.go).
	Step *StepAsk
}

// Scoped is the key in its scope as one string, for an index that holds one
// (the record's key of the session a first turn opens). Scopes end where '/'
// is, which no key sent holds.
func (k Asked) Scoped() string {
	if k.Scope == "" {
		return k.Key
	}
	return k.Scope + "/" + k.Key
}

// TurnOfKey is the turn job k's key made for the request k names (keyedJob,
// the lookup createAt makes): found false when it made none, ErrKeyConflict
// when it made a job of another request. It writes nothing, so a caller
// asks it before reading anything a retry must not be refused by.
func (q *Queue) TurnOfKey(team string, k Asked) (job Job, found bool, err error) {
	if k.Key == "" || k.Sent == "" {
		return Job{}, false, nil
	}
	tx, err := q.rd.Begin()
	if err != nil {
		return Job{}, false, fmt.Errorf("queue: begin: %w", err)
	}
	id, err := keyedJob(tx, team, k.Scope, k.Key, KindTurn, Spec{}, Links{}, "", k.Sent)
	_ = tx.Rollback()
	if err != nil || id == "" {
		return Job{}, false, err
	}
	job, err = q.Get(team, id)
	return job, err == nil, err
}

// B15: the verdict and findings columns are no longer read (review is a normal
// turn, with no verdict in core). They stay in an older DB, unreferenced.
var jobCols = `id, team, kind, state, COALESCE(idem_key, ''), spec, links, COALESCE(attempt, ''), COALESCE(turn, ''), cancel, reason, result, COALESCE(session, ''), created, updated, ended, COALESCE(tree, ''),
	COALESCE((SELECT b.session FROM jobs b WHERE b.team = jobs.team AND b.turn = json_extract(jobs.links, '$.chain.by') LIMIT 1), ''), not_before, COALESCE(end_seq, 0), COALESCE(owner, ''),
	EXISTS(SELECT 1 FROM attempts ta WHERE ta.job = jobs.id), ` + scratchMachine + `, ` + scratchBoxed("jobs")

// stored is l as a job keeps it. Who asked is kept once, as the asking turn
// (Chain.By); the session that turn ran in is its own job's, read back with
// the job (jobCols), so it is never stored beside By.
func stored(l Links) Links {
	if l.Chain != nil && l.Chain.BySession != "" {
		c := *l.Chain
		c.BySession = ""
		l.Chain = &c
	}
	return l
}

type scanner interface{ Scan(...any) error }

func scanJob(s scanner) (Job, error) {
	var j Job
	var spec, links string
	var result sql.NullString
	var created, updated int64
	var ended, notBefore sql.NullInt64
	var bySession, scratchOn string
	var boxed bool
	if err := s.Scan(&j.ID, &j.Team, &j.Kind, &j.State, &j.IdempotencyKey, &spec, &links, &j.Attempt, &j.Turn, &j.CancelRequested,
		&j.Reason, &result, &j.Session, &created, &updated, &ended, &j.Tree, &bySession, &notBefore, &j.EndSeq, &j.Owner, &j.Taken, &scratchOn, &boxed); err != nil {
		return j, err
	}
	_ = json.Unmarshal([]byte(spec), &j.Spec)
	if scratchOn != "" {
		j.Spec.Machine = scratchOn
	}
	// The scratch's mark, read every time, never the stored spec's.
	j.Spec.ScratchBoxed = boxed
	// The wall is worked out on every job read (WallOf), never the stored
	// stamp, so every runner is handed it: one queued before control stamped
	// it (a build before 0.6.9) too, and an older runner then refuses it rather
	// than run the turn without the wall (found in review 2026-11-28).
	j.Spec.Wall = WallOf(j.Kind, j.Spec)
	_ = json.Unmarshal([]byte(links), &j.Links)
	if c := j.Links.Chain; c != nil && c.By != "" {
		c.BySession = bySession // the asking turn's own job's session
	}
	if result.Valid {
		j.Result = json.RawMessage(result.String)
	}
	j.Created, j.Updated, j.Ended, j.NotBefore = fromNanos(created), fromNanos(updated), optTime(ended), optTime(notBefore)
	return j, nil
}

// attemptCols reads an attempt, and whether its runner reported its turn
// started (the turn.created event).
const attemptCols = `id, job, number, runner, state, lease_until, taken, started, ended, reason, result, last_seq, expected_seq, COALESCE(rules, ''),
	EXISTS (SELECT 1 FROM attempt_events e WHERE e.attempt = attempts.id AND e.kind = 'turn.created'), COALESCE(own_login, 0), COALESCE(home_login, 0)`

func scanAttempt(s scanner) (Attempt, error) {
	var a Attempt
	var lease, taken int64
	var started, ended sql.NullInt64
	var result sql.NullString
	var expected sql.NullInt64
	if err := s.Scan(&a.ID, &a.Job, &a.Number, &a.Runner, &a.State, &lease, &taken, &started, &ended, &a.Reason, &result, &a.LastSeq, &expected,
		&a.Rules, &a.TurnStarted, &a.OwnLogin, &a.HomeLogin); err != nil {
		return a, err
	}
	if expected.Valid {
		a.ExpectedSeq = &expected.Int64
	}
	a.LeaseUntil, a.Taken, a.Started, a.Ended = fromNanos(lease), fromNanos(taken), optTime(started), optTime(ended)
	if result.Valid {
		a.Result = json.RawMessage(result.String)
	}
	return a, nil
}

// ByKey is the job team's key made, or ErrNotFound.
func (q *Queue) ByKey(team, key string) (Job, error) {
	var id string
	err := q.db.QueryRow(`SELECT id FROM jobs WHERE team = ? AND idem_key = ?`, team, key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("queue: read key: %w", err)
	}
	return q.Get(team, id)
}

// Get reads one job of team, with its attempts, oldest first.
func (q *Queue) Get(team, id string) (Job, error) { return jobOf(q.rd, team, id) }

// jobOf is Get through db. A write that answers its job reads it in its own
// transaction: once that has committed, whoever waited for the job may drop
// it (DropHome and the like), and a read after it answers ErrNotFound for a
// write that was taken (the Mac gate, 2026-12-23).
func jobOf(db reader, team, id string) (Job, error) {
	j, err := scanJob(db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ? AND team = ?`, id, team))
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, fmt.Errorf("queue: read job: %w", err)
	}
	if j.Workspace, err = workspaceOf(db, j); err != nil {
		return j, err
	}
	rows, err := db.Query(`SELECT `+attemptCols+` FROM attempts WHERE job = ? ORDER BY number`, id)
	if err != nil {
		return j, fmt.Errorf("queue: read attempts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			return j, fmt.Errorf("queue: read attempts: %w", err)
		}
		j.Attempts = append(j.Attempts, a)
	}
	return j, rows.Err()
}

// Filter picks jobs for List. Empty fields pick all.
type Filter struct {
	State   string
	Kind    string
	Session string // jobs of this framework session, reviews of it included
	Reviews string // reviews of this job
	Open    bool   // only jobs that have not ended
}

// List reads team's jobs, newest first, with their attempts.
func (q *Queue) List(team string, f Filter, limit int) ([]Job, error) {
	where, args := `team = ?`, []any{team}
	if f.State != "" {
		where += ` AND state = ?`
		args = append(args, f.State)
	}
	if f.Kind != "" {
		where += ` AND kind = ?`
		args = append(args, f.Kind)
	}
	if f.Session != "" {
		where += ` AND session = ?`
		args = append(args, f.Session)
	}
	if f.Reviews != "" {
		where += ` AND kind = 'review' AND json_extract(links, '$.reviews_job') = ?`
		args = append(args, f.Reviews)
	}
	if f.Open {
		where += ` AND ended IS NULL`
	}
	args = append(args, limit)
	rows, err := q.db.Query(`SELECT id FROM jobs WHERE `+where+` ORDER BY created DESC, id LIMIT ?`, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list jobs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: list jobs: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	jobs := make([]Job, 0, len(ids))
	for _, id := range ids {
		j, err := q.Get(team, id)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, nil
}

type querier interface {
	QueryRow(string, ...any) *sql.Row
}

var workspaceCols = `id, ` + copyMachine("copies") + `, kind, folder, created, closed, removed`

func scanWorkspace(s scanner) (Workspace, error) {
	var w Workspace
	var created int64
	var closed, removed sql.NullInt64
	var where string
	err := s.Scan(&w.Session, &w.Machine, &w.Kind, &where, &created, &closed, &removed)
	w.Created, w.Closed, w.Removed = fromNanos(created), optTime(closed), optTime(removed)
	w.setWhere(where)
	return w, err
}

// where is what the sessions table keeps in its folder column: the space
// id, the folder's reference, or, for a session made before them, the path.
func (w Workspace) where() string {
	switch {
	case w.Space != "":
		return w.Space
	case w.FolderRef != "":
		return w.FolderRef
	}
	return w.Folder
}

func (w *Workspace) setWhere(v string) {
	switch {
	case strings.HasPrefix(v, "/") || strings.Contains(v, `\`):
		w.Folder = v
	case FolderRefShape.MatchString(v):
		w.FolderRef = v
	default:
		w.Space = v
	}
}

// workspaceOf is the workspace of the job's session: the one it continues,
// the one its finish recorded, or for a review the reviewed job's. Nil when
// the queue knows none.
func workspaceOf(db querier, j Job) (*Workspace, error) {
	// The copy belongs to the workspace, so it is keyed by the workspace id; a
	// hook or legacy turn with no workspace keys it by its session, its own.
	key := CopyKey(j.Spec.Workspace, j.Session)
	if key == "" {
		return nil, nil
	}
	w, err := scanWorkspace(db.QueryRow(`SELECT `+workspaceCols+` FROM copies WHERE id = ? AND team = ?`, string(key), j.Team))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("queue: read workspace: %w", err)
	}
	return &w, nil
}

// Take hands the runner the oldest queued job of its team it may run, if it has a
// free slot, as a new attempt with a lease: a job of a session the queue
// knows goes only to a runner of its copy's machine, and a session's turn
// jobs run one at a time, so a next turn waits for the one before it. The count of
// the lane's places and the claim are one transaction. ok is false when there is
// no job.
//
// lane says which of the runner's places the take is for (lanes.go): a folder
// job of its own machine, in one of its FolderCapacity folder places, so a
// folder check never waits behind running turns; a delegated turn, in one of its
// delegated places; or interactive work, which is not counted.
func (q *Queue) Take(runnerID string, lease time.Duration, lane Lane) (job Job, att Attempt, ok bool, err error) {
	if !lane.Known() {
		return job, att, false, ErrBadState
	}
	q.prepareTakes()
	// A take that would find nothing holds no write connection (takeidle.go).
	if q.takeIdle(runnerID, lane) {
		return job, att, false, nil
	}
	var sweptAt time.Time
	err = q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		if _, err := sweepTx(tx, now, q.FolderLimit()); err != nil {
			return err
		}
		sweptAt = now
		var team string
		var atOnce sql.NullInt64
		var caps sql.NullString
		// A runner removed since its token was checked takes nothing. Its
		// turns at once is read here, in the take's own transaction, so a
		// change holds for this take (atonce.go).
		err := tx.QueryRow(`SELECT team, at_once, caps FROM runners WHERE id = ? AND removed IS NULL`, runnerID).Scan(&team, &atOnce, &caps)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read runner: %w", err)
		}
		// A take that got here spoke control's protocol: any refusal kept on
		// the runner (RunnerRefused) is over.
		if _, err := tx.Exec(`UPDATE runners SET seen = ?, protocol = 0, protocol_at = NULL WHERE id = ?`, nanos(now), runnerID); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
		// Each lane counts against its own places; interactive work is not
		// counted (lanes.go).
		reported := capsOf(caps)
		// A finishing runner asks for no job (Capabilities.TakesJobs): read
		// in the take's own transaction, so once its report is held no take
		// hands it one.
		if !reported.TakesJobs() {
			return nil
		}
		kinds, places := laneFilter(lane, turnsAtOnce(atOnce, reported), reported)
		if places >= 0 {
			var busy int
			if err := tx.QueryRow(busySQL(kinds), runnerID).Scan(&busy); err != nil {
				return fmt.Errorf("queue: count attempts: %w", err)
			}
			if busy >= places {
				return nil
			}
		}
		// A job goes only to a runner that can run it (caps.go): the job's
		// machine, the session's runner, every label it asks for, and its
		// harness. A runner stored as a connector of a build before 0.5
		// takes nothing.
		// A job's key is used when it is taken: one whose agent's key has
		// ended (live.go) ends here, cancelled with reason
		// revoked, and the take picks the next.
		var id string
		for {
			err = q.takeRow(tx, kinds, takeArgs(runnerID, team, now)...).Scan(&id)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("queue: read queue: %w", err)
			}
			revoked, err := revokedJob(tx, team, id, now)
			if err != nil {
				return err
			}
			if !revoked {
				break
			}
		}
		if err := q.decideShared(tx, id); err != nil {
			return err
		}
		var n int
		if err := tx.QueryRow(`SELECT COALESCE(MAX(number), 0) + 1 FROM attempts WHERE job = ?`, id).Scan(&n); err != nil {
			return fmt.Errorf("queue: number attempt: %w", err)
		}
		// The attempt is the turn: the same id, in the turn id's shape.
		aid := NewID("t_")
		if _, err := tx.Exec(`INSERT INTO attempts(id, job, number, runner, state, lease_until, taken) VALUES(?,?,?,?,?,?,?)`,
			aid, id, n, runnerID, Taken, nanos(now.Add(lease)), nanos(now)); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		if _, err := tx.Exec(`UPDATE jobs SET state = ?, attempt = ?, updated = ? WHERE id = ?`, Taken, aid, nanos(now), id); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		if job, err = scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, id)); err != nil {
			return fmt.Errorf("queue: read job: %w", err)
		}
		if job.Workspace, err = workspaceOf(tx, job); err != nil {
			return err
		}
		if att, err = scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ?`, aid)); err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		ok = true
		return nil
	})
	if err == nil {
		q.swept(sweptAt)
	}
	if err == nil && ok && job.Kind == KindFolder {
		// Only once the take committed: a rolled-back take keeps the paths
		// for the take that follows. One path goes in Folder, as a runner of any 0.6 build reads it;
		// several in TypedFolders only, so a runner that knows only Folder
		// refuses the job rather than check one of them.
		if paths := q.takeTyped(job.ID); job.Spec.FolderOp != "" {
			job.Spec.FolderArgs = paths
		} else if len(paths) == 1 {
			job.Spec.Folder = paths[0]
		} else {
			job.Spec.TypedFolders = paths
		}
	}
	return job, att, ok, err
}

// takeSQL is Take's choice of the next job for runner r (the first of
// takeArgs) among the lane's kinds: the one query the take's transaction and
// its check from the read connections (takeIdle) both run.
func takeSQL(kinds string) string {
	return `SELECT j.id FROM jobs j, runners r WHERE r.id = ? AND j.team = ? AND j.state = 'queued'
				AND (j.not_before IS NULL OR j.not_before <= ` + nowParam + `)
				AND json_extract(j.spec, '$.awaits') IS NULL
				AND ` + kinds + ` AND COALESCE(json_extract(r.caps, '$.role'), '') = ''
				AND (j.kind IN ` + folderKinds + ` OR ` + jobCopyKey("j") + ` IS NULL OR NOT EXISTS (SELECT 1 FROM copies s WHERE s.id = ` + jobCopyKey("j") + ` AND s.team = j.team)
					OR EXISTS (SELECT 1 FROM copies s WHERE s.id = ` + jobCopyKey("j") + ` AND s.team = j.team AND ` + copyHeldBy("s", "r") + ` AND s.closed IS NULL))
				AND ((j.kind NOT IN ` + laneKinds + ` AND j.kind != '` + KindExec + `') OR NOT EXISTS (SELECT 1 FROM jobs o WHERE o.team = j.team AND o.id != j.id AND (` + laneTake() + `)))
				AND (` + machineTake + `) AND (` + labelsTake + `) AND (` + harnessTake + `) AND (` + wallTake + `) AND (` + removeTake + `) AND (` + scratchTake + `)
				ORDER BY j.created, j.id LIMIT 1`
}

// capsOf reads a runner's stored capabilities; nil when it reported none.
func capsOf(caps sql.NullString) *Capabilities {
	if !caps.Valid {
		return nil
	}
	var c Capabilities
	if json.Unmarshal([]byte(caps.String), &c) != nil {
		return nil
	}
	return &c
}

// busySQL counts the lane's jobs runner ? holds (Take).
func busySQL(kinds string) string {
	return `SELECT COUNT(*) FROM attempts a JOIN jobs j ON j.id = a.job WHERE a.runner = ? AND a.state IN ('taken','running') AND ` + kinds
}

// takeArgs are takeSQL's arguments, through boundNow: the time comes last.
func takeArgs(runnerID, team string, now time.Time) []any {
	return []any{runnerID, team, nanos(now.Add(-RunnerFresh)), nanos(now.Add(-RunnerFresh)), nanos(now)}
}

// revokedJob ends queued job id as cancelled, reason revoked, when a key it
// belongs to has ended (jobLive), and says so.
func revokedJob(tx *sql.Tx, team, id string, now time.Time) (bool, error) {
	err := jobLive(tx, team, id)
	if err == nil {
		return false, nil
	}
	if !errors.Is(err, ErrTreeRevoked) {
		return false, err
	}
	return true, endRefused(tx, id, now)
}

// endRefused ends queued job id as cancelled, reason revoked, as a key it needs
// has ended.
func endRefused(tx *sql.Tx, id string, now time.Time) error {
	res, _ := json.Marshal(Result{Refused: keyEnded, Status: 403})
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, cancel = 1, reason = ?, result = ?, updated = ?, ended = ? WHERE id = ?`,
		Cancelled, ReasonRevoked, string(res), nanos(now), nanos(now), id); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	// It ended with no finish: a removal has its outcome marked due (lost.go).
	// markOutcomeDue passes over other kinds.
	return markOutcomeDue(tx, id)
}

// current loads the attempt and its job for a runner's call, and checks the
// fence: the runner holds the attempt, its number matches, it is the job's
// current attempt, it is taken or running, and its lease has not expired.
// An expired lease is settled here, as Sweep would, before ErrStale.
func current(tx *sql.Tx, now time.Time, runnerID, attemptID string, number int) (Attempt, Job, error) {
	a, err := scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ? AND runner = ?`, attemptID, runnerID))
	if errors.Is(err, sql.ErrNoRows) {
		return a, Job{}, ErrNotFound
	}
	if err != nil {
		return a, Job{}, fmt.Errorf("queue: read attempt: %w", err)
	}
	j, err := scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, a.Job))
	if err != nil {
		return a, j, fmt.Errorf("queue: read job: %w", err)
	}
	if a.Number != number || j.Attempt != a.ID || (a.State != Taken && a.State != Running) {
		return a, j, ErrStale
	}
	if !now.Before(a.LeaseUntil) && !accepted(tx, a.ID) {
		if err := expire(tx, now, a, j); err != nil {
			return a, j, err
		}
		return a, j, committed{ErrStale}
	}
	return a, j, nil
}

// accepted says attempt id holds a finish control accepted and has not
// ended yet (Accept): a finish hash and no end. Its lease no longer
// counts, since the runner's part is done and control's is to end it
// (Accepted).
func accepted(tx *sql.Tx, id string) bool {
	var n int
	tx.QueryRow(`SELECT COUNT(*) FROM attempts WHERE id = ? AND finish_hash IS NOT NULL AND ended IS NULL`, id).Scan(&n)
	return n > 0
}

// expire settles one attempt whose lease ran out: taken goes back to the
// queue (or to cancelled, when a cancel was asked for), running fails with
// runner_lost (or is cancelled).
func expire(tx *sql.Tx, now time.Time, a Attempt, j Job) error {
	if _, err := tx.Exec(`UPDATE attempts SET state = ?, ended = ?, reason = 'lease_expired' WHERE id = ?`, Lost, nanos(now), a.ID); err != nil {
		return fmt.Errorf("queue: write attempt: %w", err)
	}
	var err error
	switch {
	case j.CancelRequested:
		// One not started keeps the reason its stop gave it (stopContinue).
		if a.State == Taken {
			_, err = tx.Exec(`UPDATE jobs SET state = ?, attempt = NULL, updated = ?, ended = ? WHERE id = ?`,
				Cancelled, nanos(now), nanos(now), j.ID)
			break
		}
		_, err = tx.Exec(`UPDATE jobs SET state = ?, attempt = NULL, reason = ?, result = NULL, updated = ?, ended = ? WHERE id = ?`,
			Cancelled, ReasonRunnerLost, nanos(now), nanos(now), j.ID)
	case a.State == Taken || j.Kind == KindRemove:
		// Nothing was spent: the next take makes a new attempt. A removal
		// started again finishes what the first left, so a machine that went
		// away in the middle of one does it when it is back.
		_, err = tx.Exec(`UPDATE jobs SET state = ?, attempt = NULL, updated = ? WHERE id = ?`, Queued, nanos(now), j.ID)
	default:
		// The agent may have done work: never retried by itself.
		_, err = tx.Exec(`UPDATE jobs SET state = ?, attempt = NULL, reason = ?, updated = ?, ended = ? WHERE id = ?`,
			Failed, ReasonRunnerLost, nanos(now), nanos(now), j.ID)
	}
	if err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	// A turn that ended with no finish cannot say which notes it gave: its
	// claims count as delivered (notes.go).
	if j.CancelRequested || a.State != Taken && j.Kind != KindRemove {
		if err := settleClaims(tx, j, false, nanos(now)); err != nil {
			return err
		}
	}
	// A removal that ended here has no finish, so nothing wrote its outcome:
	// mark it due (lost.go).
	if j.Kind == KindRemove && j.CancelRequested {
		if err := markOutcomeDue(tx, j.ID); err != nil {
			return err
		}
	}
	return nil
}

// sweepTx settles every attempt whose lease ran out, ends the queued
// turns of every ended session (sessionEnded), and ends every folder job
// that waited too long (endFoldersTx). It answers how many attempts it
// settled. A saved finish (Accept) is not one: its lease no longer counts,
// and the finisher ends it.
func sweepTx(tx *sql.Tx, now time.Time, folderWait time.Duration) (int, error) {
	rows, err := tx.Query(`SELECT `+attemptCols+` FROM attempts WHERE state IN ('taken','running') AND lease_until <= ?
		AND finish_hash IS NULL`, nanos(now))
	if err != nil {
		return 0, fmt.Errorf("queue: read leases: %w", err)
	}
	var expired []Attempt
	for rows.Next() {
		a, err := scanAttempt(rows)
		if err != nil {
			rows.Close()
			return 0, fmt.Errorf("queue: read leases: %w", err)
		}
		expired = append(expired, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, a := range expired {
		j, err := scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, a.Job))
		if err != nil {
			return 0, fmt.Errorf("queue: read job: %w", err)
		}
		if err := expire(tx, now, a, j); err != nil {
			return 0, err
		}
	}
	if err := endFoldersTx(tx, now, folderWait); err != nil {
		return 0, err
	}
	// A session whose runner was removed takes no more work (removed.go).
	if err := endRemovedTx(tx, now); err != nil {
		return 0, err
	}
	if err := endRemovalsTx(tx, now); err != nil {
		return 0, err
	}
	// A turn waiting for a folder check that ended without End (a stop, a
	// lost runner, a wait that ran out) is settled (awaits.go).
	if err := settleAllAwaitsTx(tx, nanos(now)); err != nil {
		return 0, err
	}
	// A continue whose session has a later turn ends here (retry.go).
	if err := endContinuesTx(tx, now); err != nil {
		return 0, err
	}
	// Whatever ended a session's first turn, its queued turns end here,
	// before any runner can take one.
	return len(expired), endSessionsTx(tx, now)
}

// A session is ended when its first job, the turn that opened it, has
// ended and the queue holds no workspace for it. (A session the queue
// first saw as a next turn, known only to the record, is not opened here.)
// A workspace is bound only by the first turn's accepted finish; every
// other way that turn ends (cancelled, lease lost, finish refused, refused
// at setup) leaves nothing to continue in. Every
// queued and later turn of an ended session, and every result for it, gets
// SessionEnded; nothing else waits on it. This is the one place the rule is
// decided: sessionEnded below, read by create and by sweepTx.

// ErrSessionEnded: a turn for an ended session.
var ErrSessionEnded = errors.New("queue: the session ended with its first turn")

// SessionEnded is why a turn of an ended session is refused or ended.
const SessionEnded = "this session's first turn ended before the session was set up (it was stopped, its runner stopped, or it did not start), so the session is ended; start a new session"

// sessionEnded is the rule, as SQL over a session id named by sess (a column or
// a bound "?1", used once). The session's first turn -- the one that opened it,
// so its spec names no session -- ended, and its WORKSPACE holds no copy: the
// copy row is keyed by the workspace (CopyKey), so a session whose workspace id
// is not its own id (an explicit ws_ workspace) still resolves, not only a
// migrated one whose workspace is its session id.
func sessionEnded(sess string) string {
	return `EXISTS (SELECT 1 FROM jobs f WHERE f.session = ` + sess + ` AND f.kind = 'turn' AND f.ended IS NOT NULL
		AND COALESCE(json_extract(f.spec, '$.session'), '') = ''
		AND f.rowid = (SELECT MIN(g.rowid) FROM jobs g WHERE g.session = f.session)
		AND NOT EXISTS (SELECT 1 FROM copies s WHERE s.team = f.team
			AND s.id = COALESCE(NULLIF(json_extract(f.spec, '$.workspace'), ''), f.session)))`
}

// endSessionsTx ends every queued turn of an ended session, with why.
func endSessionsTx(tx *sql.Tx, now time.Time) error {
	res, _ := json.Marshal(Result{Refused: SessionEnded, Status: 409}) // 409 Conflict, as the API answers it
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ?
		WHERE kind = 'turn' AND state = 'queued' AND session IS NOT NULL AND `+sessionEnded("jobs.session"),
		Failed, ReasonSetup, string(res), nanos(now), nanos(now)); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return nil
}

// Lost says which of these turns ended because the lease of the attempt
// that ran them ran out. A turn starts only under a running attempt, so that
// is a lost attempt of the turn's job that had started; a lost one that was
// only taken ran no turn. The job no longer names its attempt once it
// expired (expire), so the attempt is found by its job.
func (q *Queue) Lost(ids []string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, id := range ids {
		var n int
		if err := q.db.QueryRow(`SELECT COUNT(*) FROM jobs j JOIN attempts a ON a.job = j.id WHERE j.turn = ? AND a.state = ? AND a.started IS NOT NULL`, id, Lost).Scan(&n); err != nil {
			return nil, fmt.Errorf("queue: read attempt: %w", err)
		}
		if n > 0 {
			out[id] = true
		}
	}
	return out, nil
}

// LostTurn is a turn whose running attempt's lease ran out (Lost).
type LostTurn struct {
	Turn string
	// End is its job's end number (end_seq): the mark LostTurns reads from.
	End int64
}

// lostTurnsSQL reads the jobs that ended from one end number up to another,
// by jobs_end_seq, and keeps those whose started attempt was lost: never
// every job (TestLostTurnsUsesItsIndex).
const lostTurnsSQL = `SELECT j.turn, j.end_seq FROM jobs j INDEXED BY jobs_end_seq
	WHERE j.end_seq >= ? AND j.end_seq <= ? AND j.turn IS NOT NULL
		AND EXISTS (SELECT 1 FROM attempts a WHERE a.job = j.id AND a.state = 'lost' AND a.started IS NOT NULL)
	ORDER BY j.end_seq`

// LostTurns lists the turns whose started attempt was lost (Lost), those
// whose job's end number is mark or more (0 for all), in end order, and
// answers next: the mark a caller reads from once it has dealt with them,
// one past the highest end number this read covered, lost or not. A job whose
// running attempt is lost ends in the same write (expire), and its end number
// is one more than any given before (endNumbers), never a clock; the queue
// writes one transaction at a time, so a read that sees an end number sees
// every one below it. The highest is read first and bounds the list, so a
// job that ends while LostTurns reads has a number of next or more.
func (q *Queue) LostTurns(mark int64) (lost []LostTurn, next int64, err error) {
	var top int64
	if err := q.rd.QueryRow(maxEndSQL).Scan(&top); err != nil {
		return nil, mark, fmt.Errorf("queue: read jobs: %w", err)
	}
	if top < mark {
		return nil, mark, nil
	}
	rows, err := q.rd.Query(lostTurnsSQL, mark, top)
	if err != nil {
		return nil, mark, fmt.Errorf("queue: read jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var l LostTurn
		if err := rows.Scan(&l.Turn, &l.End); err != nil {
			return nil, mark, fmt.Errorf("queue: read jobs: %w", err)
		}
		lost = append(lost, l)
	}
	if err := rows.Err(); err != nil {
		return nil, mark, fmt.Errorf("queue: read jobs: %w", err)
	}
	return lost, top + 1, nil
}

// Sweep settles every attempt whose lease ran out, and says how many: the
// ones it settled (sweepTx), so a saved finish, which it leaves to the
// finisher, is never reported as expired.
func (q *Queue) Sweep() (int, error) {
	var n int
	var sweptAt time.Time
	now := q.now()
	err := q.tx(func(tx *sql.Tx) error {
		var err error
		at := q.txNow()
		n, err = sweepTx(tx, at, q.FolderLimit())
		if err == nil {
			sweptAt = at
		}
		return err
	})
	q.forgetTyped(now)
	if err == nil {
		q.swept(sweptAt)
	}
	if err == nil && n > 0 {
		q.wake()
	}
	return n, err
}

// RenewLeases gives every running attempt a lease of its own from now, and
// says how many. Control calls it once when it starts, before it serves or
// sweeps: while control was away no runner could heartbeat, so the time it
// was away is no runner's fault. A runner still working answers within the
// new lease; one that is gone loses it then. A lease already longer is kept.
// A taken attempt no runner started is queued again at once, as its lease
// running out would: nothing was spent, and its runner, retrying its start,
// is told it is no longer current, so the next take runs the job now, not a
// lease later, and a runner that left with it holds nothing (runner/lease.go).
// How long it was away is not known then. A gap in control's own run is
// (ExtendLeasesWhenAway), and gives back exactly that.
func (q *Queue) RenewLeases(lease time.Duration) (int, error) {
	var n int64
	err := q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		until := nanos(now.Add(lease))
		res, err := tx.Exec(`UPDATE attempts SET lease_until = ? WHERE state = 'running' AND finish_hash IS NULL
			AND lease_until < ?`, until, until)
		if err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		if n, err = res.RowsAffected(); err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE attempts SET lease_until = ? WHERE state = 'taken' AND finish_hash IS NULL`,
			nanos(now)-1); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		_, err = sweepTx(tx, now, q.FolderLimit())
		if err != nil {
			return err
		}
		// After the sweep: a job taken and never started is queued again.
		return endOldKindsTx(tx, now)
	})
	if err == nil {
		q.wake()
	}
	return int(n), err
}

// Start moves a taken attempt to running and renews its lease. Starting a
// running attempt again answers the same, and renews the lease as a heartbeat
// does: the runner sends no heartbeat until it hears a start's answer, so a
// start it sends again, because it did not hear the last one, is the only
// call control gets from it (CI run 49515800048, 2026-12-15: a lease counted
// from the first start ran out under the retries, and a live runner's turn
// ended runner_lost). cancel is true when the job was asked to stop: the
// runner then finishes it as cancelled.
//
// A turn that asks for no box its key does not allow never starts: it ends
// failed here, and the runner, of any version, hears ErrStale and drops it.
func (q *Queue) Start(runnerID, attemptID string, number int, lease time.Duration) (att Attempt, cancel bool, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		a, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if a.State == Taken {
			// The turn keeps the lines it starts with (live.go), and its box is
			// decided by those same lines (box.go), before it is running. Work
			// whose key ended since it was taken does not run.
			ended := jobLive(tx, j.Team, j.ID)
			if ended != nil && !errors.Is(ended, ErrTreeRevoked) {
				return ended
			}
			// What cannot run in a boxed scratch's box never starts there.
			if why := scratchRefusal(j.Kind, j.Spec); ended == nil && why != "" {
				return refuseStart(tx, a, j, why, now)
			}
			if ended == nil && j.Kind == KindTurn {
				chain, err := pinLines(tx, j, a.ID)
				if err != nil {
					return err
				}
				if d := decideBox(j, chain); !d.Allow {
					return refuseBox(tx, a, j, d, now)
				}
			}
			if _, err := tx.Exec(`UPDATE attempts SET state = ?, started = ?, lease_until = ? WHERE id = ?`,
				Running, nanos(now), nanos(now.Add(lease)), a.ID); err != nil {
				return fmt.Errorf("queue: write attempt: %w", err)
			}
			if err := pinScratch(tx, j, runnerID, now); err != nil {
				return err
			}
			if _, err := tx.Exec(`UPDATE jobs SET state = ?, updated = ? WHERE id = ?`, Running, nanos(now), j.ID); err != nil {
				return fmt.Errorf("queue: write job: %w", err)
			}
			if ended != nil {
				if _, err := tx.Exec(`UPDATE jobs SET cancel = 1 WHERE id = ?`, j.ID); err != nil {
					return fmt.Errorf("queue: write job: %w", err)
				}
				j.CancelRequested = true
			}
		} else if _, err := tx.Exec(`UPDATE attempts SET lease_until = ? WHERE id = ?`, nanos(now.Add(lease)), a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		cancel = j.CancelRequested
		att, err = scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ?`, a.ID))
		return err
	})
	if errors.Is(err, ErrStale) {
		q.wake() // it may have ended the turn (refuseBox), and freed its lane
	}
	return att, cancel, err
}

// PinRules records rules as the rules attempt's turn runs under, with
// snapshot, the whole settings the turn takes with them (the policy and
// its version, as control sends them to the runner), once:
// an attempt that has rules keeps them, so a start sent again gets what the
// first one took. It returns the attempt's rules and snapshot; the snapshot is
// empty for an attempt pinned before snapshots were kept.
func (q *Queue) PinRules(runnerID, attemptID string, number int, rules string, snapshot json.RawMessage) (pinned string, pinnedSnap json.RawMessage, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		a, _, err := current(tx, q.txNow(), runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if a.Rules != "" {
			var snap sql.NullString
			if err := tx.QueryRow(`SELECT settings FROM attempts WHERE id = ?`, a.ID).Scan(&snap); err != nil {
				return fmt.Errorf("queue: read attempt: %w", err)
			}
			pinned = a.Rules
			if snap.Valid {
				pinnedSnap = json.RawMessage(snap.String)
			}
			return nil
		}
		if _, err := tx.Exec(`UPDATE attempts SET rules = ?, settings = ? WHERE id = ?`, rules, string(snapshot), a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		pinned, pinnedSnap = rules, snapshot
		return nil
	})
	return pinned, pinnedSnap, err
}

// LoginChoice is control's one decision of how an attempt's turn reaches
// its model: on its tool's own login (Own, else a key through control's
// relay), on the login in its agent's own home (Home, only with Own), and
// why it cannot start now (Refused, "" when it can). One value, decided at
// the attempt's first start (PinLogin) and kept for every retry of that
// start: a retry never recomputes part of it. A new attempt decides again.
type LoginChoice struct {
	Own, Home bool
	Refused   string
}

// PinLogin records c on the attempt, once: an attempt that has a choice
// keeps it, so a start sent again, or a control restarted with other
// settings or a newer report, gets what the first start decided, all of
// it. It returns the attempt's choice (Attempt.OwnLogin, Attempt.HomeLogin
// carry its first two parts to the runner).
func (q *Queue) PinLogin(runnerID, attemptID string, number int, c LoginChoice) (pinned LoginChoice, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		a, _, err := current(tx, q.txNow(), runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE attempts SET own_login = ?, home_login = ?, login_refused = ? WHERE id = ? AND own_login IS NULL`,
			c.Own, c.Own && c.Home, c.Refused, a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		return tx.QueryRow(`SELECT COALESCE(own_login, 0), COALESCE(home_login, 0), COALESCE(login_refused, '') FROM attempts WHERE id = ?`,
			a.ID).Scan(&pinned.Own, &pinned.Home, &pinned.Refused)
	})
	return pinned, err
}

// Pinned is the rules and snapshot PinRules recorded on the attempt, or
// empty ones when it has none yet.
func (q *Queue) Pinned(runnerID, attemptID string, number int) (rules string, snapshot json.RawMessage, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		a, _, err := current(tx, q.txNow(), runnerID, attemptID, number)
		if err != nil {
			return err
		}
		var snap sql.NullString
		if err := tx.QueryRow(`SELECT settings FROM attempts WHERE id = ?`, a.ID).Scan(&snap); err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		rules = a.Rules
		if snap.Valid {
			snapshot = json.RawMessage(snap.String)
		}
		return nil
	})
	return rules, snapshot, err
}

// Heartbeat renews the attempt's lease. cancel is true when the job was asked
// to stop.
func (q *Queue) Heartbeat(runnerID, attemptID string, number int, lease time.Duration) (until time.Time, cancel bool, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		a, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		until = now.Add(lease)
		if _, err := tx.Exec(`UPDATE attempts SET lease_until = ? WHERE id = ?`, nanos(until), a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		if _, err := tx.Exec(`UPDATE runners SET seen = ? WHERE id = ?`, nanos(now), runnerID); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
		cancel = j.CancelRequested
		return nil
	})
	if errors.Is(err, ErrStale) {
		q.wake()
	}
	return until, cancel, err
}

// AddEvents stores a batch of an attempt's events, numbered from offset. A
// batch sent again stores nothing new: a sequence number already stored is
// skipped. A batch that starts past the next expected number gets GapError.
// Events of an attempt that is no longer current are still kept on it; they
// never change its job. next is the next expected number; current says the
// attempt is still the job's current one.
func (q *Queue) AddEvents(runnerID, attemptID string, number int, offset int64, evs []AttemptEvent) (next int64, isCurrent bool, err error) {
	err = q.tx(func(tx *sql.Tx) error {
		a, err := scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ? AND runner = ?`, attemptID, runnerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		if a.Number != number {
			return ErrStale
		}
		var cur string
		if err := tx.QueryRow(`SELECT COALESCE(attempt, '') FROM jobs WHERE id = ?`, a.Job).Scan(&cur); err != nil {
			return fmt.Errorf("queue: read job: %w", err)
		}
		isCurrent = cur == a.ID && (a.State == Taken || a.State == Running) && q.txNow().Before(a.LeaseUntil)
		if offset < 1 {
			return &GapError{Next: a.LastSeq + 1}
		}
		if offset > a.LastSeq+1 {
			return &GapError{Next: a.LastSeq + 1}
		}
		last := a.LastSeq
		for i, e := range evs {
			seq := offset + int64(i)
			if seq <= a.LastSeq {
				continue // sent before
			}
			data := e.Data
			if len(data) == 0 {
				data = json.RawMessage(`{}`)
			}
			t := e.Time
			if t.IsZero() {
				t = q.now()
			}
			if _, err := tx.Exec(`INSERT INTO attempt_events(attempt, seq, time, kind, data) VALUES(?,?,?,?,?)`,
				a.ID, seq, nanos(t), e.Kind, string(data)); err != nil {
				return fmt.Errorf("queue: write event: %w", err)
			}
			last = seq
		}
		if _, err := tx.Exec(`UPDATE attempts SET last_seq = ? WHERE id = ?`, last, a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		next = last + 1
		return nil
	})
	return next, isCurrent, err
}

// Events reads an attempt's events of team, oldest first.
func (q *Queue) Events(team, attemptID string) ([]AttemptEvent, error) {
	var t string
	err := q.db.QueryRow(`SELECT j.team FROM attempts a JOIN jobs j ON j.id = a.job WHERE a.id = ?`, attemptID).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && t != team) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("queue: read attempt: %w", err)
	}
	rows, err := q.db.Query(`SELECT seq, time, kind, data FROM attempt_events WHERE attempt = ? ORDER BY seq`, attemptID)
	if err != nil {
		return nil, fmt.Errorf("queue: read events: %w", err)
	}
	defer rows.Close()
	evs := []AttemptEvent{}
	for rows.Next() {
		var e AttemptEvent
		var tm int64
		var data string
		if err := rows.Scan(&e.Seq, &tm, &e.Kind, &data); err != nil {
			return nil, fmt.Errorf("queue: read events: %w", err)
		}
		e.Time, e.Data = fromNanos(tm), json.RawMessage(data)
		evs = append(evs, e)
	}
	return evs, rows.Err()
}

// Accept saves finish f of the attempt before control writes the job's
// outcome (jobs/outcome.go). The job's result is f's, in the job's own
// result, where every reader of results reads it; the job stays running,
// with no end, so no reader takes it as done. The attempt holds f's hash
// (its one finish) and f's other fields (its result column, which holds
// nothing else before the end). From then on another finish gets
// ErrFinishConflict, from Accept or End, and writes nothing, and the
// attempt's lease no longer counts: it never expires, and control ends it
// with f (End), from Accepted: one finisher does that (jobs/finisher.go).
// The same finish sent again changes nothing. It answers the attempt's job;
// ended: the attempt ended already, by this same finish. A stale attempt
// gets ErrStale, as End answers it.
func (q *Queue) Accept(runnerID, attemptID string, number int, f Finish) (j Job, ended bool, err error) {
	if err := CheckFinish(Job{}, f); err != nil {
		return Job{}, false, err
	}
	if len(f.Result) == 0 {
		f.Result = nil
	}
	f.Kept = nil
	shown := splitShown(&f)
	hash := hashOf(f)
	rest := f
	rest.Result = nil
	fields, err := json.Marshal(rest)
	if err != nil {
		return Job{}, false, err
	}
	err = q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		var done sql.NullString
		var number0 int
		err := tx.QueryRow(`SELECT finish_hash, number, ended IS NOT NULL FROM attempts WHERE id = ? AND runner = ?`,
			attemptID, runnerID).Scan(&done, &number0, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		if done.Valid && number0 == number {
			if done.String != hash {
				return ErrFinishConflict
			}
			// Held already, ended or not: nothing changes. The finisher
			// ends it (or has).
			var jobID string
			if err := tx.QueryRow(`SELECT job FROM attempts WHERE id = ?`, attemptID).Scan(&jobID); err != nil {
				return fmt.Errorf("queue: read attempt: %w", err)
			}
			j, err = scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, jobID))
			if err != nil {
				return fmt.Errorf("queue: read job: %w", err)
			}
			return nil
		}
		ended = false
		a, cur, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if err := CheckFinish(cur, f); err != nil {
			return err
		}
		var result any
		if f.Result != nil {
			result = string(f.Result)
		}
		if _, err := tx.Exec(`UPDATE attempts SET finish_hash = ?, result = ? WHERE id = ?`, hash, string(fields), a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		if _, err := tx.Exec(`UPDATE jobs SET result = ?, updated = ? WHERE id = ?`, result, nanos(now), cur.ID); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		cur.Result = f.Result
		j = cur
		// The attempt's first finish only (folder.go, keepShown).
		q.keepShown(cur.ID, shown)
		return nil
	})
	return j, ended, err
}

// AcceptedFinish is a finish control accepted (Accept) and has not ended
// the job with yet: control stopped between the two.
type AcceptedFinish struct {
	Runner, Attempt string
	Number          int
	Job             Job
	Finish          Finish
	// Place is where it sits in the order Accepted reads: a later read
	// from here starts past it.
	Place Place
}

// Place is a saved finish's place in the order Accepted reads them: its
// attempt's take, then the attempt's id. The zero Place is before all.
type Place struct {
	taken   int64
	attempt string
}

// Accepted reads the finishes control accepted and has not ended, oldest
// first, past after (Place), at most limit, in one read: each finish's
// fields from its attempt, its result from its job, as Accept saved them.
// A reader that could not end one reads on from its Place, so the
// finishes after it never wait behind it.
func (q *Queue) Accepted(after Place, limit int) ([]AcceptedFinish, error) {
	var out []AcceptedFinish
	err := q.tx(func(tx *sql.Tx) error {
		out = nil
		rows, err := tx.Query(`SELECT a.runner, a.id, a.number, a.job, a.result, a.taken FROM attempts a
			WHERE a.finish_hash IS NOT NULL AND a.ended IS NULL AND (a.taken > ? OR (a.taken = ? AND a.id > ?))
			ORDER BY a.taken, a.id LIMIT ?`, after.taken, after.taken, after.attempt, limit)
		if err != nil {
			return fmt.Errorf("queue: read accepted finishes: %w", err)
		}
		var jobIDs []string
		for rows.Next() {
			var a AcceptedFinish
			var job string
			var fields sql.NullString
			if err := rows.Scan(&a.Runner, &a.Attempt, &a.Number, &job, &fields, &a.Place.taken); err != nil {
				rows.Close()
				return fmt.Errorf("queue: read accepted finishes: %w", err)
			}
			if err := json.Unmarshal([]byte(fields.String), &a.Finish); err != nil {
				rows.Close()
				return fmt.Errorf("queue: read accepted finishes: %w", err)
			}
			a.Place.attempt = a.Attempt
			out, jobIDs = append(out, a), append(jobIDs, job)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for i, id := range jobIDs {
			j, err := scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, id))
			if err != nil {
				return fmt.Errorf("queue: read job: %w", err)
			}
			out[i].Job, out[i].Finish.Result = j, j.Result
		}
		return nil
	})
	return out, err
}

// End ends the attempt and its job with f. Sending the same f again for an
// attempt that already ended answers the same job. Another f gets
// ErrFinishConflict. A stale attempt gets ErrStale and changes nothing. A
// cancel asked for before the finish does not change it: the finish that
// arrives first is the one outcome. The job and its attempt keep f.Kept as
// their result when it is set, else f.Result.
func (q *Queue) End(runnerID, attemptID string, number int, f Finish) (Job, error) {
	if f.Status != Finished && f.Status != Failed && f.Status != Cancelled {
		return Job{}, ErrBadState
	}
	if len(f.Result) == 0 {
		f.Result = nil
	}
	shown := splitShown(&f)
	hash := hashOf(f)
	var out Job
	err := q.tx(func(tx *sql.Tx) (err error) {
		var team, jobID string
		defer func() {
			if err == nil {
				out, err = jobOf(tx, team, jobID)
			}
		}()
		now := q.txNow()
		var done sql.NullString
		var number0 int
		var ended bool
		err = tx.QueryRow(`SELECT a.job, j.team, a.finish_hash, a.number, a.ended IS NOT NULL FROM attempts a JOIN jobs j ON j.id = a.job
			WHERE a.id = ? AND a.runner = ?`, attemptID, runnerID).Scan(&jobID, &team, &done, &number0, &ended)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		if done.Valid && number0 == number {
			if done.String != hash {
				return ErrFinishConflict // another finish ended or was accepted
			}
			if ended {
				return nil // a retry of the same finish
			}
			// Accepted already (Accept): end it now. Accept held its
			// answer, if any (keepShown).
			shown = nil
		}
		a, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if err := CheckFinish(j, f); err != nil {
			return err
		}
		var result any
		switch {
		case f.Kept != nil:
			result = string(f.Kept)
		case f.Result != nil:
			result = string(f.Result)
		}
		// The notes the turn was given end their messages' queued jobs
		// first, in this write, before the lane frees (notes.go),
		// and before continueTurn asks whether a turn still waits.
		if j.Kind == KindTurn && len(f.Notes) > 0 && j.Session != "" {
			if err := deliverNotes(tx, j.Team, j.Session, j.Turn, f.Notes, nanos(now)); err != nil {
				return err
			}
		}
		if err := settleClaims(tx, j, true, nanos(now)); err != nil {
			return err
		}
		// A turn whose vendor could not be reached is continued by a next turn
		// made in this same write, so no reader ever sees it ended with
		// nothing after it (retry.go).
		// A turn the person asked to stop is never continued, even when its
		// agent ended by itself before the runner heard the stop.
		reason := f.Reason
		if f.Unreached && j.Kind == KindTurn && f.Status == Failed && !j.CancelRequested {
			if reason, err = q.continueTurn(tx, j, now); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(`UPDATE attempts SET state = ?, ended = ?, reason = ?, finish_hash = ?, result = ?, expected_seq = ?
			WHERE id = ?`, f.Status, nanos(now), f.Reason, hash, result, f.LastSeq, a.ID); err != nil {
			return fmt.Errorf("queue: write attempt: %w", err)
		}
		if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ? WHERE id = ?`,
			f.Status, reason, result, nanos(now), nanos(now), j.ID); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		if f.Status == Failed && f.Reason == ReasonSetup {
			if err := unpinScratch(tx, j); err != nil {
				return err
			}
		}
		// The turns waiting for the workspace this check made, in the
		// same write that ends it (awaits.go).
		if j.Kind == KindFolder && len(j.Spec.MakeWorkspace) > 0 {
			if err := settleAwaitsTx(tx, j.Team, j.ID, nanos(now)); err != nil {
				return err
			}
		}
		// A removal ends, in the same write, the turns queued before it that
		// it leaves nothing to run in (lanes.go).
		if j.Kind == KindRemove {
			if err := endClosedTx(tx, j, now); err != nil {
				return err
			}
		}
		// Held before the end commits, and for the first finish only
		// (folder.go, keepShown).
		q.keepShown(j.ID, shown)
		// A turn's finish records its WORKSPACE's place (one row per workspace,
		// keyed by the workspace id), which every session of the workspace
		// shares. The first turn of the workspace writes it; a later turn, in the
		// same or an asked session, changes nothing (ON CONFLICT DO NOTHING). A
		// turn with no workspace (a hook or legacy session) keys the row by its
		// session, its own workspace.
		if j.Kind == KindTurn && f.Session != "" && f.Session == j.Session && f.Workspace != nil {
			id := CopyKey(j.Spec.Workspace, f.Session)
			w := f.Workspace
			if _, err := tx.Exec(`INSERT INTO copies(id, team, runner, kind, folder, created) VALUES(?,?,?,?,?,?)
				ON CONFLICT DO NOTHING`, string(id), j.Team, runnerID, w.Kind, w.where(), nanos(now)); err != nil {
				return fmt.Errorf("queue: write workspace: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return Job{}, err
	}
	q.wake() // a slot is free
	return out, nil
}

// Waiting reads team's turn and review jobs that no runner has started yet,
// newest first.
func (q *Queue) Waiting(team string) ([]Job, error) {
	return q.listJobs(waitingSQL, team, MaxQueued)
}

// waitingSQL is Waiting's read. It names jobs_queue: with no statistics the
// planner took jobs_message (team, kind), which reads every turn job the
// team ever had (2026-12-10 audit: 6 ms at 5,604 jobs, under 1 ms by
// jobs_queue; TestTurnListQueueReadsUseTheirIndexes).
var waitingSQL = `SELECT ` + jobCols + ` FROM jobs INDEXED BY jobs_queue WHERE team = ? AND kind IN ('turn', 'review') AND state IN ('queued', 'taken') AND NOT ` + hiddenSQL + `
		ORDER BY created DESC, rowid DESC LIMIT ?`

// NeverStarted reads team's turn and review jobs that ended before their
// turn started, such as a turn stopped while queued, newest first: those
// asked for at from or later and before to. A zero from or to is no bound.
// session, when set, keeps one session's: a review's own session is the one
// control named for it. The record holds no such turn; only the queue does.
func (q *Queue) NeverStarted(team, session string, from, to time.Time) ([]Job, error) {
	where := neverStartedWhere
	args := []any{team}
	if !from.IsZero() {
		where += ` AND created >= ?`
		args = append(args, nanos(from))
	}
	if !to.IsZero() {
		where += ` AND created < ?`
		args = append(args, nanos(to))
	}
	if session != "" {
		where += ` AND CASE kind WHEN 'review' THEN json_extract(links, '$.review_session') ELSE session END = ?`
		args = append(args, session)
	}
	args = append(args, MaxQueued)
	return q.listJobs(neverStartedSQL(where), args...)
}

// neverStartedWhere picks the jobs whose turn ended before it started. Its
// ended IS NOT NULL and a page's created bound let it read
// jobs_ended_created from the page's time on, never every job
// (TestNeverStartedUsesItsIndex).
var neverStartedWhere = `team = ? AND kind IN ('turn', 'review') AND ended IS NOT NULL AND NOT ` + hiddenSQL + `
	AND NOT EXISTS (SELECT 1 FROM attempts a JOIN attempt_events e ON e.attempt = a.id
		WHERE a.job = jobs.id AND e.kind = 'turn.created')`

// neverStartedSQL is NeverStarted's read for where, newest first.
func neverStartedSQL(where string) string {
	return `SELECT ` + jobCols + ` FROM jobs WHERE ` + where + ` ORDER BY created DESC, rowid DESC LIMIT ?`
}

// JobsByTurns reads the jobs of team that run these turns, by turn id,
// without their attempts.
func (q *Queue) JobsByTurns(team string, turns []string) (map[string]Job, error) {
	out := map[string]Job{}
	for len(turns) > 0 {
		n := min(len(turns), 500)
		args := []any{team}
		marks := strings.Repeat(",?", n)[1:]
		for _, t := range turns[:n] {
			args = append(args, t)
		}
		turns = turns[n:]
		list, err := q.listJobs(jobsByTurnsSQL(marks), args...)
		if err != nil {
			return nil, err
		}
		for _, j := range list {
			out[j.Turn] = j
		}
	}
	return out, nil
}

// jobsByTurnsSQL is JobsByTurns' read of the turns marks holds a ? for. It
// names jobs_turn, one search per turn: with no statistics the planner took
// jobs_message (team), which reads every job of the team (2026-12-10 audit:
// 10 ms at 5,604 jobs, 2 ms by jobs_turn; TestTurnListQueueReadsUseTheirIndexes).
func jobsByTurnsSQL(marks string) string {
	return `SELECT ` + jobCols + ` FROM jobs INDEXED BY jobs_turn WHERE team = ? AND turn IN (` + marks + `)`
}

// jobsWhere reads the jobs a query of jobCols picks, without their attempts.
func (q *Queue) jobsWhere(query string, args ...any) ([]Job, error) {
	return readJobs(q.db, query, args...)
}

// listJobs is jobsWhere for a list: through rd, so it never waits for a
// write.
func (q *Queue) listJobs(query string, args ...any) ([]Job, error) {
	return readJobs(q.rd, query, args...)
}

// readJobs reads the jobs a query of jobCols picks through db.
func readJobs(db reader, query string, args ...any) ([]Job, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: read jobs: %w", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: read jobs: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Workspace reads the copy row of the workspace ws of team; ok is false when
// the queue holds none. The caller resolves a session to its workspace first
// (workspaceID), so this never takes a session.
func (q *Queue) Workspace(team string, ws ids.WorkspaceID) (w Workspace, ok bool, err error) {
	w, err = scanWorkspace(q.db.QueryRow(`SELECT `+workspaceCols+` FROM copies WHERE id = ? AND team = ?`, string(ws), team))
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, false, nil
	}
	if err != nil {
		return Workspace{}, false, fmt.Errorf("queue: read workspace: %w", err)
	}
	return w, true, nil
}

// CopyKey is the id a job's copy is keyed by in the copies table: its
// workspace, or its session for a job with no workspace (a hook or legacy
// session, which is its own workspace). It is the ONE door that turns a job's
// session into its workspace id, so routing, affinity, the copy row and the
// archive's removal all agree; nothing else casts a session to a
// workspace. It takes a job's own recorded session, never an unvalidated id.
func CopyKey(ws ids.WorkspaceID, session string) ids.WorkspaceID {
	return ids.WorkspaceID(workspace.KeyOf(string(ws), session).String())
}

// workspaceID is the workspace a session's turns run in, read from its latest
// turn job's spec, so a caller that knows only a session finds the one copy the
// session's workspace holds. A session with no workspace on its jobs (a hook or
// legacy session) is its own workspace, as the migration records it.
func (q *Queue) workspaceID(team string, session ids.SessionID) (ids.WorkspaceID, error) {
	var ws sql.NullString
	err := q.db.QueryRow(`SELECT json_extract(spec, '$.workspace') FROM jobs
		WHERE team = ? AND session = ? AND kind = 'turn' AND COALESCE(json_extract(spec, '$.workspace'), '') <> ''
		ORDER BY rowid DESC LIMIT 1`, team, string(session)).Scan(&ws)
	if errors.Is(err, sql.ErrNoRows) || ws.String == "" {
		return ids.WorkspaceID(session), nil
	}
	if err != nil {
		return "", fmt.Errorf("queue: read session workspace: %w", err)
	}
	return ids.WorkspaceID(ws.String), nil
}

// SessionWorkspace is the workspace a session's turns run in, and whether the
// queue holds any turn of the session. found is false for an id no turn job
// names as its session -- a workspace id among them -- so a caller resolving a
// session the store does not yet know (its turn ran through the queue before its
// events landed) still answers, while a workspace id stays unknown and cannot
// pass as a session. The workspace is the one door's (CopyKey): the turn's
// spec workspace, or the session itself.
func (q *Queue) SessionWorkspace(team string, session ids.SessionID) (ids.WorkspaceID, bool, error) {
	var ws sql.NullString
	err := q.db.QueryRow(`SELECT json_extract(spec, '$.workspace') FROM jobs
		WHERE team = ? AND session = ? AND kind = 'turn' ORDER BY rowid DESC LIMIT 1`,
		team, string(session)).Scan(&ws)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("queue: read session workspace: %w", err)
	}
	return CopyKey(ids.WorkspaceID(ws.String), string(session)), true, nil
}

// JobByTurn reads the job of team that runs the turn with this id.
func (q *Queue) JobByTurn(team, turn string) (Job, error) {
	return q.jobBySubject(team, turn, `kind != '`+KindExec+`'`)
}

// JobByCommand reads the exec job of team that runs the command with this id
// (c_...), as POST /api/v0/commands named it.
func (q *Queue) JobByCommand(team, id string) (Job, error) {
	return q.jobBySubject(team, id, `kind = '`+KindExec+`'`)
}

// jobBySubject reads the job whose turn column is id and whose kind passes
// kinds (an SQL condition): a turn's, or a command's.
func (q *Queue) jobBySubject(team, turn, kinds string) (Job, error) {
	var id string
	err := q.db.QueryRow(`SELECT id FROM jobs WHERE turn = ? AND team = ? AND `+kinds, turn, team).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	if err != nil {
		return Job{}, fmt.Errorf("queue: read job: %w", err)
	}
	return q.Get(team, id)
}

// Cancel asks for a job of team to stop. A queued job is cancelled at once. A
// taken or running one is marked, and its runner hears it on its next
// heartbeat. A job that has ended is returned as it is, but for a failed turn
// that a continue goes on with (retry.go): the continue is stopped in its
// place, and returned.
func (q *Queue) Cancel(team, id string) (Job, error) {
	return q.CancelBy(team, id, nil)
}

// CancelBy is Cancel asked by by: checked in the same transaction as the
// cancel (askerLive), so a caller of whom a key was revoked first gets
// ErrTreeRevoked and cancels nothing.
func (q *Queue) CancelBy(team, id string, by *By) (Job, error) {
	var out Job
	err := q.tx(func(tx *sql.Tx) (err error) {
		defer func() {
			if err == nil {
				out, err = jobOf(tx, team, id)
			}
		}()
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		c, err := goesOn(tx, team, id)
		if err != nil {
			return err
		}
		if c != "" {
			of := id
			id = c
			return stopContinue(tx, team, id, of, nanos(q.now()))
		}
		return cancelTx(tx, team, id, nanos(q.now()))
	})
	if err != nil {
		return Job{}, err
	}
	return out, nil
}

// noteHeldSQL says whether a working turn holds the note of a job, by the index of
// those that are held: a stop asks it of every job it reaches.
const noteHeldSQL = `SELECT EXISTS(SELECT 1 FROM notes WHERE team = ? AND job = ? AND claimed IS NOT NULL AND delivered IS NULL)`

// cancelTx is Cancel inside tx, at now: a queued job ends cancelled, a taken
// or running one is marked for its runner to stop, an ended one is left as
// it is. A queued message whose note a working turn claimed is ErrClaimed:
// it may be with that turn's model already, and that turn's end settles it
// (notes.go).
func cancelTx(tx *sql.Tx, team, id string, now int64) error {
	var state string
	err := tx.QueryRow(`SELECT state FROM jobs WHERE id = ? AND team = ?`, id, team).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("queue: read job: %w", err)
	}
	switch state {
	case Queued:
		var held bool
		if err := tx.QueryRow(noteHeldSQL, team, id).Scan(&held); err != nil {
			return fmt.Errorf("queue: read notes: %w", err)
		}
		if held {
			return ErrClaimed
		}
		if _, err := tx.Exec(`UPDATE jobs SET state = ?, cancel = 1, updated = ?, ended = ? WHERE id = ?`, Cancelled, now, now, id); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		// It ended with no finish: a removal has its outcome marked due
		// (lost.go). markOutcomeDue passes over other kinds.
		return markOutcomeDue(tx, id)
	case Taken, Running:
		_, err = tx.Exec(`UPDATE jobs SET cancel = 1, updated = ? WHERE id = ?`, now, id)
	}
	if err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return nil
}

// Sessions lists team's sessions, newest first.
func (q *Queue) Sessions(team string, limit int) ([]Workspace, error) {
	rows, err := q.db.Query(`SELECT `+workspaceCols+` FROM copies WHERE team = ? ORDER BY created DESC, id LIMIT ?`, team, limit)
	if err != nil {
		return nil, fmt.Errorf("queue: list sessions: %w", err)
	}
	defer rows.Close()
	out := []Workspace{}
	for rows.Next() {
		w, err := scanWorkspace(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list sessions: %w", err)
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// Closed reads when each closed workspace of team was closed, by workspace id
// (the copies table's key). A migrated session, whose workspace is its own id,
// is read under that id.
func (q *Queue) Closed(team string) (map[ids.WorkspaceID]time.Time, error) {
	rows, err := q.rd.Query(`SELECT id, closed FROM copies WHERE team = ? AND closed IS NOT NULL`, team)
	if err != nil {
		return nil, fmt.Errorf("queue: list closed sessions: %w", err)
	}
	defer rows.Close()
	out := map[ids.WorkspaceID]time.Time{}
	for rows.Next() {
		var id string
		var closed int64
		if err := rows.Scan(&id, &closed); err != nil {
			return nil, fmt.Errorf("queue: list closed sessions: %w", err)
		}
		out[ids.WorkspaceID(id)] = fromNanos(closed)
	}
	return out, rows.Err()
}

// B15: Review, ReviewAs and review retired. A review is a normal turn asked
// with ask_agent and a prompt that names what to review. Core holds
// no review job kind, prompt or workspace recipe.
