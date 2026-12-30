package runner

// What a runner does when a call to control gets no answer it can use: the
// one rule every wait for control follows (await), a turn's setup (its reads
// of control's record, History.read, and its sends of the session's earlier
// turns, flushSession) and a turn's end (deliver, and the record it sends,
// send) alike, and the outbox's drain (drainOutbox) by the same count.
//
//   - Control did not answer (verdictOf: noAnswer): no connection, no reply in
//     time, or a status control did not send (a proxy's). The call is tried
//     again, a second apart at first and up to FinishRetry, as the take loops
//     are.
//   - Control is known to be here when any call of this runner's got
//     control's own answer since the try before: a 2xx or a reply with its
//     mark (Runner.client counts them), such as the attempt's heartbeat. A try
//     with no answer then counts: control is here, and this one call does not
//     get through (a proxy that answers 413 to a big body, or 503 to one
//     route). A try with no answer while control answered nothing else puts
//     the count back: control is away, and the wait goes on for as long as
//     that lasts, a restart of any length. So the count is of tries in a row
//     that failed while control was here.
//   - How many such tries end the wait depends on what a give-up costs
//     (tries.over). A setup's read or flush, a turn's changes, events or
//     record: recordTries, since the turn only fails early, or its record
//     stays in the outbox. A turn's start (forStart), its end's heartbeat and
//     its finish (forOutcome): recordTries, and the tries must also have gone
//     on for the attempt's lease (Runner.leaseOf), because giving up there
//     tells a turn that ended well, or could have run, as lost by its lease.
//     Giving up is so never quicker than control's own rule for a runner it
//     lost: a proxy with one bad backend, or one that comes back route by
//     route, is waited out. (2026-12-23: a proxy that answered every record
//     batch 503 held a turn's end for ever, its heartbeats answered, so its
//     lease never ran out.)
//   - A reply that will not get better (unusable): a reply cut short, not read
//     in time, or not the JSON asked for (one over the read's limit is cut),
//     or control's own 5xx. It counts by the same limits, in a count of its
//     own: recordTries in a row, and for a start and an outcome the lease
//     too, so control's database busy for some seconds loses no turn. A call
//     control did not answer between two of them starts that count again.
//   - At either limit the wait ends (awaitUnreached, awaitUnusable), and each
//     caller ends with its own reason. A record never leaves the outbox by it:
//     only control's own answer gives a record up (send), and only the
//     outbox's own drain counts towards that (drainOne, own).
//   - What else ends the wait: the attempt no longer control's (stale); for a
//     setup, the person's stop and the runner stopping, at once; for a turn's
//     end, which goes whatever stopped the turn, the runner stopping or up's
//     runner giving up on control (Config.GiveUp), after stopTries more
//     tries, the end kept on disk for the next runner (pending.go). A runner
//     that retires (Config.Retire) waits as any runner does.
//
// Control marks every reply of the runner protocol as its own
// (jobs.ReplyHeader). A proxy in front of control, which answers 404, 502,
// 503 or 504 while control restarts, does not, while it passes control's own
// replies on with the mark. So a status with the mark is control's answer,
// and any other non-2xx is no answer from control: callLimit answers it as
// errNotControl, for every call of the runner. One such status is told
// apart, for one purpose: a proxy's 413 (errTooLarge, still errNotControl,
// so still no answer) makes the runner send less, a record batch half the
// size (send) or a finish with its changes cut down (smallFinish). It ends
// no work. A control before 0.7.2 marks
// nothing, so its 2xx alone tell the runner it is here, and each of its
// refusals counts as a call that does not get through; a release runner
// refuses such a control at its start (refuseControl, on its 2xx), so only a
// source build meets one.

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/jobs"
)

// verdict is one call to control, as a wait for control reads it.
type verdict int

