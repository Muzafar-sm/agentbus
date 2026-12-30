package api

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// machineOf is turn's machine in session, read alone, in the whole list and in
// its session's list, which must agree.
func machineOf(t *testing.T, e *env, session, turn string) string {
	t.Helper()
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/"+turn+"?session="+session, &one); code != 200 {
		t.Fatalf("GET turn %s: %d", turn, code)
	}
	for _, path := range []string{"/api/v0/turns", "/api/v0/turns?session=" + session} {
		var list TurnList
		if code := getJSON(t, e, path, &list); code != 200 {
			t.Fatalf("GET %s: %d", path, code)
		}
		found := false
		for _, row := range list.Turns {
			if row.ID != turn || row.Session != session {
				continue
			}
			found = true
			if row.Machine != one.Turn.Machine {
				t.Errorf("turn %s: machine %q in %s, %q alone", turn, row.Machine, path, one.Turn.Machine)
			}
		}
		if !found {
			t.Fatalf("GET %s lacks turn %s", path, turn)
		}
	}
	return one.Turn.Machine
}

// A turn that was taken names the runner of its latest turn.taken, whatever
// became of that machine.
func TestATakenTurnNamesItsMachine(t *testing.T) {
	t.Parallel()
	var later atomic.Int64 // how far the queue's clock is ahead
	e := newJobsEnvAt(t, func() time.Time { return time.Now().Add(time.Duration(later.Load())) })
	const one, two = "con_00000000000000a1", "con_00000000000000a2"
	now, code := time.Now().UTC(), 0
	n := 0
	add := func(ev event.Event) {
		n++
		ev.ID, ev.Time = "e"+string(rune('A'+n)), now
		appendAll(t, e.store, ev)
	}
	taken := func(session, turn, runner string) {
		add(event.Event{Kind: event.TurnTaken, Turn: turn, JobSession: session, Runner: runner})
	}
	started := func(session, turn string) {
		add(event.Event{Kind: event.TurnStarted, Session: session, Turn: turn, Text: "hi", Harness: "claude"})
		add(event.Event{Kind: event.RunStarted, Session: session, Turn: turn, Hold: "h_" + session + turn, Harness: "claude"})
	}
	ended := func(session, turn string) {
		add(event.Event{Kind: event.RunEnded, Session: session, Turn: turn, Hold: "h_" + session + turn, ExitCode: &code})
	}
	taken("s1", "t_done", one)
	started("s1", "t_done")
	ended("s1", "t_done")
	taken("s1", "t_runs", two)
	started("s1", "t_runs")
	taken("s1", "t_twice", one)
	taken("s1", "t_twice", two)
	started("s1", "t_twice")
	// One turn id in two sessions: each has its own.
	taken("s1", "t_same", one)
	started("s1", "t_same")
	taken("s2", "t_same", two)
	started("s2", "t_same")
	// A sign-in's id is no machine, and a record from before 0.7.2 names none.
	taken("s1", "t_signin", "run_00000000000000a1")
	started("s1", "t_signin")
	started("s1", "t_old")

	check := func(when string) {
		t.Helper()
		for _, c := range []struct{ session, turn, want string }{
			{"s1", "t_done", one}, {"s1", "t_runs", two}, {"s1", "t_twice", two},
			{"s1", "t_same", one}, {"s2", "t_same", two}, {"s1", "t_signin", ""}, {"s1", "t_old", ""},
		} {
			if got := machineOf(t, e, c.session, c.turn); got != c.want {
				t.Errorf("%s: %s in %s: machine %q, want %q", when, c.turn, c.session, got, c.want)
			}
		}
	}
	check("no runner known")
	if _, err := e.q.RegisterRunner(queue.DefaultTeam, "one", nil, queue.HashToken("tok_one"), &queue.Capabilities{Machine: one}); err != nil {
		t.Fatal(err)
	}
	check("a runner online")
	later.Store(int64(2 * queue.RunnerFresh)) // it went offline
	if err := e.q.RemoveRunner(queue.DefaultTeam, one); err != nil {
		t.Fatal(err)
	}
	check("its machine removed")
}

// A turn that waits names the machine that will run it when only one may take
// it, by its job or by its session's earlier work, and none otherwise, with a
// runner online or not. Stopped before a runner started on it, it ran nowhere.
func TestAWaitingTurnNamesOnlyAFixedMachine(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	const machine = "con_00000000000000aa"
	r, err := e.q.RegisterRunner(queue.DefaultTeam, "one", nil, queue.HashToken("tok_one"), &queue.Capabilities{Machine: machine, Scratch: true,
		Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}})
	if err != nil {
		t.Fatal(err)
	}
	ask := func(sp queue.Spec) queue.Job {
		t.Helper()
		sp.Harness, sp.AgentID, sp.AgentBox, sp.Prompt = "claude", "claude", "asker", "p"
		j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", sp, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	want := func(what string, j queue.Job, machine string) {
		t.Helper()
		if got := machineOf(t, e, j.Session, j.Turn); got != machine {
			t.Errorf("%s: machine %q, want %q", what, got, machine)
		}
	}
	// The only runner online is another machine's: it is no guess either way.
	fixed := ask(queue.Spec{FolderRef: "fld_0123456789abcdef", Machine: "con_00000000000000bb"})
	want("a job that names its machine", fixed, "con_00000000000000bb")
	first := ask(queue.Spec{Session: "s_free", Workspace: "s_free", Scratch: "s_free"})
	want("a job any machine may take", first, "")

	j, a, ok, err := e.q.Take(r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || j.ID != first.ID {
		t.Fatalf("take: %+v %v", j, err)
	}
	want("taken, not started", first, "")
	if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished, Session: j.Session, Result: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	next := ask(queue.Spec{Session: "s_free", Workspace: "s_free", Scratch: "s_free"})
	want("the next turn of a session that worked there", next, machine)
	if _, err := e.q.Cancel(queue.DefaultTeam, fixed.ID); err != nil {
		t.Fatal(err)
	}
	want("stopped before it started", fixed, "")
}
