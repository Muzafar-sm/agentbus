package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// Control away is no runner's fault, whether it was stopped by a restart
// (RenewLeases) or by a sleep, a stall or a clock step while it ran. In these
// tests the clock moves and nobody calls ("frozen": the machine slept, control
// and the runner with it), or control's tick runs every second as it does
// (ticking).

// watch asks the queue to notice a gap in control's own run, as control does
// when it starts.
func watch(t *testing.T, q *Queue) {
	t.Helper()
	q.ExtendLeasesWhenAway(lease)
}

func frozen(c *clock, d time.Duration) { c.add(d) }

// ticking is control running for d: its sweep, once a second.
func ticking(t *testing.T, q *Queue, c *clock, d time.Duration) {
	t.Helper()
	for left := d; left > 0; left -= time.Second {
		c.add(time.Second)
		if _, err := q.Sweep(); err != nil {
			t.Fatal(err)
		}
	}
}

// beating is control and the runner both running for d: a heartbeat every
// two seconds and control's tick every second.
func beating(t *testing.T, q *Queue, c *clock, r Runner, a Attempt, d time.Duration) {
	t.Helper()
	for left := d; left > 0; left -= time.Second {
		c.add(time.Second)
		if left%(2*time.Second) == 0 {
			if _, _, err := q.Heartbeat(r.ID, a.ID, a.Number, lease); err != nil {
				t.Fatalf("heartbeat: %v", err)
			}
		}
		if _, err := q.Sweep(); err != nil {
			t.Fatal(err)
		}
	}
}

// startedBy is a turn job taken and started by r.
func startedBy(t *testing.T, q *Queue, r Runner, key string) (Job, Attempt) {
	t.Helper()
	j := job(t, q, key)
	got, a := take(t, q, r)
	if got.ID != j.ID {
		t.Fatalf("took %s, want %s", got.ID, j.ID)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	return j, a
}

func wantRunning(t *testing.T, q *Queue, id, when string) {
	t.Helper()
	if got := state(t, q, id); got.State != Running || got.Reason != "" {
		t.Fatalf("%s: the job is %s (%s), want running", when, got.State, got.Reason)
	}
}

func wantSweep(t *testing.T, q *Queue, want int, when string) {
	t.Helper()
	if n, err := q.Sweep(); err != nil || n != want {
		t.Fatalf("%s: sweep settled %d (%v), want %d", when, n, err, want)
	}
}

// A stop inside the lease is judged as always.
func TestControlAwayInsideTheLease(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, a := startedBy(t, q, r, "")
	beating(t, q, c, r, a, 4*time.Second)
	frozen(c, 10*time.Second)
	wantSweep(t, q, 0, "10 s away")
	if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	wantRunning(t, q, j.ID, "10 s away")
}

// A running turn is not lost for the time control was away, whichever call
// reaches control first after it: its own sweep, the runner's heartbeat, the
// runner's finish, a batch of events, or another runner's take.
func TestControlAwayPastTheLeaseFirstCall(t *testing.T) {
	for _, tc := range []struct {
		name string
		away time.Duration
		call func(t *testing.T, q *Queue, r, other Runner, a Attempt)
	}{
		{"sweep, just past the lease", lease + time.Second, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			wantSweep(t, q, 0, "the first sweep")
		}},
		{"heartbeat, just past the lease", lease + time.Second, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
				t.Fatalf("the first heartbeat: %v", err)
			}
		}},
		{"finish, three hours", 3 * time.Hour, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if j, err := q.End(r.ID, a.ID, 1, Finish{Status: Finished}); err != nil || j.State != Finished {
				t.Fatalf("the first finish: %s, %v", j.State, err)
			}
		}},
		{"events, three hours", 3 * time.Hour, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if next, cur, err := q.AddEvents(r.ID, a.ID, 1, 1, []AttemptEvent{{Kind: "late"}}); err != nil || !cur || next != 2 {
				t.Fatalf("the first events: next %d current %v %v", next, cur, err)
			}
		}},
		{"another runner's take, just past the lease", lease + time.Second, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if _, _, ok, err := q.Take(other.ID, lease, LaneInteractive); err != nil || ok {
				t.Fatalf("the first take: ok %v %v", ok, err)
			}
		}},
		{"pin login, three hours", 3 * time.Hour, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if _, err := q.PinLogin(r.ID, a.ID, 1, LoginChoice{}); err != nil {
				t.Fatalf("the first pin login: %v", err)
			}
		}},
		{"read of the pinned rules, three hours", 3 * time.Hour, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if _, _, err := q.Pinned(r.ID, a.ID, 1); err != nil {
				t.Fatalf("the first read of the pinned rules: %v", err)
			}
		}},
		{"notes, three hours", 3 * time.Hour, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			if _, err := q.AttemptNotes(r.ID, a.ID, 1); err != nil {
				t.Fatalf("the first notes: %v", err)
			}
			if _, err := q.ClaimNotes(r.ID, a.ID, 1, nil); err != nil {
				t.Fatalf("the first claim of notes: %v", err)
			}
			if _, _, err := q.CurrentAttempt(r.ID, a.ID, 1); err != nil {
				t.Fatalf("the first current attempt: %v", err)
			}
		}},
		{"sweep, inside the lease but past what the last beat left", 29 * time.Second, func(t *testing.T, q *Queue, r, other Runner, a Attempt) {
			wantSweep(t, q, 0, "the first sweep")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, c := open(t)
			watch(t, q)
			r, other := runner(t, q, 1), runner(t, q, 1)
			j, a := startedBy(t, q, r, "")
			beating(t, q, c, r, a, 4*time.Second)
			// The last beat is the runner's; control's last tick came two seconds after it.
			c.add(2 * time.Second)
			wantSweep(t, q, 0, "before the stop")
			frozen(c, tc.away)
			tc.call(t, q, r, other, a)
			if got := state(t, q, j.ID); got.State == Running {
				wantRunning(t, q, j.ID, "after the stop")
				if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
					t.Fatalf("heartbeat after the stop: %v", err)
				}
				if j, err := q.End(r.ID, a.ID, 1, Finish{Status: Finished}); err != nil || j.State != Finished {
					t.Fatalf("finish after the stop: %s, %v", j.State, err)
				}
			}
			if got := state(t, q, j.ID); got.State != Finished || got.Attempts[0].Reason == "lease_expired" {
				t.Fatalf("the job: %+v", got)
			}
		})
	}
}

