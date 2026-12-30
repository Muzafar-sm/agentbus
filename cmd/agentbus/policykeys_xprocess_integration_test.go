//go:build integration

package main

// Policies across real processes: control, and a runner that is a process of
// its own. One function decides for keys and turns together, at control's
// door (DESIGN_policy.md).

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A key made with allow read reads and starts no turn there, naming the line.
// A turn on the runner makes no key: its agent's key forbids permissions. Control records the refusal with the turn as
// who asked.
func TestXProcPolicyDecidesKeysAndTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := filepath.Join(dir, "key")
	steps, _ := json.Marshal(map[string]any{"make": []map[string]any{
		{"post": `/api/v0/keys {"name":"made by a turn"}`, "out": out},
	}})
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps), `ABTEST_FAKE_STDOUT={"type":"result","session_id":"keys","result":"done"}`)
	x.addRunner("far", t.TempDir())
	f := x.folders()[0]
	session, _ := sessionIn(t, x, f)
	agent := saveAgentOf(t, x, "Builder", "boxed")
	key := keyOfAgent(t, x, agent)

	code, raw := x.post("/api/v0/keys", map[string]any{"name": "reader", "policy": map[string]any{"allow": []any{map[string]any{"action": "read"}}}})
	var reader struct{ ID, Key string }
	if code != 201 || json.Unmarshal(raw, &reader) != nil || reader.Key == "" {
		t.Fatalf("the read key: %d %s", code, raw)
	}
	if code, raw := doAs(t, x, reader.Key, "GET", "/api/v0/turns", nil); code != 200 {
		t.Fatalf("the read key lists turns: %d %s", code, raw)
	}
	code, raw = doAs(t, x, reader.Key, "POST", "/api/v0/turns", map[string]any{"session": session, "agent": agent, "prompt": "make"})
	if code != 403 || !strings.Contains(string(raw), reader.ID+": no allow matches") {
		t.Fatalf("the read key starts a turn: %d %s", code, raw)
	}

	st := startAs(t, x, x.tok, session, agent, "make")
	waitFor(t, "the turn ended", func() bool { return x.turnState(st.Turn) == queue.TurnCompleted })
	if status, body := readOut(t, out); status != "403" || !strings.Contains(string(body), key+" forbid permissions") {
		t.Errorf("the runner's turn makes a key: %s %s", status, body)
	}
	_, kb := x.get("/api/v0/keys")
	if strings.Contains(string(kb), "made by a turn") {
		t.Errorf("a key made by the turn is listed: %s", kb)
	}
	recorded := false
	for _, e := range x.refusedOnControl() {
		if e.Action == "createKey" && e.By != nil && e.By.Turn == st.Turn && e.Rule == key+" forbid permissions" {
			recorded = true
		}
		if e.Action == "startTurn" && e.By != nil && e.By.KeyID == reader.ID && !strings.Contains(e.Rule, reader.ID) {
			t.Errorf("the read key's refusal names %q", e.Rule)
		}
	}
	if !recorded {
		t.Errorf("control recorded no action.refused by the runner's turn")
	}
}

