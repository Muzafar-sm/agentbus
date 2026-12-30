package queue

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// The waits double from First up to Most.
func TestRetryWaits(t *testing.T) {
	p := RetryPolicy{First: time.Minute, Most: 8 * time.Minute, Tries: 8}
	want := []time.Duration{1, 2, 4, 8, 8, 8}
	for i, w := range want {
		if got := p.wait(i + 1); got != w*time.Minute {
			t.Errorf("try %d waits %v, want %v", i+1, got, w*time.Minute)
		}
	}
}

// Every sweep and take reads the queued continues, in the queue's one writer,
// and every stop looks for a continue. Neither reads every job.
func TestContinueLookupsUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	for _, c := range []struct {
		name, query string
		args        []any
		want        []string
	}{
		{"endContinues", endContinuesSQL, nil, []string{
			"SEARCH c USING INDEX jobs_queue (team=? AND state=?)", "SEARCH m USING INDEX jobs_session (session=?)"}},
		{"goesOn", goesOnSQL, []any{"job_x", DefaultTeam, Failed, ReasonContinued}, []string{
			"SEARCH c USING INDEX jobs_session (session=? AND state=?)"}},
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
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		all := strings.Join(plan, " | ")
		t.Logf("%s: %s", c.name, all)
		for _, w := range c.want {
			if strings.Count(all, w) != 1 {
				t.Errorf("%s: plan %q, want %q once", c.name, all, w)
			}
		}
		for _, d := range plan {
			if strings.HasPrefix(d, "SCAN ") && !strings.HasPrefix(d, "SCAN t ") {
				t.Errorf("%s: plan %q scans more than the teams", c.name, all)
			}
		}
	}
}

// A continue dropped after the newer turn ended is not the session's result:
// it never ran. An asker waiting on the session hears the newer turn, and one
// that hears every turn never hears the dropped one.
func TestDroppedContinueIsNoResult(t *testing.T) {
	for _, report := range []string{OnReportDone, OnReportEvery} {
		t.Run(report, func(t *testing.T) {
			q, _ := open(t)
			r := runner(t, q, 5)
			read, last := endedRecord(t, q)
			asker := job(t, q, "")
			runEnd(t, q, r, asker)
			// Its copy is kept, so its session takes the results.
			if _, err := q.db.Exec(`INSERT INTO copies(id, team, runner, kind, folder, created) VALUES(?,?,?,?,?,0)`,
				asker.Session, DefaultTeam, r.ID, "overlay", "/x"); err != nil {
				t.Fatal(err)
			}
			work := job(t, q, "")
			if _, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: work.Session}, asker.Session, report, "",
				Maker{Session: asker.Session, Turn: asker.Turn}, last()); err != nil {
				t.Fatal(err)
			}
			// The failed turn, its continue, and the newer turn that ran while
			// the continue was still queued.
			_, a := take(t, q, r)
			if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
				t.Fatal(err)
			}
			if _, err := q.End(r.ID, a.ID, a.Number, firstEnd(work, Finish{Status: Failed, Reason: ReasonAgent, Unreached: true})); err != nil {
				t.Fatal(err)
			}
			w, err := q.Waiting(DefaultTeam)
			if err != nil || len(w) != 1 || w[0].Links.Retry == nil {
				t.Fatalf("waiting %+v %v, want the continue", w, err)
			}
			cont := w[0]
			// Making the newer turn ends the continue. Put it back as a runner
			// that held it then would, so it is dropped after the newer turn.
			newer := message(t, q, work.Session, steerSpec(work.Session, "go on"), Links{})
			runEnd(t, q, r, newer)
			if _, err := q.db.Exec(`UPDATE jobs SET state = 'queued', reason = '', result = NULL, ended = NULL, end_seq = NULL WHERE id = ?`, cont.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := q.Sweep(); err != nil {
				t.Fatal(err)
			}
			c, n := get(t, q, cont.ID), get(t, q, newer.ID)
			if c.Reason != ReasonSuperseded || c.EndSeq <= n.EndSeq {
				t.Fatalf("the continue ended %s (%s) at %d, the newer turn at %d; want superseded, after it", c.State, c.Reason, c.EndSeq, n.EndSeq)
			}
			for range 2 {
				if _, err := q.FireWatchOns(DefaultTeam, read, nil, nil, nil); err != nil {
					t.Fatal(err)
				}
			}
			var heard []string
			for _, d := range deliveriesOf(t, q, asker.Session) {
				heard = append(heard, d.Links.ResultOf.Turn)
			}
			want := []string{newer.Turn}
			if report == OnReportEvery {
				want = []string{work.Turn, newer.Turn}
			}
			slices.Sort(heard)
			slices.Sort(want)
			if !slices.Equal(heard, want) {
				t.Fatalf("the asker heard %v, want %v (the dropped continue is %s)", heard, want, cont.Turn)
			}
		})
	}
}

// watchedOutage is a session whose turn failed on its vendor and whose newer
// turn ended, with the continue still queued: as it is when a runner held the
// continue as the newer turn was made. asker watches coord, and coord watches
// work. drop ends the continue as the sweep does, on the queue's own clock.
type watchedOutage struct {
	q                  *Queue
	asker, coord, work Job
	newer, cont        Job
	parent, child      On
	tick               func()
	drop               func()
}

