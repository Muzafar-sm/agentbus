package api

// A first turn with no folder (POST /api/v0/turns with agent and prompt alone).
// Its session has no workspace: its turns run in scratch, a folder its runner
// makes, on the runner that takes the first of them (queue/scratch.go).

import (
	"errors"
	"net/http"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// turnUnboxedRefused: a turn in a copy asked an agent that runs with no box to
// work in a session with no folder. A copy's promise is that the person's folder
// changes only by an apply, and a turn with no box can write it (queue/box.go).
const turnUnboxedRefused = "a turn that works in a copy cannot ask an agent that runs with no box (box: none) to work in a session with no folder: " +
	"with no box it could write past the copy. Ask an agent that runs in the box, or ask the person"

// The scratch a new session asks for (SessionRequest.Scratch, TurnRequest.Scratch).
const (
	// ScratchOwn: a new, empty scratch of its own.
	ScratchOwn = "own"
	// ScratchAsker: the asking turn's own scratch.
	ScratchAsker = "asker"
)

// Refusals of scratch. Fixed wording.
const (
	scratchBad           = "scratch must be own or asker"
	scratchBeside        = "scratch is for a new session that names no place: send scratch, or session, workspace, folder or folder_ref, not both"
	scratchNoAgent       = "scratch own needs agent: the session's agent runs in it"
	scratchNoAsker       = "scratch asker is the asking turn's scratch, and an API key has no asking turn: send scratch own, or leave scratch out"
	scratchAskerFolder   = "scratch asker is your turn's own scratch, and your turn works in a folder, not in a scratch: leave scratch out for an empty scratch of the new session's own, or name the folder (folder) for the agent to work on"
	scratchNoMachine     = "your turn's machine is not known yet, so a scratch of its own cannot be put on it: send the machine to open it on"
	scratchOtherMachine  = "a turn that works in no folder opens a scratch of its own only on its own machine: leave the machine out, or name your own"
	scratchNoSuchMachine = "no machine has that id; GET /api/v0/runners lists them"
)

// scratchPlace is where a session with no folder works, as a workspace the
// checks of a session's place read: its id is the owner's, the session whose
// scratch it is, and it has no mode, since it is no folder of the person's: its
// turns put work only in their own line (queue.InFolder). Its machine is the one its owner's session.created
// names, "" when that left it to its first turn's runner, and own says that
// session.created was asked for with scratch own. It is never stored, and no
// route shows it.
func scratchPlace(owner ids.SessionID, machine string, own bool) store.Workspace {
	return store.Workspace{ID: string(owner), Machine: machine, ScratchOwn: own}
}

// askScratch is the scratch of an ask by c that names no place and no scratch:
// own, a scratch of the new session's own, for a turn that works in a folder or
// in a scratch. "" is the place as before, for a command, which runs where its
// caller works, a step of an automation, whose run opens its sessions as before,
// and an API key, which gets a scratch of its own already. false once it has
// answered why not. With own comes where the asking turn works, for the request's
// hash: a default adds nothing to it.
func (a *API) askScratch(w http.ResponseWriter, c *caller, agent ids.AgentID) (scratch string, home ids.WorkspaceID, ok bool) {
	l, asked := c.limits.(agentLimits)
	if !asked || c.step != nil || agent == "" || agents.IsCommand(string(agent)) {
		return "", "", true
	}
	if home, ok = l.home(a, w); !ok {
		return "", "", false
	}
	return ScratchOwn, home, true
}

// askerHasScratch says ws, the asking turn's place ("" for none), is a scratch,
// as scratch asker needs, and has answered why not when it is not.
func (a *API) askerHasScratch(w http.ResponseWriter, ws ids.WorkspaceID) bool {
	if ws == "" {
		writeError(w, http.StatusBadRequest, scratchNoAsker)
		return false
	}
	_, ok, err := a.cfg.Store.ScratchAt(ws)
	switch {
	case err != nil:
		a.internal(w)
	case !ok:
		writeError(w, http.StatusConflict, scratchAskerFolder)
	}
	return err == nil && ok
}

// scratchMachine is the machine a scratch own that c asks for is on from the
// start: named when sent, else the asking turn's (queue.TurnMachine), so a path
// the asker names means the same thing there. An API key that names none gets ""
// (its first turn's runner decides, as without scratch). A turn with no
// folder names only its own machine: the scratch gives it no machine it could not
// reach before. false once it has answered why not.
func (a *API) scratchMachine(w http.ResponseWriter, c *caller, named string) (string, bool) {
	l, asked := c.limits.(agentLimits)
	if !asked && named == "" {
		return "", true
	}
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return "", false
	}
	own := ""
	if asked {
		m, ok, err := a.cfg.Queue.TurnMachine(queue.DefaultTeam, l.g.Turn)
		if err != nil {
			a.internal(w)
			return "", false
		}
		if ok {
			own = m
		}
	}
	if named == "" {
		if own == "" {
			writeError(w, http.StatusConflict, scratchNoMachine)
			return "", false
		}
		return own, true
	}
	if asked && !l.g.InFolder && named != own {
		writeError(w, http.StatusForbidden, scratchOtherMachine)
		return "", false
	}
	switch _, err := a.cfg.Queue.Machine(queue.DefaultTeam, named); {
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusBadRequest, scratchNoSuchMachine)
		return "", false
	case err != nil:
		a.internal(w)
		return "", false
	}
	return named, true
}

