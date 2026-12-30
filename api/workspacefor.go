package api

// Two fields of POST /api/v0/workspaces that make a workspace for an agent,
// which start_agent's first step sends (apps.go, startAgentApp):
//
//   - folders_of: the same folder as another workspace (the caller's own
//     by default), by its reference. It only fills in folder_ref and machine, so
//     what the caller may make is decided as for any workspace
//     (workspaceAuthority).
//   - agent: the saved agent the workspace is for. Its mode is the workspace's.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// Refusals of folders_of and agent. Fixed wording.
const (
	foldersOfWithOthers = "send folders_of, or folder or folder_ref, not both"
	foldersOfNoOwn      = "folders_of needs workspace: only an agent's turn token may leave it out, for its own workspace"
	foldersOfBad        = "folders_of.workspace must be a workspace id (ws_ and 16 hex digits)"
	foldersOfMissing    = "folders_of names no workspace"
	foldersOfEmpty      = "folders_of names a workspace with no folder"
	foldersOfSeveral    = "folders_of names a workspace of several folders, and a workspace has one: name it by folder_ref"
	foldersOfMachine    = "machine must be the machine of the workspace named in folders_of, or left out"
)

// foldersOf fills body's folders and machine from the workspace its
// folders_of names, and has answered why not when it returns false.
func (a *API) foldersOf(w http.ResponseWriter, r *http.Request, body *WorkspaceRequest) bool {
	if body.Folder != "" || body.FolderRef != "" {
		writeError(w, http.StatusBadRequest, foldersOfWithOthers)
		return false
	}
	c := callerOf(r)
	src := ids.WorkspaceID(body.FoldersOf.Workspace)
	switch {
	case src == "" && (c.Turn == "" || c.Session == ""):
		writeError(w, http.StatusBadRequest, foldersOfNoOwn)
		return false
	case src == "":
		own, found, err := a.workspaceOf(c.Session)
		if err != nil {
			a.internal(w)
			return false
		}
		if !found {
			writeError(w, http.StatusForbidden, agentNoWorkspace)
			return false
		}
		src = own
	case !sessionID.MatchString(string(src)):
		writeError(w, http.StatusBadRequest, foldersOfBad)
		return false
	}
	// Its folders are read off it.
	if !a.decideWorkspace(w, c, "getWorkspace", src) {
		return false
	}
	ws, found, err := a.cfg.Store.Workspace(src)
	if err != nil {
		a.internal(w)
		return false
	}
	if !found {
		writeError(w, http.StatusNotFound, foldersOfMissing)
		return false
	}
	if body.Machine != "" && body.Machine != a.machineOf(ws) {
		writeError(w, http.StatusBadRequest, foldersOfMachine)
		return false
	}
	body.Machine = a.machineOf(ws)
	switch {
	case len(ws.Folders) > 1:
		writeError(w, http.StatusBadRequest, foldersOfSeveral)
		return false
	case ws.FolderRef != "":
		body.FolderRef = ws.FolderRef
	case ws.Folder != "":
		body.Folder = ws.Folder
	default:
		writeError(w, http.StatusBadRequest, foldersOfEmpty)
		return false
	}
	body.FoldersOf = nil
	return true
}

// agentMode sets body's mode from its agent's. It has answered why not when it
// returns false: a command has no mode, and an agent saved in Copy mode works on
// no folder.
func (a *API) agentMode(w http.ResponseWriter, body *WorkspaceRequest) bool {
	ag, err := a.resolveAgent(body.Agent)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if a.copyAgentRefused(w, ag) {
		return false
	}
	if ag.Mode != settings.ModeDirect {
		writeError(w, http.StatusConflict, "agent "+strconv.Quote(string(body.Agent))+" has a mode AgentBus does not know: make a new agent")
		return false
	}
	body.Mode = ag.Mode
	return true
}

// agentKeyFirst hashes a request that names an agent as sent (sentHash)
// and answers a keyed one from what its key made, before the agent is read:
// its mode can change between a request and its retry, and fills in the
// mode, the folder's check and the workspace to make. Every path that makes
// the workspace records sentHash, the folder check that makes one too, so
// the key has one identity wherever it is held: the record, or a folder
// check still running (queue.FolderRequest.Hash). It has
// answered when it returns true.
func (a *API) agentKeyFirst(w http.ResponseWriter, r *http.Request, body *WorkspaceRequest) bool {
	// The mode is kept as sent: with none, it is the agent's, read only after
	// the key.
	sent, err := json.Marshal(*body)
	if err != nil {
		a.internal(w)
		return true
	}
	body.sentHash = requestHash(withMaker([]string{"agent request", string(sent)}, callerOf(r).origin())...)
	key := body.IdempotencyKey
	if key == "" {
		return false
	}
	if a.workspaceByKey(w, key, body.sentHash) {
		return true
	}
	if a.cfg.Queue == nil {
		return false
	}
	// A key whose folder check is still running gets that check; a check of
	// another request, or one that makes no workspace, is a conflict.
	job, err := a.cfg.Queue.ByKey(queue.DefaultTeam, queue.FolderKeyPrefix+key)
	switch {
	case errors.Is(err, queue.ErrNotFound):
		return false
	case err != nil:
		a.internal(w)
		return true
	}
	if len(job.Spec.MakeWorkspace) == 0 || job.Spec.MakeHash != body.sentHash {
		writeError(w, http.StatusConflict, workspaceConflict)
		return true
	}
	a.answerCheck(w, job, key)
	return true
}

// hashOr is the request's hash: sentHash for a request that names an agent
// (agentKeyFirst), else computed, over its fields as resolved.
func (b WorkspaceRequest) hashOr(computed string) string {
	if b.sentHash != "" {
		return b.sentHash
	}
	return computed
}
