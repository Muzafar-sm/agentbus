package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// folderSession posts a session made from a folder and answers its reply.
func folderSession(t *testing.T, e *env, body string) (int, CreateSessionResponse, string) {
	t.Helper()
	resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(body)))
	var sc CreateSessionResponse
	_ = json.Unmarshal([]byte(raw), &sc)
	return resp.StatusCode, sc, raw
}

// workspaceOf reads a workspace from the record.
func workspaceRecord(t *testing.T, e *env, id string) store.Workspace {
	t.Helper()
	ws, found, err := e.store.Workspace(ids.WorkspaceID(id))
	if err != nil || !found {
		t.Fatalf("workspace %s: found %v, %v", id, found, err)
	}
	return ws
}

// A person who starts a session picks the agent and the folder only:
// AgentBus picks the workspace from the agent's mode.
func TestSessionFromFolderTakesAgentsMode(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	direct := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Direct","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	ref, machine := e.folderRef(t, t.TempDir())
	of := func(agent ids.AgentID) string {
		return fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":%q}`, agent, ref, machine)
	}

	t.Run("an agent saved in Copy mode is refused, and nothing is made", func(t *testing.T) {
		// Copy is retired (0.7.7): no new copy, and the agent is not made
		// direct for it. Sent twice, it is refused twice.
		sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
		for range 2 {
			code, _, raw := folderSession(t, e, of(copier.ID))
			if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Copier"))) {
				t.Fatalf("%d %s, want 410 with the Copy agent's words", code, raw)
			}
		}
		if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
			t.Fatalf("a refused session recorded %d sessions and %d workspaces, was %d and %d", s, w, sessions, workspaces)
		}
		if got, _ := e.api.cfg.Agents.Get(copier.ID); got.Mode != store.ModeCopy {
			t.Fatalf("the agent's mode after the refusal: %q, want copy", got.Mode)
		}
	})

	t.Run("a direct agent gets the folder's workspace", func(t *testing.T) {
		// None yet: one is made, of the folder as it is.
		code, first, raw := folderSession(t, e, of(direct.ID))
		if code != http.StatusCreated {
			t.Fatalf("%d %s", code, raw)
		}
		ws := workspaceRecord(t, e, first.Workspace)
		if ws.Mode != store.ModeDirect || ws.FolderRef != ref || ws.Machine != machine {
			t.Fatalf("workspace %+v, want the folder itself", ws)
		}
		// The next direct session shares it.
		_, second, raw := folderSession(t, e, of(direct.ID))
		if second.Workspace != first.Workspace || second.Session == first.Session {
			t.Fatalf("a second direct session: %s, want workspace %s", raw, first.Workspace)
		}
	})

	t.Run("a direct agent gets the oldest direct workspace already there", func(t *testing.T) {
		ref2, machine2 := e.folderRef(t, t.TempDir())
		older := e.makeWorkspace(t, ref2, machine2, false)
		e.makeWorkspace(t, ref2, machine2, false)
		_, sc, raw := folderSession(t, e, fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, direct.ID, ref2))
		if sc.Workspace != older {
			t.Fatalf("a direct session of a folder with direct workspaces: %s, want the oldest %s", raw, older)
		}
	})
}

