package queue

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
)

// timerRig is a queue with a test clock and what the control loop hands
// FireTimers: a start that makes a turn as the API does.
type timerRig struct {
	t       *testing.T
	q       *Queue
	c       *clock
	key     string
	refuse  string // why start refuses
	fault   error  // what start fails with
	started []Job
	told    []Skip
}

func newTimerRig(t *testing.T) *timerRig {
	q, c := open(t)
	k, err := q.CreateKey(DefaultTeam, "timers", policy.Spec{}, nil, "hash-timers", c.now())
	if err != nil {
		t.Fatal(err)
	}
	return &timerRig{t: t, q: q, c: c, key: k.ID}
}

func (x *timerRig) timer(every string) On {
	x.t.Helper()
	o, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: every, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key})
	if err != nil {
		x.t.Fatal(err)
	}
	return o
}

func (x *timerRig) ask(_ On, f Firing) (string, error) {
	if x.refuse != "" || x.fault != nil {
		return x.refuse, x.fault
	}
	j, created, err := x.q.CreateAskedTurn(DefaultTeam, Asked{Key: f.Key(), Sent: "sent", Fire: &f}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{KeyID: x.key})
	if err == nil && created {
		x.started = append(x.started, j)
	}
	return "", err
}

func (x *timerRig) tick() int {
	x.t.Helper()
	n, err := x.q.FireTimers(DefaultTeam, x.ask)
	if err != nil && !errors.Is(err, x.fault) {
		x.t.Fatal(err)
	}
	x.record()
	return n
}

// record writes the skips due for the record, as control does (jobs.RecordDue).
func (x *timerRig) record() {
	x.t.Helper()
	due, err := x.q.DueFacts(1000)
	if err != nil {
		x.t.Fatal(err)
	}
	for _, d := range due {
		if d.What != DueOnSkipped {
			continue
		}
		x.told = append(x.told, *d.On.Skipped)
		if err := x.q.KeepDue(d); err != nil {
			x.t.Fatal(err)
		}
	}
}

// end ends the turn started last.
func (x *timerRig) end() {
	x.t.Helper()
	if _, err := x.q.Cancel(DefaultTeam, x.started[len(x.started)-1].ID); err != nil {
		x.t.Fatal(err)
	}
}

func (x *timerRig) get(id string) On {
	x.t.Helper()
	o, err := x.q.GetOn(DefaultTeam, id)
	if err != nil {
		x.t.Fatal(err)
	}
	return o
}

func (x *timerRig) reasons() (out []string) {
	for _, s := range x.told {
		out = append(out, s.Reason)
	}
	return out
}

// A due timer starts one turn, and its due time moves in the same write. The
// turn names the timer, its due time and the key that asked, and has the time
// limit of a turn nobody watches.
func TestTimerFiresOnceWhenDue(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("30m")
	x.c.add(29 * time.Minute)
	if x.tick() != 0 {
		t.Fatal("it fired before it was due")
	}
	x.c.add(time.Minute + 5*time.Second)
	if x.tick() != 1 || x.tick() != 0 || len(x.started) != 1 {
		t.Fatalf("started %d turns, want one", len(x.started))
	}
	j, due := x.started[0], time.Unix(0, o.Due).UTC()
	if f := j.Links.Fired; f == nil || f.On != o.ID || !f.Due.Equal(due) || j.Links.KeyID != x.key {
		t.Errorf("the turn's links: %+v", j.Links)
	}
	if j.Spec.TimeLimit != AgentTurnMinutes*60 {
		t.Errorf("its time limit is %d s", j.Spec.TimeLimit)
	}
	if now := x.get(o.ID); now.Due != nanos(due.Add(30*time.Minute)) {
		t.Errorf("next due %s", time.Unix(0, now.Due).UTC())
	}
	if len(x.told) != 0 {
		t.Errorf("told of %v", x.told)
	}
}

