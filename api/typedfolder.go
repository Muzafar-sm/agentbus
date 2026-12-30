package api

// A folder a person typed, on the machine they chose. Control never reads a
// folder, and keeps no list of folders: the machine's runner owns them
// (folders.json stays on that machine), and control knows them from its
// report (GET /api/v0/folders). So a typed path becomes a folder job to
// that machine (queue.KindFolder), in agentbus up as in agentbus server, and
// the request answers 202 at once with the job, which nobody waits on
// inside the request. Its runner expands ~, checks the folder, registers it
// and reports it; the job's result carries the reference, or the plain
// reason it was refused (GET /api/v0/machine-actions/{id}, kind
// folder.check). A workspace asked
// for on a typed path is made by control's finisher when the job succeeds,
// as one queued step after it (jobs.keepOutcomes).

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// Fixed wording of a folder check that did not get its answer.
const (
	checkSlow   = "the machine's runner did not take the folder check within 15 seconds; check that it runs, and send it again"
	checkFailed = "the machine's runner could not check the folder; send it again"
	checkKey    = "idempotency_key already checked other folders, or on another machine; send a new key"
)

// typedMachine is the machine whose runner checks a typed folder: the one
// named, when it is online; else the only one online. status and msg say why
// not, when msg is not empty. The same rule in agentbus up and server:
// control has no machine of its own.
func (a *API) typedMachine(machine string) (string, int, string) {
	if machine != "" {
		if !queue.ConnectorShape.MatchString(machine) {
			return "", http.StatusBadRequest, "machine must be con_ and 16 hex digits: a machine's id, from GET /api/v0/runners"
		}
		seen, err := a.cfg.Queue.MachineSeen(queue.DefaultTeam, machine)
		if err != nil {
			return "", http.StatusInternalServerError, "internal"
		}
		if !seen {
			return "", http.StatusServiceUnavailable, "machine " + machine + " is offline; start agentbus runner there, or name another"
		}
		return machine, 0, ""
	}
	all, err := a.cfg.Queue.Machines(queue.DefaultTeam)
	if err != nil {
		return "", http.StatusInternalServerError, "internal"
	}
	switch len(all) {
	case 0:
		return "", http.StatusServiceUnavailable, "no machine is online, so the folder cannot be reached; start agentbus runner on the folder's machine"
	case 1:
		return all[0].ID, 0, ""
	}
	return "", http.StatusBadRequest, severalOnline(all)
}

// severalOnline is the refusal of a typed folder with no machine while more
// than one is online: it names each, so the person can pick one.
func severalOnline(all []queue.OnlineMachine) string {
	names := make([]string, len(all))
	for i, m := range all {
		names[i] = m.Name + " (" + m.ID + ")"
	}
	return strconv.Itoa(len(all)) + " machines are online: " + strings.Join(names, ", ") +
		"; pass machine to say which one holds the folder"
}

// checkFolders queues the folder job of req and answers it, having written
// the refusal when ok is false. A retry under the same key gets the job the
// key first made.
func (a *API) checkFolders(w http.ResponseWriter, r *http.Request, req queue.FolderRequest) (queue.Job, bool) {
	req.By = askedBy(r)
	job, _, err := a.cfg.Queue.RegisterFolder(queue.DefaultTeam, req)
	switch {
	case a.writeKeyEnded(w, r, err):
		return job, false
	case errors.Is(err, queue.ErrFull):
		writeError(w, http.StatusTooManyRequests, "too many jobs are waiting; wait for some to end and retry")
		return job, false
	case errors.Is(err, queue.ErrKeyConflict):
		writeError(w, http.StatusConflict, checkKey)
		return job, false
	case err != nil:
		a.internal(w)
		return job, false
	}
	// Read back: a retry's job may have ended already.
	if job, err = a.cfg.Queue.Get(queue.DefaultTeam, job.ID); err != nil {
		a.internal(w)
		return job, false
	}
	return job, true
}

// typedRefused writes a typed folder's refusal, as typedMachine said it.
func (a *API) typedRefused(w http.ResponseWriter, status int, msg string) {
	if status == http.StatusInternalServerError {
		a.internal(w)
		return
	}
	writeError(w, status, msg)
}

// typedWorkspace answers POST /api/v0/workspaces for a body that types a
// folder: its check is queued with the workspace.created to write once it
// succeeds (made, with the folder's reference empty), and the request answers 202 with the check. A
// retry with the same key gets the workspace once it is made, or the
// check's refusal.
//
// sentHash, set for a request that names an agent (agentKeyFirst), is what
// the check's key is matched by in place of the workspace it makes; a
// request with no agent is matched by that workspace.
func (a *API) typedWorkspace(w http.ResponseWriter, r *http.Request, machine, path, key, hash, sentHash string, made event.Event) {
	if done := a.workspaceByKey(w, key, hash); done {
		return
	}
	machine, status, msg := a.typedMachine(machine)
	if msg != "" {
		a.typedRefused(w, status, msg)
		return
	}
	made.IdempotencyKey, made.RequestHash = key, hash
	mb, err := json.Marshal(made)
	if err != nil {
		a.internal(w)
		return
	}
	job, ok := a.checkFolders(w, r, queue.FolderRequest{Machine: machine, Paths: []string{path}, Key: key, Make: mb, Hash: sentHash})
	if !ok {
		return
	}
	a.answerCheck(w, job, key)
}

// answerCheck answers POST /api/v0/workspaces with the folder check job
// that makes its workspace: the workspace once made, the check's refusal,
// or the check, as a machine action, while it runs.
func (a *API) answerCheck(w http.ResponseWriter, job queue.Job, key string) {
	act, _ := a.machineActionOf(job)
	switch {
	case act.State == ActionRefused && key != "":
		// The key's check ended refused: a retry gets the same answer.
		writeError(w, http.StatusBadRequest, act.Refused)
	case act.State == ActionDone && key != "":
		// Made by the finisher since the record was read above.
		a.replyWorkspace(w, queue.WorkspaceOfJob(job.ID))
	default:
		writeJSON(w, http.StatusAccepted, act)
	}
}

// replyWorkspace writes the workspace id as POST /api/v0/workspaces answers
// it: 201 with the workspace.
func (a *API) replyWorkspace(w http.ResponseWriter, id string) {
	out, ok, err := a.cfg.Store.Workspace(ids.WorkspaceID(id))
	if err != nil || !ok {
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusCreated, out)
}
