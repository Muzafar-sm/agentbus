package queue

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// #219: every ask_agent and run_command opens a session and
// leaves a standing on over it (api.reportBackOn). Control's tick read the
// record once per standing on and wrote a row per on for each turn that
// ended: on the person's control, 429 ons cost 4.6% CPU while idle on Dec 3,
// and there are over 600 now. The tick's work must follow the live set (ons
// holding a result), never the number of ons ever made.

// tickCost is what one tick did: record reads, ons looked at, rows written.
type tickCost struct{ reads, ons, rows int64 }

// measured is a report rig whose record reads and on looks are counted.
type measured struct {
	*reportRig
	reads, ons int64
}

func newMeasured(t *testing.T) *measured {
	t.Helper()
	m := &measured{reportRig: newReportRig(t, "")}
	read := m.read
	m.read = func(kind string, after int64, limit int) ([]RecordEvent, error) {
		m.reads++
		return read(kind, after, limit)
	}
	m.q.watchSeen = func(string) { m.ons++ }
	return m
}

// tick runs one check and says what it cost.
func (m *measured) tick() tickCost {
	m.t.Helper()
	changes := func() int64 {
		var n int64
		if err := m.q.db.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
			m.t.Fatal(err)
		}
		return n
	}
	m.reads, m.ons = 0, 0
	before := changes()
	if _, err := m.q.FireWatchOns(DefaultTeam, m.read, nil, nil, nil); err != nil {
		m.t.Fatal(err)
	}
	return tickCost{reads: m.reads, ons: m.ons, rows: changes() - before}
}

// standing registers n ons into the coordinator over sessions that have
// settled: nothing in flight, nothing held, as asks that reported leave them.
func (m *measured) standing(n int) {
	m.t.Helper()
	for i := range n {
		s := fmt.Sprintf("settled%04d", i)
		if _, err := m.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: s}, m.coord.Session, "", "",
			Maker{Session: m.coord.Session, Turn: m.coord.Turn}, m.last()); err != nil {
			m.t.Fatal(err)
		}
	}
}

// tickCosts builds a live set of one (the builder's on, holding its turn while
// its review runs) beside n settled ons, and measures an idle tick and a tick
// after a turn no on watches ended.
func tickCosts(t *testing.T, n int) (idle, unrelated tickCost) {
	m := newMeasured(t)
	m.standing(n)
	b1 := m.start(m.builder)
	review := m.ask(m.builder, 2)
	m.end(b1, m.builder, Finished)
	m.start(review) // the review runs: the builder's result is held
	m.tick()        // the builder's turn is read and held
	var held string
	if err := m.q.db.QueryRow(`SELECT COALESCE(held, '') FROM ons WHERE id = ?`, m.on.ID).Scan(&held); err != nil || held != m.builder.Turn {
		t.Fatalf("the builder's on holds %q, %v, want %s", held, err, m.builder.Turn)
	}
	idle = m.tick()
	other := job(t, m.q, "")
	runEnd(t, m.q, m.r, other)
	unrelated = m.tick()
	if got := m.heard(); len(got) != 0 {
		t.Fatalf("the coordinator heard %d with the review still out, want none", len(got))
	}
	return idle, unrelated
}

// The measure. Before the fix (main at d739019), at 200 settled ons: an idle
// tick read the record 200 times and a turn's end wrote 200 rows. Now both
// ticks cost the same with 600 settled ons as with none: one record read, the
// one on that holds a result, and at most the shared position written.
func TestWatchTickFollowsTheLiveSet(t *testing.T) {
	idle0, end0 := tickCosts(t, 0)
	idle, end := tickCosts(t, 600)
	t.Logf("idle tick: %+v with no settled ons, %+v with 600", idle0, idle)
	t.Logf("a turn no on watches ended: %+v with no settled ons, %+v with 600", end0, end)
	if idle != idle0 || end != end0 {
		t.Errorf("600 settled ons changed the tick's cost: idle %+v want %+v, end %+v want %+v", idle, idle0, end, end0)
	}
	if want := (tickCost{reads: 1, ons: 1, rows: 0}); idle != want {
		t.Errorf("an idle tick cost %+v, want %+v: one read, the one on holding a result, no write", idle, want)
	}
	if end.reads != 1 || end.ons != 1 || end.rows > 1 {
		t.Errorf("a turn no on watches cost %+v, want one read, one on, at most the position written", end)
	}
}

