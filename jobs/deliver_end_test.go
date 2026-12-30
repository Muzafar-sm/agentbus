package jobs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// The delivery path end to end, with the real record: a turn that failed as its
// runner was lost, or one stopped before it started, reaches its asker once, at
// its end, carrying the turn's state and its reply. A tick read again tells
// nothing twice.
func TestDoneDeliversTheEnd(t *testing.T) {
	for _, outcome := range []string{"stopped-before-start", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			q, st := openQS(t)
			appendEvent := func(e event.Event) {
				t.Helper()
				if _, _, err := st.Append(e); err != nil {
					t.Fatal(err)
				}
			}
			want, count := queue.TurnCanceled, 1
			if outcome == "failed" {
				want = queue.TurnFailed
			}
			// The on is made before the turn ends: a turn that had ended
			// when an on was made is not its to tell (queue.markBefore).
			j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
			if err != nil {
				t.Fatal(err)
			}
			turn, session := j.Turn, j.Session
			if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Session: "s_target", Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/target", Prompt: "ask"}, queue.Links{}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.RegisterWatchOn(queue.DefaultTeam, queue.OnTurnCompleted, queue.OnFilter{Session: session}, "s_target", queue.OnReportDone, "", queue.Maker{}, 0); err != nil {
				t.Fatal(err)
			}
			appendEvent(event.Event{ID: "created", Kind: event.SessionCreated, Session: session})
			if want == queue.TurnFailed {
				r := newRunner(t, q)
				jb, a, ok, err := q.Take(r.ID, testLease, queue.LaneInteractive)
				if err != nil || !ok || jb.ID != j.ID {
					t.Fatalf("take: %s ok=%v err=%v", jb.ID, ok, err)
				}
				if _, _, err := q.Start(r.ID, a.ID, a.Number, testLease); err != nil {
					t.Fatal(err)
				}
				appendEvent(event.Event{ID: "started", Kind: event.TurnStarted, Session: session, Turn: turn})
				if _, err := q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonRunnerLost,
					Result: json.RawMessage(`{"session":"` + session + `","state":"failed"}`)}); err != nil {
					t.Fatal(err)
				}
			} else if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
				t.Fatal(err)
			}
			q.ReadReplyWith(func(s, tn string) (string, error) { return "reply of " + tn, nil })
			read := func(kind string, after int64, limit int) ([]queue.RecordEvent, error) {
				recs, err := st.EventsOfKind(kind, after, limit)
				var out []queue.RecordEvent
				for _, e := range recs {
					out = append(out, queue.RecordEvent{ID: e.ID, Seq: e.Seq, Session: e.Session, Turn: e.Turn})
				}
				return out, err
			}
			fire := func() {
				t.Helper()
				if _, err := q.FireWatchOns(queue.DefaultTeam, read, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			fire()
			if _, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil {
				t.Fatal(err)
			}
			fire()
			fire() // replay must not add another report
			list, err := q.List(queue.DefaultTeam, queue.Filter{Session: "s_target"}, 10)
			if err != nil {
				t.Fatal(err)
			}
			var delivered int
			var found bool
			for _, j := range list {
				if j.Links.ResultOf == nil {
					continue
				}
				delivered++
				found = found || strings.Contains(j.Spec.Prompt, "Turn: "+turn+", "+want) && strings.Contains(j.Spec.Prompt, "reply of "+turn)
			}
			if delivered != count || !found {
				t.Fatalf("got %d deliveries, one with the turn's state and reply %v; want %d, with %s", delivered, found, count, want)
			}
		})
	}
}
