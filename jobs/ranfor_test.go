package jobs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// A command line's delivered result says how long its turn ran as the record
// holds it: from the turn's turn.started to its run's end. A runner's own
// clock counts only its last attempt, so a result's duration_ms is not read
// (2026-12-20: t_71f823a2e65f8307, recorded 04:44:54 to 05:31:45, was
// delivered as "Ran for: 3m23s").
func TestCommandResultRanForIsTheRecordsSpan(t *testing.T) {
	q, st := openQS(t)
	// New wires the queue's reads of the record, as control does.
	if _, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Record: st}); err != nil {
		t.Fatal(err)
	}
	cmd, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "shell", Folder: "/x", Prompt: "make gate"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	asking, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "ask"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, cmd.Turn, asking.Session, "", queue.Maker{Session: asking.Session, Turn: asking.Turn}); err != nil {
		t.Fatal(err)
	}
	// The record's start and end, 47 minutes apart on the test's clock.
	start := time.Date(2026, 12, 20, 4, 44, 54, 0, time.UTC)
	end := time.Date(2026, 12, 20, 5, 31, 45, 0, time.UTC)
	for _, e := range []event.Event{
		{ID: "started", Kind: event.TurnStarted, Time: start, Session: cmd.Session, Turn: cmd.Turn, Harness: "shell"},
		{ID: "run", Kind: event.RunStarted, Time: start, Session: cmd.Session, Turn: cmd.Turn, Hold: "h1"},
		{ID: "ran", Kind: event.RunEnded, Time: end, Session: cmd.Session, Turn: cmd.Turn, Hold: "h1", ExitCode: new(0)},
	} {
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	// The runner's last attempt says it ran 3m23s.
	r2 := newRunner(t, q)
	jb, a, ok, err := q.Take(r2.ID, testLease, queue.LaneInteractive)
	if err != nil || !ok || jb.ID != cmd.ID {
		t.Fatalf("take: %s ok=%v err=%v, want the command's turn", jb.ID, ok, err)
	}
	if _, _, err := q.Start(r2.ID, a.ID, a.Number, testLease); err != nil {
		t.Fatal(err)
	}
	res, _ := json.Marshal(queue.Result{Session: cmd.Session, ExitCode: new(0), Output: "ok\n", OutputBytes: 3, DurationMS: 203000, State: "completed"})
	if _, err := q.End(r2.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished, Result: res}); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FireOns(queue.DefaultTeam, func(s string) (bool, error) { return s == cmd.Turn, nil }, nil, nil, nil); err != nil || n != 1 {
		t.Fatalf("FireOns: %d %v, want one delivery", n, err)
	}
	list, err := q.List(queue.DefaultTeam, queue.Filter{Session: asking.Session}, 10)
	if err != nil {
		t.Fatal(err)
	}
	var prompt string
	for _, d := range list {
		if d.Links.ResultOf != nil {
			prompt = d.Spec.Prompt
		}
	}
	if !strings.Contains(prompt, "Ran for: 46m51s\n") || strings.Contains(prompt, "3m23s") {
		t.Fatalf("the delivered result does not say the record's 46m51s:\n%s", prompt)
	}
}
