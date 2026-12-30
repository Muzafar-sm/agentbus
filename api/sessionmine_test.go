package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
)

// mineEnv is an API on a real store and queue, whose first key is token's
// (the root), with alice and bob below it, a script and an agent below alice.
type mineEnv struct {
	st  *store.Store
	q   *queue.Queue
	api *API
	db  string // the queue's file
	n   int
	now time.Time
	// The keys, by name, and the bearer of each person's.
	root, alice, bob, script, agent string
	others                          []string // more ids no reply may name
}

const (
	aliceToken = "tok-alice-0123456789"
	bobToken   = "tok-bob-0123456789"
)

func newMineEnv(t *testing.T) *mineEnv {
	t.Helper()
	dir := t.TempDir()
	e := &mineEnv{db: filepath.Join(dir, "jobs.db"), now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(e.db, func() time.Time { e.now = e.now.Add(time.Second); return e.now }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	e.st, e.q = st, q
	keys := keysIn(q, token)
	e.root = keys.first
	e.alice = e.key(t, "alice", e.root, HashOf(aliceToken))
	e.bob = e.key(t, "bob", e.root, HashOf(bobToken))
	e.script = e.key(t, "deploy script", e.alice, "hash-of-the-script")
	if err := queuetest.General(q, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	by := queue.PersonBy(queue.Cause{}, e.alice, "alice", "")
	if e.agent, err = q.AddAgent("helper", json.RawMessage(`{"id":"helper"}`), policy.Spec{}, agentrow.Change{Asker: by, Keys: []string{"helper"}}); err != nil {
		t.Fatal(err)
	}
	if e.api, err = New(Config{Store: st, Keys: keys, Port: "1", BaseURL: "http://127.0.0.1:1", Queue: q}); err != nil {
		t.Fatal(err)
	}
	return e
}

// key makes a key named name below maker.
func (e *mineEnv) key(t *testing.T, name, maker, hash string) string {
	t.Helper()
	k, err := e.q.CreateKey(queue.DefaultTeam, name, policy.Root(), queue.PersonBy(queue.Cause{}, maker, "", ""), hash, e.now)
	if err != nil {
		t.Fatal(err)
	}
	return k.ID
}

// session records a session.created of id, with owners and origin.
func (e *mineEnv) session(t *testing.T, id string, owners []string, origin *event.Origin) {
	t.Helper()
	e.n++
	if _, _, err := e.st.Append(event.Event{ID: fmt.Sprintf("e-%d", e.n), Kind: event.SessionCreated, Session: id, Workspace: "ws_" + id,
		Owners: owners, Origin: origin, Time: e.now}); err != nil {
		t.Fatal(err)
	}
}

// turn is a turn job of session, asked for by key.
func (e *mineEnv) turn(t *testing.T, session, key string) {
	t.Helper()
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f",
		Session: ids.SessionID(session), Prompt: "hi"}, queue.Links{KeyID: key}); err != nil {
		t.Fatal(err)
	}
}

func (e *mineEnv) get(t *testing.T, bearer, path string) string {
	t.Helper()
	r := httptest.NewRequest("GET", "http://127.0.0.1:1"+path, nil)
	r.Header.Set("Authorization", "Bearer "+bearer)
	w := httptest.NewRecorder()
	e.api.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	return w.Body.String()
}

// mine is each session's mine as bearer reads the list, and the same read
// of each one alone, which must agree. No key id is in either reply.
func (e *mineEnv) mine(t *testing.T, bearer string) map[string]bool {
	t.Helper()
	raw := e.get(t, bearer, "/api/v0/sessions")
	var page struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(raw), &page); err != nil {
		t.Fatal(err)
	}
	out := map[string]bool{}
	for _, s := range page.Sessions {
		id := s["id"].(string)
		m, ok := s["mine"].(bool)
		if !ok {
			t.Fatalf("session %s: mine %v, want it always sent", id, s["mine"])
		}
		out[id] = m
		one := e.get(t, bearer, "/api/v0/sessions/"+id)
		var got struct {
			Session map[string]any `json:"session"`
		}
		if err := json.Unmarshal([]byte(one), &got); err != nil {
			t.Fatal(err)
		}
		if got.Session["mine"] != m {
			t.Errorf("session %s: mine %v alone, %v on the list", id, got.Session["mine"], m)
		}
		raw += one
	}
	for _, k := range append([]string{e.root, e.alice, e.bob, e.script, e.agent}, e.others...) {
		if strings.Contains(raw, k) {
			t.Fatalf("a reply names key %s: %s", k, raw)
		}
	}
	return out
}