// A caller that names a workspace keeps today's path: one that gives the
// agent more room than its mode is refused, and nothing is
// recorded, neither a session nor a workspace.
func TestSessionNamingWiderWorkspaceRefused(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	ref, machine := e.folderRef(t, t.TempDir())
	wider := e.makeWorkspace(t, ref, machine, false) // the folder as it is
	sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
	code, _, raw := folderSession(t, e, fmt.Sprintf(`{"workspace":%q,"agent":%q}`, wider, copier.ID))
	if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Copier"))) {
		t.Fatalf("a copy agent's session in a direct workspace: %d %s, want 410", code, raw)
	}
	if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
		t.Fatalf("a refused session recorded %d sessions and %d workspaces, was %d and %d", s, w, sessions, workspaces)
	}
	// Both a workspace and a folder is no request AgentBus can read.
	if code, _, raw := folderSession(t, e, fmt.Sprintf(`{"workspace":%q,"agent":%q,"folder_ref":%q}`, wider, copier.ID, ref)); code != http.StatusBadRequest {
		t.Fatalf("workspace and folder_ref: %d %s, want 400", code, raw)
	}
	if code, _, raw := folderSession(t, e, fmt.Sprintf(`{"folder_ref":%q}`, ref)); code != http.StatusBadRequest {
		t.Fatalf("a folder with no agent: %d %s, want 400", code, raw)
	}
	if code, _, raw := folderSession(t, e, fmt.Sprintf(`{"agent":%q,"folder":"/tmp/x"}`, copier.ID)); code != http.StatusBadRequest || !strings.Contains(raw, "idempotency_key") {
		t.Fatalf("a typed folder with no key: %d %s, want 400", code, raw)
	}
}

// An agent saved in Copy mode asked for a session on a folder is refused
// before the key is used: sent with the same key and a direct agent, the request
// makes the session, one of it.
func TestSessionFromFolderRefusedLeavesItsKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	ref, machine := e.folderRef(t, t.TempDir())
	body := fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":%q,"idempotency_key":"k-1"}`, copier.ID, ref, machine)
	sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
	if code, _, raw := folderSession(t, e, body); code != http.StatusGone || !strings.Contains(raw, "Make a new agent from Packages") {
		t.Fatalf("a Copy agent on a folder: %d %s, want 410", code, raw)
	}
	if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
		t.Fatalf("the refusal recorded %d sessions and %d workspaces", s-sessions, w-workspaces)
	}
	lead := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct"}`)
	body = strings.Replace(body, string(copier.ID), string(lead.ID), 1)
	_, one, raw1 := folderSession(t, e, body)
	_, two, raw2 := folderSession(t, e, body)
	if one.Session == "" || one != two {
		t.Fatalf("the same key twice, on a direct agent: %s and %s, want one answer", raw1, raw2)
	}
	if s := countKindAPI(t, e, event.SessionCreated); s != sessions+1 {
		t.Fatalf("the key made %d sessions, want one", s-sessions)
	}
	if ws := workspaceRecord(t, e, one.Workspace); ws.Mode != store.ModeDirect {
		t.Fatalf("its workspace %+v, want the folder itself", ws)
	}
	// The same key with another agent is another request.
	other := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Other","harness":"claude","access":"subscription","mode":"direct"}`)
	if code, _, raw := folderSession(t, e, fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":%q,"idempotency_key":"k-1"}`, other.ID, ref, machine)); code != http.StatusConflict {
		t.Fatalf("the key with another agent: %d %s, want 409", code, raw)
	}
}

// A session's body may leave workspace out: sent with agent and folder_ref,
// AgentBus picks the workspace from the agent's mode, as the field's own
// description says. The document required it, so a client generated from the
// document could not start a session that way. The body here is one the
// service answers 201.
func TestOpenAPISessionBodyLeavesWorkspaceOut(t *testing.T) {
	body := loadSpec(t).Components.Schemas["SessionRequest"].Value
	if slices.Contains(body.Required, "workspace") {
		t.Errorf("SessionRequest requires %v; the description of workspace says to leave it out and send agent with folder or folder_ref", body.Required)
	}
	e := newJobsEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	sent := fmt.Sprintf(`{"agent":"claude","folder_ref":%q,"machine":%q}`, ref, machine)
	if code, _, raw := folderSession(t, e, sent); code != http.StatusCreated {
		t.Fatalf("the service: %d %s, want 201", code, raw)
	}
	for _, in := range []string{sent, `{"workspace":"ws_0123456789abcdef"}`} {
		var v any
		if err := json.Unmarshal([]byte(in), &v); err != nil {
			t.Fatal(err)
		}
		if err := body.VisitJSON(v, openapi3.EnableJSONSchema2020()); err != nil {
			t.Errorf("the document refuses %s: %v", in, err)
		}
	}
}
