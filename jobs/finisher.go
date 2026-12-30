package jobs

// The finisher: control's one ender of jobs (from 0.5). A runner's finish
// route only saves the finish (queue.Accept) and wakes it; the finisher
// alone writes each saved finish's outcome to the record, from the saved
// finish, then ends the job (endAccepted). One per control, and one control
// per data folder (the store's lock), so no two enders ever meet: what one
// reads of a saved finish cannot change under it. It takes the saved
// finishes one at a time, when woken and once a second, so a finish saved
// before a stop is ended when control is back.

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// errFinishing: the caller left before the finisher ended the job. The
// finish route waits for the finisher for as long as its caller does, with
// no limit of its own: a span it chose would only turn a slow pass into a
// 503 and the same finish sent again (a guess of 5 s until 2026-12-20).
var errFinishing = errors.New("jobs: the job is still being finished")

type finisher struct {
	q    *queue.Queue
	rec  Recorder
	wake chan struct{}

	mu     sync.Mutex
	passes int                   // passes ended
	passed chan struct{}         // closed when a pass ends
	failed map[string]int        // attempt → the pass whose write of it failed
	asked  map[string]*endAnswer // attempt → what its finish routes wait for (expect)
}

// endAnswer is the job a pass ended, for the finish routes that wait for it.
type endAnswer struct {
	waits int        // the routes that wait
	job   *queue.Job // as End left it, once it has
}

// expect has the finisher keep, for await, the job as attempt's end leaves
// it, until done is called. A finish route calls it before it saves the
// finish: whoever waited for the job may drop it the moment it has ended
// (queue.DropHome), so the job read after that can be gone, and a runner
// whose finish was taken would hear "not found".
func (f *finisher) expect(attempt string) (done func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.asked[attempt]
	if a == nil {
		a = &endAnswer{}
		f.asked[attempt] = a
	}
	a.waits++
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if a.waits--; a.waits == 0 {
			delete(f.asked, attempt)
		}
	}
}

func newFinisher(q *queue.Queue, rec Recorder) *finisher {
	return &finisher{q: q, rec: rec, wake: make(chan struct{}, 1), passed: make(chan struct{}), failed: map[string]int{}, asked: map[string]*endAnswer{}}
}

// poke asks for a pass soon.
func (f *finisher) poke() {
	select {
	case f.wake <- struct{}{}:
	default:
	}
}

// run takes saved finishes until stop closes: at once, when woken, and
// once a second.
func (f *finisher) run(stop <-chan struct{}) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		f.pass()
		select {
		case <-stop:
			return
		case <-f.wake:
		case <-t.C:
		}
	}
}

// finishPage is how many saved finishes a pass reads at a time.
var finishPage = 100

// pass ends each finish saved now, one at a time, oldest first. It reads
// them a page at a time, each page from past the last one it read: a
// finish whose write fails is tried again next pass, and never holds up
// the finishes after it, however many fail.
func (f *finisher) pass() {
	f.mu.Lock()
	n := f.passes + 1
	f.mu.Unlock()
	failed := map[string]bool{}
	var after queue.Place
	for {
		list, err := f.q.Accepted(after, finishPage)
		if err != nil {
			break
		}
		for _, a := range list {
			j, err := endAccepted(f.rec, f.q, a)
			if err != nil {
				failed[a.Attempt] = true // tried again next pass
				continue
			}
			f.mu.Lock()
			if w := f.asked[a.Attempt]; w != nil {
				w.job = &j
			}
			f.mu.Unlock()
		}
		if len(list) < finishPage {
			break
		}
		after = list[len(list)-1].Place
	}
	f.mu.Lock()
	f.passes = n
	for id := range f.failed {
		if !failed[id] {
			delete(f.failed, id)
		}
	}
	for id := range failed {
		f.failed[id] = n
	}
	close(f.passed)
	f.passed = make(chan struct{})
	f.mu.Unlock()
}

// await waits until the finisher has ended attempt's job (team, id), and
// answers it: errOutcome when a pass that began after this call could not
// write its outcome, errFinishing when ctx ended first (the caller left).
// The caller asked for it first (expect).
func (f *finisher) await(ctx context.Context, team, id, attempt string) (queue.Job, error) {
	f.mu.Lock()
	after := f.passes + 1 // a pass that has begun may have read before the save
	f.mu.Unlock()
	for {
		f.mu.Lock()
		ch, passes, bad := f.passed, f.passes, f.failed[attempt]
		var ended *queue.Job
		if w := f.asked[attempt]; w != nil {
			ended = w.job
		}
		f.mu.Unlock()
		if ended != nil {
			return *ended, nil
		}
		if passes > after {
			j, err := f.q.Get(team, id)
			if err != nil {
				return queue.Job{}, err
			}
			if j.Ended != nil {
				return j, nil
			}
			if bad > after {
				return queue.Job{}, errOutcome
			}
		}
		f.poke()
		select {
		case <-ch:
		case <-ctx.Done():
			return queue.Job{}, errFinishing
		}
	}
}

