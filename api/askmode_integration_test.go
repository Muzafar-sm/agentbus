//go:build integration

package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// askModeEnv is an ask env with two saved agents: lead (direct) and worker
// (copy).
func askModeEnv(t *testing.T) (e *env, dir string, lead, worker SavedAgent) {
	t.Helper()
	e, dir = askEnv(t)
	withAgents(t, e)
	lead = saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	worker = saveCopyAgent(t, e, `{"name":"Worker","harness":"claude","access":"subscription","mode":"copy"}`)
	return e, dir, lead, worker
}

func askModeCall(id int, agent ids.AgentID) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":%q,"prompt":"quick"}}}`, id, agent)
}

func workspaceOf(t *testing.T, e *env, session string) store.Workspace {
	t.Helper()
	id, found, err := e.store.WorkspaceOf(ids.SessionID(session))
	if err != nil || !found {
		t.Fatalf("session %s has no workspace: %v", session, err)
	}
	w, found, err := e.store.Workspace(id)
	if err != nil || !found {
		t.Fatalf("workspace %s: %v %v", id, found, err)
	}
	return w
}

func jobMode(t *testing.T, e *env, turn string) (agent string, inFolder bool) {
	t.Helper()
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatal(err)
	}
	return j.Spec.AgentMode, queue.InFolder(j.Kind, j.Spec)
}

// A Direct turn asks a Copy agent and names no place. Its new session opens in
// a scratch of its own, on the asker's machine, as every ask from a folder does
// since the agents stopped using Copy: no workspace is made, and the asker's
// stays Direct. A retry of the same call finds the same session. A follow-up
// turn in that session runs in the same scratch. (0.6.15 to 0.7.7 made a new
// Copy workspace on the asker's folder for it; with the folder named it still
// gets a copy of the folder, by its mode.)
func TestDirectAskOfACopyAgentGetsAScratchOfItsOwn(t *testing.T) {
	t.Parallel()
	e, dir, lead, worker := askModeEnv(t)
	root := e.firstTurn(t, t.TempDir(), string(lead.ID), "root")
	tok := tokenOf(t, dir, "root")
	before := len(kindEvents(t, e, event.WorkspaceCreated))

	turn, session := callAskAgent(t, e, tok, askModeCall(1, worker.ID))
	if owner, ok, err := e.store.ScratchOf(ids.SessionID(session)); err != nil || !ok || string(owner) != session {
		t.Fatalf("the asked session's place: %q %v %v, want a scratch of its own", owner, ok, err)
	}
	if again := workspaceOf(t, e, root.Session); again.Mode != store.ModeDirect {
		t.Fatalf("the asker's workspace became %q", again.Mode)
	}
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatal(err)
	}
	if string(j.Spec.Scratch) != session || j.Spec.Machine == "" || j.Spec.AgentMode != settings.ModeCopy {
		t.Fatalf("the asked turn: %+v, want a copy agent in a scratch of its own on the asker's machine", j.Spec)
	}
	if t2, s2 := callAskAgent(t, e, tok, askModeCall(1, worker.ID)); t2 != turn || s2 != session {
		t.Fatalf("a retry made %s in %s, want %s in %s", t2, s2, turn, session)
	}
	if n := len(kindEvents(t, e, event.WorkspaceCreated)); n != before {
		t.Fatalf("%d workspaces made for the ask, want none", n-before)
	}
	code, out := as(t, e, tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"prompt":"quick"}`, session))
	if code != http.StatusAccepted {
		t.Fatalf("a follow-up turn in the asked session: %d %s", code, out)
	}
	var st Started
	if err := decodeInto(out, &st); err != nil {
		t.Fatal(err)
	}
	if j, err := e.q.JobByTurn(queue.DefaultTeam, st.Turn); err != nil || string(j.Spec.Scratch) != session {
		t.Fatalf("the follow-up runs in %+v, %v, want the same scratch", j.Spec, err)
	}
}

// A turn in a scratch that asks beside itself shares its scratch, whatever the
// asked agent's mode, and no workspace is made. A Direct agent has no more room
// there than its asker, never what its own mode would give it.
func TestAskBesideAScratchIsNeverWider(t *testing.T) {
	t.Parallel()
	e, dir, lead, worker := askModeEnv(t)
	root := startTurn(t, e, fmt.Sprintf(`{"agent":%q,"prompt":"root"}`, worker.ID)) // in a scratch of its own
	tok := tokenOf(t, dir, "root")
	before := workspacesMade(t, e)
	for _, c := range []struct {
		agent ids.AgentID
		mode  string
	}{{worker.ID, settings.ModeCopy}, {lead.ID, settings.ModeDirect}} {
		code, raw := as(t, e, tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":%q,"prompt":"quick","scratch":"asker"}`, c.agent))
		st := startedOf(t, code, raw)
		j, err := e.q.JobByTurn(queue.DefaultTeam, st.Turn)
		if err != nil || string(j.Spec.Scratch) != root.Session {
			t.Fatalf("a %s agent asked beside a scratch works in %q, %v, want %s", c.mode, j.Spec.Scratch, err, root.Session)
		}
		if agent, mode := jobMode(t, e, st.Turn); agent != c.mode || mode {
			t.Fatalf("a %s agent asked beside a scratch: %q, in a folder %v", c.mode, agent, mode)
		}
	}
	if after := workspacesMade(t, e); after != before {
		t.Fatalf("the asks made %d workspaces", after-before)
	}
}