// A session's row says whether the caller's key started it: its own, a
// script's below it, a sign-in's of either from before 0.7.7, a revoked key's
// below it; never an agent's turn's, an agent's key's, or a key's beside it.
// An older session is the key's that asked for its first turn, and one with
// neither the first key's.
func TestSessionMine(t *testing.T) {
	t.Parallel()
	e := newMineEnv(t)
	// A sign-in from before 0.7.7: a row of api_keys that is no key, made by
	// the key it signed in with (queue.isKeyRow).
	const signin = "key_00000000000000aa"
	db, err := sql.Open("sqlite", e.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO api_keys (id, team, name, signin, key_hash, created, policy, made_by) VALUES (?, ?, 'cockpit, Chrome, Dec 9', 1, 'h-old', ?, '{}', ?)`,
		signin, queue.DefaultTeam, e.now.UnixNano(), e.alice); err != nil {
		t.Fatal(err)
	}
	db.Close()
	gone := e.key(t, "old script", e.alice, "hash-of-the-old-script")
	if _, err := e.q.RevokeKey(queue.DefaultTeam, gone); err != nil {
		t.Fatal(err)
	}
	e.others = []string{signin, gone}

	e.session(t, "s_own", []string{e.alice}, nil)
	e.session(t, "s_script", []string{e.script}, nil)
	e.session(t, "s_agent_turn", []string{e.agent, e.alice}, &event.Origin{Kind: event.OriginAsked, Session: "s_own", Turn: "t_1"})
	e.session(t, "s_agent_key", []string{e.agent}, nil)
	e.session(t, "s_beside", []string{e.bob}, nil)
	e.session(t, "s_signin", []string{signin}, nil)
	e.session(t, "s_signin_older", nil, nil)
	e.turn(t, "s_signin_older", signin)
	e.session(t, "s_older", nil, nil)
	e.turn(t, "s_older", e.alice)
	e.turn(t, "s_older", e.bob) // a later turn starts nothing
	e.session(t, "s_neither", nil, nil)
	e.session(t, "s_revoked", []string{gone}, nil)

	want := map[string]map[string]bool{
		aliceToken: {"s_own": true, "s_script": true, "s_agent_turn": false, "s_agent_key": false, "s_beside": false,
			"s_signin": true, "s_signin_older": true, "s_older": true, "s_neither": false, "s_revoked": true},
		bobToken: {"s_own": false, "s_script": false, "s_agent_turn": false, "s_agent_key": false, "s_beside": true,
			"s_signin": false, "s_signin_older": false, "s_older": false, "s_neither": false, "s_revoked": false},
		// The first key is above every key: an agent's key and its turn's
		// sessions are still no one's, and one from before keys is its own.
		token: {"s_own": true, "s_script": true, "s_agent_turn": false, "s_agent_key": false, "s_beside": true,
			"s_signin": true, "s_signin_older": true, "s_older": true, "s_neither": true, "s_revoked": true},
	}
	for _, who := range []string{aliceToken, bobToken, token} {
		got := e.mine(t, who)
		for id, w := range want[who] {
			if m, ok := got[id]; !ok || m != w {
				t.Errorf("%s reads %s: mine %v (listed %v), want %v", who[:7], id, m, ok, w)
			}
		}
	}
}
