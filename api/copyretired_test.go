package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A session a release before 0.7.7 opened in a copy takes no more turns: a
// message, a command, a turn on its own agent or another, and a new session in
// that copy are answered 410 with where to go on, whoever asks. Nothing is made
// for any of them: no job, no session, no on, and no agent becomes the session's.
// An archived one stays archived.
func TestAnOldCopySessionTakesNoMoreTurns(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	ref, m := x.folderRef(t, namedDir(t, "held"))
	ws := x.copyWorkspace(t, ref, m)
	session := x.makeSession(t, ws)
	asker := x.makeSession(t, x.makeWorkspace(t, ref, m, false))
	code, st, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"session":%q,"agent":"Open","prompt":"hi"}`, asker))
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	if code, raw := with(t, x.env, token, "PATCH", "/api/v0/sessions/"+session, `{"archived":true}`); code != http.StatusOK {
		t.Fatalf("archive: %d %s", code, raw)
	}
	before, archives := leftNow(t, x.env), countKindAPI(t, x.env, event.SessionArchived)
	for _, c := range []struct{ name, bearer, path, body, want string }{
		{"a message", token, "/api/v0/turns", `{"session":"` + session + `","agent":"Open","prompt":"go on"}`, queue.CopySessionRetired},
		{"a command", token, "/api/v0/turns", `{"session":"` + session + `","command":"ls"}`, queue.CopySessionRetired},
		{"a shell turn", token, "/api/v0/turns", `{"session":"` + session + `","agent":"shell","prompt":"ls"}`, queue.CopySessionRetired},
		{"a new session in the copy", token, "/api/v0/sessions", `{"workspace":"` + ws + `"}`, queue.CopySessionRetired},
		{"one with an agent", token, "/api/v0/sessions", `{"workspace":"` + ws + `","agent":"` + string(agentIDOf(t, x.env, "Open")) + `"}`, queue.CopySessionRetired},
		{"one a turn asks for", "tok_" + st.Turn, "/api/v0/sessions", `{"workspace":"` + ws + `"}`, queue.CopySessionRetired},
	} {
		code, raw := with(t, x.env, c.bearer, "POST", c.path, c.body)
		if code != http.StatusGone || !strings.Contains(raw, quoted(c.want)) {
			t.Errorf("%s: %d %s, want 410 %q", c.name, code, raw, c.want)
		}
	}
	if now := leftNow(t, x.env); now != before {
		t.Errorf("the refusals left %+v, was %+v", now, before)
	}
	if n := countKindAPI(t, x.env, event.SessionArchived); n != archives {
		t.Error("a refused turn brought the session back")
	}
	if ag, found, err := x.store.SessionAgent(ids.SessionID(session)); err != nil || found {
		t.Errorf("a refused turn gave the session the agent %q (%v)", ag, err)
	}
	if work, err := x.q.SessionHasWork(queue.DefaultTeam, session); err != nil || work {
		t.Errorf("a refused turn left work in the session (%v)", err)
	}
}

// What such a session did still lists, opens, searches and streams, with the
// events of its copy.
func TestAnOldCopySessionStillReads(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	ref, m := x.folderRef(t, namedDir(t, "held"))
	ws := x.copyWorkspace(t, ref, m)
	s := x.makeSession(t, ws)
	at := time.Now().UTC()
	appendAll(t, x.store,
		event.Event{ID: "evt_o1", Kind: event.TurnStarted, Time: at, Session: s, Turn: "t_old", Workspace: ws, Text: "rename the walrus", Harness: "claude"},
		event.Event{ID: "evt_o2", Kind: event.TurnChanged, Time: at, Session: s, Turn: "t_old", Changeset: strings.Repeat("a", 64),
			Changes: &event.TurnChanges{Isolated: true, From: "base", To: "t_old", Count: 1, Files: []event.ChangedFile{{Path: "walrus.go", Change: "added"}}}},
		event.Event{ID: "evt_o3", Kind: event.WorkspaceApplied, Time: at, Session: s, Turn: "t_old", Workspace: ws, Applied: &event.Applied{Result: "applied"}},
		event.Event{ID: "evt_o4", Kind: event.WorkspaceDiscarded, Time: at, Workspace: ws, Discarded: &event.Discarded{ResetTo: "base"}},
		event.Event{ID: "evt_o5", Kind: event.WorkspaceClosed, Time: at, Workspace: ws})
	get := func(path string) string {
		t.Helper()
		code, raw := with(t, x.env, token, "GET", path, "")
		if code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
		return raw
	}
	var one struct {
		Session struct{ ID, Mode string }
	}
	if raw := get("/api/v0/sessions/" + s); json.Unmarshal([]byte(raw), &one) != nil || one.Session.ID != s || one.Session.Mode != settings.ModeCopy {
		t.Errorf("the session: %s", raw)
	}
	for path, want := range map[string]string{
		"/api/v0/sessions":                           s,
		"/api/v0/workspaces/" + ws:                   `"mode":"copy"`,
		"/api/v0/turns/t_old?session=" + s:           "rename the walrus",
		"/api/v0/sessions/" + s + "/search?q=walrus": "t_old",
		"/api/v0/sessions/" + s + "/events":          "turn.changed",
		"/api/v0/sessions/" + s + "/context":         "",
	} {
		if raw := get(path); !strings.Contains(raw, want) {
			t.Errorf("GET %s: %s, want %q in it", path, raw, want)
		}
	}
	recs, err := x.store.After(0, store.Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v0/events", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	g, ok := x.api.authorized(req)
	if !ok {
		t.Fatal("no grant for the root key")
	}
	r := x.api.eventsFor(x.api.callerFor(g), "streamEvents")
	served := map[event.Kind]bool{}
	for _, rec := range recs {
		if _, ok := r.serves(rec.Data); ok {
			served[rec.Kind] = true
		}
	}
	for _, k := range []event.Kind{event.TurnChanged, event.WorkspaceApplied, event.WorkspaceDiscarded, event.WorkspaceClosed} {
		if !served[k] {
			t.Errorf("the stream leaves out %s", k)
		}
	}
}
