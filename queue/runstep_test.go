package queue

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// runRig is a queue whose runs are stopped by the test's word.
type runRig struct {
	*timerRig
	stopped map[string]bool
	keys    map[string][]string // those each run belongs to
}

func newRunRig(t *testing.T) *runRig {
	x := &runRig{timerRig: newTimerRig(t), stopped: map[string]bool{}, keys: map[string][]string{}}
	x.q.ReadRunStoppedWith(func(run string) (bool, error) { return x.stopped[run], nil })
	return x
}

// step is the turn step s of run asks for.
func (x *runRig) step(run, s string) Job {
	x.t.Helper()
	ask := &StepAsk{Step: Step{Automation: "a", Run: run, Step: s}, Open: func() error { return nil }, From: Cause{Owners: x.keys[run]}}
	j, _, err := x.q.CreateAskedTurn(DefaultTeam, Asked{Key: run + "." + s, Scope: StepScope(run), Sent: s, Step: ask}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{KeyID: x.key})
	if err != nil {
		x.t.Fatal(err)
	}
	return j
}

// below makes a turn with links l.
func (x *runRig) below(l Links) (Job, error) {
	j, _, err := x.q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, l)
	return j, err
}

func askedBy(j Job) Links {
	c := &Chain{Root: j.Tree, Depth: 1, By: j.Turn, BySession: j.Session}
	if up := j.Links.Chain; up != nil {
		c.Depth = up.Depth + 1
	}
	return Links{Chain: c}
}

func (x *runRig) must(l Links) Job {
	x.t.Helper()
	j, err := x.below(l)
	if err != nil {
		x.t.Fatal(err)
	}
	return j
}

// stop is a stop of run, in the record and then here.
func (x *runRig) stop(run string) error {
	x.stopped[run] = true
	return x.q.Stop(DefaultTeam, nil, "", func() ([]string, error) { return []string{run}, nil })
}

func (x *runRig) want(what string, j Job, state string) {
	x.t.Helper()
	if got := get(x.t, x.q, j.ID); got.State != state {
		x.t.Errorf("%s is %s, want %s", what, got.State, state)
	}
}

// Each way a turn is caused by another is below it: asked for, hearing a result
// for it, going on with it, and started by a timer it made. A turn that only
// hears what a step ended with is not. Of each, a turn that waits is stopped,
// and none is made after the stop.
func TestAStopFollowsEveryLink(t *testing.T) {
	x := newRunRig(t)
	older := x.must(Links{})
	step := x.step("ar_1", "one")
	other := x.step("ar_2", "one")
	o, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: x.key, Turn: json.RawMessage(`{}`)}, "", "", Maker{Session: step.Session, Turn: step.Turn})
	if err != nil {
		t.Fatal(err)
	}
	child := x.must(askedBy(step))
	links := map[string]Links{
		"asked for":       askedBy(child),
		"hears a result":  {MadeBy: child.Turn, ResultOf: &ResultOf{Turn: other.Turn}},
		"goes on with it": {Retry: &Retry{Of: child.Turn, First: child.Turn, Try: 1}},
		"a timer's":       {Fired: &Fired{On: o.ID, Due: time.Unix(0, o.Due)}},
	}
	beside := map[string]Links{
		"the other run's":            askedBy(other),
		"one that watched the step":  {MadeBy: older.Turn, ResultOf: &ResultOf{Turn: step.Turn}},
		"one a key's on made":        {MadeBy: x.key, ResultOf: &ResultOf{Turn: step.Turn}},
		"the person's":               {},
		"one an older turn asks for": askedBy(older),
	}
	waits, stays := map[string]Job{}, map[string]Job{}
	for what, l := range links {
		waits[what] = x.must(l)
	}
	for what, l := range beside {
		stays[what] = x.must(l)
	}
	for range 2 { // a stop repeated is the same
		if err := x.stop("ar_1"); err != nil {
			t.Fatal(err)
		}
	}
	x.want("the step's", step, Cancelled)
	x.want("the child", child, Cancelled)
	x.want("the other run's step", other, Queued)
	for what, j := range waits {
		x.want(what, j, Cancelled)
		if _, err := x.below(links[what]); !errors.Is(err, ErrRunEnded) {
			t.Errorf("%s, after the stop: %v", what, err)
		}
	}
	for what, j := range stays {
		x.want(what, j, Queued)
		if _, err := x.below(beside[what]); err != nil {
			t.Errorf("%s, after the stop: %v", what, err)
		}
	}
}

