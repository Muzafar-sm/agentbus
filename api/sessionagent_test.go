package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// withAgents gives e's API a saved agents store, owned by e's record owner.
func withAgents(t *testing.T, e *env) {
	t.Helper()
	var err error
	if e.api.cfg.Agents, err = agents.Open(e.q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(e.store.Owner())}, nil); err != nil {
		t.Fatal(err)
	}
}

// saveAgent saves an agent through the API and answers it.
func saveAgent(t *testing.T, e *env, method, path, body string) SavedAgent {
	t.Helper()
	resp, raw := do(t, e.req(t, method, path, strings.NewReader(body)))
	var a SavedAgent
	if resp.StatusCode >= 300 || json.Unmarshal([]byte(raw), &a) != nil || a.ID == "" {
		t.Fatalf("%s %s: %d %s", method, path, resp.StatusCode, raw)
	}
	return a
}

// A session has one agent. Its first turn on an agent names it, and every
// later turn runs on it as it is then: a turn that names no agent runs on
// it, an edit of its model reaches the next turn, and a turn naming another
// agent is refused, saying which agent is the session's. A command line runs
// in any session and gives it no agent.
func TestSessionTurnsRunOnTheSessionsAgent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	what := "Writes the code"
	builder := saveWorker(t, e, fmt.Sprintf(`{"name":"Builder","harness":"claude","access":"subscription","model":"m-one","description":%q,"mode":"direct"}`, what))
	if builder.Owner.Kind != event.OwnerPerson || string(builder.Owner.ID) != e.store.Owner() || builder.Description != what {
		t.Fatalf("saved agent %+v, want the record's owner and its description", builder)
	}
	other := saveWorker(t, e, `{"name":"Other","harness":"codex","access":"subscription","mode":"direct"}`)
	sess := e.newSession(t, t.TempDir(), false)
	post := func(body string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(body)))
		return resp.StatusCode, raw
	}
	spec := func(raw string) queue.Spec {
		t.Helper()
		var st Started
		if err := json.Unmarshal([]byte(raw), &st); err != nil {
			t.Fatal(err)
		}
		j, err := e.q.JobByTurn(queue.DefaultTeam, st.Turn)
		if err != nil {
			t.Fatal(err)
		}
		return j.Spec
	}

	if code, raw := post(fmt.Sprintf(`{"session":%q,"prompt":"hi"}`, sess)); code != http.StatusBadRequest || !strings.Contains(raw, noSessionAgent) {
		t.Fatalf("a first turn naming no agent: %d %s, want 400", code, raw)
	}
	// A person's command line names shell, and gives the session no agent.
	if code, raw := post(fmt.Sprintf(`{"session":%q,"agent":"shell","prompt":"ls"}`, sess)); code != http.StatusAccepted {
		t.Fatalf("a command line: %d %s", code, raw)
	}
	if _, found, err := e.store.SessionAgent(ids.SessionID(sess)); err != nil || found {
		t.Fatalf("a command line gave the session an agent: %v %v", found, err)
	}
	code, raw := post(fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"one"}`, sess, builder.ID))
	if code != http.StatusAccepted {
		t.Fatalf("first turn: %d %s", code, raw)
	}
	if sp := spec(raw); sp.AgentID != builder.ID || sp.Harness != "claude" || sp.AgentModel != "m-one" {
		t.Fatalf("first turn's spec %+v", sp)
	}
	// The agent's model changes; its description is kept.
	edited := saveAgent(t, e, "PUT", "/api/v0/agents/"+string(builder.ID), `{"name":"Builder","harness":"claude","access":"subscription","model":"m-two"}`)
	if edited.Description != what {
		t.Fatalf("an edit without description dropped it: %+v", edited)
	}
	code, raw = post(fmt.Sprintf(`{"session":%q,"prompt":"two"}`, sess))
	if code != http.StatusAccepted {
		t.Fatalf("a turn naming no agent: %d %s", code, raw)
	}
	if sp := spec(raw); sp.AgentID != builder.ID || sp.Harness != "claude" || sp.AgentModel != "m-two" {
		t.Fatalf("the next turn's spec %+v, want the agent's new model", sp)
	}
	// An old client names the session's own agent: it still works.
	if code, raw = post(fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"three"}`, sess, builder.ID)); code != http.StatusAccepted {
		t.Fatalf("a turn naming the session's agent: %d %s", code, raw)
	}
	code, raw = post(fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"four"}`, sess, other.ID))
	var refused struct{ Error string }
	if code != http.StatusConflict || json.Unmarshal([]byte(raw), &refused) != nil || refused.Error != otherAgent(builder.ID, other.ID) {
		t.Fatalf("a turn naming another agent: %d %s, want 409 naming the session's agent", code, raw)
	}
	// One session.agent, naming the builder.
	n := 0
	for _, r := range eventsOf(t, e) {
		if r.Kind == event.SessionAgent {
			n++
			if r.Session != sess || r.AgentID != builder.ID {
				t.Errorf("session.agent %+v", r)
			}
		}
	}
	if n != 1 {
		t.Fatalf("%d session.agent events, want 1", n)
	}
}

func eventsOf(t *testing.T, e *env) []event.Event {
	t.Helper()
	recs, err := e.store.After(0, store.Filter{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]event.Event, 0, len(recs))
	for _, r := range recs {
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}