// startNext takes jobs, ending any other finished, until it takes want, and
// starts it.
func (m *measured) startNext(want Job) Attempt {
	m.t.Helper()
	for range 10 {
		j, a := take(m.t, m.q, m.r)
		if j.ID == want.ID {
			if _, _, err := m.q.Start(m.r.ID, a.ID, a.Number, lease); err != nil {
				m.t.Fatal(err)
			}
			return a
		}
		if _, _, err := m.q.Start(m.r.ID, a.ID, a.Number, lease); err != nil {
			m.t.Fatal(err)
		}
		m.end(a, j, Finished)
	}
	m.t.Fatalf("job %s was never taken", want.ID)
	return Attempt{}
}

// A done on that has reported and holds nothing is not looked at by later
// ticks, and still reports when its session gets more work: a new turn the
// coordinator asks of the builder, which asks a review and reads it. The
// coordinator hears once more, the last turn.
func TestSettledDoneOnFiresOnLaterWork(t *testing.T) {
	m := newMeasured(t)
	m.standing(50)
	b1 := m.start(m.builder)
	m.end(b1, m.builder, Finished)
	m.tick()
	m.tick()
	if got := m.heard(); len(got) != 1 || got[0].Links.ResultOf.Turn != m.builder.Turn {
		t.Fatalf("the coordinator heard %+v, want once, %s", got, m.builder.Turn)
	}
	for range 3 {
		if c := m.tick(); c.ons != 0 {
			t.Fatalf("a tick after the on reported looked at %d ons, want none", c.ons)
		}
	}

	again, _, err := m.q.CreateTurnLinked(DefaultTeam, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: ids.SessionID(m.builder.Session), Prompt: "again"},
		asked(m.coord.Session, m.coord.Turn, m.coord.Session, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	a := m.startNext(again)
	review := m.ask(again, 2)
	m.end(a, again, Finished)
	m.tick()
	m.tick()
	if got := m.heard(); len(got) != 1 {
		t.Fatalf("the builder's new turn ended with its review out: the coordinator heard %d, want still 1", len(got))
	}
	ra := m.startNext(review)
	m.end(ra, review, Finished)
	m.tick()
	read := m.into(string(m.builder.Session), review)
	ra = m.startNext(read)
	m.end(ra, read, Finished)
	m.tick()
	m.tick()
	var turns []string
	for _, d := range m.heard() {
		turns = append(turns, d.Links.ResultOf.Turn)
	}
	slices.Sort(turns)
	want := []string{m.builder.Turn, read.Turn}
	slices.Sort(want)
	if !slices.Equal(turns, want) {
		t.Fatalf("the coordinator heard the results of %v, want %v: the first turn, then the turn that read the review", turns, want)
	}
	for range 2 {
		if n, err := m.q.FireWatchOns(DefaultTeam, m.read, nil, nil, nil); err != nil || n != 0 {
			t.Fatalf("a later tick queued %d, %v, want none", n, err)
		}
	}
}

// Across a restart of control, for done and for every: a result whose turn
// ended before the restart is delivered once after it, a tick after a second
// restart sends nothing more, and a shared position whose write was lost
// (read again from the start) sends nothing twice.
func TestWatchResultsOnceAcrossARestart(t *testing.T) {
	for _, report := range []string{OnReportDone, OnReportEvery} {
		t.Run(report, func(t *testing.T) {
			x := newReportRig(t, report)
			for i := range 30 {
				s := fmt.Sprintf("settled%04d", i)
				if _, err := x.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: s}, x.coord.Session, "", "",
					Maker{Session: x.coord.Session, Turn: x.coord.Turn}, x.last()); err != nil {
					t.Fatal(err)
				}
			}
			a := x.start(x.builder)
			x.end(a, x.builder, Finished)
			x.reopen() // control stops before the tick reads the turn
			x.fire()
			if got := x.heard(); len(got) != 1 || got[0].Links.ResultOf.Turn != x.builder.Turn {
				t.Fatalf("after a restart the coordinator heard %+v, want once, %s", got, x.builder.Turn)
			}
			x.reopen()
			x.fire()
			if _, err := x.q.db.Exec(`UPDATE watch_cursors SET seq = 0`); err != nil {
				t.Fatal(err)
			}
			x.fire()
			if got := x.heard(); len(got) != 1 {
				t.Fatalf("after a second restart and the record read again, the coordinator heard %d, want 1", len(got))
			}
		})
	}
}

