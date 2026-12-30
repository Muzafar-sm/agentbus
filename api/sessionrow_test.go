package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A session made with its agent shows it from the start: a command session
// (agent shell, as run_command makes it) reads shell, and a Claude session
// reads claude after ! lines too. A turn that leaves agent out in a command
// session is refused rather than run as a command, and an unknown agent is
// refused when the session is made.
func TestSessionMadeWithItsAgent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	newSess := func(agent string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(fmt.Sprintf(`{"workspace":%q,"agent":%q}`, ws, agent))))
		var c CreateSessionResponse
		json.Unmarshal([]byte(raw), &c)
		return resp.StatusCode, c.Session
	}
	post := func(body string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(body)))
		return resp.StatusCode, raw
	}
	row := func(id string) store.Session {
		t.Helper()
		snap, err := e.store.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range snap.Sessions {
			if x.ID == id {
				return x
			}
		}
		t.Fatalf("no row for %s", id)
		return store.Session{}
	}

	code, cmd := newSess("shell")
	if code != http.StatusCreated {
		t.Fatalf("a command session: %d", code)
	}
	if code, raw := post(fmt.Sprintf(`{"session":%q,"agent":"shell","prompt":"make gate"}`, cmd)); code != http.StatusAccepted {
		t.Fatalf("its command: %d %s", code, raw)
	}
	if x := row(cmd); x.Harness != "shell" || x.AgentID != "shell" {
		t.Errorf("command session: agent %q (%q), want shell", x.Harness, x.AgentID)
	}
	if code, raw := post(fmt.Sprintf(`{"session":%q,"prompt":"hi"}`, cmd)); code != http.StatusBadRequest || !strings.Contains(raw, commandSessionAgent) {
		t.Errorf("a turn naming no agent in a command session: %d %s, want 400", code, raw)
	}

	code, chat := newSess("claude")
	if code != http.StatusCreated {
		t.Fatalf("a Claude session: %d", code)
	}
	for _, line := range []string{"ls", "git status"} {
		if code, raw := post(fmt.Sprintf(`{"session":%q,"agent":"shell","prompt":%q}`, chat, line)); code != http.StatusAccepted {
			t.Fatalf("a ! line: %d %s", code, raw)
		}
	}
	if x := row(chat); x.Harness != "claude" || x.AgentID != "claude" {
		t.Errorf("Claude session with ! lines: agent %q (%q), want claude", x.Harness, x.AgentID)
	}

	if code, _ := newSess("a_0123456789abcdef"); code != http.StatusBadRequest {
		t.Errorf("an unknown agent: %d, want 400", code)
	}

	// A person's chat opened with no agent, whose only turns so far are !
	// lines, has none, and its first Claude turn is accepted and sets it.
	code, bang := newSess("")
	if code != http.StatusCreated {
		t.Fatalf("a chat: %d", code)
	}
	// Its ! line as the record holds one that ran: this env queues turns and
	// runs none.
	if _, _, err := e.store.Append(event.Event{ID: "ts-bang", Kind: event.TurnStarted, Time: time.Now(), Session: bang,
		Turn: "t_bang", Harness: "shell", AgentID: "shell", Continuity: "none", Text: "ls"}); err != nil {
		t.Fatal(err)
	}
	if x := row(bang); x.Harness != "" {
		t.Errorf("a chat with only ! lines: agent %q, want none", x.Harness)
	}
	if code, raw := post(fmt.Sprintf(`{"session":%q,"agent":"claude","prompt":"hi"}`, bang)); code != http.StatusAccepted {
		t.Errorf("its first Claude turn: %d %s, want 202", code, raw)
	}
	if x := row(bang); x.Harness != "claude" {
		t.Errorf("the chat after its Claude turn: agent %q, want claude", x.Harness)
	}
}

// A session made with its agent in a workspace that gives the agent more
// room than its mode is refused before anything is recorded: it
// would be bound to an agent none of its turns could run on.
func TestSessionMadeWithAgentHeldToItsMode(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copyAgent := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	ref, machine := e.folderRef(t, t.TempDir())
	direct := e.makeWorkspace(t, ref, machine, false)
	before := countKindAPI(t, e, event.SessionCreated)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(fmt.Sprintf(`{"workspace":%q,"agent":%q}`, direct, copyAgent.ID))))
	if resp.StatusCode != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Copier"))) {
		t.Fatalf("a copy agent's session in a direct workspace: %d %s, want 410", resp.StatusCode, raw)
	}
	if after := countKindAPI(t, e, event.SessionCreated); after != before {
		t.Fatalf("a refused session was recorded: %d session.created, was %d", after, before)
	}
}

func countKindAPI(t *testing.T, e *env, kind event.Kind) int {
	t.Helper()
	recs, err := e.store.After(0, store.Filter{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range recs {
		var ev event.Event
		if json.Unmarshal(r.Data, &ev) == nil && ev.Kind == kind {
			n++
		}
	}
	return n
}