const (
	// heard: control answered, with a reply the caller can read (a
	// refusal is an answer too).
	heard verdict = iota
	// noAnswer: control did not answer.
	noAnswer
	// unusable: a reply that will not get better by asking again soon.
	unusable
)

// verdictOf reads one call: its status, the error callLimit gave, and the
// error body it decoded (nil when the call decoded none).
//
// A status control did not send is no answer before it gets here: callLimit
// answers it as errNotControl, status 0.
func verdictOf(status int, err error) verdict {
	switch {
	case errors.Is(err, errReplyUnread), errors.Is(err, errReplyTimedOut), errors.Is(err, errReplyNotJSON):
		return unusable
	case err != nil:
		return noAnswer
	case status >= 500:
		return unusable // control's own failure
	}
	return heard
}

// awaitEnd is how a wait for control ended.
type awaitEnd int

const (
	awaitHeard     awaitEnd = iota // control answered
	awaitUnusable                  // too many unusable replies in a row (tries.over)
	awaitUnreached                 // too many tries with no answer while control answered other calls
	awaitStale                     // control said the attempt is not current
	awaitCancelled                 // the person stopped the job
	awaitStopping                  // the runner stops (or, for a turn's end, gives up on control)
)

// waitKind is what a wait is for, which says what else ends it.
type waitKind int

const (
	// forSetup: a turn's setup. The person's stop and the runner stopping
	// end it at once, and the call under way is given up (History.read).
	forSetup waitKind = iota
	// forEnd: a turn's end (deliver, send), which goes whatever stopped the
	// turn. The runner stopping, or giving up on control (Config.GiveUp),
	// ends it after stopTries more tries, a second more apart each.
	forEnd
	// forOutcome: the end's heartbeat and the finish, which carry the turn's
	// outcome. As forEnd, and a call that control fails, or that does not get
	// through while control is here, is tried for at least the attempt's
	// lease (tries.over).
	forOutcome
	// forStart: a turn's start. As forSetup, and tried for at least the
	// attempt's lease, as forOutcome is: control may have made the attempt
	// running before it failed to answer (jobs' start), and nothing else
	// would run it.
	forStart
)

// setup says the kind is of a turn's setup, before its agent ran.
func (k waitKind) setup() bool { return k == forSetup || k == forStart }

// stopTries is how many times a turn's end is tried once the runner is
// stopping or gives up on control (forEnd).
const stopTries = 5

// await calls try until control answers, by the rule above, and says how
// the wait ended. try is handed a context that ends with the wait; a call
// that keeps its own (at.post sends a record batch or a finish to its end) is
// not cut, and the wait ends once that call is answered or the client's
// limit runs out.
func (at *attempt) await(ctx context.Context, kind waitKind, try func(context.Context) verdict) awaitEnd {
	r := at.r
	stop, leave := at.cancel, (<-chan struct{})(nil)
	if !kind.setup() {
		stop, leave = nil, r.cfg.GiveUp
	}
	call, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-stop:
		case <-at.stale:
		case <-call.Done():
		}
		cancel()
	}()
	over := func() (awaitEnd, bool) {
		switch {
		case at.gone():
			return awaitStale, true
		case kind.setup() && isClosed(at.cancel):
			return awaitCancelled, true
		case kind.setup() && ctx.Err() != nil:
			return awaitStopping, true
		case kind == forStart && isClosed(r.cfg.GiveUp):
			// Read here, not only through ctx, which work's goroutine
			// cancels and may not have yet: up's runner that gave up on
			// control sends no start again.
			return awaitStopping, true
		}
		return 0, false
	}
	wait, after := time.Second, 0
	lost, bad := r.newLost(), tries{}
	if kind == forOutcome || kind == forStart {
		lost.patience, bad.patience = r.leaseOf(), r.leaseOf()
	}
	for {
		v := try(call)
		if v == heard {
			r.down.heard()
			return awaitHeard
		}
		if r.retiring() {
			r.down.unheard(clock.Now())
		}
		if v == unusable {
			bad.n++
		} else {
			bad.reset()
		}
		lost.note(v)
		switch {
		case bad.over():
			return awaitUnusable
		case lost.over():
			return awaitUnreached
		}
		if end, ok := over(); ok {
			return end
		}
		if ctx.Err() != nil || isClosed(leave) {
			// A turn's end while the runner stops or gives up on control
			// (forSetup ended above): a few more tries, then it is kept for
			// the next runner.
			if after++; after >= stopTries {
				return awaitStopping
			}
			<-r.after(time.Duration(after) * time.Second)
			continue
		}
		lost.waited(wait)
		bad.waited(wait)
		select {
		case <-r.after(wait):
		case <-stop:
		case <-at.stale:
		case <-ctx.Done():
		case <-leave:
		}
		if end, ok := over(); ok {
			return end
		}
		wait = min(2*wait, FinishRetry)
	}
}