// A queue from a build before the shared position: its ons each kept their
// own cursor. A turn that ended before the upgrade, not yet read, is
// delivered once after it.
func TestWatchPositionStartsFromAnOlderQueue(t *testing.T) {
	x := newReportRig(t, "")
	a := x.start(x.builder)
	x.end(a, x.builder, Finished)
	for _, s := range []string{`DROP INDEX ons_held`, `DROP INDEX ons_watched`, `DROP TABLE watch_cursors`} {
		if _, err := x.q.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	x.reopen()
	x.fire()
	x.fire()
	if got := x.heard(); len(got) != 1 || got[0].Links.ResultOf.Turn != x.builder.Turn {
		t.Fatalf("after the upgrade the coordinator heard %+v, want once, %s", got, x.builder.Turn)
	}
}

// The tick finds ons by the session they watch, and the ons holding a result,
// through their indexes, never by reading every on.
func TestWatchQueriesUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	for _, c := range []struct {
		sql, index string
		args       []any
	}{
		{`SELECT id FROM ons WHERE team = ? AND ` + watchedSession + ` = ? AND event = ? AND subject = '' AND off IS NULL AND filter IS NOT NULL ORDER BY created, id`,
			"ons_watched", []any{DefaultTeam, "s", OnTurnCompleted}},
		{`SELECT id FROM ons WHERE team = ? AND held IS NOT NULL AND off IS NULL AND subject = '' AND filter IS NOT NULL ORDER BY created, id`,
			"ons_held", []any{DefaultTeam}},
		{automationOnsSQL, "ons_automation", []any{DefaultTeam, `["am_1"]`}},
	} {
		var plan string
		rows, err := q.db.Query("EXPLAIN QUERY PLAN "+c.sql, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan += detail + " | "
		}
		rows.Close()
		if !strings.Contains(plan, "INDEX "+c.index+" ") || len(scansOf(plan, c.sql, "ons")) > 0 {
			t.Errorf("%s does not use %s: %s", c.sql, c.index, plan)
		}
	}
}

