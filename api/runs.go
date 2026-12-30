package api

// POST /api/v0/turns: a program starts a turn, an agent with a prompt. Every
// turn runs as a job: this makes a turn job in the queue and answers once a
// runner has started its turn (package runner, which starts it through
// package run). The reply keeps its shape: the session, the turn and its base
// URL. With session in the body, the same endpoint starts that session's next
// turn.

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/staysup/agentbus/agents"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// MaxRunBody bounds a turn's request body. A 256 KiB prompt can take six
// bytes per byte once JSON-escaped.
const MaxRunBody = 2 << 20

// MaxPrompt bounds a turn's prompt, in bytes.
const MaxPrompt = run.MaxPrompt

// DefaultTurnWait bounds how long a workspace's changes preview (changes.go)
// waits on its preview job, when Config.TurnWait is zero. POST /api/v0/turns
// and the workspace actions (apply, discard, update, close) never wait.
const DefaultTurnWait = 30 * time.Second

var runModel = run.ModelShape

const badRun = "the body must be one JSON object with prompt, and with agent or session, or with command alone, and optionally folder or folder_ref (and on), report, model and idempotency_key, at most 2 MiB"

// TurnRequest is the body of POST /api/v0/turns. A turn names the session it
// runs in and its agent, and nothing about where it runs: the folder and the
// mode are the session's workspace's, set when the workspace was created. The
// three calls are POST /api/v0/workspaces, POST /api/v0/sessions, then this.
// A first turn needs only an agent and a prompt: it opens its session, which
// runs in scratch, or, sent by a turn, where that turn works. It may name a
// folder (folder or folder_ref, and on): the session is then opened on it, as
// POST /api/v0/sessions opens one.
type TurnRequest struct {
	Session string      `json:"session,omitempty" doc:"The session the turn runs in, from POST /api/v0/sessions. Its workspace is where the turn runs (the folder and the mode), and its earlier turns are the conversation this turn continues. Absent: a new session, opened by this turn on the folder it names. With none, a turn token's opens where the asking turn works, as POST /api/v0/sessions from that turn would, and an API key's in scratch. Sending session with a folder is 400."`
	Agent   ids.AgentID `json:"agent,omitempty" doc:"A saved agent's id, from GET /api/v0/agents, or its name, ignoring case, as GET /api/v0/agents lists it: an id is used first, so an agent named like another agent's id is reached by its own id. Neither is 400, naming the agent asked for. The turn and the session record the agent's id. A session has one agent, which answers every turn in it: the session's first turn on an agent names it (400 without it), and that agent becomes the session's (event session.agent). A later turn may leave agent out, or name the session's agent; naming another is refused with 409, which names the session's agent. Each turn runs on the session's agent as it is when the turn is asked for: its harness, access and model, so editing the agent changes every one of its sessions from the next turn. A session a command opened has agent shell, and takes commands only (400 for a turn that names no agent, 409 for one that names another). A removed agent is refused with 403. An agent saved in Copy mode before 0.7.7 is refused with 410 in a session on a folder. shell is no saved agent: a turn that names it with prompt is the same as one that sends command. On the same harness as the latest turn the conversation continues by own replay, on a new model too; on another harness the turn gets the earlier turns as plain text (continuity transcript)."`
	Prompt  string      `json:"prompt,omitempty" doc:"Required without command. From 1 byte to 256 KiB, no NUL byte. Always passed after --."`
	Command string      `json:"command,omitempty" doc:"In place of agent and prompt: one shell command line, run by /bin/sh -c, from 1 byte to 16 KiB, no NUL byte. The turn has no model and names no agent. It runs in the caller's own space, with the caller's key and in the caller's box: from a turn, in a new session where that turn works, once that turn has ended, and its end comes back to that turn's session; from an API key, in the session named, or with none in a new one in scratch. Sent with agent, prompt, model or a folder it is 400."`
	Model   string      `json:"model,omitempty" doc:"Passed only as the value of --model, for this turn only. Absent: the session's agent's model, as it is when the turn is asked for; an agent with none runs on its harness's own default."`
	// IdempotencyKey makes a retry safe: a client whose request timed out
	// sends it again with the same key and gets the same turn.
	TimeoutMinutes int    `json:"timeout_minutes,omitempty" doc:"The most minutes the turn may run, from 1 to 240. Past it the turn is stopped (SIGTERM, then SIGKILL after 5 seconds) and ends failed with reason timeout. Absent: for a turn a turn token sends, 180; 30 for a command; no limit for a turn an API key sends (the person's)."`
	IdempotencyKey string `json:"idempotency_key,omitempty" doc:"Optional, 1 to 128 characters of A-Z, a-z, 0-9 and . _ : -. A retry with the same key and the same fields starts nothing and answers for the turn the key first started, whichever of the person's API keys sends it: 202 with that turn, existing true, or, when that turn ended before it started, the answer that says why (the refusal it ended with, such as 400 for an agent whose program the runner lacks). The same key with other fields gets 409. A key is matched on every field exactly as sent (an agent or a folder named by name is another request than by id) and belongs to its caller, so a turn token's key is its own session's and the same key from another session's token is another key. A request refused before it was queued used no key."`

	// Folder, FolderRef and On: a first turn that opens its own session.
	Folder    string `json:"folder,omitempty" doc:"In place of session, with agent: the folder's name, exactly as GET /api/v0/folders lists it (the last part of its path), to open a new session on it, as POST /api/v0/sessions with agent and that folder's folder_ref and machine would: the agent's mode picks the workspace, and the reply names the new session. The name is read from the machines' reports, never from a disk, and a folder that is missing on its machine is not matched. No folder of that name is 400, naming it. Two or more folders of that name (on different machines, or in two places on one) are 409, naming each folder_ref and its machine; send on to pick the machine, or folder_ref. A path is no name: type it into POST /api/v0/sessions. With idempotency_key a retry opens no second session."`
	FolderRef string `json:"folder_ref,omitempty" doc:"In place of session and folder, with agent: the folder's reference (fld_ and 16 hex digits), from GET /api/v0/folders, to open a new session on it, as POST /api/v0/sessions with agent and folder_ref would."`
	On        string `json:"on,omitempty" doc:"With scratch own: the machine its scratch opens on, by its name or its id, as GET /api/v0/runners lists it; no machine of that name or id is 400, and a name two machines share is 409. With folder or folder_ref: the machine that holds the folder, by its name or its id (con_ and 16 hex digits), as GET /api/v0/runners lists it. Only that machine's folders match. No machine of that name or id is 400, naming it; with folder_ref, a name two machines share is 409, naming both."`
	Scratch   string `json:"scratch,omitempty" doc:"For a first turn that names no folder: where its new session works. own: a new, empty scratch folder of its own. Opened by a turn, it is on the asking turn's machine, recorded as the session is made, so a path the asker names means the same there; with on, on that machine instead (a turn that works in no folder may name only its own). Only that machine runs its turns: while it is offline or busy they wait, and when it cannot run the agent (its tool is not installed or not signed in there, or it lacks the wall) the turn ends failed with what is missing. Opened by an API key with no on, it is on the machine that takes its first turn, as without scratch. When its first agent runs in the box, that scratch is boxed for good: everything that runs in it runs in the box, a person's command too, and git works there as in any folder (clone, config, hooks, commit). An agent of box: none, or one changed to it, is then refused there: its turn ends failed and says to ask it with scratch own, for a scratch of its own. asker: the asking turn's own scratch; 409 when the asking turn works in a folder, and 400 for an API key, which has no asker. Absent: own for a turn token that works in a folder or in a scratch, so the asked agent sees none of the asker's files, and none it has not pushed (name the folder, send asker, or push a branch to share them); for an API key, a scratch of its own. Sent with session, folder or folder_ref it is 400; on goes with own only."`
	Report    string `json:"report,omitempty" doc:"For a first turn a turn token sends: when the asking turn's session hears back, as report on POST /api/v0/sessions: done (the default), once when the new session's work is done; every, each of its turns; none, never. With session it is 400: a session reports as it was opened to. An API key's sessions report to no session whatever it says."`
	// delivery was a field here until 0.6.8; a body that sends it is 410
	// (deliveryGone): an on over the session (POST /api/v0/ons) replaces it.
}

