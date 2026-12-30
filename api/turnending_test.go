package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// A message sent while a turn ends is taken. The turn's job has ended in the queue
// and the record still shows its run open: so it is for a moment after a runner is
// lost, and so it read to a request whose read of the record came before a turn's
// end and whose read of the queue came after it (2026-12-25: 409). A turn that is no
// job of this queue still refuses the next.
func TestAMessageSentAsATurnEndsIsTaken(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		end  func(t *testing.T, e *env, runner string, a queue.Attempt, now *time.Time)
		turn string // the run's turn; "" is the job's
		in   string // what the run's turn is a job of: another session
		want int
	}{
		"its runner was lost": {want: http.StatusAccepted, end: func(t *testing.T, e *env, _ string, _ queue.Attempt, now *time.Time) {
			*now = now.Add(2 * time.Minute)
			if _, err := e.q.Sweep(); err != nil {
				t.Fatal(err)
			}
		}},
		"it finished":            {want: http.StatusAccepted, end: finishInQueue},
		"another service's turn": {want: http.StatusConflict, end: finishInQueue, turn: "t_00000000000000ff"},
		"another session's turn": {want: http.StatusConflict, end: finishInQueue, in: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC()
			e := newJobsEnvAt(t, func() time.Time { return now })
			sess, other := e.newSession(t, t.TempDir(), false), e.newSession(t, t.TempDir(), false)
			r := e.signIn(t, &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: e.fr.Machine()})
			post := func(key string) (int, string) {
				resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"hi","idempotency_key":"`+key+`"}`)))
				return resp.StatusCode, raw
			}
			if code, raw := post("k-first"); code != http.StatusAccepted {
				t.Fatalf("the first turn: %d %s", code, raw)
			}
			j, a, ok, err := e.q.Take(r.ID, time.Minute, queue.LaneInteractive)
			if err != nil || !ok {
				t.Fatalf("take: %v %v", ok, err)
			}
			if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
				t.Fatal(err)
			}
			turn := j.Turn
			if c.turn != "" {
				turn = c.turn
			}
			if c.in != "" {
				resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+other+`","agent":"claude","prompt":"hi","idempotency_key":"k-other"}`)))
				var o Started
				if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &o) != nil || o.Turn == "" {
					t.Fatalf("the other session's turn: %d %s", resp.StatusCode, raw)
				}
				turn = o.Turn
			}
			appendAll(t, e.store, event.Event{ID: "evt_00000000000000c1", Kind: event.RunStarted, Time: now, Session: j.Session, Turn: turn, Hold: "hold_1", Harness: "claude"})
			c.end(t, e, r.ID, a, &now)
			if busy, err := e.q.SessionHasWork(queue.DefaultTeam, sess); err != nil || busy {
				t.Fatalf("the turn's job has not ended: %v", err)
			}
			if open, err := e.store.Continuation(sess); err != nil || !open.Open {
				t.Fatalf("the record does not show the run open: %v", err)
			}
			code, raw := post("k-next")
			if code != c.want || (code == http.StatusConflict) != strings.Contains(raw, run.TurnRunning) {
				t.Errorf("the next message: %d %s, want %d", code, raw, c.want)
			}
		})
	}
}

// finishInQueue ends the job in the queue alone, not in the record.
func finishInQueue(t *testing.T, e *env, runner string, a queue.Attempt, _ *time.Time) {
	t.Helper()
	if _, err := e.q.End(runner, a.ID, a.Number, queue.Finish{Status: queue.Finished}); err != nil {
		t.Fatal(err)
	}
}
