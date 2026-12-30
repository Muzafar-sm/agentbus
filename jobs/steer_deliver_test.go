package jobs

import (
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// A message offered to a working turn as a note, seen by an asker watching
// the session (0.6.15 steer; 0.6.14: delivery to an asker is at a turn's
// end). Delivered, it ends no turn: the record gets no turn.ended for it and
// the asker is told of the turn that was given it, never of the message. Not
// taken, it runs as a turn of its own, and the asker is told of it as of any
// turn.
func TestSteerDeliversToAnAskerOnlyAsATurn(t *testing.T) {
	for _, delivered := range []bool{true, false} {
		name := map[bool]string{true: "delivered", false: "runs as a turn"}[delivered]
		t.Run(name, func(t *testing.T) {
			q, st := openQS(t)
			appendEvent := func(e event.Event) {
				t.Helper()
				if _, _, err := st.Append(e); err != nil {
					t.Fatal(err)
				}
			}
			spec := queue.Spec{Harness: "claude", AgentID: "a_builder", AgentBox: "none", Folder: "/x", Prompt: "build it"}
			a, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, queue.Links{})
			if err != nil {
				t.Fatal(err)
			}
			session := a.Session
			if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Session: "s_target", Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/target", Prompt: "ask"}, queue.Links{}); err != nil {
				t.Fatal(err)
			}
			if _, err := q.RegisterWatchOn(queue.DefaultTeam, queue.OnTurnCompleted, queue.OnFilter{Session: session}, "s_target", queue.OnReportDone, "", queue.Maker{}, 0); err != nil {
				t.Fatal(err)
			}
			appendEvent(event.Event{ID: "created", Kind: event.SessionCreated, Session: session})
			r := newRunner(t, q)
			run := func(j queue.Job) queue.Attempt {
				t.Helper()
				// The asker's own turn may come first: it stays taken.
				var jb queue.Job
				var at queue.Attempt
				var ok bool
				var err error
				for range 3 {
					if jb, at, ok, err = q.Take(r.ID, testLease, queue.LaneInteractive); err != nil || !ok || jb.ID == j.ID {
						break
					}
				}
				if err != nil || !ok || jb.ID != j.ID {
					t.Fatalf("take: %s ok=%v err=%v, want %s", jb.ID, ok, err, j.ID)
				}
				if _, _, err := q.Start(r.ID, at.ID, at.Number, testLease); err != nil {
					t.Fatal(err)
				}
				appendEvent(event.Event{ID: "started_" + j.Turn, Kind: event.TurnStarted, Session: session, Turn: j.Turn})
				return at
			}
			end := func(j queue.Job, at queue.Attempt, notes []int64) {
				t.Helper()
				f := queue.Finish{Status: queue.Finished, Notes: notes}
				if j.ID == a.ID {
					f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}
				}
				if _, err := q.End(r.ID, at.ID, at.Number, f); err != nil {
					t.Fatal(err)
				}
			}
			at := run(a)
			msgSpec := spec
			msgSpec.Session, msgSpec.Prompt = ids.SessionID(session), "and the docs"
			b, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", msgSpec, queue.Links{})
			if err != nil || b.Links.Steer != queue.SteerOffered {
				t.Fatalf("message: steer %q %v, want offered", b.Links.Steer, err)
			}
			if delivered {
				notes, err := q.AttemptNotes(r.ID, at.ID, at.Number)
				if err != nil || len(notes) != 1 {
					t.Fatalf("notes %+v %v", notes, err)
				}
				if got, err := q.ClaimNotes(r.ID, at.ID, at.Number, []int64{notes[0].ID}); err != nil || len(got) != 1 {
					t.Fatalf("claim %v %v", got, err)
				}
				end(a, at, []int64{notes[0].ID})
			} else {
				end(a, at, nil)
				end(b, run(b), nil)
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
			fire()
			ends, err := st.EventsOfKind(string(event.TurnEnded), 0, 50)
			if err != nil {
				t.Fatal(err)
			}
			var bEnded bool
			for _, e := range ends {
				bEnded = bEnded || e.Turn == b.Turn
			}
			if bEnded == delivered {
				t.Fatalf("turn.ended for the message: %v, want %v", bEnded, !delivered)
			}
			list, err := q.List(queue.DefaultTeam, queue.Filter{Session: "s_target"}, 10)
			if err != nil {
				t.Fatal(err)
			}
			var toldA, toldB bool
			for _, j := range list {
				if j.Links.ResultOf == nil {
					continue
				}
				toldA = toldA || strings.Contains(j.Spec.Prompt, a.Turn)
				toldB = toldB || strings.Contains(j.Spec.Prompt, b.Turn)
			}
			if delivered && (toldB || !toldA) {
				t.Fatalf("asker told of the message %v, of the turn given it %v; want only the turn", toldB, toldA)
			}
			if !delivered && !toldB {
				t.Fatal("the asker was not told of the message that ran as a turn")
			}
		})
	}
}
