package api

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// atStop has do done as a stop is under way: at the n-th point the stop has let go of
// the queue's lock, or from the moment it holds it, when do waits for the stop. cut
// says that control stops there instead of going on. wait returns once do is done, and
// says whether the stop had such a point.
func (x *autoEnv) atStop(n int, cut bool, do func()) (wait func() bool) {
	var at atomic.Int64 // do may be a stop too, past the point
	done := make(chan struct{})
	x.api.stopping = func(held bool) error {
		if at.Add(1) != int64(n) {
			return nil
		}
		all := func() { defer close(done); do() }
		if held {
			go all()
		} else {
			all()
		}
		if cut {
			return errTimerFault
		}
		return nil
	}
	return func() bool {
		reached := at.Load() >= int64(n)
		if reached {
			<-done
		}
		x.api.stopping = nil
		return reached
	}
}

// A stop of a run, or of the run above it, or a removal of either automation, is one
// write: whatever comes as it is under way comes before all of it or after all of it.
// The run does not complete, a turn a runner holds does not start, a turn at work
// starts no other, and nothing below goes on; also when control stops between the
// record's commit and the queue's, or after both.
func TestNothingComesInsideAStop(t *testing.T) {
	t.Parallel()
	for _, stop := range []struct {
		name, method, path string
		above              bool
	}{
		{"a stop of the run", "POST", "/api/v0/automations/runs/{low}/stop", false},
		{"a stop of the run above", "POST", "/api/v0/automations/runs/{up}/stop", true},
		{"the automation's removal", "DELETE", "/api/v0/automations/gap_scan", false},
		{"the removal of the one above", "DELETE", "/api/v0/automations/upper", true},
	} {
		for _, what := range []string{"it completes", "a turn starts", "a turn is asked for"} {
			// Between the two commits, there with control stopping, and after both. A stop
			// cut short after both is TestARemovalCutShortIsFinished's.
			for _, at := range []struct {
				n   int
				cut bool
			}{{1, false}, {1, true}, {2, false}} {
				t.Run(fmt.Sprintf("%s, %s, at %d, cut %v", stop.name, what, at.n, at.cut), func(t *testing.T) {
					t.Parallel()
					n, cut := at.n, at.cut
					x := newAutoEnv(t)
					x.add(t, gapScan)
					x.add(t, runsAnother("upper", "gap_scan"))
					x.finish(t, turnJob(t, x.env, x.session(t, "Writer").Turn), "ready", "") // the runner is there
					up := x.run(t, token, "upper", `{}`)
					low := x.nRuns(t, "gap_scan", 1)[0].ID
					scan := x.theTurn(t, low, "scan")
					x.finish(t, scan, "", atWork)
					left := x.asks(t, scan.Turn, "Writer")
					var do func()
					switch what {
					case "it completes":
						x.finish(t, scan, "a reply", "")
						x.finish(t, left, "", atWork)
						x.r.stopAt = func(point, _ string) bool { return point == pointEnds }
						x.finish(t, x.theTurn(t, low, "file"), "filed", "")
						x.r.stopAt = nil
						do = func() {
							if err := x.r.advance(low); err != nil {
								t.Error(err)
							}
						}
					case "a turn starts":
						x.finish(t, scan, "a reply", "")
						a := x.takes(t, left.Turn)
						do = func() {
							// Of a queue that never heard of the stop, as control stopped
							// first, the reactor's own round tells it to.
							if _, told, err := x.q.Start(x.runner, a.ID, a.Number, time.Hour); err != nil || !told && !cut {
								t.Errorf("%s, at %d: it starts after the stop: %v", stop.name, n, err)
							}
						}
					case "a turn is asked for":
						do = func() {
							if code, raw := with(t, x.env, "tok_"+scan.Turn, "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"more"}`); code < 400 {
								t.Errorf("%s, cut %v, at %d: made after the stop: %d %s", stop.name, cut, n, code, raw)
							}
						}
					}
					wait := x.atStop(n, cut, do)
					code, raw := with(t, x.env, token, stop.method, strings.NewReplacer("{low}", low, "{up}", up).Replace(stop.path), "")
					if !wait() {
						t.Fatalf("no such point: %d %s", code, raw)
					}
					if (code >= 500) != cut {
						t.Fatalf("%s, cut %v, at %d: %d %s", stop.name, cut, n, code, raw)
					}
					if cut {
						x.restart(t, nil)
					}
					x.loop(t)
					runs := []string{low}
					if stop.above {
						runs = append(runs, up)
					}
					for _, run := range runs {
						if v := x.view(t, run); v.State != "canceled" {
							t.Errorf("%s, %s, cut %v, at %d: the run of %s is %s", stop.name, what, cut, n, v.Automation, v.State)
						}
					}
					for _, turn := range x.openTurns(t) {
						if j := turnJob(t, x.env, turn); stop.above || j.Links.Step == nil || j.Links.Step.Run != up {
							t.Errorf("%s, %s, cut %v, at %d: a turn goes on: %+v", stop.name, what, cut, n, j.Links)
						}
					}
				})
			}
		}
	}
}

