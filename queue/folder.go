package queue

// A folder a person typed: a folder job asks the runner of the machine named
// to check the path and register it, and its result is the folder's
// reference. Control has no folders of its own, in agentbus up as in
// agentbus server: the machine's runner owns them (package folders, on that
// machine) and control knows them from its report (Folders).
//
// One rule keeps the path off control's disk: it is never written. The job
// is stored without it; the path is held in memory, by job id, until Take
// hands it to that runner, or until FolderWait has passed and the sweep
// ends the job. A control plane that restarts has forgotten it, so the
// runner is handed no path and refuses the job.
//
// The request that typed the path does not wait for the runner: it answers
// 202 with the job (api/typedfolder.go, api/machineactions.go), and the job's result carries the
// reference, or the plain reason it was refused. A workspace asked for on a
// typed path rides the job (Spec.MakeWorkspace), and control's finisher
// makes it when the job succeeds (jobs.keepOutcomes).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// FolderWait bounds how long a folder job waits for its machine's runner to
// take it: a job still queued after it ends, and its path is forgotten.
const FolderWait = 15 * time.Second

// SetFolderLimit sets how long a folder, home or processes job waits for its
// machine's runner, judged by the queue's clock: the sweep ends a job still
// queued after it, and the API stops waiting for an answer then
// (FolderWaitOver). Zero is FolderWait, which control keeps. A test whose
// stack waits for what the test does sets it past the test's -timeout, so
// a loaded machine's slow runner is never a refusal (TestFolderHomeFiles,
// TestAskCaps, 2026-12-22).
func (q *Queue) SetFolderLimit(d time.Duration) { q.folderLimit.Store(int64(d)) }

// FolderLimit is how long a folder, home or processes job waits for its
// answer (SetFolderLimit).
func (q *Queue) FolderLimit() time.Duration {
	if d := time.Duration(q.folderLimit.Load()); d > 0 {
		return d
	}
	return FolderWait
}

// FolderWaitOver says whether job, a folder, home or processes job, has
// waited its limit (FolderLimit) by the queue's clock: the one the sweep
// ends it by, so the API and the sweep never judge the wait apart.
func (q *Queue) FolderWaitOver(job Job) bool {
	return !q.now().Before(job.Created.Add(q.FolderLimit()))
}

// MaxTyped bounds the paths one folder job checks: a workspace's folders.
const MaxTyped = 8

// FolderKeyPrefix is put before the idempotency key of the request that
// made a folder job, so a key the person also used for a turn names two
// jobs, not one. '/' is not allowed in a request's key.
const FolderKeyPrefix = "folder/"

// typedPaths is what control holds in memory of one folder job: the paths
// it checks, and when it was made.
type typedPaths struct {
	paths []string
	made  time.Time
}

// FolderRequest is one request that typed folders: the paths, the machine
// whose runner checks them, the request's idempotency key ("" for none),
// and the workspace to make of them once they are registered (nil to only
// register them).
type FolderRequest struct {
	Machine string
	Paths   []string
	Key     string
	// Make is the workspace.created to write once the job succeeds, as
	// JSON, with each typed folder's reference empty, in the order of
	// Paths; control fills them in and names the workspace by the job
	// (WorkspaceOfJob).
	Make json.RawMessage
	// Hash is the hash of the request that asked for Make (api's
	// sentHash). The key's request is matched by it in place of Make,
	// which holds what the request resolved to and can differ between a
	// request and its retry (an agent's mode changed in between).
	Hash string
	// Op is FolderList or FolderMake for a job that browses the machine's
	// folders (Spec.FolderOp); empty to check and register Paths. A list's
	// Paths is the folder to list ("~" for the home); a make's, the folder
	// to make it in and the new folder's name.
	Op string
	// By is who asked for the folder job, checked in the same transaction
	// as the job is created (live.go).
	By *By
}

// Folder jobs that browse a machine's folders (Spec.FolderOp).
const (
	FolderList = "list"
	FolderMake = "make"
)

// FolderKeep bounds how long control holds what a folder list or make
// answered, in memory, for GET /api/v0/machine-actions/{id} to read.
const FolderKeep = 10 * time.Minute

// FolderListing is what a folder list job answers: the folder listed, as
// a cleaned absolute path, its parent ("" at the root), the home of the user
// the machine's runner runs as, and the names of the folders inside it,
// sorted. More: there were more than MaxListed, and the rest are left out.
type FolderListing struct {
	Path    string   `json:"path"`
	Parent  string   `json:"parent"`
	Home    string   `json:"home"`
	Folders []string `json:"folders"`
	More    bool     `json:"more,omitempty"`
}