// Started is the answer to a turn's start, and to a review's.
type Started struct {
	Session string `json:"session" doc:"The turn's session: a new one, or the session sent. A review's is a session of its own."`
	Turn    string `json:"turn" doc:"The turn's id. Every event of the turn carries it in turn; GET /api/v0/turns/{id} follows it from now on. For a message offered as a note: the id its turn takes if it has to run. Until it runs, and for good once it is delivered, no turn of that id shows: GET /api/v0/turns/{id} answers 404, and the turn list leaves it out."`
	// Workspace is where the turn runs, from its job.
	Workspace ids.WorkspaceID `json:"workspace,omitempty" doc:"The workspace the turn runs in. Absent for a session with no folder, which runs in scratch."`
	State     string          `json:"state" doc:"working: a runner started it. submitted: it waits for jobs ahead in its workspace's lane (ahead says how many), or for a runner, or, for delegated work, for a place. A retry of a turn that has ended says how it ended: completed, failed or canceled. For a message offered as a note (steer offered), the message's state instead, as GET /api/v0/sessions/{id}/messages/{message} says it: pending, or delivered (delivered_to names the turn given it); once it runs as a turn of its own, that turn's state."`
	BaseURL   string          `json:"base_url,omitempty" doc:"The address the agent uses, <service>/s/<session>/t/<turn>. Present only when this service runs the turn itself. Absent while submitted, and since 0.6.7 on agentbus up too: every turn runs on a runner, and that runner serves its gateway (up's built-in runner is a process of its own)."`
	// Existing marks the answer to a retry: the idempotency key had already
	// made this turn.
	Existing bool `json:"existing,omitempty" doc:"True when idempotency_key had already made this turn, so nothing new was made."`
	Ahead    int  `json:"ahead,omitempty" doc:"With state submitted or pending: how many jobs are ahead in the workspace's lane, as POST /api/v0/turns describes (for pending, before the turn it runs as if the note is not taken). Absent when nothing in the lane is ahead."`
	// Message is the id control gave the turn's message.
	Message ids.MessageID `json:"message,omitempty" doc:"The id of the turn's message (m_ and 16 hex digits), made by control when the turn was asked for. Every event of the turn carries it in message, and the answer AgentBus delivers to the asker names it in origin.reply_to. A retry with the same idempotency_key answers the same id."`
	// Steer is what became of the message's note (queue.Links.Steer).
	Steer string `json:"steer,omitempty" doc:"Set when the session had a turn not yet ended as the message came: what became of the note AgentBus makes of it. offered: the session's working turn, when it runs on the same agent as the message, is given the message at its next main-thread model call, as a note that says who sent it. The agent decides what to do with it. The message then stays a message: no turn of its own runs or shows, and GET /api/v0/sessions/{id}/messages/{message} says delivered, with delivered_to. If that turn ends first, the message runs as the session's next turn, as without a note. A message sent after an archive's removal in the workspace was asked for is not given to the turn that works before it: it waits behind that, as a turn sent then does. too_long: no note, the message is over 2,048 bytes. not_supported: no note, the agent's harness takes none: agy (not covered yet), or shell. notes_full: no note, 20 notes wait in the session. With any of the last three the message is a queued turn, as without a note. Absent when the session was idle, or when its open turns belong to other runs of automations than the message, or to one and the message to none: work of different runs never mixes in one turn, so the message is a turn of its own, behind them. Absent too when the message was asked with a key whose end would not reach the turn that works, because that turn belongs neither to it nor to one below it: the message is then a turn of its own as well."`
	// DeliveredTo, for a retry of a message given as a note.
	DeliveredTo string `json:"delivered_to,omitempty" doc:"With state delivered: the turn that was given the message as a note."`
}

