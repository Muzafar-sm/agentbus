package jobs

// A job's outcomes in control's record (from 0.5): jobs.db holds what is
// needed to run work, events.db holds each outcome once. When a runner
// sends a job's finish, control saves it (queue.Accept); its one finisher
// then puts what the job did into the record, as an event (files.removed,
// folder.registered), and then ends the job
// keeping only that event's id (queue.Result's *Event pointers): the
// record first, the finish second, so "finished" means "its outcome is in
// the record" (keepOutcomes). Readers read the outcome from the record by
// that id; a job from before 0.5 has no pointer and keeps its outcome in
// its result, which is read as it is. Nothing older is moved or rewritten.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/workspace"
)

// EventBy is who asked, as the record names it: the person (with the
// API key they asked with) or an agent's turn. Never a key's value.
func EventBy(b *queue.By) *event.By {
	if b == nil {
		return nil
	}
	return &event.By{Kind: b.Kind, Session: b.Session, Turn: b.Turn, Agent: b.Agent, KeyID: b.KeyID, KeyName: b.KeyName, SignIn: b.SignIn}
}

func removedID(j queue.Job) string { return "evt_rm_" + j.ID }

// failedWhy is a failed removal's error when its job carried no refusal of its
// own: its machine stopped answering, or it was stopped. Fixed wording.
func failedWhy(j queue.Job, refused string) string {
	switch {
	case refused != "":
		return refused
	case j.Reason == queue.ReasonRunnerLost:
		return "its runner stopped answering while it ran, so it did not finish; send it again"
	case j.State == queue.Cancelled:
		return "it was stopped before it finished; send it again"
	}
	return "it did not finish; send it again"
}

// registeredID is the id of a folder's folder.registered, by its reference and
// machine rather than by the job, so the many folder jobs of one folder (one
// per workspace that types it) record it once.
func registeredID(ref, machine string) string {
	sum := sha256.Sum256([]byte(ref + "\x00" + machine))
	return "evt_fr_" + hex.EncodeToString(sum[:8])
}

// madeWorkspace is the workspace.created folder job j asked for
// (Spec.MakeWorkspace), with each typed folder's reference, in order, from
// refs, named by the job (queue.WorkspaceOfJob). refused says why it cannot
// be made: the registered folders name one folder twice, which only their
// machine could tell.
func madeWorkspace(e event.Event, refs []string, j queue.Job, now time.Time) (event.Event, string) {
	ws := queue.WorkspaceOfJob(j.ID)
	e.ID, e.Kind, e.Time, e.Workspace, e.Machine = "wc_"+ws, event.WorkspaceCreated, now, ws, j.Spec.Machine
	next, short := 0, false
	take := func() string {
		if next >= len(refs) {
			short = true // a typed folder with no reference: never recorded
			return ""
		}
		next++
		return refs[next-1]
	}
	if len(e.Folders) == 0 {
		if e.FolderRef == "" {
			e.FolderRef = take()
		}
	} else {
		e.Folders = append([]event.WorkspaceFolderEntry(nil), e.Folders...)
		seen := map[string]bool{}
		for i := range e.Folders {
			if e.Folders[i].FolderRef == "" {
				e.Folders[i].FolderRef = take()
			}
			if seen[e.Folders[i].FolderRef] {
				return e, "folders names the same folder twice"
			}
			seen[e.Folders[i].FolderRef] = true
		}
	}
	if short || next != len(refs) || (e.FolderRef == "" && len(e.Folders) == 0) {
		return e, "the machine's runner registered another number of folders than were typed; send it again"
	}
	return e, ""
}

// errOutcome: the job's outcome could not be written to the record. Its
// finish is saved (queue.Accept), so it is ended later.
var errOutcome = errors.New("jobs: the job's outcome could not be written")