// A run that completed by itself is not stopped, and what it left goes on.
func TestAStopLeavesACompletedRun(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	run := x.run(t, token, "gap_scan", `{}`)
	scan := x.theTurn(t, run, "scan")
	x.finish(t, scan, "", atWork)
	left := x.asks(t, scan.Turn, "Writer")
	x.finish(t, scan, "a reply", "")
	x.finish(t, left, "", atWork)
	x.finish(t, x.theTurn(t, run, "file"), "filed", "")
	if code, raw := with(t, x.env, token, "POST", "/api/v0/automations/runs/"+run+"/stop", ""); code != http.StatusConflict || !strings.Contains(raw, runOver) {
		t.Errorf("a stop of a completed run: %d %s", code, raw)
	}
	x.loop(t)
	x.want(t, run, "completed", "completed", "completed")
	if open := x.openTurns(t); !slices.Contains(open, left.Turn) {
		t.Errorf("what it left was stopped: %v go on", open)
	}
}

// Two stop one run, the second at any point of the first, or after control stopped in
// it: the run and the one below it are both the first's, whichever of the two that is.
func TestAStopIsWhollyTheFirsts(t *testing.T) {
	t.Parallel()
	for _, bobFirst := range []bool{false, true} {
		for _, cut := range []bool{false, true} {
			for n := 1; ; n++ {
				x := newAutoEnv(t)
				x.add(t, gapScan)
				x.add(t, runsAnother("upper", "gap_scan"))
				up := x.run(t, token, "upper", `{}`)
				low := x.nRuns(t, "gap_scan", 1)[0].ID
				bob := makeKeyAs(t, x.env, token, "bob")
				first, second, who := token, bob.Key, x.keyID(t)
				if bobFirst {
					first, second, who = bob.Key, token, bob.ID
				}
				path := "/api/v0/automations/runs/" + up + "/stop"
				again := func() {
					if code, raw := with(t, x.env, second, "POST", path, ""); code != http.StatusOK {
						t.Errorf("the second stop: %d %s", code, raw)
					}
				}
				wait := x.atStop(n, cut, func() {
					if !cut {
						again()
					}
				})
				with(t, x.env, first, "POST", path, "")
				if !wait() {
					if n < 2 {
						t.Fatal("a stop with no point")
					}
					break
				}
				if cut {
					again() // before the reactor has heard of either
				}
				x.loop(t)
				for _, run := range []string{up, low} {
					evs, err := x.store.EventsByID(runEndedID(run))
					if err != nil || len(evs) != 1 || evs[0].State != queue.TurnCanceled || evs[0].By == nil || evs[0].By.KeyID != who {
						t.Errorf("Bob first %v, cut %v, at %d: %+v %v, want it stopped by %s", bobFirst, cut, n, evs, err, who)
					}
				}
				if open := x.openTurns(t); len(open) != 0 {
					t.Errorf("Bob first %v, cut %v, at %d: %v go on", bobFirst, cut, n, open)
				}
			}
		}
	}
}