// idempotencyKey is the shape of any idempotency_key a request sends. It
// excludes '/', which is how the internal key namespaces (delivery/, result/,
// apply/) stay unreachable by a caller — so every route that accepts a key must
// check it with checkIdempotencyKey, not just this one (his call, 2026-11-19:
// one rule, one function, after a key that could hold '/' at POST /ons let a
// caller's on collide with a turn's delivery on).
var idempotencyKey = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

// checkIdempotencyKey is the one validator every route with an idempotency_key
// shares. It returns "" for a valid key (including an empty one, which means no
// key) or the message to refuse with. It reads only the incoming value; keys
// already stored are never re-checked, so this changes no existing row.
func checkIdempotencyKey(key string) string {
	if key != "" && !idempotencyKey.MatchString(key) {
		return "idempotency_key must match " + idempotencyKey.String()
	}
	return ""
}

func (a *API) run(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, badRun)
		return
	}
	if sentField(data, "delivery") {
		writeError(w, http.StatusGone, deliveryGone)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	var body TurnRequest
	if !decodeObject(r, &body) {
		writeError(w, http.StatusBadRequest, badRun)
		return
	}
	if msg := checkIdempotencyKey(body.IdempotencyKey); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	// A key that made a turn gets that turn back, before anything is read
	// that may have changed since (the agent, the folder, the session, the
	// caller's reach): the request is named by every field it sent
	// (turnFingerprint), and the queue's own key lookup matches it. The key
	// is its caller's (turnScope), so a hit is the caller's own turn, which
	// it was let ask for, and reads, already.
	who := callerOf(r)
	k := queue.Asked{Key: body.IdempotencyKey, Scope: turnScope(who), Sent: turnFingerprint(body)}
	if who.step != nil {
		k.Step = &who.step.StepAsk
	}
	if job, found, err := a.cfg.Queue.TurnOfKey(queue.DefaultTeam, k); err != nil || found {
		a.answerQueued(w, r, job, false, err)
		return
	}
	// A command is a turn of the harness with no model, from here on
	// (shellturn.go).
	if sentField(data, "command") {
		if msg := body.readCommand(); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	if body.placesCommand(who, sentField(data, "session")) {
		writeError(w, http.StatusBadRequest, commandElsewhere)
		return
	}
	// A first turn names no session and opens one (firstTurn). A session sent
	// empty names no session: it is refused below, never read as left out.
	if body.Scratch != "" && sentField(data, "session") {
		writeError(w, http.StatusBadRequest, scratchBeside)
		return
	}
	if body.Folder != "" || body.FolderRef != "" || body.Scratch != "" || (body.On == "" && !sentField(data, "session")) {
		a.firstTurn(w, r, &body, k)
		return
	}
	if body.Report != "" {
		writeError(w, http.StatusBadRequest, turnReportAlone)
		return
	}
	// A name is read as the id it names, once, here (turnnames.go).
	var msg string
	if body.Agent, msg = a.namedAgentID(body.Agent); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	if body.On != "" {
		writeError(w, http.StatusBadRequest, turnOnAlone)
		return
	}
	// A turn token asks: its checks (tokens.go) verify the session is in its
	// branch, and name the asking turn.
	links, ok := who.limits.ask(a, w, &body)
	if !ok {
		return
	}
	// The person through an API key: control binds it to the turn's events,
	// from its own table, so the turn's from names it.
	links.KeyID, links.KeyName, links.SignIn = who.KeyID, who.KeyName, who.SignIn
	if !sessionID.MatchString(body.Session) {
		writeError(w, http.StatusBadRequest, "session is required and must match "+sessionID.String())
		return
	}
	if msg := run.CheckPrompt(body.Prompt, body.Model); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	// The agent a turn names is read here, once, as it is now (his rule,
	// 2026-11-12), and the turn's tool and credential both come from it.
	var named agents.Agent
	if body.Agent != "" {
		var ok bool
		if named, ok = a.turnAgent(w, body.Agent, ids.SessionID(body.Session), k); !ok {
			return
		}
	}
	if m := body.TimeoutMinutes; m != 0 && (m < 1 || m > MaxCommandMinutes) {
		writeError(w, http.StatusBadRequest, commandBadTimeout)
		return
	}
	timeLimit := int64(body.TimeoutMinutes) * 60
	shell := false
	if h, ok := harness.Get(named.Harness); ok && h.Info().NoModel {
		shell = true
		if timeLimit, ok = a.shellTurn(w, who, &body); !ok {
			return
		}
	}
	// The turn runs in its session's workspace: the folder, the machine and the
	// mode are the workspace's, the one source (his API rules,
	// 2026-11-21). The session must already exist (POST /api/v0/sessions).
	ws, found, err := a.cfg.Store.WorkspaceOf(ids.SessionID(body.Session))
	if err != nil {
		a.internal(w)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "no such session")
		return
	}
	// A workspace still being made (its folder is being checked): the turn
	// is queued to wait for it, and runs once it is made, or ends failed
	// with the check's reason (pendingWorkspace, queue/awaits.go).
	wsp, scratch, awaits, _, wok, err := a.place(ws)
	if err != nil {
		a.internal(w)
		return
	}
	if !wok {
		// A session the record knows but places in no workspace (no
		// workspace.created): every session is created in a workspace (POST
		// /api/v0/sessions, or the gateway/hook at the session's birth), so this
		// is a session recorded without one. It cannot run a turn until it has a
		// workspace, and nothing here guesses one (his rule: nothing implicit).
		writeError(w, http.StatusInternalServerError, "this session has no workspace to run in")
		return
	}
	spec := queue.Spec{Prompt: body.Prompt, Model: body.Model, Session: ids.SessionID(body.Session), Awaits: awaits}
	placeOn(&spec, wsp, scratch)
	// A command line is no agent's: it runs in any session as named. Every
	// other turn runs on the session's agent (DESIGN_roles, 2026-12-06), held
	// to its mode in this session's workspace (spec).
	ag := named
	if !shell {
		var ok bool
		if ag, ok = a.sessionTurnAgent(w, r, ids.SessionID(body.Session), body.Agent, named, k, spec); !ok {
			return
		}
		// A command session's agent is shell. A turn that leaves agent out
		// there would run its prompt as a command line past the command's
		// own checks (shellTurn), so it must name shell.
		if h, ok := harness.Get(ag.Harness); ok && h.Info().NoModel {
			writeError(w, http.StatusBadRequest, commandSessionAgent)
			return
		}
	}
	// startTurn is decided on the session's agent, now that it is known, so a
	// follow-up turn that names no agent is decided too.
	if !who.decideTurn(a, w, body.Session, ag) {
		return
	}
	// Before the ask's on is made, as nothing is to come back.
	if !a.turnMayRun(w, spec, ids.SessionID(body.Session)) {
		return
	}
	if !a.mayAskUnboxed(w, who, scratch, ag) {
		return
	}
	a.withAgent(&spec, ag)
	spec.TimeLimit = timeLimit
	if spec.Model == "" {
		spec.AgentModel = ag.Model
	}
	// A session whose turn runs takes the next one too: its job waits in the
	// queue behind the turns before it. A turn the record shows open that is no
	// job of this queue (a turn this service did not start) cannot be waited for,
	// so the next is refused, before the key is used, unless a turn of this queue
	// waits or runs in the session: then it waits behind that one. A retry of a
	// known key goes on to the queue, which returns its job.
	foreign, err := a.foreignTurnOpen(body.Session)
	if err != nil {
		a.internal(w)
		return
	}
	if foreign {
		busy, err := a.cfg.Queue.SessionHasWork(queue.DefaultTeam, body.Session)
		if err != nil {
			a.internal(w)
			return
		}
		known, err := a.cfg.Queue.HasAskedKey(queue.DefaultTeam, k)
		if err != nil {
			a.internal(w)
			return
		}
		if !busy && !known {
			writeError(w, http.StatusConflict, run.TurnRunning)
			return
		}
	}
	// Whoever asks hears (reportToAsker): the on is made before the turn is
	// queued, so a turn that ends at once is not missed.
	if err := a.reportToAsker(body.Session, who); a.writeKeyEnded(w, r, err) {
		return
	} else if err != nil {
		a.internal(w)
		return
	}
	// Never refused for a busy session: the job waits behind the session's turns
	// that have not ended, as a delivered result does.
	job, created, err := a.cfg.Queue.CreateAskedTurn(queue.DefaultTeam, k, spec, links)
	a.answerQueued(w, r, job, created, err)
}