// MaxListed and MaxListedBytes bound the folder names one listing answers:
// at most MaxListed names, whose JSON strings take at most MaxListedBytes in
// all, so its finish fits the runner protocol's body (2 MiB) whatever the
// names hold.
const (
	MaxListed      = 5000
	MaxListedBytes = 1 << 20
)

// shownFolder is what control holds in memory of one folder list or make,
// or one processes job: what its runner answered, and when.
type shownFolder struct {
	listing   *FolderListing
	made      string
	processes *ProcessList
	at        time.Time
}

// splitShown takes a folder list's or make's answer, or a processes job's,
// out of f's result, so the path or command line it names is never
// written, and answers it (nil when f has none). It runs before f is
// hashed, so the runner's finish and control's later End of the same
// finish hash alike.
func splitShown(f *Finish) *shownFolder {
	if len(f.Result) == 0 {
		return nil
	}
	var res Result
	if err := json.Unmarshal(f.Result, &res); err != nil || (res.Listing == nil && res.Made == "" && res.Processes == nil) {
		return nil
	}
	s := &shownFolder{listing: res.Listing, made: res.Made, processes: res.Processes}
	res.Listing, res.Made, res.Processes = nil, "", nil
	b, err := json.Marshal(res)
	if err != nil {
		return nil
	}
	f.Result = b
	return s
}

// keepShown holds s, what folder job id answered, for FolderKeep. Accept and
// End call it inside the write that ends the job, before it commits, and
// only for a job's first finish: no reader sees the job ended before its
// answer is held, and a later finish of the attempt never replaces it. A
// write that does not commit leaves an answer no reader reads (the job has
// not ended), which goes after FolderKeep. It takes shownMu alone, never
// typedMu, which RegisterFolder holds across a write.
func (q *Queue) keepShown(id string, s *shownFolder) {
	if s == nil || id == "" {
		return
	}
	q.shownMu.Lock()
	defer q.shownMu.Unlock()
	if q.shown == nil {
		q.shown = map[string]shownFolder{}
	}
	s.at = q.now()
	q.shown[id] = *s
}

// FolderShown is what folder list or make job id answered: the listing, or
// the new folder's path. ok is false once control no longer holds it
// (FolderKeep passed, or control restarted).
func (q *Queue) FolderShown(id string) (listing *FolderListing, made string, ok bool) {
	q.shownMu.Lock()
	defer q.shownMu.Unlock()
	s, ok := q.shown[id]
	return s.listing, s.made, ok
}

// ErrTypedCount: a folder job checks 1 to MaxTyped paths.
var ErrTypedCount = errors.New("queue: a folder job checks 1 to 8 paths")

// RegisterFolder makes a folder job: the runner of the machine checks the
// folders at the request's paths and registers them. The paths are kept in
// memory only, until Take hands them out. created is false when the
// request's key already made a job, which is answered as it is; a key that
// made a job of other fields is ErrKeyConflict.
func (q *Queue) RegisterFolder(team string, r FolderRequest) (Job, bool, error) {
	if len(r.Paths) == 0 || len(r.Paths) > MaxTyped {
		return Job{}, false, ErrTypedCount
	}
	// Held while the job is made, so Take, which waits for this lock, never
	// hands the job out before its paths are here.
	q.typedMu.Lock()
	defer q.typedMu.Unlock()
	key := ""
	if r.Key != "" {
		key = FolderKeyPrefix + r.Key
	}
	// The paths are in the request's hash (Typed is never stored), so a retry
	// that types other folders under the same key is a conflict.
	spec := Spec{Machine: r.Machine, MakeWorkspace: r.Make, MakeHash: r.Hash, Typed: strings.Join(r.Paths, "\x00"), TypedMachine: r.Machine, FolderOp: r.Op}
	job, created, err := q.create(team, KindFolder, key, spec, Links{ApplyBy: r.By}, "", nil)
	if err != nil || !created {
		return job, created, err
	}
	if q.typed == nil {
		q.typed = map[string]typedPaths{}
	}
	q.typed[job.ID] = typedPaths{paths: append([]string(nil), r.Paths...), made: q.now()}
	return job, true, nil
}

