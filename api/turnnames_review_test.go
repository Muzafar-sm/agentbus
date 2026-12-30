package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// An agent's name passes the OpenAPI description, as the route takes it: a
// name with spaces and a middle dot is no id, and the request and the
// answer both match the spec.
func TestTurnAgentNameMatchesTheSpec(t *testing.T) {
	t.Parallel()
	doc := loadSpec(t)
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Claude Code · sonnet","harness":"claude","access":"subscription","mode":"direct"}`)
	e.folderRef(t, namedDir(t, "solo"))
	check(t, doc, e, "POST", "/api/v0/turns", `{"agent":"Claude Code · sonnet","folder":"solo","on":"`+e.fr.Machine()+`","prompt":"hi"}`, true, http.StatusAccepted)
}

// A keyed retry answers the turn the key started, even once its agent was
// removed: the session's key is looked up before the agent is read.
func TestTurnByFolderRetryAfterAgentRemoved(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	e.folderRef(t, namedDir(t, "solo"))
	body := fmt.Sprintf(`{"agent":%q,"folder":"solo","prompt":"hi","idempotency_key":"gone-1"}`, copier.ID)
	code, first, raw := postTurnBody(t, e, body)
	if code != http.StatusAccepted {
		t.Fatalf("first: %d %s", code, raw)
	}
	if resp, raw := do(t, e.req(t, "DELETE", "/api/v0/agents/"+string(copier.ID), nil)); resp.StatusCode >= 300 {
		t.Fatalf("remove the agent: %d %s", resp.StatusCode, raw)
	}
	code, again, raw := postTurnBody(t, e, body)
	if code != http.StatusAccepted || again.Turn != first.Turn || again.Session != first.Session || !again.Existing {
		t.Fatalf("a retry once the agent was removed: %d %s, want turn %s (existing)", code, raw, first.Turn)
	}
}