// A stop longer than a lease, twice over, with the turn going on in between.
func TestControlAwayTwice(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, a := startedBy(t, q, r, "")
	for i := 0; i < 2; i++ {
		beating(t, q, c, r, a, 6*time.Second)
		frozen(c, 3*time.Hour)
		if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
			t.Fatalf("heartbeat after stop %d: %v", i+1, err)
		}
	}
	wantRunning(t, q, j.ID, "after two stops")
}

// Every running turn gets the time back, not only the one whose runner calls
// first.
func TestControlAwayRenewsEveryRunningTurn(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r1, r2 := runner(t, q, 1), runner(t, q, 1)
	a, aa := startedBy(t, q, r1, "a")
	b, ba := startedBy(t, q, r2, "b")
	frozen(c, 40*time.Second)
	if _, _, err := q.Heartbeat(r1.ID, aa.ID, 1, lease); err != nil {
		t.Fatalf("the first runner's heartbeat: %v", err)
	}
	wantSweep(t, q, 0, "after the first heartbeat")
	wantRunning(t, q, a.ID, "the first turn")
	wantRunning(t, q, b.ID, "the second turn, whose runner has not called yet")
	if j, err := q.End(r2.ID, ba.ID, 1, Finish{Status: Finished}); err != nil || j.State != Finished {
		t.Fatalf("the second runner's finish: %s, %v", j.State, err)
	}
}