// foreignTurnOpen says whether the record shows a run of session open whose turn
// is no turn job of this queue in that session. Whose turn it is never changes, so the answer does not
// hang on when the two are read. Whether the turn's job has ended does: a job ends
// in the queue and its runs end in the record at two moments, and a turn that was
// ending then read as one nobody could wait for (2026-12-25). A turn of this queue
// needs no check here: its open runs are closed in the record before its job ends
// (jobs.closeOpenRuns), or, its runner lost, before the next turn is handed out
// (jobs.closedLost).
func (a *API) foreignTurnOpen(session string) (bool, error) {
	turns, err := a.cfg.Store.OpenTurns(session)
	if err != nil || len(turns) == 0 {
		return false, err
	}
	ours, err := a.cfg.Queue.JobsByTurns(queue.DefaultTeam, turns)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(turns, func(t string) bool {
		j, ok := ours[t]
		return !ok || j.Kind != queue.KindTurn || j.Session != session
	}), nil
}

// jobPlace is the workspace turn job j runs in, "" for one in scratch, whose
// job names the session that owns the scratch there (queue.Spec).
func jobPlace(j queue.Job) ids.WorkspaceID {
	if j.Spec.Scratch != "" {
		return ""
	}
	return j.Spec.Workspace
}

// writeTurnRefused answers a turn its workspace may not run (queue.TurnRefusal):
// 410 for a copy's, which never comes back, and 409 for one that gives its agent
// more room than its mode.
func writeTurnRefused(w http.ResponseWriter, no *queue.ModeRefused) {
	code := http.StatusConflict
	if no.Gone {
		code = http.StatusGone
	}
	writeError(w, code, no.Why)
}

