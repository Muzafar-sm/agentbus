package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// 0.6.15 step 0: the mode is the agent's, and a session's turns are held to
// it. A Copy agent's turn in a workspace that works in the folder as it is is
// refused with 410 before the agent becomes the session's, so the session can still take another agent.
func TestSessionTurnsAreHeldToTheAgentsMode(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	worker := saveCopyAgent(t, e, `{"name":"Worker","harness":"claude","access":"subscription","mode":"copy"}`)
	lead := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	if worker.Mode != settings.ModeCopy || lead.Mode != settings.ModeDirect {
		t.Fatalf("modes %q %q, want copy, direct", worker.Mode, lead.Mode)
	}
	post := func(session string, agent ids.AgentID) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"hi"}`, session, agent))))
		return resp.StatusCode, raw
	}

	direct := e.newSession(t, t.TempDir(), false)
	code, raw := post(direct, worker.ID)
	if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Worker"))) {
		t.Fatalf("a Copy agent's turn in a folder used as it is: %d %s, want 410", code, raw)
	}
	if bound, found, err := e.store.SessionAgent(ids.SessionID(direct)); err != nil || found {
		t.Fatalf("the refused agent became the session's: %q %v", bound, err)
	}
	if code, raw := post(direct, lead.ID); code != http.StatusAccepted {
		t.Fatalf("a Direct agent's turn after the refusal: %d %s, want 202", code, raw)
	}
}

// POST /api/v0/agents needs a mode: a body with none, or with a word that
// names no mode, gets 400, and no agent is saved. PUT that leaves mode out keeps the agent's mode (his call,
// 2026-12-10: the mode is the room an agent gets, so its maker says it).
func TestCreateAgentNeedsAMode(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	before := len(e.api.cfg.Agents.List())
	want := `{"error":"mode must be direct"}`
	for _, body := range []string{
		`{"name":"Plain","harness":"claude","access":"subscription"}`,
		`{"name":"Plain","harness":"claude","access":"subscription","mode":""}`,
		`{"name":"Plain","harness":"claude","access":"subscription","mode":"admin"}`,
		`{"name":"Plain","harness":"claude","access":"subscription","mode":"sandbox"}`,
		`{"name":"Plain","harness":"claude","access":"subscription","mode":"copy"}`,
	} {
		resp, raw := do(t, e.req(t, "POST", "/api/v0/agents", strings.NewReader(body)))
		if resp.StatusCode != http.StatusBadRequest || strings.TrimSpace(raw) != want {
			t.Fatalf("POST %s: %d %s, want 400 %s", body, resp.StatusCode, raw, want)
		}
	}
	if after := e.api.cfg.Agents.List(); len(after) != before {
		t.Fatalf("a refused agent was saved: %+v", after)
	}
	lead := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	kept := saveAgent(t, e, "PUT", "/api/v0/agents/"+string(lead.ID), `{"name":"Lead two","harness":"claude","access":"subscription"}`)
	if kept.Mode != settings.ModeDirect || kept.Name != "Lead two" {
		t.Fatalf("PUT with no mode: %+v, want direct kept", kept)
	}
}
