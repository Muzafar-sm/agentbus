package api

// What a request's key made.

import (
	"net/http"

	"github.com/staysup/agentbus/event"
)

// workspaceByKey answers a retry of POST /api/v0/workspaces whose key already
// made a workspace: 201 with it, or 409 when the key made it of other
// fields. done is false when the key made none (or there is no key).
func (a *API) workspaceByKey(w http.ResponseWriter, key, hash string) (done bool) {
	if key == "" {
		return false
	}
	id, hitHash, found, err := a.cfg.Store.CreatedByKey(event.WorkspaceCreated, "$.workspace", key)
	switch {
	case err != nil:
		a.internal(w)
		return true
	case !found:
		return false
	case hitHash != hash:
		writeError(w, http.StatusConflict, workspaceConflict)
		return true
	}
	a.replyWorkspace(w, id)
	return true
}