// place is workspaceOrPending for every place a session's turns run in: a
// workspace, one still being made, or a scratch. scratch is the session whose
// scratch it is, "" for a workspace.
func (a *API) place(ws ids.WorkspaceID) (w store.Workspace, scratch ids.SessionID, check, refused string, found bool, err error) {
	w, check, refused, found, err = a.workspaceOrPending(ws)
	if err != nil || found {
		return w, "", check, refused, found, err
	}
	owner, ok, err := a.cfg.Store.ScratchAt(ws)
	if err != nil || !ok {
		return w, "", "", "", false, err
	}
	machine, own, err := a.cfg.Store.ScratchMade(owner)
	if err != nil {
		return w, "", "", "", false, err
	}
	return scratchPlace(owner, machine, own), owner, "", "", true, nil
}

// placeOn puts a turn job of spec in the place w: its workspace, or the scratch
// of owner when owner is set. A scratch whose machine was named as it was made
// names it on each of its jobs, as a workspace's folders do: only that machine
// takes them (queue, machineTake).
func placeOn(spec *queue.Spec, w store.Workspace, owner ids.SessionID) {
	spec.Workspace = ids.WorkspaceID(w.ID)
	if owner != "" {
		spec.Scratch, spec.Machine, spec.ScratchOwn = owner, w.Machine, w.ScratchOwn
		return
	}
	spec.FolderRef, spec.Machine, spec.Isolate = w.FolderRef, w.Machine, w.Mode == store.ModeCopy
}

// mayAskUnboxed holds a turn token's turn into scratch to the promise of the
// copy it was asked from, however far up (turnUnboxedRefused), and has answered
// 403 when it says no. A scratch asked for from a copy is held too, or its boxed
// agent could ask the one with no box in its place. A turn AgentBus queues itself
// is held where its agent is read (sessionAgentOf in cmd/agentbus).
func (a *API) mayAskUnboxed(w http.ResponseWriter, c *caller, scratch ids.SessionID, ag agents.Agent) bool {
	l, ok := c.limits.(agentLimits)
	if !ok || scratch == "" || ag.Box != policy.BoxNone {
		return true
	}
	from, err := a.cfg.Store.UnderCopy(l.g.Session)
	switch {
	case err != nil:
		a.internal(w)
		return false
	case from:
		writeError(w, http.StatusForbidden, turnUnboxedRefused)
		return false
	}
	return true
}