// The write itself refuses a second turn for one on and one due time, under
// another key too, and one for a timer that was removed.
func TestOneDueTimeNeverStartsTwoTurns(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("1m")
	f := Firing{On: o.ID, Due: time.Unix(0, o.Due), next: time.Unix(0, o.Due).Add(time.Minute)}
	make := func(key string) error {
		_, _, err := x.q.CreateAskedTurn(DefaultTeam, Asked{Key: key, Sent: "sent", Fire: &f}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{KeyID: x.key})
		return err
	}
	if err := make(f.Key()); err != nil {
		t.Fatal(err)
	}
	if err := make(f.Key()); err != nil {
		t.Fatalf("the same firing again: %v", err) // the turn it made
	}
	if err := make("other"); !errors.Is(err, errNotFired) {
		t.Fatalf("another turn of that due time: %v", err)
	}
	if err := x.q.RemoveOn(DefaultTeam, o.ID); err != nil {
		t.Fatal(err)
	}
	f.Due, f.next = f.next, f.next.Add(time.Minute)
	if err := make(f.Key()); !errors.Is(err, errNotFired) {
		t.Fatalf("a turn of a removed timer: %v", err)
	}
	var jobs int
	if err := x.q.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&jobs); err != nil || jobs != 1 {
		t.Fatalf("%d jobs %v, want one", jobs, err)
	}
}

// Control away across due times: none is made up for, the record is told once,
// of the first, and the timer follows its schedule from now. Each return is
// told. A due time less than a minute old is still kept.
func TestMissedDueTimeIsSkipped(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("10m")
	first := time.Unix(0, o.Due).UTC()
	x.c.add(35 * time.Minute)
	if x.tick() != 0 || x.tick() != 0 || len(x.told) != 1 {
		t.Fatalf("told %v, started %d", x.told, len(x.started))
	}
	if s := x.told[0]; s.Reason != SkipMissed || !s.Due.Equal(first) {
		t.Errorf("told %+v", s)
	}
	now := x.get(o.ID)
	if now.Due != nanos(first.Add(30*time.Minute)) || now.Skipped == nil || now.Skipped.Reason != SkipMissed {
		t.Errorf("the timer: due %s, skipped %+v", time.Unix(0, now.Due).UTC(), now.Skipped)
	}
	x.c.add(20 * time.Minute)
	x.tick()
	if got := x.reasons(); !slices.Equal(got, []string{SkipMissed, SkipMissed}) {
		t.Errorf("away twice: told %v", got)
	}
	x.c.add(time.Unix(0, x.get(o.ID).Due).Add(59 * time.Second).Sub(x.c.now()))
	if x.tick() != 1 || x.get(o.ID).Skipped != nil {
		t.Errorf("59 s late: started %d, skipped %+v", len(x.started), x.get(o.ID).Skipped)
	}
}

// While the turn before has not ended, a due time is skipped: told once, and
// counted. Once it ends, the next due time starts a turn, and a later overlap
// is told again.
func TestOverlapIsSkipped(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("1m")
	for range 4 {
		x.c.add(time.Minute)
		x.tick()
	}
	if len(x.started) != 1 || !slices.Equal(x.reasons(), []string{SkipOverlap}) {
		t.Fatalf("started %d, told %v", len(x.started), x.reasons())
	}
	if s := x.get(o.ID).Skipped; s == nil || s.Times != 3 {
		t.Errorf("skipped %+v, want 3 times", s)
	}
	x.end()
	x.c.add(time.Minute)
	x.tick()
	x.c.add(time.Minute)
	x.tick()
	if len(x.started) != 2 || !slices.Equal(x.reasons(), []string{SkipOverlap, SkipOverlap}) {
		t.Errorf("after it ended: started %d, told %v", len(x.started), x.reasons())
	}
}