// A result on its way to a turn below a stopped run is refused for good, so the
// on that brings it does not try again for ever.
func TestAResultBelowAStoppedRunIsRefused(t *testing.T) {
	x := newRunRig(t)
	x.q.ReadReplyWith(func(session, turn string) (string, error) { return "the answer", nil })
	step := x.step("ar_1", "one")
	x.stopped["ar_1"] = true
	why, err := x.q.DeliverRun(DefaultTeam, RunResult{Automation: "b", Run: "ar_2", Maker: Maker{Session: step.Session, Turn: step.Turn}, Prompt: "p"}, nil, nil)
	if err != nil || !strings.Contains(why, "was stopped") {
		t.Errorf("delivered: %q %v", why, err)
	}
}

// begin has a runner take job j, and starts it.
func (x *runRig) begin(r Runner, j Job) Attempt {
	x.t.Helper()
	got, a := take(x.t, x.q, r)
	if got.ID != j.ID {
		x.t.Fatalf("took %s, want %s", got.ID, j.ID)
	}
	if _, _, err := x.q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		x.t.Fatal(err)
	}
	return a
}

// A message of a run that a turn of the run is reading as the run is stopped
// cannot be taken back. Should that turn let it go, it ends there, and never
// runs: the stop is asked once.
func TestAStopReachesAClaimedMessage(t *testing.T) {
	x := newRunRig(t)
	step := x.step("ar_1", "one")
	r := runner(t, x.q, 1)
	busy := message(t, x.q, "", steerSpec("", "build it"), askedBy(step))
	if _, err := x.q.Cancel(DefaultTeam, step.ID); err != nil { // out of the runner's way
		t.Fatal(err)
	}
	at := x.begin(r, busy)
	held := message(t, x.q, busy.Session, steerSpec("", "and the docs"), askedBy(step))
	rest := x.must(askedBy(step))
	notes, err := x.q.AttemptNotes(r.ID, at.ID, at.Number)
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes %v %v", notes, err)
	}
	claim(t, x.q, r, at, notes[0].ID)
	if err := x.stop("ar_1"); err != nil {
		t.Fatal(err)
	}
	x.want("the held message", held, Queued)
	x.want("the rest", rest, Cancelled)
	if !get(t, x.q, busy.ID).CancelRequested {
		t.Error("the turn that reads it was not told to stop")
	}
	if _, err := x.q.End(r.ID, at.ID, at.Number, firstEnd(busy, Finish{Status: Cancelled})); err != nil {
		t.Fatal(err)
	}
	x.want("the message let go", held, Cancelled)
}

// The reads of a stop, and of every turn that is made, use their indexes.
func TestStopReadsUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	for _, c := range []struct {
		query string
		args  []any
		want  string
	}{
		{openWorkSQL, []any{`["ar_x"]`, DefaultTeam}, "carries_name (kind=? AND name=?)"},
		{stopOnsSQL, []any{1, OnRunStopped, `["ar_x"]`, DefaultTeam}, "carries_name (kind=? AND name=?)"},
		{turnCarriesSQL, []any{"t_x", DefaultTeam}, "jobs_turn (turn=?)"},
		{noteHeldSQL, []any{DefaultTeam, "job_x"}, "notes_held (team=? AND job=?)"},
		{jobKeysSQL + `turn = ? AND team = ?`, []any{"t_x", DefaultTeam}, "jobs_turn (turn=?)"},
		{onCarriesSQL, []any{"on_x", DefaultTeam}, "SEARCH c USING PRIMARY KEY (id=?)"},
	} {
		rows, err := q.db.Query("EXPLAIN QUERY PLAN "+c.query, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := closeRows(rows); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(plan, "|"), c.want) || slices.ContainsFunc(plan, func(d string) bool {
			return strings.HasPrefix(d, "SCAN") && !strings.HasPrefix(d, "SCAN json_each") && d != "SCAN CONSTANT ROW"
		}) {
			t.Errorf("%s: %q", c.query, plan)
		}
	}
}