// A runner that is really gone is not kept by the time control was away: what
// its lease had left when control stopped is what it has when control is back,
// so it loses the turn within one lease of control running, and not at wake.
func TestControlAwayDoesNotKeepADeadRunner(t *testing.T) {
	for _, tc := range []struct {
		name   string
		silent time.Duration // how long the runner had been quiet when control went away
		away   time.Duration
	}{
		{"died in the gap", 0, 40 * time.Second},
		{"quiet before the gap", 25 * time.Second, 16 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q, c := open(t)
			watch(t, q)
			r := runner(t, q, 1)
			j, a := startedBy(t, q, r, "")
			beating(t, q, c, r, a, 6*time.Second)
			ticking(t, q, c, tc.silent)
			frozen(c, tc.away)
			wantSweep(t, q, 0, "at wake")
			wantRunning(t, q, j.ID, "at wake")
			ticking(t, q, c, lease)
			if got := state(t, q, j.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
				t.Fatalf("a lease after control was back: %+v", got)
			}
			if _, err := q.End(r.ID, a.ID, 1, Finish{Status: Finished}); !errors.Is(err, ErrStale) {
				t.Fatalf("finish after the loss: %v", err)
			}
		})
	}
}

// A control that stalls again and again gives back what it was away and no
// more: a runner that never answers is lost once control has run what its lease
// had left, not a lease at every stall.
func TestControlStallingDoesNotKeepADeadRunner(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, _ := startedBy(t, q, r, "")
	cycles := 0
	for ; cycles < 3*int(lease/time.Second); cycles++ {
		ticking(t, q, c, time.Second)
		frozen(c, 16*time.Second)
		wantSweep(t, q, 0, "a stall")
		if state(t, q, j.ID).State != Running {
			break
		}
	}
	if got := state(t, q, j.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
		t.Fatalf("after %d stalls: %+v", cycles, got)
	}
	if cycles > int(lease/time.Second) {
		t.Fatalf("lost after %d stalls of 16 s with control running 1 s between, want within one lease of that running", cycles)
	}
}

// A transaction that holds the queue for long is time no runner was heard in.
func TestControlAwayInsideATransaction(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, a := startedBy(t, q, r, "")
	beating(t, q, c, r, a, 4*time.Second)
	if err := q.tx(func(*sql.Tx) error { c.add(40 * time.Second); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
		t.Fatalf("heartbeat after the long transaction: %v", err)
	}
	wantRunning(t, q, j.ID, "after the long transaction")
}

// While control runs, its tick every second never exceeds the gap that counts:
// a runner that stops answering is lost at its lease.
func TestControlTickingDoesNotKeepADeadRunner(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, _ := startedBy(t, q, r, "")
	ticking(t, q, c, lease-time.Second)
	wantRunning(t, q, j.ID, "inside the lease")
	ticking(t, q, c, 2*time.Second)
	if got := state(t, q, j.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
		t.Fatalf("at the lease: %+v", got)
	}
}

// A finish control accepted before it went away is not touched by it, and an
// ended turn stays ended.
func TestControlAwayAfterAFinish(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 2)
	done, da := startedBy(t, q, r, "done")
	if _, err := q.End(r.ID, da.ID, 1, Finish{Status: Finished}); err != nil {
		t.Fatal(err)
	}
	j, a := startedBy(t, q, r, "accepted")
	fin := Finish{Status: Finished, Result: json.RawMessage(`{"checkpoint":"cp_A"}`)}
	if _, _, err := q.Accept(r.ID, a.ID, 1, fin); err != nil {
		t.Fatal(err)
	}
	frozen(c, 3*time.Hour)
	wantSweep(t, q, 0, "after the stop")
	if got := state(t, q, done.ID); got.State != Finished {
		t.Fatalf("the ended job: %+v", got)
	}
	if got, err := q.End(r.ID, a.ID, 1, fin); err != nil || got.State != Finished {
		t.Fatalf("end of the accepted finish: %+v %v", got, err)
	}
	if got := state(t, q, j.ID); got.State != Finished {
		t.Fatalf("the accepted job: %+v", got)
	}
}