// A turn acts with its agent's key, whoever asked, with control and the runner
// two processes. The key asker may start Lead and nothing else. It is refused
// another agent, and Lead's turn, which it may ask for, makes a key all the
// same: Lead's key may. Then Lead's key is narrowed to forbid permissions, while
// that turn waits: it still makes a key, as when it started. Lead's next turn,
// asked by the root, which may do everything, makes none.
func TestXProcTheAgentsKeyDecidesFromItsNextTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out := func(n string) string { return filepath.Join(dir, n) }
	step := func(name string, waits bool) []map[string]any {
		s := []map[string]any{{"post": `/api/v0/keys {"name":"` + name + ` started"}`, "out": out(name + ".started")}}
		if waits {
			s = append(s, map[string]any{"wait": out("gate")}, map[string]any{"post": `/api/v0/keys {"name":"` + name + ` after"}`, "out": out(name + ".after")})
		}
		return s
	}
	steps, _ := json.Marshal(map[string]any{"first": step("first", true), "second": step("second", false)})
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps), `ABTEST_FAKE_STDOUT={"type":"result","session_id":"narrow","result":"done"}`)
	x.addRunner("far", t.TempDir())
	f := x.folders()[0]
	lead, other := saveAgentOf(t, x, "Lead", "direct"), saveAgentOf(t, x, "Other", "direct")
	code, raw := x.post("/api/v0/keys", map[string]any{"name": "asker", "policy": map[string]any{"allow": []any{map[string]any{"action": "startTurn", "on": "Agent::Lead"}}}})
	var asker struct{ ID, Key string }
	if code != 201 || json.Unmarshal(raw, &asker) != nil || asker.Key == "" {
		t.Fatalf("the asker's key: %d", code)
	}
	status := func(name string) string {
		t.Helper()
		s, _ := readOut(t, out(name))
		return s
	}
	session, _ := sessionIn(t, x, f)
	if code, raw := doAs(t, x, asker.Key, "POST", "/api/v0/turns", map[string]any{"session": session, "agent": other, "prompt": "first"}); code != 403 || !strings.Contains(string(raw), asker.ID+": no allow matches") {
		t.Errorf("the asker starts another agent: %d %s, want 403", code, raw)
	}
	first := startAs(t, x, asker.Key, session, lead, "first")
	if s := status("first.started"); s != "201" {
		t.Fatalf("Lead's turn makes a key, asked by one that may not: %s, want 201", s)
	}
	if code, raw := doAs(t, x, asker.Key, "POST", "/api/v0/keys", map[string]any{"name": "by the asker"}); code != 403 {
		t.Errorf("the asker makes a key itself: %d %s, want 403", code, raw)
	}
	own := agentKeyOf(t, x, lead)
	if code, raw := x.do("PATCH", "/api/v0/keys/"+own, map[string]any{"version": 1, "policy": map[string]any{"forbid": []any{map[string]any{"action": "permissions", "except": []string{"box"}}}}}); code != 200 {
		t.Fatalf("narrow Lead's key: %d %s", code, raw)
	}
	if err := os.WriteFile(out("gate"), []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s := status("first.after"); s != "201" {
		t.Errorf("the running turn lost the lines it started with: %s", s)
	}
	waitFor(t, "the first turn ended", func() bool { return x.turnState(first.Turn) == queue.TurnCompleted })
	second := startAs(t, x, x.tok, session, lead, "second")
	waitFor(t, "the second turn ended", func() bool { return x.turnState(second.Turn) == queue.TurnCompleted })
	if s, body := readOut(t, out("second.started")); s != "403" || !strings.Contains(string(body), own+" forbid permissions") {
		t.Errorf("Lead's next turn makes a key, asked by the root: %s %s, want 403", s, body)
	}
}

// refusedOnControl are the action.refused events of control's record.
func (x *xproc) refusedOnControl() []event.Event { return x.onControl(event.ActionRefused) }

// onControl are the events of kind in control's record, read from it opened
// read-only beside control, which holds it open.
func (x *xproc) onControl(kind event.Kind) []event.Event {
	x.t.Helper()
	st, err := store.OpenReadOnly(filepath.Join(x.serverHome, "events.db"))
	if err != nil {
		x.t.Fatal(err)
	}
	defer st.Close()
	rows, err := st.After(0, store.Filter{}, 100000)
	if err != nil {
		x.t.Fatal(err)
	}
	var out []event.Event
	for _, r := range rows {
		var e event.Event
		if json.Unmarshal(r.Data, &e) == nil && e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// keyOfAgent is the id of saved agent id's own key.
func keyOfAgent(t *testing.T, x *xproc, id string) string {
	t.Helper()
	code, raw := x.get("/api/v0/agents/" + id)
	var a struct {
		KeyID string `json:"key_id"`
	}
	if code != 200 || json.Unmarshal(raw, &a) != nil || a.KeyID == "" {
		t.Fatalf("agent %s: %d %s", id, code, raw)
	}
	return a.KeyID
}