// endAccepted ends the job of saved finish a: its outcome into the record
// first (keepOutcomes), from the saved finish alone, then the job's end
// (queue.End), the commit point. Only the finisher calls it.
func endAccepted(rec Recorder, q *queue.Queue, a queue.AcceptedFinish) (queue.Job, error) {
	// Every run of the turn that control's record saw start ends there with
	// the attempt, before the job ends, whatever its runner managed to send
	// (closeOpenRuns).
	if closeOpenRuns(rec, a) != nil {
		return queue.Job{}, errOutcome
	}
	kept, err := keepOutcomes(rec, a.Job, a.Finish)
	if err != nil {
		return queue.Job{}, errOutcome
	}
	fin := a.Finish
	fin.Kept = kept
	if fin.Unreached, err = unreached(rec, a); err != nil {
		return queue.Job{}, errOutcome
	}
	j, err := q.End(a.Runner, a.Attempt, a.Number, fin)
	if err != nil {
		return j, err
	}
	// Record the turn's end AFTER End commits the job's final state, so a
	// reactor that sees turn.ended (FireOns) always reads the job in its final
	// state, never mid-End (review P1, 2026-11-19). Best-effort: a failure here
	// must NOT undo the ended job, and the sweep's reconciler backfills any
	// turn.ended the finisher missed, idempotent by job id (his must #1).
	// The outcome above still blocks End; turn.ended is only the reactor trigger.
	ended := a.Job
	ended.EndSeq = j.EndSeq // End gave it its end number
	_, _ = recordTurnEnded(rec, ended, a.Finish.Result, queue.TurnState(a.Finish.Status), cmp.Or(j.Reason, a.Finish.Reason), time.Now().UTC())
	return j, nil
}

// RunNotEndedText is the run.ended control writes for a run of a turn whose
// attempt ended without the runner sending that run's end.
const RunNotEndedText = "the runner ended the turn without sending how its agent ended"

// closeOpenRuns ends, in control's record, each run of attempt a's turn that
// the record saw start (run.started) and not end. A runner sends a turn's start
// to control before its agent starts (run.Request.Recorded), so from that
// moment control holds a run open, and every way the turn can end after it --
// the agent failing to start, a stop, the runner's own crash before its
// final send, control refusing a later batch -- reaches control here, as the
// attempt's finish, or as a lost attempt (CloseLost). One rule on control's
// side, so no early exit on the runner can leave a session open on control
// and refuse its next turn (review P1, 2026-11-27: an agent program without
// execute permission left one open run, and the next turn got 409). A run
// the runner did end is closed already, and is left as it is. The run.ended
// is unsettled (its calls may be missing) and keyed by the attempt and hold,
// so a finish sent again writes it once.
func closeOpenRuns(rec Recorder, a queue.AcceptedFinish) error {
	if a.Job.Turn == "" {
		return nil
	}
	holds, err := rec.OpenHoldsOfTurn(a.Job.Turn)
	if err != nil {
		return err
	}
	// run.ended's own words: stopped, else failed, since it ended with no
	// end of its agent's run.
	state := store.RunFailed
	if a.Finish.Status == queue.Cancelled {
		state = store.RunStopped
	}
	for _, h := range holds {
		if _, err := rec.AppendOnce(event.Event{ID: "evt_runend_" + a.Attempt + "_" + h.Hold, Kind: event.RunEnded, Time: time.Now().UTC(),
			Session: h.Session, Turn: h.Turn, Hold: h.Hold, Unsettled: true, State: state, Error: RunNotEndedText}); err != nil {
			return err
		}
	}
	return nil
}

// EndAs ends attempt number of job j (as it was taken) with finish f the way
// control's finisher does (endAccepted): its outcome into the record first,
// then the job's end. For a caller that drives a queue without the runner
// protocol, as the API's tests do, so the record holds what it would.
func EndAs(rec Recorder, q *queue.Queue, runner, attempt string, number int, j queue.Job, f queue.Finish) (queue.Job, error) {
	return endAccepted(rec, q, queue.AcceptedFinish{Runner: runner, Attempt: attempt, Number: number, Job: j, Finish: f})
}

// RunFinisher runs control's one finisher until stop closes (finisher.go).
// Its owner starts it once; without it, finishes are saved and wait.
func (s *Server) RunFinisher(stop <-chan struct{}) {
	if s.fin == nil {
		return
	}
	s.fin.run(stop)
}

// turnCalls is the slice of the record unreached reads: a turn's model
// calls, newest request first (store.TurnCalls).
type turnCalls interface {
	TurnCalls(session, turn string) ([]store.Call, error)
}

// unreached says whether saved finish a ends a turn that failed because its
// model's vendor could not be reached: its agent failed (queue.ReasonAgent:
// not stopped, timed out or refused), and the newest model call of its turn in
// control's record never reached the vendor (gateway.Unreached), so nothing of
// it was sent. Such a turn is continued (queue/retry.go). The runner's record
// of the turn reaches control before its finish (runner.deliver), and a call
// control's relay made is in control's record already.
func unreached(rec Recorder, a queue.AcceptedFinish) (bool, error) {
	j, f := a.Job, a.Finish
	if j.Kind != queue.KindTurn || j.Turn == "" || f.Status != queue.Failed || f.Reason != queue.ReasonAgent {
		return false, nil
	}
	tc, ok := rec.(turnCalls)
	if !ok {
		return false, nil
	}
	session := cmp.Or(j.Session, f.Session, string(j.Spec.Session))
	if session == "" {
		return false, nil
	}
	calls, err := tc.TurnCalls(session, j.Turn)
	if err != nil || len(calls) == 0 {
		return false, err
	}
	c := calls[0]
	return c.Responded && c.Error == gateway.Unreached, nil
}