// An agent whose mode AgentBus does not know (a row edited by hand) is refused
// before anything is made: no workspace, no session, no turn.
func TestAskOfAnAgentWithAnUnknownModeMakesNothing(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	odd := `{"id":"a_0123456789abcdef","name":"Odd","harness":"claude","access":"subscription","mode":"wide"}`
	lead := `{"id":"a_1123456789abcdef","name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`
	for id, data := range map[string]string{"a_0123456789abcdef": odd, "a_1123456789abcdef": lead} {
		if _, err := e.q.AddAgent(id, []byte(data), policy.Spec{}, agentrow.Change{Keys: []string{id}}); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if e.api.cfg.Agents, err = agents.Open(e.q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(e.store.Owner())}, nil); err != nil {
		t.Fatal(err)
	}
	e.firstTurn(t, t.TempDir(), "a_1123456789abcdef", "root")
	tok := tokenOf(t, dir, "root")
	before, _ := e.store.EventsOfKind("workspace.created", 0, 100)
	code, out := as(t, e, tok, "POST", "/api/v0/mcp", askModeCall(1, "a_0123456789abcdef"))
	if code != http.StatusOK || !strings.Contains(out, `"isError":true`) || !strings.Contains(out, "not one AgentBus knows") {
		t.Fatalf("an ask of an agent with an unknown mode: %d %s", code, out)
	}
	after, _ := e.store.EventsOfKind("workspace.created", 0, 100)
	sessions, _ := e.store.EventsOfKind("session.created", 0, 100)
	if len(after) != len(before) || len(sessions) != 1 {
		t.Fatalf("the refused ask made %d workspaces and %d sessions", len(after)-len(before), len(sessions)-1)
	}
}

// One idempotency key, sent first with the asker's workspace named and then
// with it left out, is two requests: only the second may get a narrower
// workspace, so it is refused with 409, never handed the first's session
// (CodeRabbit, 2026-12-09). The named agent is a Direct one, so the first
// request is a valid one (a Copy agent named in a wider workspace is refused,
// TestSessionMadeWithAgentHeldToItsMode).
func TestANamedWorkspaceAndANarrowedOneAreTwoRequests(t *testing.T) {
	t.Parallel()
	e, dir, lead, _ := askModeEnv(t)
	root := e.firstTurn(t, t.TempDir(), string(lead.ID), "root")
	tok := tokenOf(t, dir, "root")
	home := workspaceOf(t, e, root.Session)
	code, out := as(t, e, tok, "POST", "/api/v0/sessions", fmt.Sprintf(`{"workspace":%q,"agent":%q,"idempotency_key":"k1"}`, home.ID, lead.ID))
	if code != http.StatusCreated {
		t.Fatalf("named: %d %s", code, out)
	}
	if code, out = as(t, e, tok, "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"idempotency_key":"k1"}`, lead.ID)); code != http.StatusConflict || !strings.Contains(out, "idempotency_key") {
		t.Fatalf("left out, same key: %d %s, want 409 for the key", code, out)
	}
}
