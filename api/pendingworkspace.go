package api

// A workspace that exists but is not ready. POST /api/v0/workspaces on a
// typed folder answers 202 with the folder check and names the workspace it
// will make (FolderCheckResult.Workspace); the record holds that workspace only
// once the folder's machine has registered the folder. A caller that opens a
// session there at once, and starts its turn, is not told "no such
// workspace": the session is accepted, and its turns are queued to wait for
// the check (queue/awaits.go). They run once the workspace is made, or end
// failed with the check's own reason. Only the check's job, on control,
// says what the workspace will be: its machine and mode ride the job
// (queue.Spec.MakeWorkspace).

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// pendingWorkspace is the workspace ws as its folder check will make it,
// when the record does not hold ws yet and a check of this queue names it:
// its id, machine and mode, and no folders. check is that check's job id,
// and refused why the check ended without making it ("" while it runs, or
// once it made the workspace, which the record then holds: ready). found is
// false when no check names ws.
func (a *API) pendingWorkspace(ws ids.WorkspaceID) (p store.Workspace, check, refused string, ready, found bool, err error) {
	if a.cfg.Queue == nil || !strings.HasPrefix(string(ws), "ws_") {
		return p, "", "", false, false, nil
	}
	check = "job_" + strings.TrimPrefix(string(ws), "ws_")
	j, err := a.cfg.Queue.Get(queue.DefaultTeam, check)
	switch {
	case errors.Is(err, queue.ErrNotFound):
		return p, "", "", false, false, nil
	case err != nil:
		return p, "", "", false, false, err
	case j.Kind != queue.KindFolder || len(j.Spec.MakeWorkspace) == 0 || queue.WorkspaceOfJob(j.ID) != string(ws):
		return p, "", "", false, false, nil
	}
	var made event.Event
	if err := json.Unmarshal(j.Spec.MakeWorkspace, &made); err != nil {
		return p, "", "", false, false, err
	}
	// One that says nothing is a copy, which takes no turn: never the folder.
	mode := store.ModeCopy
	if made.Sandbox != nil && !*made.Sandbox {
		mode = store.ModeDirect
	}
	p = store.Workspace{ID: string(ws), Machine: j.Spec.Machine, Mode: mode}
	if j.Ended != nil {
		// Ended since the record was read: made, or refused.
		if _, ok, err := a.cfg.Store.Workspace(ws); err != nil || ok {
			return p, check, "", ok, true, err
		}
		_, refused = folderCheckOutcome(j)
		if refused == "" {
			refused = queue.AwaitsGone
		}
	}
	return p, check, refused, false, true, nil
}

// workspaceOrPending is workspace ws as the record holds it, or, when it
// does not hold it yet, as its folder check will make it (pendingWorkspace):
// then check names the check its turns wait for, and refused why the check
// ended without making it. found is false when neither names ws.
func (a *API) workspaceOrPending(ws ids.WorkspaceID) (w store.Workspace, check, refused string, found bool, err error) {
	w, found, err = a.cfg.Store.Workspace(ws)
	if err != nil || found {
		return w, "", "", found, err
	}
	p, check, refused, ready, found, err := a.pendingWorkspace(ws)
	if err != nil || !found {
		return w, "", "", false, err
	}
	if ready {
		w, found, err = a.cfg.Store.Workspace(ws)
		return w, "", "", found, err
	}
	return p, check, refused, true, nil
}