// A job waiting for a runner stays takeable. An attempt taken and not yet
// started keeps its lease too, so its runner's start is taken after a gap of 20 s
// and of 40 s; one nobody starts is queued again a lease after control is back,
// and nothing was spent.
func TestControlAwayQueuedAndTaken(t *testing.T) {
	for _, away := range []time.Duration{20 * time.Second, 40 * time.Second} {
		t.Run(away.String(), func(t *testing.T) {
			q, c := open(t)
			watch(t, q)
			r := runner(t, q, 3)
			first := job(t, q, "first")
			_, a := take(t, q, r)
			c.add(time.Millisecond)
			second := job(t, q, "second")
			c.add(time.Millisecond)
			third := job(t, q, "third")
			_, b := take(t, q, r)
			frozen(c, away)
			wantSweep(t, q, 0, "after the stop")
			if _, _, err := q.Start(r.ID, a.ID, 1, lease); err != nil {
				t.Fatalf("the start after the stop: %v", err)
			}
			wantRunning(t, q, first.ID, "after the start")
			if got := state(t, q, second.ID); got.State != Taken {
				t.Fatalf("the job taken and not started: %+v", got)
			}
			ticking(t, q, c, lease)
			if got := state(t, q, second.ID); got.State != Queued {
				t.Fatalf("the job whose runner never started it, a lease after the stop: %+v", got)
			}
			if _, _, err := q.Start(r.ID, b.ID, 1, lease); err == nil {
				t.Fatal("the start of an attempt queued again was taken")
			}
			if got := state(t, q, third.ID); got.State != Queued {
				t.Fatalf("the job still waiting: %+v", got)
			}
		})
	}
}

// A step of the clock back, and a stop after it, are measured from where the
// clock went.
func TestControlAwayAfterTheClockStepsBack(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, a := startedBy(t, q, r, "")
	beating(t, q, c, r, a, 4*time.Second)
	c.add(-time.Hour)
	wantSweep(t, q, 0, "after the step back")
	if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
		t.Fatalf("heartbeat after the step back: %v", err)
	}
	wantRunning(t, q, j.ID, "after the step back")
	ticking(t, q, c, 2*time.Second)
	frozen(c, 40*time.Second)
	wantSweep(t, q, 0, "after the stop that followed")
	wantRunning(t, q, j.ID, "after the stop that followed")
}

// A queue nobody asked to notice a gap is judged as it always was: tests that
// move the clock between calls to run a lease out keep their meaning.
func TestLeaseRunsOutWithoutWatching(t *testing.T) {
	q, c := open(t)
	r := runner(t, q, 1)
	j, _ := startedBy(t, q, r, "")
	frozen(c, 40*time.Second)
	wantSweep(t, q, 1, "a queue not watching")
	if got := state(t, q, j.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
		t.Fatalf("the job: %+v", got)
	}
}

// A folder job's wait is the API's, not a runner's: it ends after FolderWait
// whatever stopped control.
func TestControlAwayEndsAWaitingFolderJob(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	f, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/x"}})
	if err != nil {
		t.Fatal(err)
	}
	frozen(c, 40*time.Second)
	wantSweep(t, q, 0, "after the stop")
	if got := state(t, q, f.ID); got.State != Cancelled {
		t.Fatalf("the folder job: %+v", got)
	}
}

// A clock that steps back and then forward is not a long sleep: what a lease had
// left is never more than a lease, so a runner that is gone is lost one lease
// after control runs on.
func TestControlAwayAfterTheClockStepsBackAndForward(t *testing.T) {
	q, c := open(t)
	watch(t, q)
	r := runner(t, q, 1)
	j, a := startedBy(t, q, r, "")
	beating(t, q, c, r, a, 2*time.Second)
	c.add(-time.Hour)
	ticking(t, q, c, 10*time.Second)
	frozen(c, time.Hour+10*time.Second)
	wantSweep(t, q, 0, "after the step forward")
	wantRunning(t, q, j.ID, "after the step forward")
	ticking(t, q, c, lease)
	if got := state(t, q, j.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
		t.Fatalf("a lease after the step forward: %+v", got)
	}
}

// jumping is a clock that, once armed, answers the time it is until left calls
// have been made and three hours later after them, as a machine that sleeps
// between two reads of the clock inside one transaction.
type jumping struct {
	c     *clock
	mu    sync.Mutex
	armed bool
	left  int
}

func (j *jumping) now() time.Time {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.armed && j.left <= 0 {
		return j.c.now().Add(3 * time.Hour)
	}
	j.left--
	return j.c.now()
}

func (j *jumping) arm(calls int) {
	j.mu.Lock()
	j.armed, j.left = true, calls
	j.mu.Unlock()
}