// takeTyped is the paths of the folder job id, and forgets them: they go to
// the one runner that took it. nil when control no longer holds them.
func (q *Queue) takeTyped(id string) []string {
	q.typedMu.Lock()
	defer q.typedMu.Unlock()
	t, ok := q.typed[id]
	if !ok {
		return nil
	}
	delete(q.typed, id)
	return t.paths
}

// forgetTyped drops every path held longer than FolderWait (its job was
// ended by the sweep, endFoldersTx, or taken and lost), and every listing or
// make answer held longer than FolderKeep.
func (q *Queue) forgetTyped(now time.Time) {
	q.typedMu.Lock()
	for id, t := range q.typed {
		if now.Sub(t.made) > q.FolderLimit() {
			delete(q.typed, id)
		}
	}
	q.typedMu.Unlock()
	q.shownMu.Lock()
	defer q.shownMu.Unlock()
	for id, s := range q.shown {
		if now.Sub(s.at) > FolderKeep {
			delete(q.shown, id)
		}
	}
}

// WorkspaceOfJob is the id of the workspace folder job id makes, when its
// spec asks for one: ws_ and the job's own 16 hex digits, so a retry of the
// request names the same workspace before it is made.
func WorkspaceOfJob(id string) string {
	return "ws_" + strings.TrimPrefix(id, "job_")
}

// ForgetFolder drops the paths of the folder job id, and stops the job if it
// has not ended.
func (q *Queue) ForgetFolder(team, id string) error {
	q.typedMu.Lock()
	delete(q.typed, id)
	q.typedMu.Unlock()
	_, err := q.Cancel(team, id)
	return err
}

// AskHome makes a home job (KindHome): the runner of the machine lists
// which of the usual config files its home holds. The API waits for it up
// to FolderWait, reads it, and drops it (DropHome).
func (q *Queue) AskHome(team, machine string) (Job, error) {
	return q.AskHomeBy(team, machine, nil)
}

// AskHomeBy is AskHome asked by by: checked in the same transaction as the
// home job cleanup and insert, so a caller whose chain was revoked gets
// ErrTreeRevoked and changes nothing.
func (q *Queue) AskHomeBy(team, machine string, by *By) (Job, error) {
	// What an earlier ask left: a job its caller gave up on (cancelled)
	// that ended since. A job another caller is about to read was never
	// cancelled, and stays until that caller drops it.
	links := Links{ApplyBy: by}
	job, _, err := q.createAt(team, KindHome, "", Spec{Machine: machine}, links, "", nil, nil, func(tx *sql.Tx) error {
		return dropJobsTx(tx, team, KindHome, `cancel = ?`, 1)
	}, nil)
	return job, err
}

// DropHome removes the home job id once ended, with its attempts: what it
// listed is read once, and kept nowhere.
func (q *Queue) DropHome(team, id string) error {
	return q.dropJobs(team, KindHome, `id = ?`, id)
}

// endFoldersTx ends every folder, home or processes job still queued
// wait (FolderLimit) after it was made: its runner did not come for it in time, and
// a home or processes job's caller no longer waits.
func endFoldersTx(tx *sql.Tx, now time.Time, wait time.Duration) error {
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, cancel = 1, updated = ?, ended = ? WHERE kind IN (?, ?, ?) AND state = ? AND created <= ?`,
		Cancelled, nanos(now), nanos(now), KindFolder, KindHome, KindProcesses, Queued, nanos(now.Add(-wait))); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return nil
}

// Machines is every machine of the team whose runner was seen within
// RunnerFresh, sorted by id.
func (q *Queue) Machines(team string) ([]OnlineMachine, error) {
	rows, err := q.db.Query(`SELECT json_extract(caps, '$.machine') AS m, MIN(name) FROM runners WHERE team = ? AND seen >= ? AND removed IS NULL
		AND COALESCE(json_extract(caps, '$.role'), '') = '' AND COALESCE(json_extract(caps, '$.machine'), '') != '' GROUP BY m ORDER BY m`,
		team, nanos(q.now().Add(-RunnerFresh)))
	if err != nil {
		return nil, fmt.Errorf("queue: read runners: %w", err)
	}
	defer rows.Close()
	var out []OnlineMachine
	for rows.Next() {
		var m OnlineMachine
		if err := rows.Scan(&m.ID, &m.Name); err != nil {
			return nil, fmt.Errorf("queue: read runners: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// OnlineMachine is a machine online now: its id, and the name its runner
// enrolled with (the first by name, where two runners share a machine).
type OnlineMachine struct{ ID, Name string }