// turnMayRun asks queue.TurnRefusal of a turn of spec in session, before
// anything is made for it, "" for one that opens a session. false once it has
// answered why not. The job's own write asks again.
func (a *API) turnMayRun(w http.ResponseWriter, spec queue.Spec, session ids.SessionID) bool {
	no, err := a.cfg.Queue.TurnRefusal(queue.DefaultTeam, spec, session)
	switch {
	case err != nil:
		a.internal(w)
	case no != nil:
		writeTurnRefused(w, no)
	}
	return err == nil && no == nil
}

// answerQueued answers a turn's job write: its refusal, or the turn.
func (a *API) answerQueued(w http.ResponseWriter, r *http.Request, job queue.Job, created bool, err error) {
	var removed *queue.RunnerRemovedError
	var refused *queue.ModeRefused
	switch {
	case errors.As(err, &removed):
		writeError(w, http.StatusConflict, removed.Error())
		return
	case errors.As(err, &refused):
		writeTurnRefused(w, refused)
		return
	case errors.Is(err, queue.ErrKeyConflict):
		writeError(w, http.StatusConflict, "idempotency_key already started a turn with other fields; send a new key for a new turn")
		return
	case errors.Is(err, queue.ErrSessionClosed):
		writeError(w, http.StatusConflict, "this session is closed; it takes no more turns")
		return
	case errors.Is(err, queue.ErrSessionEnded):
		writeError(w, http.StatusConflict, queue.SessionEnded)
		return
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrNoAgentKey):
		writeError(w, http.StatusBadRequest, "the turn's agent is not a saved agent; GET /api/v0/agents lists them")
		return
	case errors.Is(err, queue.ErrFull):
		writeError(w, http.StatusTooManyRequests, "too many turns are waiting; wait for some to end and retry")
		return
	case err != nil:
		a.internal(w)
		return
	}
	if created {
		a.answerCreated(w, job)
		return
	}
	a.answerStarted(w, job.ID, true)
}

// answerCreated answers the call that made the turn's job: queued, as it was
// recorded, as a new Apply, Discard and Close answer. The job is never read
// back for it: the queue wakes the runners when it records the job, so by the
// time it is read back one may have started it, or even ended it, and the
// answer would say running for a turn the call had only queued. A turn queued
// behind jobs in its workspace's lane says how many are ahead, including a
// job that is still finishing.
func (a *API) answerCreated(w http.ResponseWriter, j queue.Job) {
	st := Started{Session: j.Session, Turn: j.Turn, Workspace: jobPlace(j), State: queue.TurnSubmitted, Message: j.Links.Message, Steer: j.Links.Steer}
	if j.Hidden() {
		st.State = queue.MessagePending
	}
	if j.Session != "" {
		var err error
		if st.Ahead, err = a.turnsAhead(j.ID); err != nil {
			a.internal(w)
			return
		}
	}
	writeJSON(w, http.StatusAccepted, st)
}

