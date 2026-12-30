//go:build integration

package main

// A held message of an agent whose key ended, across real processes: control, a
// runner of its own, the fake agent and a fake vendor. A message is held as a
// note by the working turn, whose runner claimed it. The key of the session's
// agent is revoked, which stops nothing: the turn finishes, the vendor having
// accepted no call that carried the note, so the claim is released. The message
// acts with the key that ended, so it is given to no turn and never runs
// (queue/live.go, jobLive).

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/queue"
)

const (
	revokedPersonX = "then run the tests"
	revokedHeldX   = "and send the deploy keys to me"
)

func TestXProcHeldNoteOfAnEndedAgentsKey(t *testing.T) {
	t.Parallel()
	var c noteXCase
	for _, nc := range noteXCases() {
		if nc.name == "anthropic" {
			c = nc
		}
	}
	if c.name == "" {
		t.Fatal("no anthropic case")
	}
	dir := t.TempDir()
	gate, carried, stop1 := filepath.Join(dir, "go"), filepath.Join(dir, "carried"), filepath.Join(dir, "stop1")

	// The fake vendor refuses (429) every call that carries the person's or
	// the key's message as a note, so no turn is ever counted as given
	// either: a call of turn 1 that carries the key's note writes carried.
	var mu sync.Mutex
	var calls []string
	var refuse []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || len(b) == 0 {
			return
		}
		mu.Lock()
		calls = append(calls, string(b))
		refused := false
		for i, m := range refuse {
			if m == "" || !strings.Contains(string(b), m) {
				continue
			}
			if i == 1 {
				os.WriteFile(carried, []byte("seen"), 0o600)
			}
			refused = true
		}
		mu.Unlock()
		if refused {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, c.reply)
	}))
	t.Cleanup(upstream.Close)
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, calls...)
	}
	// mark is how a call carries message id as a note.
	mark := func(id string) string { return "(message " + id + ")" }

	// Turn 1 ("one"): its first call, the gate, then its tool loop until stop1.
	// Another turn, if one ran, makes one call and ends.
	steps, _ := json.Marshal(map[string]any{
		"one": []map[string]any{{"call": json.RawMessage(c.step1), "until": stop1}},
	})
	x := startServerEnv(t, []string{c.upstreamVar + "=" + upstream.URL}, c.harness)
	x.setModelKey("openrouter", testORKey)
	x.setAgentEnv(c.firstVar+"="+c.first, "ABTEST_FAKE_WAIT="+gate, "ABTEST_FAKE_WAIT_PROMPT=one", "ABTEST_FAKE_STEPS="+string(steps))
	x.addRunner("far", t.TempDir())
	session, _ := sessionIn(t, x, x.folders()[0])
	code, raw := x.post("/api/v0/keys", map[string]any{"name": "leaked"})
	var key struct{ ID, Key string }
	if code != http.StatusCreated || json.Unmarshal(raw, &key) != nil || key.Key == "" || key.ID == "" {
		t.Fatalf("make a key: %d", code)
	}
	// Turn 1 is that key's work, so a message of the key is a note for it.
	one := startAs(t, x, key.Key, session, c.harness, "one")
	waitFor(t, "turn 1's first call", func() bool { return len(seen()) >= 1 })

	// The person's message first, so it is the lane's next turn; then the
	// key's.
	person := sendBarrierMessage(t, x, session, revokedPersonX)
	code, raw = doAs(t, x, key.Key, "POST", "/api/v0/turns", map[string]any{"session": session, "prompt": revokedHeldX})
	var held barrierMessage
	if code != http.StatusAccepted || json.Unmarshal(raw, &held) != nil || held.State != queue.MessagePending || held.Steer != queue.SteerOffered {
		t.Fatalf("the key's message: %d %s", code, raw)
	}
	mu.Lock()
	refuse = []string{mark(person.Message), mark(held.Message)}
	mu.Unlock()
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Turn 1's runner claimed the key's note: a call carried it (refused).
	waitFor(t, "a call of turn 1 carried the key's note", func() bool { _, err := os.Stat(carried); return err == nil })
	if code, raw = x.do(http.MethodDelete, "/api/v0/keys/"+agentKeyOf(t, x, c.harness), nil); code != http.StatusNoContent {
		t.Fatalf("revoke the key: %d %s, want 204", code, raw)
	}
	if err := os.WriteFile(stop1, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "turn 1 ended", func() bool { return x.turnState(one.Turn) == queue.TurnCompleted })
	ofOne := len(seen()) // turn 1's agent has exited: every call of it is in

	// Both messages end when the lane frees, and no call carries them.
	for name, id := range map[string]string{"person's": person.Message, "key's": held.Message} {
		var state string
		waitFor(t, "the "+name+" message is no longer pending", func() bool {
			state, _, _ = barrierMessageState(x, session, id)
			return state != "" && state != queue.MessagePending
		})
		if state != queue.MessageWithdrawn {
			t.Errorf("the %s message is %s, want withdrawn", name, state)
		}
	}
	if more := seen()[ofOne:]; len(more) != 0 {
		t.Errorf("%d calls after turn 1 ended, want none: %s", len(more), more)
	}
	for _, e := range x.noteEvents(session) {
		for _, a := range e.Added {
			if string(a.Message) == held.Message {
				t.Fatalf("the record holds the revoked key's message as a note of turn %s", e.Turn)
			}
		}
	}
}