// The time a transaction judges a lease by is the one it checked control's gap
// by. A sleep between the two reads of the clock cannot run a lease out that the
// gap check had left alive, whichever call judges it.
func TestControlAwayInsideOneTransactionJudgesOneInstant(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(q *Queue, r Runner, a Attempt) error
	}{
		{"heartbeat", func(q *Queue, r Runner, a Attempt) error {
			_, _, err := q.Heartbeat(r.ID, a.ID, 1, lease)
			return err
		}},
		{"events", func(q *Queue, r Runner, a Attempt) error {
			_, cur, err := q.AddEvents(r.ID, a.ID, 1, 1, []AttemptEvent{{Kind: "late", Time: time.Unix(0, 1)}})
			if err == nil && !cur {
				err = ErrStale
			}
			return err
		}},
		{"pin rules", func(q *Queue, r Runner, a Attempt) error {
			_, _, err := q.PinRules(r.ID, a.ID, 1, "rules", nil)
			return err
		}},
		{"pin login", func(q *Queue, r Runner, a Attempt) error {
			_, err := q.PinLogin(r.ID, a.ID, 1, LoginChoice{})
			return err
		}},
		{"read of the pinned rules", func(q *Queue, r Runner, a Attempt) error {
			_, _, err := q.Pinned(r.ID, a.ID, 1)
			return err
		}},
		{"notes", func(q *Queue, r Runner, a Attempt) error {
			_, err := q.AttemptNotes(r.ID, a.ID, 1)
			return err
		}},
		{"claim of notes", func(q *Queue, r Runner, a Attempt) error {
			_, err := q.ClaimNotes(r.ID, a.ID, 1, nil)
			return err
		}},
		{"current attempt", func(q *Queue, r Runner, a Attempt) error {
			_, _, err := q.CurrentAttempt(r.ID, a.ID, 1)
			return err
		}},
		{"sweep", func(q *Queue, r Runner, a Attempt) error {
			_, err := q.Sweep()
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
			j := &jumping{c: c}
			q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), j.now, "own_0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { q.Close() })
			watch(t, q)
			r := runner(t, q, 1)
			job, a := startedBy(t, q, r, "")
			beating(t, q, c, r, a, 4*time.Second)
			j.arm(1)
			if err := tc.call(q, r, a); err != nil {
				t.Fatalf("when the clock jumped inside the transaction: %v", err)
			}
			j.mu.Lock()
			j.armed = false
			j.mu.Unlock()
			wantRunning(t, q, job.ID, "after the jump")
		})
	}
}

// A queue nobody asked to notice a gap judges a lease by the clock when the call
// judges it, not by when the transaction began: a stall inside the call, after
// the lease would have run out, still ends it.
func TestLeaseJudgedByTheClockWithoutWatching(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	j := &jumping{c: c}
	q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), j.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	r := runner(t, q, 1)
	job, a := startedBy(t, q, r, "")
	j.arm(1)
	_, _, err = q.Heartbeat(r.ID, a.ID, 1, lease)
	j.mu.Lock()
	j.armed = false
	j.mu.Unlock()
	if !errors.Is(err, ErrStale) {
		t.Fatalf("heartbeat after the stall: %v, want ErrStale", err)
	}
	if got := state(t, q, job.ID); got.State != Failed || got.Reason != ReasonRunnerLost {
		t.Fatalf("the job: %+v", got)
	}
}

// A queue that is watching counts from the instant a call began: time that
// passes after it, inside the call or after the call returned, is a gap the next
// transaction adds to the lease the call wrote, so a heartbeat that began before
// a stall does not leave a lease that is already past. The 3 h step after the
// heartbeat stands for that stall; the armed clock fails the heartbeat if it
// reads the clock a second time.
func TestControlStallAfterACallBeganIsAGapForTheNext(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	j := &jumping{c: c}
	q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), j.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	watch(t, q)
	r := runner(t, q, 1)
	job, a := startedBy(t, q, r, "")
	beating(t, q, c, r, a, 4*time.Second)
	j.arm(1)
	if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
		t.Fatalf("heartbeat: %v", err)
	}
	j.mu.Lock()
	j.armed = false
	j.mu.Unlock()
	c.add(3 * time.Hour)
	wantSweep(t, q, 0, "after the stall")
	if _, _, err := q.Heartbeat(r.ID, a.ID, 1, lease); err != nil {
		t.Fatalf("heartbeat after the stall: %v", err)
	}
	wantRunning(t, q, job.ID, "after the stall")
}
