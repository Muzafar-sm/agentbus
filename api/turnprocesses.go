package api

// A turn's processes: GET /api/v0/turns/{id}/processes. Control never reads
// a machine: the runner of the machine that ran the turn answers a
// processes job (queue.KindProcesses) from what its process sweep reads,
// the processes that carry the turn's tag (proctag). It follows the home
// files route (homefiles.go): the request waits for the job up to
// queue.FolderWait, reads it once, and the job is removed. The command
// lines it names stay in control's memory only, never on its disk.

import (
	"errors"
	"net/http"

	"github.com/staysup/agentbus/queue"
)

// TurnProcesses is the answer to GET /api/v0/turns/{id}/processes.
type TurnProcesses struct {
	Turn      string              `json:"turn" doc:"The turn's id, as asked."`
	Machine   string              `json:"machine,omitempty" doc:"The machine whose runner read the processes: the one that ran the turn (con_ and 16 hex digits). Absent when no runner has taken the turn."`
	Ended     bool                `json:"ended" doc:"The turn had ended before its machine was read, so every process listed outlived it: its end, or the runner's sweep a minute later at most, stops it, and one listed again then is one the sweep could not stop. false: the turn was running, or waiting to start, when it was asked."`
	Processes []queue.TurnProcess `json:"processes" doc:"Each process running on the machine that carries the turn's tag, oldest first: the turn's agent and every process it started, detached ones too. Every one listed is running as it is read; one that ended, or that the turn's end or the sweep stopped, is not listed. Empty when none runs."`
	More      bool                `json:"more,omitempty" doc:"More processes carry the tag than one answer holds (1000, or 1 MiB of command lines); processes has the oldest."`
}

// Answers of the processes route, in fixed wording.
const (
	procsOffline = "the machine that ran this turn is offline, so its processes cannot be read; ask again once its runner is back"
	procsSlow    = "the machine that ran this turn did not answer within 15 seconds; ask again"
	procsFailed  = "the machine that ran this turn could not list its processes"
)

// GET /api/v0/turns/<id>/processes.
func (a *API) turnProcesses(w http.ResponseWriter, r *http.Request, id string) {
	if !noBody(w, r) {
		return
	}
	_, j, ok := a.findTurn(w, r, id)
	if !ok {
		return
	}
	out := TurnProcesses{Turn: id, Processes: []queue.TurnProcess{}, Ended: true}
	if j == nil || a.cfg.Queue == nil {
		// A turn this service did not run: it started nothing here.
		writeJSON(w, http.StatusOK, out)
		return
	}
	// Read before the machine is asked, so ended true says every process
	// listed was read after the turn's end.
	out.Ended = j.Ended != nil
	machine, taken, err := a.cfg.Queue.TurnMachine(queue.DefaultTeam, id)
	if err != nil {
		a.internal(w)
		return
	}
	if !taken {
		// No runner took it: it started nothing.
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.Machine = machine
	seen, err := a.cfg.Queue.MachineSeen(queue.DefaultTeam, machine)
	if err != nil {
		a.internal(w)
		return
	}
	if !seen {
		writeError(w, http.StatusServiceUnavailable, procsOffline)
		return
	}
	job, err := a.cfg.Queue.AskProcessesBy(queue.DefaultTeam, machine, id, callerOf(r).actor())
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrFull):
		writeError(w, http.StatusTooManyRequests, "too many jobs are waiting; wait for some to end and retry")
		return
	case err != nil:
		a.internal(w)
		return
	}
	// The job goes once read, or once it ends unread.
	defer func() {
		_, _ = a.cfg.Queue.Cancel(queue.DefaultTeam, job.ID)
		_ = a.cfg.Queue.DropProcesses(queue.DefaultTeam, job.ID)
	}()
	// The home job's wait: up to the queue's folder limit, or until the caller goes.
	done, err := a.awaitHome(r, job)
	if err != nil || done.Ended == nil {
		switch {
		case r.Context().Err() != nil:
			// The caller went away; there is nothing to answer.
		case err != nil:
			a.internal(w)
		default:
			writeError(w, http.StatusGatewayTimeout, procsSlow)
		}
		return
	}
	res, _ := queue.ReadResult(done.Result)
	list, held := a.cfg.Queue.ProcessesShown(job.ID)
	if done.State != queue.Finished || !held {
		if done.Reason == queue.ReasonRevoked {
			writeError(w, http.StatusUnauthorized, "a valid bearer token is required")
			return
		}
		msg := res.Refused
		if msg == "" {
			msg = procsFailed
		}
		writeError(w, http.StatusConflict, msg)
		return
	}
	if list.Processes != nil {
		out.Processes = list.Processes
	}
	out.More = list.More
	writeJSON(w, http.StatusOK, out)
}