// A record that holds the end of a stopped run and not of the one below it, as a build
// before the one write could leave it, is finished by whoever comes first, as the stop
// that was: a second person's, or the reactor's own.
func TestAHalfRecordedStopIsFinishedAsItWas(t *testing.T) {
	t.Parallel()
	for _, person := range []bool{false, true} {
		x := newAutoEnv(t)
		x.add(t, gapScan)
		x.add(t, runsAnother("upper", "gap_scan"))
		up := x.run(t, token, "upper", `{}`)
		low := x.nRuns(t, "gap_scan", 1)[0].ID
		bob := makeKeyAs(t, x.env, token, "bob")
		starts, err := x.store.EventsByID(runStartedID(up))
		if err != nil || len(starts) != 1 {
			t.Fatal(err)
		}
		if err := x.api.endRun(starts[0].Automation, queue.TurnCanceled, "", because(event.WhyStopped, "the run was stopped"), nil, &event.By{Kind: "person", KeyID: "key_alice"}); err != nil {
			t.Fatal(err)
		}
		if person {
			if code, raw := with(t, x.env, bob.Key, "POST", "/api/v0/automations/runs/"+up+"/stop", ""); code != http.StatusOK {
				t.Fatalf("stop: %d %s", code, raw)
			}
		}
		x.loop(t)
		if evs, err := x.store.EventsByID(runEndedID(low)); err != nil || len(evs) != 1 || evs[0].By == nil || evs[0].By.KeyID != "key_alice" {
			t.Errorf("a person %v: %+v %v", person, evs, err)
		}
		if open := x.openTurns(t); len(open) != 0 {
			t.Errorf("a person %v: %v go on", person, open)
		}
	}
}

// What a step was refused is kept with its run, for every reader of that: it names no
// key, though the caller of the step may read the one that ended.
func TestAStepsRefusalNamesNoKey(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	parent := makeKeyAs(t, x.env, token, "parent")
	if code, raw := with(t, x.env, parent.Key, "POST", "/api/v0/agents", `{"name":"Below","harness":"claude","access":"subscription","mode":"direct"}`); code != http.StatusCreated {
		t.Fatalf("save an agent: %d %s", code, raw)
	}
	x.add(t, strings.Replace(step1("asks", "/api/v0/turns", `{agent: Below, prompt: "hi"}`), "[Scout]", "[Scout, Below]", 1))
	x.endsKey(t, parent.ID)
	run := x.run(t, token, "asks", `{}`)
	x.loop(t)
	evs, err := x.store.EventsByID(stepEndedID(run, "call"), runEndedID(run))
	if err != nil || len(evs) == 0 {
		t.Fatal(evs, err)
	}
	for _, e := range evs {
		if !strings.Contains(e.Error, "a key this needs has ended") || strings.Contains(e.Error, "key_") || strings.Contains(e.Error, "parent") {
			t.Errorf("%s keeps %q", e.Kind, e.Error)
		}
	}
	// The same refusal told to that caller itself names it.
	if _, raw := with(t, x.env, token, "POST", "/api/v0/turns", `{"agent":"Below","prompt":"hi"}`); !strings.Contains(raw, parent.ID) {
		t.Errorf("the caller is told %s", raw)
	}
	if n := len(x.jobs(t)); n != 0 {
		t.Errorf("%d turns were asked for", n)
	}
}

// A removal whose second commit, the queue's, failed with control still running: one
// asked for again stops the work of the runs the first one ended, before it answers and
// before the reactor has heard of either. A run that completed keeps what it left.
func TestARemovalAskedAgainStopsWhatTheFirstLeft(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, gapScan)
	done := x.run(t, token, "gap_scan", `{}`)
	scan := x.theTurn(t, done, "scan")
	x.finish(t, scan, "", atWork)
	left := x.asks(t, scan.Turn, "Writer")
	x.finish(t, scan, "a reply", "")
	x.finish(t, left, "", atWork)
	x.finish(t, x.theTurn(t, done, "file"), "filed", "")
	x.want(t, done, "completed", "completed", "completed")

	run := x.run(t, token, "gap_scan", `{}`)
	turn := x.theTurn(t, run, "scan").Turn
	m, there, err := x.api.liveAutomation("gap_scan")
	if err != nil || !there {
		t.Fatal(there, err)
	}
	wait := x.atStop(1, true, func() {})
	if err := x.api.endAutomation(&m.Automation, nil, "", nil); !errors.Is(err, errTimerFault) || !wait() {
		t.Fatalf("the first removal: %v", err)
	}
	if open := x.openTurns(t); !slices.Contains(open, turn) {
		t.Fatalf("the queue heard of the first: %v", open)
	}
	if err := x.api.endAutomation(&m.Automation, nil, "", nil); err != nil {
		t.Fatal(err)
	}
	if open := x.openTurns(t); slices.Contains(open, turn) || !slices.Contains(open, left.Turn) {
		t.Errorf("%v go on, want only what the completed run left, %s", open, left.Turn)
	}
}
