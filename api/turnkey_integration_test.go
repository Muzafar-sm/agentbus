//go:build integration

package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// The key a turn token sent is the key every reader is shown: the turn's
// turn.started (from run.Request, which the runner fills from the job) and
// GET /api/v0/turns/{id}. Its scope is only where the queue indexes it.
func TestTurnTokenKeyIsShownAsSent(t *testing.T) {
	t.Parallel()
	e, dir := heldEnv(t)
	sess := e.newSession(t, t.TempDir(), false)
	e.api.cfg.RunnerTokens = fakeTurns(e.store, map[string]run.Grant{
		"tok_own": {Session: sess, Turn: "t_own", Root: sess, InFolder: true},
	})
	code, out := asTok(t, e, "tok_own", "POST", "/api/v0/turns", `{"session":"`+sess+`","agent":"claude","prompt":"hi","idempotency_key":"tok-1"}`)
	var st Started
	if code != 202 || json.Unmarshal([]byte(out), &st) != nil || st.Turn == "" {
		t.Fatalf("the token's turn: %d %s", code, out)
	}
	testwait.Until(t, "the turn's child", func() bool { return children(t, dir) > 0 })
	recs, err := e.store.After(0, store.Filter{Turn: st.Turn}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	started := false
	for _, r := range recs {
		var ev event.Event
		if json.Unmarshal(r.Data, &ev) == nil && ev.Kind == event.TurnStarted {
			started = true
			if ev.IdempotencyKey != "tok-1" {
				t.Errorf("turn.started's idempotency_key %q, want the key sent, tok-1", ev.IdempotencyKey)
			}
		}
	}
	if !started {
		t.Fatal("no turn.started in the turn's record")
	}
	code, out = asTok(t, e, token, "GET", "/api/v0/turns/"+st.Turn, "")
	var one OneTurn
	if code != 200 || json.Unmarshal([]byte(out), &one) != nil || one.Turn.IdempotencyKey != "tok-1" {
		t.Errorf("GET /api/v0/turns/%s: %d %s, want idempotency_key tok-1", st.Turn, code, out)
	}
	os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
}