// #219 follow-up (CodeRabbit on df0c86e): with no live on over a session the
// tick reads no record at all. Turns that end meanwhile are no on's: the next
// on made starts the shared position at its own start, so its first tick
// reads from there, not the whole stretch it was not live for.
func TestWatchTickReadsNothingWithNoLiveOn(t *testing.T) {
	m := newMeasured(t)
	if err := m.q.RemoveOn(DefaultTeam, m.on.ID); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		runEnd(t, m.q, m.r, job(t, m.q, ""))
	}
	if c := m.tick(); c.reads != 0 {
		t.Fatalf("a tick with no live on read the record %d times, want none", c.reads)
	}
	from := m.last()
	on, err := m.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "later"}, m.coord.Session, "", "",
		Maker{Session: m.coord.Session, Turn: m.coord.Turn}, from)
	if err != nil {
		t.Fatal(err)
	}
	var pos int64
	if err := m.q.db.QueryRow(`SELECT seq FROM watch_cursors WHERE team = ? AND kind = 'turn.ended'`, DefaultTeam).Scan(&pos); err != nil || pos != from {
		t.Fatalf("the shared position after a new on: %d %v, want its start %d", pos, err, from)
	}
	if c := m.tick(); c.reads != 1 {
		t.Fatalf("a tick with a live on read the record %d times, want once", c.reads)
	}
	// A second on finds the position live: it is not moved past events
	// the first on has still to read.
	runEnd(t, m.q, m.r, job(t, m.q, ""))
	if _, err := m.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "another"}, m.coord.Session, "", "",
		Maker{Session: m.coord.Session, Turn: m.coord.Turn}, m.last()); err != nil {
		t.Fatal(err)
	}
	if err := m.q.db.QueryRow(`SELECT seq FROM watch_cursors WHERE team = ? AND kind = 'turn.ended'`, DefaultTeam).Scan(&pos); err != nil || pos != from {
		t.Fatalf("the shared position after a second on: %d %v, want it kept at %d (on %s is live)", pos, err, from, on.ID)
	}
}

// #219 follow-up (CodeRabbit on df0c86e): an every on that meets a full queue
// stops the tick's read of the record, but not the release of a done on's
// held turn: a slot that frees meanwhile takes it in the same tick, and the
// every on's result is delivered later, never lost.
func TestFullQueueDoesNotHoldBackARelease(t *testing.T) {
	x := newReportRig(t, OnReportDone)
	other, err := askTurn(x.q, asked(x.coord.Session, x.coord.Turn, x.coord.Session, 1), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := x.q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: string(other.Session)}, x.coord.Session, OnReportEvery, "",
		Maker{Session: x.coord.Session, Turn: x.coord.Turn}, x.last()); err != nil {
		t.Fatal(err)
	}
	// The builder's turn ends first, then the other's: the tick holds the
	// builder's, then meets the full queue at the other's.
	started := map[string]Attempt{}
	for range 2 {
		j, at := take(t, x.q, x.r)
		if _, _, err := x.q.Start(x.r.ID, at.ID, at.Number, lease); err != nil {
			t.Fatal(err)
		}
		started[j.ID] = at
	}
	x.end(started[x.builder.ID], x.builder, Finished)
	x.last() // the record has the builder's end first
	x.end(started[other.ID], other, Finished)
	var open int
	if err := x.q.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE team = ? AND state IN ('queued','taken','running')`, DefaultTeam).Scan(&open); err != nil {
		t.Fatal(err)
	}
	var filler []Job
	for range MaxQueued - open {
		filler = append(filler, job(t, x.q, ""))
	}
	// A slot frees as the held turn is released.
	x.q.idleSeen = func() {
		if len(filler) == 0 {
			return
		}
		if _, err := x.q.Cancel(DefaultTeam, filler[0].ID); err != nil {
			t.Fatal(err)
		}
		filler = filler[1:]
	}
	if _, err := x.q.FireWatchOns(DefaultTeam, x.read, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	x.q.idleSeen = nil
	got := x.heard()
	if len(got) != 1 || got[0].Links.ResultOf.Turn != x.builder.Turn {
		t.Fatalf("after a tick that met a full queue the coordinator heard %+v, want the builder's held turn", got)
	}
	// The other's result waited, and comes once a slot is free.
	for _, f := range filler[:2] {
		if _, err := x.q.Cancel(DefaultTeam, f.ID); err != nil {
			t.Fatal(err)
		}
	}
	x.fire()
	if got := x.heard(); len(got) != 2 {
		t.Fatalf("after slots freed the coordinator heard %d results, want 2: the other's came late, not lost", len(got))
	}
}