// A turn that failed as its vendor could not be reached goes on in a later turn:
// until that one ends, the timer's work has not.
func TestATurnThatGoesOnIsAnOverlap(t *testing.T) {
	x := newTimerRig(t)
	r := runner(t, x.q, 1)
	x.timer("1m")
	x.c.add(time.Minute)
	x.tick()
	_, a := take(t, x.q, r)
	if _, _, err := x.q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	j := x.started[0]
	goesOn, _, err := x.q.CreateTurnLinked(DefaultTeam, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: j.Spec.Session, Prompt: "go on"}, Links{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// As End leaves the two (continueTurn).
	for _, c := range []struct {
		sql  string
		args []any
	}{
		{`UPDATE jobs SET state = ?, reason = ?, ended = ? WHERE id = ?`, []any{Failed, ReasonContinued, nanos(x.c.now()), j.ID}},
		{`UPDATE jobs SET session = ?, links = json_object('retry', json_object('of', ?, 'first', ?, 'try', 1)) WHERE id = ?`, []any{j.Session, j.Turn, j.Turn, goesOn.ID}},
	} {
		if _, err := x.q.db.Exec(c.sql, c.args...); err != nil {
			t.Fatal(err)
		}
	}
	x.c.add(time.Minute)
	x.tick()
	if len(x.started) != 1 || !slices.Equal(x.reasons(), []string{SkipOverlap}) {
		t.Fatalf("while it goes on: started %d, told %v", len(x.started), x.reasons())
	}
	if _, err := x.q.db.Exec(`UPDATE jobs SET state = ?, ended = ? WHERE id = ?`, Finished, nanos(x.c.now()), goesOn.ID); err != nil {
		t.Fatal(err)
	}
	x.c.add(time.Minute)
	if x.tick() != 1 {
		t.Fatalf("once it ended: told %v", x.reasons())
	}
}

// An hourly timer refused every time writes one event and no job in a week. A
// new cause is told, and the timer goes on: it starts its turn once it may.
func TestARefusedTimerDoesNotFillTheRecord(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("1h")
	x.refuse = "the agent was removed"
	for range 7 * 24 {
		x.c.add(time.Hour)
		x.tick()
	}
	if len(x.told) != 1 || x.told[0].Reason != SkipRefused || x.told[0].Error != x.refuse {
		t.Fatalf("told %+v", x.told)
	}
	if s := x.get(o.ID).Skipped; s.Times != 7*24 {
		t.Errorf("counted %d", s.Times)
	}
	var jobs, fires int
	if err := x.q.db.QueryRow(`SELECT (SELECT COUNT(*) FROM jobs), (SELECT COUNT(*) FROM on_fires)`).Scan(&jobs, &fires); err != nil || jobs+fires != 0 {
		t.Errorf("%d jobs and %d fires %v, want none", jobs, fires, err)
	}
	x.refuse = "the key may not start it"
	x.c.add(time.Hour)
	x.tick()
	if len(x.told) != 2 {
		t.Errorf("another cause: told %d times", len(x.told))
	}
	x.refuse = ""
	x.c.add(time.Hour)
	if x.tick() != 1 {
		t.Error("it did not go on")
	}
}

// A fault leaves the due time where it is, so the next tick tries again, and
// holds back no other timer.
func TestAFaultIsTriedAgain(t *testing.T) {
	x := newTimerRig(t)
	o, other := x.timer("30m"), x.timer("30m")
	x.c.add(30 * time.Minute)
	fault := errors.New("a fault")
	n, err := x.q.FireTimers(DefaultTeam, func(on On, f Firing) (string, error) {
		if on.ID == o.ID {
			return "", fault
		}
		return x.ask(on, f)
	})
	if n != 1 || !errors.Is(err, fault) || x.get(o.ID).Due != o.Due || x.get(other.ID).Due == other.Due {
		t.Fatalf("started %d, %v", n, err)
	}
	if x.tick() != 1 {
		t.Fatal("the next tick did not try again")
	}
}

// Codex review t_4ff7740102c6737b, P2: a due time told as skipped never fires,
// wherever control stops. The skip and the move of the due time are one write;
// the record hears after it, and until it has, the timer does nothing more.
func TestASkippedDueTimeNeverFires(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("1m")
	x.c.add(time.Minute)
	x.tick()
	x.c.add(time.Minute)
	skipped := x.get(o.ID).Due
	if _, err := x.q.FireTimers(DefaultTeam, x.ask); err != nil { // an overlap, not yet in the record
		t.Fatal(err)
	}
	if x.get(o.ID).Due == skipped {
		t.Fatal("the due time did not move with its skip")
	}
	x.end()
	if n, err := x.q.FireTimers(DefaultTeam, x.ask); n != 0 || err != nil {
		t.Fatalf("the skipped due time fired: %d %v", n, err)
	}
	x.c.add(time.Minute)
	if n, err := x.q.FireTimers(DefaultTeam, x.ask); n != 0 || err != nil {
		t.Fatalf("it went on with a skip the record does not hold: %d %v", n, err)
	}
	if x.tick() != 0 || len(x.told) != 1 || !x.told[0].Due.Equal(time.Unix(0, skipped)) {
		t.Fatalf("told %+v", x.told)
	}
	if x.tick() != 1 {
		t.Fatal("it did not go on once the record held the skip")
	}
}

// A stop of control after the write that fires a timer, before a runner took
// the turn: the turn waits, and the timer starts no other for that time.
func TestAStopAfterTheWriteKeepsTheTurn(t *testing.T) {
	x := newTimerRig(t)
	o := x.timer("30m")
	x.c.add(30 * time.Minute)
	x.tick()
	var seq int
	var name, path string
	if err := x.q.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &name, &path); err != nil {
		t.Fatal(err)
	}
	if err := x.q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err := Open(path, x.c.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	x.q = q
	if x.tick() != 0 {
		t.Fatal("a second turn for one due time")
	}
	if j, err := q.Get(DefaultTeam, x.started[0].ID); err != nil || j.State != Queued || j.Links.Fired == nil {
		t.Fatalf("the turn: %+v %v", j, err)
	}
	if now := x.get(o.ID); now.Due != nanos(time.Unix(0, o.Due).Add(30*time.Minute)) {
		t.Errorf("next due %s", time.Unix(0, now.Due).UTC())
	}
}

// Revoking a key ends the timers that ask with it, and with a key below it, in
// the same write, and tells the record. Another key's go on.
func TestARevokedKeyEndsItsTimers(t *testing.T) {
	x := newTimerRig(t)
	below, err := x.q.CreateKey(DefaultTeam, "below", policy.Spec{}, byRef(x.key), "hash-below", x.c.now())
	if err != nil {
		t.Fatal(err)
	}
	other, err := x.q.CreateKey(DefaultTeam, "other", policy.Spec{}, nil, "hash-other", x.c.now())
	if err != nil {
		t.Fatal(err)
	}
	own := x.timer("1h")
	key := x.key
	x.key = below.ID
	under := x.timer("1h")
	x.key = other.ID
	stays := x.timer("1h")
	keys, ons, err := x.q.MadeBelow(DefaultTeam, key)
	if err != nil || len(keys) != 1 || len(ons) != 2 {
		t.Fatalf("a revoke would end %d keys and %d ons, %v", len(keys), len(ons), err)
	}
	for {
		due, err := x.q.DueFacts(100)
		if err != nil {
			t.Fatal(err)
		}
		if len(due) == 0 {
			break
		}
		for _, d := range due {
			if err := x.q.KeepDue(d); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := x.q.RevokeKey(DefaultTeam, key); err != nil {
		t.Fatal(err)
	}
	live, err := x.q.ListOns(DefaultTeam)
	if err != nil || len(live) != 1 || live[0].ID != stays.ID {
		t.Fatalf("live: %+v %v", live, err)
	}
	due, err := x.q.DueFacts(100)
	if err != nil {
		t.Fatal(err)
	}
	var ended []string
	for _, d := range due {
		if d.What == DueOnRemoved && d.Why == OnKeyEnded {
			ended = append(ended, d.ID)
		}
	}
	slices.Sort(ended)
	want := []string{own.ID, under.ID}
	slices.Sort(want)
	if !slices.Equal(ended, want) {
		t.Errorf("the record is told %v ended, want %v", ended, want)
	}
	x.c.add(time.Hour)
	if x.tick() != 1 || x.started[0].Links.Fired.On != stays.ID {
		t.Errorf("fired: %+v", x.started)
	}
}

// An idempotency key names the timer it made; with other fields, or for an on
// of another kind, it is a conflict.
func TestTimerIdempotencyKey(t *testing.T) {
	x := newTimerRig(t)
	reg := func(every string) (On, error) {
		return x.q.RegisterTimer(DefaultTeam, Timer{Every: every, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "k1", Maker{Key: x.key})
	}
	o, err := reg("1h")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := reg("1h"); err != nil || again.ID != o.ID {
		t.Errorf("again: %+v %v", again, err)
	}
	if _, err := reg("2h"); !errors.Is(err, ErrKeyConflict) {
		t.Errorf("another interval: %v", err)
	}
	if _, err := x.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_a"}, "s_b", "", "k1", Maker{Key: x.key}, 0); !errors.Is(err, ErrKeyConflict) {
		t.Errorf("an on over a session: %v", err)
	}
}

// An ons table from 0.7.5 has no timer columns: once opened, its ons read as
// they were and fire as before, and a timer goes in beside them.
func TestOnsFrom075ReadAndFire(t *testing.T) {
	x := newReportRig(t, OnReportEvery)
	before, err := x.q.GetOn(DefaultTeam, x.on.ID)
	if err != nil {
		t.Fatal(err)
	}
	x.reopen(`DROP TRIGGER ons_made`, `DROP TRIGGER ons_ended`, `DROP TRIGGER jobs_asked`, `DROP TRIGGER jobs_asked_taken`, `DROP TRIGGER jobs_asked_shown`,
		`DROP TRIGGER jobs_running`, `DROP TRIGGER logins_asked`, `DROP TRIGGER logins_over`, `DROP TRIGGER runners_gone`, `DROP TRIGGER runners_back`,
		`DROP TRIGGER runners_named`, `DROP INDEX ons_timers`, `DROP INDEX ons_skip_due`, `ALTER TABLE ons DROP COLUMN skip_due`,
		`ALTER TABLE ons DROP COLUMN timer`, `ALTER TABLE ons DROP COLUMN due`, `ALTER TABLE ons DROP COLUMN skipped`)
	if after, err := x.q.GetOn(DefaultTeam, x.on.ID); err != nil || !reflect.DeepEqual(after, before) {
		t.Fatalf("read as %+v %v, was %+v", after, err, before)
	}
	if n, err := x.q.FireTimers(DefaultTeam, nil); n != 0 || err != nil {
		t.Fatalf("an old on read as a timer: %d %v", n, err)
	}
	a := x.start(x.builder)
	x.end(a, x.builder, Finished)
	x.fire()
	if got := x.heard(); len(got) != 1 || got[0].Links.ResultOf.Turn != x.builder.Turn {
		t.Fatalf("heard %+v", got)
	}
	root, err := rootOf(x.q.db, DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: root, Turn: json.RawMessage(`{}`)}, "", "", Maker{Key: root}); err != nil {
		t.Fatal(err)
	}
}

// A one-time timer starts its turn once at its time, then ends as fired and
// leaves the live list.
func TestOneTimeTimerFiresOnceAndEnds(t *testing.T) {
	x := newTimerRig(t)
	due := x.c.now().Add(30 * time.Minute).UTC()
	o, err := x.q.RegisterTimer(DefaultTeam, Timer{At: due.Format(time.RFC3339), Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key})
	if err != nil {
		t.Fatal(err)
	}
	if o.Due != nanos(due) || !o.FirstDue().Equal(due) {
		t.Fatalf("due %d, first %s, want %s", o.Due, o.FirstDue(), due)
	}
	x.c.add(29 * time.Minute)
	if x.tick() != 0 {
		t.Fatal("it fired before its time")
	}
	x.c.add(time.Minute)
	if x.tick() != 1 || x.tick() != 0 || len(x.started) != 1 {
		t.Fatalf("started %d turns, want one", len(x.started))
	}
	live, err := x.q.ListOns(DefaultTeam)
	if err != nil || len(live) != 0 {
		t.Fatalf("live after firing: %+v %v", live, err)
	}
	x.c.add(time.Hour)
	if x.tick() != 0 || len(x.started) != 1 {
		t.Fatalf("fired again: %d turns", len(x.started))
	}
	var endedWhy string
	dueFacts, err := x.q.DueFacts(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dueFacts {
		if d.What == DueOnRemoved && d.ID == o.ID {
			endedWhy = d.Why
		}
	}
	if endedWhy != OnFired {
		t.Errorf("on.removed reason = %q, want %q", endedWhy, OnFired)
	}
}

// A one-time timer is never missed: if control was away past its due time, it
// starts its turn once when control is back, and is then over.
func TestOneTimeTimerFiresWhenBackAfterDowntime(t *testing.T) {
	x := newTimerRig(t)
	due := x.c.now().Add(10 * time.Minute).UTC()
	o, err := x.q.RegisterTimer(DefaultTeam, Timer{At: due.Format(time.RFC3339), Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key})
	if err != nil {
		t.Fatal(err)
	}
	x.c.add(3 * time.Hour)
	if x.tick() != 1 || x.tick() != 0 || len(x.started) != 1 || len(x.told) != 0 {
		t.Fatalf("started %d, told %+v", len(x.started), x.told)
	}
	if j := x.started[0]; j.Links.Fired == nil || j.Links.Fired.On != o.ID || !j.Links.Fired.Due.Equal(due) {
		t.Errorf("links: %+v", j.Links)
	}
	if live, err := x.q.ListOns(DefaultTeam); err != nil || len(live) != 0 {
		t.Fatalf("live: %+v %v", live, err)
	}
}

// A one-time timer refused when due records the skip and ends; a fault leaves
// it live to try again on the next tick, even more than a minute later.
func TestOneTimeTimerRefusedAndFault(t *testing.T) {
	x := newTimerRig(t)
	due1 := x.c.now().Add(10 * time.Minute).UTC()
	o1, err := x.q.RegisterTimer(DefaultTeam, Timer{At: due1.Format(time.RFC3339), Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key})
	if err != nil {
		t.Fatal(err)
	}
	x.refuse = "the agent was removed"
	x.c.add(10 * time.Minute)
	if x.tick() != 0 || len(x.told) != 1 || x.told[0].Reason != SkipRefused || x.told[0].Error != x.refuse {
		t.Fatalf("refused: told %+v", x.told)
	}
	if live, err := x.q.ListOns(DefaultTeam); err != nil || len(live) != 0 {
		t.Fatalf("still live after refusal: %+v %v", live, err)
	}
	if x.tick() != 0 || len(x.told) != 1 {
		t.Fatalf("looped after refusal: told %+v", x.told)
	}
	// Check that o1 ended with OnFired.
	var endedWhy string
	dueFacts, err := x.q.DueFacts(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dueFacts {
		if d.What == DueOnRemoved && d.ID == o1.ID {
			endedWhy = d.Why
		}
	}
	if endedWhy != OnFired {
		t.Errorf("ended reason = %q, want %q", endedWhy, OnFired)
	}

	// A fault tries again on a later tick, even past timerLate.
	x.refuse = ""
	due2 := x.c.now().Add(10 * time.Minute).UTC()
	if _, err := x.q.RegisterTimer(DefaultTeam, Timer{At: due2.Format(time.RFC3339), Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key}); err != nil {
		t.Fatal(err)
	}
	x.fault = errors.New("queue full")
	x.c.add(10 * time.Minute)
	if x.tick() != 0 {
		t.Fatal("started despite fault")
	}
	x.fault = nil
	x.c.add(5 * time.Minute)
	if x.tick() != 1 || len(x.started) != 1 {
		t.Fatalf("after fault cleared: started %d", len(x.started))
	}
}

// A one-time timer in the past is refused when made; a retry with the same
// idempotency key after its time has passed returns the timer it made.
func TestOneTimeTimerPastAndIdempotency(t *testing.T) {
	x := newTimerRig(t)
	past := x.c.now().Add(-time.Minute).UTC().Format(time.RFC3339)
	var bad *ScheduleError
	if _, err := x.q.RegisterTimer(DefaultTeam, Timer{At: past, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key}); !errors.As(err, &bad) || bad.Why != errAtPast {
		t.Fatalf("past: %v, want %v", err, errAtPast)
	}
	nowStr := x.c.now().UTC().Format(time.RFC3339)
	if _, err := x.q.RegisterTimer(DefaultTeam, Timer{At: nowStr, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key}); !errors.As(err, &bad) || bad.Why != errAtPast {
		t.Fatalf("now: %v, want %v", err, errAtPast)
	}
	future := x.c.now().Add(5 * time.Minute).UTC().Format(time.RFC3339)
	reg := func(atStr string) (On, error) {
		return x.q.RegisterTimer(DefaultTeam, Timer{At: atStr, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "once-k1", Maker{Key: x.key})
	}
	o, err := reg(future)
	if err != nil {
		t.Fatal(err)
	}
	x.c.add(10 * time.Minute)
	if x.tick() != 1 {
		t.Fatal("did not fire")
	}
	// Retry after at has passed and fired: returns the same on.
	if again, err := reg(future); err != nil || again.ID != o.ID {
		t.Fatalf("retry after firing: %+v %v", again, err)
	}
	if _, err := reg(x.c.now().Add(time.Hour).UTC().Format(time.RFC3339)); !errors.Is(err, ErrKeyConflict) {
		t.Errorf("different at with same key: %v, want ErrKeyConflict", err)
	}

	// Revoking a key ends its pending one-time timer with OnKeyEnded.
	pendingDue := x.c.now().Add(time.Hour).UTC().Format(time.RFC3339)
	pending, err := x.q.RegisterTimer(DefaultTeam, Timer{At: pendingDue, Key: x.key, Turn: json.RawMessage(`{"prompt":"hi"}`)}, "", "", Maker{Key: x.key})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.q.RevokeKey(DefaultTeam, x.key); err != nil {
		t.Fatal(err)
	}
	if live, err := x.q.ListOns(DefaultTeam); err != nil || len(live) != 0 {
		t.Fatalf("live after key revoke: %+v %v", live, err)
	}
	var revokeWhy string
	dueFacts, err := x.q.DueFacts(100)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dueFacts {
		if d.What == DueOnRemoved && d.ID == pending.ID {
			revokeWhy = d.Why
		}
	}
	if revokeWhy != OnKeyEnded {
		t.Errorf("revoked key on.removed reason = %q, want %q", revokeWhy, OnKeyEnded)
	}
}