// keepOutcomes writes what job j did, as finish f says, into the record,
// and answers the result the job keeps in its place: the same result with
// each outcome named by its event's id (nil when nothing moved), and, for a
// finished review, the verdict and findings it reads from the reviewer's
// reply in the record (nil for any other job). End stores the verdict.
//
// Only the finisher calls it (finisher.go), from a saved finish, and then
// ends the job: End's one jobs.db transaction is the commit point, so no
// job is finished before its outcome is in the record, and no reader ever
// sees a finished job without it. The events' ids are fixed by the job, so
// a write done twice stores each once: a stop or a failed write before End
// leaves an event and an unfinished job, and the finisher's next pass
// writes the same event (no change) and then ends the job. This is the one
// place a job's outcomes are written; every kind goes through it.
//
// j is the job before End, still running. j.Ended is not set yet, so the
// events take control's time now, a moment before End's.
func keepOutcomes(rec Recorder, j queue.Job, f queue.Finish) (kept json.RawMessage, err error) {
	now := time.Now().UTC()
	// B15: a review is a normal turn, so there is no verdict to read from the
	// reply here. Its findings are the reviewer's reply, delivered as a turn.
	j.State, j.Reason, j.Result, j.Ended = f.Status, f.Reason, f.Result, &now
	res, err := queue.ReadResult(j.Result)
	if err != nil {
		return nil, nil // not ours to read; End takes it as it is
	}
	moved := false
	switch j.Kind {
	case queue.KindRemove:
		e, ok := RemovedOf(j, res, now)
		if !ok || res.RemovedEvent != "" {
			break
		}
		if _, err := rec.AppendOnce(e); err != nil {
			return nil, err
		}
		res.Refused, res.Status, res.Removed, res.RemovedEvent, moved = "", 0, nil, e.ID, true
	case queue.KindFolder:
		// Folders a person typed were checked and registered on their
		// machine's runner. folder.registered records each becoming known to
		// control, keyed by its reference and machine (not the job), so
		// repeated registrations of the same folder store it once. Written
		// here, before End, it survives the request that typed the folder
		// going away. No path: it is kept off control's disk.
		// No guard on res.Workspace: it is control's to set, below, never
		// the runner's, and a runner that sent one would otherwise skip the
		// workspace its check promised (Codex review, 2026-12-03). Every
		// write here is AppendOnce by a fixed id, so a second pass over a
		// kept result writes nothing new.
		if j.State != queue.Finished {
			break
		}
		// Places, like Workspace, is control's: rebuilt on each pass.
		res.Workspace, res.Places = "", nil
		refs := res.FolderRefs
		if len(refs) == 0 && res.FolderRef != "" {
			refs = []string{res.FolderRef}
		}
		for _, ref := range refs {
			if !queue.FolderRefShape.MatchString(ref) {
				refs = nil
				break
			}
		}
		if len(refs) == 0 {
			break
		}
		for _, ref := range refs {
			e := event.Event{ID: registeredID(ref, j.Spec.Machine), Kind: event.FolderRegistered,
				Time: now, FolderRef: ref, Machine: j.Spec.Machine}
			if _, err := rec.AppendOnce(e); err != nil {
				return nil, err
			}
		}
		// The workspace the request asked for on them, as one step after the
		// check: made here, so it is in the record whether or not anyone
		// waits for it, and named by the job, so a retry of the request names
		// it before it is made.
		if len(j.Spec.MakeWorkspace) == 0 {
			break
		}
		var asked event.Event
		if err := json.Unmarshal(j.Spec.MakeWorkspace, &asked); err != nil {
			res.Refused, res.Status, moved = "the workspace asked for could not be read; send it again", 400, true
			break
		}
		e, refused := madeWorkspace(asked, refs, j, now)
		if refused != "" {
			res.Refused, res.Status, moved = refused, 400, true
			break
		}
		if _, err := rec.AppendOnce(e); err != nil {
			return nil, err
		}
		res.Workspace, moved = e.Workspace, true
		// A turn that waited for it gets its folders (queue/awaits.go).
		for _, f := range e.Folders {
			res.Places = append(res.Places, workspace.Place{Name: ids.FolderName(f.Name), Ref: f.FolderRef})
		}
	}
	if !moved {
		return nil, nil
	}
	return json.Marshal(res)
}

func endedAt(j queue.Job) time.Time {
	if j.Ended != nil {
		return j.Ended.UTC()
	}
	return time.Now().UTC()
}