// noSessionAgent is why a session's first turn on an agent that names none
// is refused.
const noSessionAgent = "agent is required on a session's first turn: name the saved agent that answers in this session (GET /api/v0/agents lists them)"

// commandSessionAgent is why a turn that sends no command to a command session
// (its agent is shell) is refused.
const commandSessionAgent = "this session's agent is shell, which runs command lines: send command; to ask an agent, start a new session"

// otherAgent is why a turn that names an agent other than its session's is
// refused. It names both agents' ids, never anything else.
func otherAgent(session, asked ids.AgentID) string {
	return "this session's agent is " + strconv.Quote(string(session)) + ", and every turn in it runs on that agent, not on " +
		strconv.Quote(string(asked)) + ": leave agent out, or name " + strconv.Quote(string(session)) +
		"; to ask another agent, start a new session"
}

// sessionAgentGone is why a session whose agent is no saved agent takes no turn: one
// from before 0.7.6 on a harness by its name (claude). An agent of that name, added
// since, is another.
const sessionAgentGone = "this session's agent is no saved agent any more, so the session takes no more turns: start a new session"

// sessionTurnAgent is the agent a turn of session runs on: the session's
// agent, as it is now. A session with none yet takes the agent the turn
// names (asked, read as named), stored once (store.SetSessionAgent); of two
// first turns at once, the one stored first decides. A turn naming another
// agent than the session's is refused. An agent whose mode the session's
// workspace (where, the turn's spec) would give more room is refused before
// it becomes the session's, so no session is left with an agent that can
// never run in it (queue.ModeRefusal, the one rule). false once it has
// answered why.
func (a *API) sessionTurnAgent(w http.ResponseWriter, r *http.Request, session ids.SessionID, asked ids.AgentID, named agents.Agent, key queue.Asked, where queue.Spec) (agents.Agent, bool) {
	bound, found, err := a.cfg.Store.SessionAgent(session)
	if err != nil {
		a.internal(w)
		return agents.Agent{}, false
	}
	if !found {
		if asked == "" {
			writeError(w, http.StatusBadRequest, noSessionAgent)
			return agents.Agent{}, false
		}
		// A turn the caller may not ask for binds nothing.
		if !callerOf(r).decideTurn(a, w, string(session), named) {
			return agents.Agent{}, false
		}
		where.AgentID, where.AgentName, where.AgentMode = named.ID, named.Name, named.Mode
		if !a.turnMayRun(w, where, session) {
			return agents.Agent{}, false
		}
		// The one step of a session's first turn that holds the queue's
		// writer before the job's own write: it is the lock that keeps a
		// revoke from committing between the live check and the binding
		// (queue.WithLive). Only the first turn binds; the read above is
		// outside it.
		err = a.withLive(r, func() error {
			var err error
			bound, err = a.cfg.Store.SetSessionAgent(session, asked, named.Harness, a.cfg.Now())
			return err
		})
		if a.writeKeyEnded(w, r, err) {
			return agents.Agent{}, false
		}
		if err != nil {
			a.internal(w)
			return agents.Agent{}, false
		}
	}
	switch {
	case !a.isAgentID(bound):
		writeError(w, http.StatusConflict, sessionAgentGone)
		return agents.Agent{}, false
	case asked != "" && asked != bound:
		writeError(w, http.StatusConflict, otherAgent(bound, asked))
		return agents.Agent{}, false
	case asked != "":
		return named, true
	}
	return a.turnAgent(w, bound, session, key)
}

// turnAgent is the saved agent a turn names, or false once it has answered
// why the turn cannot start. A retry of a request whose agent was removed
// since gets a stand-in: the queue matches the key against the request as
// asked, the agent by its id, and answers with the first job. session is the
// one the turn goes on in, "" for none: when the removed agent is its own, the
// refusal says the session is over, since no other agent runs in it.
func (a *API) turnAgent(w http.ResponseWriter, id ids.AgentID, session ids.SessionID, key queue.Asked) (agents.Agent, bool) {
	var retried func() (bool, error)
	if key.Key != "" && sessionID.MatchString(string(id)) {
		retried = func() (bool, error) { return a.cfg.Queue.HasAskedKey(queue.DefaultTeam, key) }
	}
	ag, why, err := agents.Lookup(id, a.resolveAgent, retried)
	switch {
	case err != nil:
		a.internal(w)
		return agents.Agent{}, false
	case errors.Is(why, agents.ErrRemoved):
		if session != "" {
			switch bound, found, err := a.cfg.Store.SessionAgent(session); {
			case err != nil:
				a.internal(w)
				return agents.Agent{}, false
			case found && bound == id:
				why = sessionAgentRemoved(session)
			}
		}
		writeError(w, http.StatusForbidden, why.Error())
		return agents.Agent{}, false
	case why != nil:
		writeError(w, http.StatusBadRequest, why.Error())
		return agents.Agent{}, false
	}
	return ag, true
}