// watchOutage makes a watchedOutage. early says the child on is made before
// the turns end, so it reads them; else after both, so it reads neither.
func watchOutage(t *testing.T, early bool) watchedOutage {
	t.Helper()
	q, c := open(t)
	r := runner(t, q, 5)
	read, last := endedRecord(t, q)
	w := watchedOutage{q: q}
	// Each end is at a time of its own, so the record reads them in order.
	step := func() { c.add(time.Millisecond) }
	kept := func(j Job) Job {
		t.Helper()
		if _, err := q.db.Exec(`INSERT INTO copies(id, team, runner, kind, folder, created) VALUES(?,?,?,?,?,0) ON CONFLICT DO NOTHING`,
			j.Session, DefaultTeam, r.ID, "overlay", "/x"); err != nil {
			t.Fatal(err)
		}
		return j
	}
	watch := func(session string, to Job) On {
		t.Helper()
		o, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: session}, to.Session, OnReportDone, "",
			Maker{Session: to.Session, Turn: to.Turn}, last())
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
	w.tick = func() {
		t.Helper()
		if _, err := q.FireWatchOns(DefaultTeam, read, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	w.asker = kept(job(t, q, ""))
	runEnd(t, q, r, w.asker)
	step()
	w.coord = kept(job(t, q, ""))
	w.parent = watch(w.coord.Session, w.asker)
	runEnd(t, q, r, w.coord)
	step()
	w.work = job(t, q, "")
	if early {
		w.child = watch(w.work.Session, w.coord)
	}
	_, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(r.ID, a.ID, a.Number, firstEnd(w.work, Finish{Status: Failed, Reason: ReasonAgent, Unreached: true})); err != nil {
		t.Fatal(err)
	}
	step()
	waiting, err := q.Waiting(DefaultTeam)
	if err != nil || len(waiting) != 1 || waiting[0].Links.Retry == nil {
		t.Fatalf("waiting %+v %v, want the continue", waiting, err)
	}
	w.cont = waiting[0]
	w.newer = message(t, q, w.work.Session, steerSpec(w.work.Session, "go on"), Links{})
	runEnd(t, q, r, w.newer)
	step()
	if _, err := q.db.Exec(`UPDATE jobs SET state = 'queued', reason = '', result = NULL, ended = NULL, end_seq = NULL WHERE id = ?`, w.cont.ID); err != nil {
		t.Fatal(err)
	}
	if !early {
		w.child = watch(w.work.Session, w.coord)
	}
	w.drop = func() {
		t.Helper()
		if _, err := q.Sweep(); err != nil {
			t.Fatal(err)
		}
		if c := get(t, q, w.cont.ID); c.Reason != ReasonSuperseded || c.Ended == nil {
			t.Fatalf("the continue is %s (%s), want ended superseded", c.State, c.Reason)
		}
	}
	return w
}

// heldBy is the turn on o holds.
func heldBy(t *testing.T, q *Queue, o On) string {
	t.Helper()
	var held string
	if err := q.db.QueryRow(`SELECT COALESCE(held, '') FROM ons WHERE id = ?`, o.ID).Scan(&held); err != nil {
		t.Fatal(err)
	}
	return held
}

// heard is the turns whose results session was given, in the order given.
func heard(t *testing.T, q *Queue, session string) (turns []string) {
	t.Helper()
	for _, d := range deliveriesOf(t, q, session) {
		turns = append(turns, d.Links.ResultOf.Turn)
	}
	return turns
}

// A done on made after the failed turn and the newer turn ended reads only
// the dropped continue. That is no result, so the on holds nothing, its
// session waits on nothing, and the on over that session delivers.
func TestDroppedContinueIsNotHeld(t *testing.T) {
	w := watchOutage(t, false)
	w.tick()
	if got := heard(t, w.q, w.asker.Session); len(got) != 0 {
		t.Fatalf("with the continue still open the asker heard %v", got)
	}
	w.drop()
	w.tick()
	w.tick()
	if h := heldBy(t, w.q, w.child); h != "" {
		t.Errorf("the on holds %s, want nothing (the dropped continue is %s)", h, w.cont.Turn)
	}
	if busy, err := waits(w.q.db, DefaultTeam, w.coord.Session); err != nil || busy {
		t.Errorf("the session waits: %v %v, want not", busy, err)
	}
	if got := heard(t, w.q, w.coord.Session); len(got) != 0 {
		t.Errorf("the session heard %v, want nothing: both turns ended before its on", got)
	}
	if got := heard(t, w.q, w.asker.Session); !slices.Equal(got, []string{w.coord.Turn}) {
		t.Errorf("the asker heard %v, want the session's result %s", got, w.coord.Turn)
	}
}

// A done on already holds the newer turn's result when the continue is
// dropped. It keeps it, and delivers it once.
func TestHeldResultOutlivesADroppedContinue(t *testing.T) {
	w := watchOutage(t, true)
	w.tick()
	if h := heldBy(t, w.q, w.child); h != w.newer.Turn {
		t.Fatalf("the on holds %q, want the newer turn %s", h, w.newer.Turn)
	}
	w.drop()
	for range 3 {
		w.tick()
	}
	if got := heard(t, w.q, w.coord.Session); !slices.Equal(got, []string{w.newer.Turn}) {
		t.Fatalf("the session heard %v, want the newer turn %s once", got, w.newer.Turn)
	}
	if h := heldBy(t, w.q, w.child); h != "" {
		t.Fatalf("after its delivery the on holds %s", h)
	}
}