// folder_ref with no on: a reference no machine reports is 400 and one two
// machines report is 409, each naming on, a field this route has; never
// machine, which it has not.
func TestTurnFolderRefNeedsOn(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	const shared = "fld_00000000000000c1"
	otherMachine(t, e, "left", "con_00000000000000c1", queue.FolderInfo{Ref: shared, Name: "both"})
	otherMachine(t, e, "right", "con_00000000000000c2", queue.FolderInfo{Ref: shared, Name: "both"})

	code, _, raw := postTurnBody(t, e, `{"agent":"Copier","folder_ref":"fld_00000000000000ff","prompt":"hi"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, "no machine reports folder_ref fld_00000000000000ff") || strings.Contains(raw, "machine,") {
		t.Errorf("a reference no machine reports: %d %s", code, raw)
	}
	code, _, raw = postTurnBody(t, e, fmt.Sprintf(`{"agent":"Copier","folder_ref":%q,"prompt":"hi"}`, shared))
	if code != http.StatusConflict || !strings.Contains(raw, "con_00000000000000c1") || !strings.Contains(raw, "con_00000000000000c2") ||
		!strings.Contains(raw, "send on with the machine's name or id") {
		t.Errorf("a reference two machines report: %d %s, want 409 naming both and on", code, raw)
	}
	code, st, raw := postTurnBody(t, e, fmt.Sprintf(`{"agent":"Copier","folder_ref":%q,"on":"right","prompt":"hi"}`, shared))
	if code != http.StatusAccepted || turnJob(t, e, st.Turn).Spec.Machine != "con_00000000000000c2" {
		t.Errorf("with on: %d %s", code, raw)
	}
}

// on: a machine's id wins over another machine's name, as an agent's id
// wins over another agent's name.
func TestTurnOnMachineIDBeatsAName(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	here, m1 := e.folderRef(t, namedDir(t, "proj"))
	// Another machine whose name is this machine's id.
	otherMachine(t, e, m1, "con_00000000000000d2", queue.FolderInfo{Ref: "fld_00000000000000d2", Name: "proj"})
	code, st, raw := postTurnBody(t, e, fmt.Sprintf(`{"agent":"Copier","folder":"proj","on":%q,"prompt":"hi"}`, m1))
	if code != http.StatusAccepted {
		t.Fatalf("on an id another machine is named: %d %s", code, raw)
	}
	if j := turnJob(t, e, st.Turn); j.Spec.FolderRef != here || j.Spec.Machine != m1 {
		t.Fatalf("on %s: job on %s %s, want the machine of that id", m1, j.Spec.FolderRef, j.Spec.Machine)
	}
}

// Two machines of one name: folder_ref with on that name picks the one
// that reports the folder, and is 409 naming the folder and both machines
// when both do.
func TestTurnFolderRefOnTwinMachines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	const both, one = "fld_00000000000000e1", "fld_00000000000000e2"
	otherMachine(t, e, "twin", "con_00000000000000e1", queue.FolderInfo{Ref: both, Name: "a"}, queue.FolderInfo{Ref: one, Name: "b"})
	otherMachine(t, e, "twin", "con_00000000000000e2", queue.FolderInfo{Ref: both, Name: "a"})

	code, st, raw := postTurnBody(t, e, fmt.Sprintf(`{"agent":"Copier","folder_ref":%q,"on":"twin","prompt":"hi"}`, one))
	if code != http.StatusAccepted || turnJob(t, e, st.Turn).Spec.Machine != "con_00000000000000e1" {
		t.Errorf("a reference one of the twins reports: %d %s, want it on con_00000000000000e1", code, raw)
	}
	code, _, raw = postTurnBody(t, e, fmt.Sprintf(`{"agent":"Copier","folder_ref":%q,"on":"twin","prompt":"hi"}`, both))
	if code != http.StatusConflict || !strings.Contains(raw, both) || !strings.Contains(raw, "con_00000000000000e1") ||
		!strings.Contains(raw, "con_00000000000000e2") || !strings.Contains(raw, "send on with the machine's id") {
		t.Errorf("a reference both twins report: %d %s, want 409 naming it and both", code, raw)
	}
}

// Two folders of one name on one machine: on cannot tell them apart, so the
// 409 names both and asks for folder_ref, not on.
func TestTurnFolderNameTwiceOnOneMachine(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	first, m := e.folderRef(t, namedDir(t, "proj"))
	second, _ := e.folderRef(t, namedDir(t, "proj"))
	for _, on := range []string{"", m} {
		body := `{"agent":"Copier","folder":"proj","prompt":"hi"}`
		if on != "" {
			body = fmt.Sprintf(`{"agent":"Copier","folder":"proj","on":%q,"prompt":"hi"}`, on)
		}
		code, _, raw := postTurnBody(t, e, body)
		if code != http.StatusConflict || !strings.Contains(raw, first) || !strings.Contains(raw, second) ||
			!strings.Contains(raw, "send folder_ref") || strings.Contains(raw, "send on") {
			t.Errorf("on %q: %d %s, want 409 naming both, asking for folder_ref", on, code, raw)
		}
	}
}

// A folder its machine reports missing is never picked: alone it is 400
// saying it is missing, and beside a folder of its name on another machine
// that one is picked.
func TestTurnMissingFolder(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	otherMachine(t, e, "attic", "con_00000000000000f1",
		queue.FolderInfo{Ref: "fld_00000000000000f1", Name: "gone", Missing: true},
		queue.FolderInfo{Ref: "fld_00000000000000f2", Name: "kept", Missing: true})
	kept, m := e.folderRef(t, namedDir(t, "kept"))

	code, _, raw := postTurnBody(t, e, `{"agent":"Copier","folder":"gone","prompt":"hi"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, `the folder named \"gone\" is missing on its machine: fld_00000000000000f1`) {
		t.Errorf("a missing folder: %d %s", code, raw)
	}
	code, _, raw = postTurnBody(t, e, `{"agent":"Copier","folder_ref":"fld_00000000000000f1","prompt":"hi"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, "folder_ref fld_00000000000000f1 is missing on its machine") {
		t.Errorf("a missing folder by reference: %d %s", code, raw)
	}
	code, st, raw := postTurnBody(t, e, `{"agent":"Copier","folder":"kept","prompt":"hi"}`)
	if code != http.StatusAccepted {
		t.Fatalf("a name missing on one machine, there on another: %d %s", code, raw)
	}
	if j := turnJob(t, e, st.Turn); j.Spec.FolderRef != kept || j.Spec.Machine != m {
		t.Errorf("picked %s on %s, want %s on %s", j.Spec.FolderRef, j.Spec.Machine, kept, m)
	}
}

// An agent's id wins over another agent's name, and a removed agent's id
// stays that id, refused as removed, never another agent's name. The routes
// that take ids only keep their wording.
func TestTurnAgentIDBeatsAName(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	first := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"First","harness":"claude","access":"subscription","mode":"direct"}`)
	gone := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Gone","harness":"claude","access":"subscription","mode":"direct"}`)
	// Agents named after the other two's ids.
	saveAgent(t, e, "POST", "/api/v0/agents", fmt.Sprintf(`{"name":%q,"harness":"claude","access":"subscription","mode":"direct"}`, first.ID))
	saveAgent(t, e, "POST", "/api/v0/agents", fmt.Sprintf(`{"name":%q,"harness":"claude","access":"subscription","mode":"direct"}`, gone.ID))
	if resp, raw := do(t, e.req(t, "DELETE", "/api/v0/agents/"+string(gone.ID), nil)); resp.StatusCode >= 300 {
		t.Fatalf("remove: %d %s", resp.StatusCode, raw)
	}
	e.folderRef(t, namedDir(t, "solo"))

	code, st, raw := postTurnBody(t, e, fmt.Sprintf(`{"agent":%q,"folder":"solo","prompt":"hi"}`, first.ID))
	if code != http.StatusAccepted || turnJob(t, e, st.Turn).Spec.AgentID != first.ID {
		t.Errorf("an id another agent is named: %d %s, want agent %s", code, raw, first.ID)
	}
	code, _, raw = postTurnBody(t, e, fmt.Sprintf(`{"agent":%q,"folder":"solo","prompt":"hi"}`, gone.ID))
	if code != http.StatusForbidden || !strings.Contains(raw, "was removed") {
		t.Errorf("a removed id another agent is named: %d %s, want 403 removed", code, raw)
	}
	// POST /api/v0/sessions reads it the same way, in the same words.
	code, _, raw = folderSession(t, e, fmt.Sprintf(`{"agent":%q,"folder_ref":"fld_00000000000000aa"}`, gone.ID))
	if code < 400 || !strings.Contains(raw, "was removed") {
		t.Errorf("POST /api/v0/sessions with a removed id another agent is named: %d %s", code, raw)
	}
	code, _, raw = folderSession(t, e, `{"agent":"Nobody Here","folder_ref":"fld_00000000000000aa"}`)
	if code != http.StatusBadRequest || !strings.Contains(raw, "is not a saved agent's id or name; GET /api/v0/agents lists them") {
		t.Errorf("POST /api/v0/sessions with a name nobody has: %d %s", code, raw)
	}
}

// Turn tokens name folders within their reach only, as GET /api/v0/folders
// shows it to them: a Copy turn its own workspace's folders, a
// Direct turn every folder. A folder outside its reach is not found, and its
// reference is never named.
func TestTurnFolderNameHeldToTurnReach(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Copier","harness":"claude","access":"subscription","mode":"direct"}`)
	held, m := e.folderRef(t, namedDir(t, "held"))
	other, _ := e.folderRef(t, namedDir(t, "other"))
	copySess := e.makeSession(t, e.copyWorkspace(t, held, m))
	directSess := e.makeSession(t, e.makeWorkspace(t, held, m, false))
	grants["tok_copy"] = run.Grant{Session: copySess, Turn: "t_copy", Root: copySess}
	grants["tok_direct"] = run.Grant{Session: directSess, Turn: "t_direct", Root: directSess}

	for _, c := range []struct{ tok, agent, folder, ref string }{
		{"tok_direct", "Copier", "held", held},
		{"tok_direct", "Copier", "other", other},
	} {
		code, raw := callAs(t, e, c.tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":%q,"folder":%q,"prompt":"hi"}`, c.agent, c.folder))
		var st Started
		if code != http.StatusAccepted || decodeInto(raw, &st) != nil {
			t.Errorf("%s, folder %s: %d %s", c.tok, c.folder, code, raw)
			continue
		}
		if j := turnJob(t, e, st.Turn); j.Spec.FolderRef != c.ref {
			t.Errorf("%s, folder %s: job on %s, want %s", c.tok, c.folder, j.Spec.FolderRef, c.ref)
		}
	}
	for _, tok := range []string{"tok_copy"} {
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Copier","folder":"other","prompt":"hi"}`)
		if code != http.StatusBadRequest || !strings.Contains(raw, `no folder named \"other\"`) || strings.Contains(raw, other) {
			t.Errorf("%s, a folder outside its reach: %d %s, want 400 not found, its reference unnamed", tok, code, raw)
		}
	}
}

// A shell line by folder is refused with queue.CommandNoMode, nothing is queued,
// and it is not run in the folder itself.
func TestTurnShellByFolder(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	e.folderRef(t, namedDir(t, "solo"))
	before := leftNow(t, e)
	code, _, raw := postTurnBody(t, e, `{"agent":"shell","folder":"solo","prompt":"echo hi"}`)
	if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CommandNoMode)) {
		t.Fatalf("a shell line by folder: %d %s, want 410", code, raw)
	}
	if now := leftNow(t, e); now != before {
		t.Fatalf("the refusal left %+v from %+v", now, before)
	}
}

// decodeInto reads a JSON reply into v.
func decodeInto(raw string, v any) error { return json.Unmarshal([]byte(raw), v) }