// sessionAgentRemoved is why a turn in session, whose own agent was removed, is
// refused, and the way on (#410).
func sessionAgentRemoved(session ids.SessionID) error {
	return errors.New("This session's agent was removed, so the session takes no more turns. To go on, start a new session and ask its agent to continue from session " + string(session) + ".")
}

// agentRemoved is why a turn on a removed agent is refused: 403, as for any
// agent whose key has ended.
type agentRemoved struct {
	id ids.AgentID
}

func (e *agentRemoved) Error() string {
	return "agent " + strconv.Quote(string(e.id)) + " was removed; pick another (GET /api/v0/agents lists them). Its key ended with it"
}

// Is says it is agents.ErrRemoved.
func (e *agentRemoved) Is(target error) bool { return target == agents.ErrRemoved }

// resolveAgent is the saved agent a turn names, or a command, or why it cannot
// start, in fixed words fit for the caller. A name that is no agent's but is
// that of an agent package is refused with how to add it.
func (a *API) resolveAgent(id ids.AgentID) (agents.Agent, error) {
	if a.cfg.Agents == nil {
		if c, ok := agents.Command(id); ok {
			return c, nil
		}
		return agents.Agent{}, errors.New(noAgents)
	}
	if !sessionID.MatchString(string(id)) {
		return agents.Agent{}, errors.New("agent must be a saved agent's id; GET /api/v0/agents lists them")
	}
	ag, err := a.cfg.Agents.Resolve(id)
	var removed *agents.RemovedError
	if errors.As(err, &removed) {
		return agents.Agent{}, &agentRemoved{id}
	}
	if err != nil {
		why := "agent " + strconv.Quote(string(id)) + " is not a saved agent; GET /api/v0/agents lists them"
		if p, ok := a.cfg.Packages.Get(packages.KindAgent, strings.ToLower(string(id))); ok {
			why += ". The package " + p.Package + " makes one: POST /api/v0/agents with " + `{"from":{"package":"` + p.Package + `"}}`
		}
		return agents.Agent{}, errors.New(why)
	}
	return ag, nil
}

const noTurns = "this service starts no turns: it keeps no queue"

// startedRunning is the Started for a turn a runner has started: its running
// state, and the gateway BaseURL when this service runs the turn itself
// (agentbus up). A retry of a turn already running answers through it.
func (a *API) startedRunning(j queue.Job, turn string, existing bool) Started {
	st := Started{Session: j.Session, Turn: turn, State: queue.TurnWorking, Existing: existing}
	// BaseURL is the turn's gateway, which only this service serves, and only
	// when it runs turns itself. Control runs no turns of its own, up included
	// since 0.6.7: the gateway is on the runner that ran it, which this service
	// does not serve, so BaseURL is left out rather than pointing at control.
	if a.cfg.Engine != nil {
		st.BaseURL = a.cfg.BaseURL + "/s/" + j.Session + "/t/" + turn
	}
	return st
}

// answerStarted answers POST /api/v0/turns at once, never waiting for a
// runner (C1, 2026-11-25: the 30 s wait was old code; every client handles a
// queued turn). It reports the job's real state, not a hardcoded queued: a
// retry whose turn already runs says running, and one whose turn was stopped
// or ended before it started says why (found in review 2026-11-19). A turn
// queued behind jobs in its workspace's lane says how many are ahead, including
// a job that is still finishing.
func (a *API) answerStarted(w http.ResponseWriter, id string, existing bool) {
	j, err := a.cfg.Queue.Get(queue.DefaultTeam, id)
	if err != nil {
		a.internal(w)
		return
	}
	if turn := startedTurn(j); turn != "" {
		if j.Ended != nil {
			// As in GET /api/v0/turns/{id}, the job decides how the turn
			// ended. Saving the changes can fail after the agent exits.
			writeJSON(w, http.StatusAccepted, Started{Session: j.Session, Turn: turn, Workspace: jobPlace(j), State: queue.TurnState(j.State), Existing: existing, Message: j.Links.Message})
			return
		}
		st := a.startedRunning(j, turn, existing)
		st.Message, st.Workspace = j.Links.Message, jobPlace(j)
		writeJSON(w, http.StatusAccepted, st)
		return
	}
	if j.Hidden() {
		// A message offered as a note: its state, never a turn's.
		state, to := queue.MessageState(j)
		st := Started{Session: j.Session, Turn: j.Turn, Workspace: jobPlace(j), State: state, Existing: existing,
			Message: j.Links.Message, Steer: j.Links.Steer, DeliveredTo: to}
		if state == queue.MessagePending {
			if st.Ahead, err = a.turnsAhead(j.ID); err != nil {
				a.internal(w)
				return
			}
		}
		writeJSON(w, http.StatusAccepted, st)
		return
	}
	if j.Ended != nil {
		a.notStarted(w, j)
		return
	}
	st := Started{Session: j.Session, Turn: j.Turn, Workspace: jobPlace(j), State: queue.TurnSubmitted, Existing: existing, Message: j.Links.Message, Steer: j.Links.Steer}
	if j.Session != "" {
		if st.Ahead, err = a.turnsAhead(j.ID); err != nil {
			a.internal(w)
			return
		}
	}
	writeJSON(w, http.StatusAccepted, st)
}