// tries counts one call's failed tries in a row: span is how long the waits
// between them add up to, in the wait's own clock.
type tries struct {
	n        int
	span     time.Duration
	patience time.Duration // how long the tries must go on too (forOutcome, forStart); 0 for none
}

func (c *tries) reset() { c.n, c.span = 0, 0 }

// waited adds a wait between two tries to the span of the tries counted.
func (c *tries) waited(d time.Duration) {
	if c.n > 0 {
		c.span += d
	}
}

// over says the count ends the wait: recordTries tries, and for a wait with
// patience, tries that went on for that long.
func (c *tries) over() bool { return c.n >= recordTries && c.span >= c.patience }

// lostCount counts one call's tries in a row that got no answer while
// control answered other calls of this runner (the rule above): mark is the
// count of control's answers when the try before ended.
type lostCount struct {
	r    *Runner
	mark uint64
	tries
}

func (r *Runner) newLost() lostCount { return lostCount{r: r, mark: r.answers.Load()} }

// note counts a try that just ended with v. One with no answer counts when
// control answered another call since the try before, and puts the count
// back when control answered nothing: it is away. An answer puts it back
// too. An unusable reply leaves it as it is: its own count ends the wait.
func (c *lostCount) note(v verdict) {
	now := c.r.answers.Load()
	switch {
	case v == noAnswer && now != c.mark:
		c.n++
	case v != unusable:
		c.reset()
	}
	c.mark = now
}

// leaseOf is how long control holds an attempt with no heartbeat: what it
// said at the runner's start, or its default.
func (r *Runner) leaseOf() time.Duration {
	if r.lease > 0 {
		return r.lease
	}
	return jobs.Lease
}

// client is the client of every call this runner makes to control:
// Config.HTTP, counting control's own answers (answerCounter) for the rule
// above.
func (r *Runner) client() *http.Client {
	r.clientOnce.Do(func() {
		c := &http.Client{}
		if r.cfg.HTTP != nil {
			*c = *r.cfg.HTTP
		}
		next := c.Transport
		if next == nil {
			next = http.DefaultTransport
		}
		c.Transport = answerCounter{next: next, n: &r.answers}
		r.counted = c
	})
	return r.counted
}

// answerCounter counts the replies control itself sent: a 2xx, which no
// proxy makes up, or one with control's mark (jobs.FromControl). It reads
// only the status and that header.
type answerCounter struct {
	next http.RoundTripper
	n    *atomic.Uint64
}

func (a answerCounter) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := a.next.RoundTrip(req)
	if err == nil && (resp.StatusCode/100 == 2 || jobs.FromControl(resp.Header)) {
		a.n.Add(1)
	}
	return resp, err
}

func isClosed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// after is the runner's clock for the waits between tries (await): a
// test hands its own (Runner.clock), else the machine's.
func (r *Runner) after(d time.Duration) <-chan time.Time {
	if r.clock != nil {
		return r.clock(d)
	}
	return time.After(d)
}