// turnsAhead is how many jobs are ahead of this one in its workspace lane
// (Queue.TurnsAhead). A job stays in that count until it ends on control,
// including after its process has exited: the record's run.ended does not
// drop it. Another session's turn and a workspace action count when the
// lane says they block. A runner still has to be free to take the turn, and
// delegated work still waits for a place; this count is the lane only.
func (a *API) turnsAhead(job string) (int, error) {
	ahead, err := a.cfg.Queue.TurnsAhead(queue.DefaultTeam, job)
	if err != nil {
		return 0, err
	}
	return len(ahead), nil
}

// startedTurn is the job's turn once an attempt has started it, else "".
func startedTurn(j queue.Job) string {
	for _, at := range j.Attempts {
		if at.TurnStarted {
			return j.Turn
		}
	}
	return ""
}

// notStarted answers for a job that ended before its turn started: the
// refusal the runner recorded, with its status.
func (a *API) notStarted(w http.ResponseWriter, j queue.Job) {
	res, _ := queue.ReadResult(j.Result)
	switch {
	case j.State == queue.Failed && (j.Reason == queue.ReasonSetup || j.Reason == queue.ReasonNoBox) && res.Refused != "":
		status := res.Status
		if status < 400 || status > 599 {
			status = http.StatusInternalServerError
		}
		writeError(w, status, res.Refused)
	case j.State == queue.Cancelled:
		writeError(w, http.StatusConflict, "the turn was stopped before it started")
	default:
		writeError(w, http.StatusInternalServerError, "the turn ended before it started: "+queue.TurnState(j.State)+" "+j.Reason)
	}
}

// recordEnd is the state the record shows the turn ended with, "" while it
// shows none: its job may still be finishing. A turn this record does not hold, as on a server whose runner
// keeps its own, is not known to have ended.
func (a *API) recordEnd(id string) string {
	list, err := a.cfg.Store.Turns(store.TurnQuery{Turn: id, Limit: 1})
	if err != nil || len(list.Turns) != 1 || list.Turns[0].State == store.TurnWorking {
		return ""
	}
	return list.Turns[0].State
}

// Stopping is the answer to a stop.
type Stopping struct {
	Session string `json:"session" doc:"The turn's session."`
	Turn    string `json:"turn" doc:"The turn being stopped: the one asked for, or the retry that goes on with it. It reads canceled once its process tree has ended; a submitted turn at once."`
}

const (
	turnNotRunning = "this turn has ended, or it is not a turn of this service"
	noTurn         = "no such turn"
)

// POST /api/v0/turns/<id>/stop: a stop cancels the turn's job. A queued one
// ends at once; a running one's runner hears it on its next heartbeat and
// stops the turn's whole process tree.
func (a *API) stopTurn(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return
	}
	j, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, id)
	switch {
	case err == nil:
		// A turn that failed as its vendor could not be reached has ended, but
		// a continue may go on with its work: the stop then stops that one
		// (queue.CancelBy).
		//
		// While its job has not ended, a stop is recorded on the job, also
		// once the record shows its agent failed: the job's end then makes no
		// continue (queue.End). One the record shows completed or canceled
		// gets no continue, and a stop recorded on it could only change how
		// its job ends, so it is refused as ended.
		over := j.Ended != nil && j.Reason != queue.ReasonContinued
		if j.Ended == nil && started(j) {
			s := a.recordEnd(id)
			over = s != "" && s != store.TurnFailed
		}
		if over {
			writeError(w, http.StatusConflict, turnNotRunning)
			return
		}
		c, err := a.cfg.Queue.CancelBy(queue.DefaultTeam, j.ID, askedBy(r))
		switch {
		case a.writeKeyEnded(w, r, err):
			return
		case errors.Is(err, queue.ErrClaimed):
			writeError(w, http.StatusConflict, noteHeld)
			return
		case err != nil:
			a.internal(w)
			return
		}
		// It had ended, or ended before the stop reached it, and nothing goes
		// on with it.
		if c.ID == j.ID && c.Ended != nil && !c.CancelRequested {
			writeError(w, http.StatusConflict, turnNotRunning)
			return
		}
		writeJSON(w, http.StatusAccepted, Stopping{turnSession(c), c.Turn})
		return
	case !errors.Is(err, queue.ErrNotFound):
		a.internal(w)
		return
	}
	recs, err := a.cfg.Store.After(0, store.Filter{Turn: id}, 1)
	if err != nil {
		a.internal(w)
		return
	}
	if len(recs) == 0 {
		writeError(w, http.StatusNotFound, noTurn)
		return
	}
	writeError(w, http.StatusConflict, turnNotRunning)
}
