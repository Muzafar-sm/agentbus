package api

// The reactor: what runs an automation's steps. It reads the event log from its
// cursors and keeps nothing else. What a run does next is read from the run's
// own events (automationrun.go), so any event of it, read twice or late, leads
// to the same step:
//
//	automation.run.started, automation.step.ended -> start every step whose needs
//	    have all ended completed, or end the run
//	turn.ended, of a step's turn                  -> automation.step.ended
//	automation.removed                            -> the removal again, whole
//	    (endAutomation), which finishes one that control stopped in
//	key.revoked                                   -> end the open runs that
//	    belong to that key or to one below it, by who ended it. Turns of theirs that
//	    run are not stopped (queue/live.go)
//	automation.run.ended                          -> the stop again, whole, if it was
//	    stopped by a person or an agent (stopRun), and an end of the calls it has under way, and, of a run
//	    a step started, that step's automation.step.ended
//
// and delivers the result of each ended run to the session whose turn started it,
// or added the automation that started by itself, from the store's index of those that wait
// (RunsToDeliver).
//
// A step that failed starts nothing more: those at work end, and then the run
// does, with the first that failed. What is next is read, and a step's start or
// end written, under one lock (mu), so no start follows a failure in the record.
//
// A step is started in three writes, and control may stop between any two:
//
//	automation.step.started, then the call, then automation.step.ended.
//
// Once started, the reactor goes over the runs that have not ended (round). A
// step with no end whose call made a turn or a run is that one's: it waits for it. One
// whose call made none, and is not under way here, is called again, when the
// call can be made twice (a read, or a route that takes an idempotency key,
// which is fixed by the run and the step), and else ends failed, unknown. An
// integration's call never can: its service keeps no key of ours.
//
// The call is made as the timer's is (timer.go): through the route table, as
// the key of the run, as that key is now. For a run a turn started it is made
// as that turn, ended or not, by its limits (stepCaller): what it may reach is
// decided by the very code that decided it for the turn. A tool of an
// integration has no route: its call goes through the edge every such call does
// (runIntegration), as the same caller.
//
// A call may take its time, so each has a goroutine of its own, and no step or
// run holds back another. Nothing waits there: one that control stops is found
// again so.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// maxStepResult bounds what a run keeps of a step's result, in bytes.
const maxStepResult = 32 << 10

// DeliverRun hands a run's result to its session (queue.DeliverRun): why says it never will be.
type DeliverRun func(queue.RunResult) (why string, err error)

// stepOf is a caller that is a step of a run: the step, and the run's key.
type stepOf struct {
	queue.StepAsk
	key string
}

// stepKey carries a step's caller to the door (allow).
type stepKey struct{}

type reactor struct {
	a       *API
	ctx     context.Context
	deliver DeliverRun
	calls   sync.WaitGroup
	// mu is held while what is next in a run is read and done, and while a call
	// writes its step's end.
	mu sync.Mutex
	// under are the calls this reactor has made for steps that have not ended,
	// by run and step, each with what cuts it off. Any other step that started
	// and has no turn is one control left as it stopped.
	under map[string]map[string]context.CancelFunc
	// left are the runs control left open as it stopped, and that have not been
	// gone over since. nil before they are read.
	left map[string]bool
	// tried is the seq of the last result the last round tried to deliver.
	tried int64
	// stopAt, when set, says the reactor stops at a point of a step, as
	// control stopping there would. Only a test sets it.
	stopAt func(point, step string) bool
}

// The points of a step a test stops at.
const (
	pointStarted  = "started" // step.started is written, the call not made
	pointCalled   = "called"  // the call is made, its end not written
	pointBetween  = "between" // a step has ended, the next not started
	pointEnds     = "ends"    // the run's end is chosen, and not written
	stepUnknown   = "unknown: control stopped while this step's call was made, so whether it was done is not known, and it cannot be made twice safely"
	stepKeyEnded  = "a key the run belongs to has ended"
	stepCanceled  = "its turn was stopped"
	stepsToolGone = "the tool it uses cannot be called: "
	stepToolSaid  = "the integration's tool answered with an error; the step's result holds its words"
)

// RunAutomations runs the reactor until ctx ends, and returns once its last
// call has.
func (a *API) RunAutomations(ctx context.Context, deliver DeliverRun) {
	r := &reactor{a: a, ctx: ctx, deliver: deliver}
	defer r.calls.Wait()
	for wait := a.cfg.Store.Wait(ctx); ctx.Err() == nil; {
		if r.round() != nil && a.cfg.Logf != nil && ctx.Err() == nil {
			a.cfg.Logf("automation.reactor_failed") // tried again at the next signal
		}
		if _, ok := <-wait; !ok {
			return
		}
	}
}

// round reads what is new, and goes over what is left of the runs control left
// open, reading what is new after each: a new run never waits for the old ones,
// nor does one run for another that cannot be gone over.
func (r *reactor) round() error {
	if r.left == nil {
		if err := r.readLeft(); err != nil {
			return err
		}
	}
	err := r.read()
	for _, run := range slices.Sorted(maps.Keys(r.left)) {
		if r.ctx.Err() != nil {
			break
		}
		err = errors.Join(err, r.advance(run), r.read())
	}
	return err
}

// readLeft reads the open runs. The turns that ended before the reactor first
// ran are no step's, so an older record is not read through.
func (r *reactor) readLeft() error {
	if err := r.a.mendStarts(); err != nil {
		return err
	}
	ended := reactorCursor(event.TurnEnded)
	if at, err := r.a.cfg.Store.Cursor(ended); err != nil {
		return err
	} else if at == 0 {
		// Never 0, which says it never ran: the next start would skip again. The
		// first event of a record ends no step's turn, as a run starts before it.
		if err := r.a.cfg.Store.Ack(ended, max(1, r.a.cfg.Store.Last())); err != nil {
			return err
		}
	}
	open, err := r.a.cfg.Store.OpenRuns()
	if err != nil {
		return err
	}
	r.left = map[string]bool{}
	for _, e := range open {
		r.left[e.Automation.Run] = true
	}
	return nil
}

// reactorKinds are the kinds that move a run on, each past a cursor of its own.
var reactorKinds = []event.Kind{event.AutomationRunStarted, event.AutomationStepEnded, event.TurnEnded}

func reactorCursor(k event.Kind) string { return "automations/" + string(k) }

const cursorStops = "automations/stops"

// read handles each event past the cursors, the removals, the ends of keys and the stops first,
// so no step of a run below a stopped one starts. An error is a fault of a store: the cursor stays,
// and the event is read again.
func (r *reactor) read() error {
	err := r.past(reactorCursor(event.AutomationRemoved), event.AutomationRemoved, r.removed)
	err = errors.Join(err, r.past(reactorCursor(event.KeyRevoked), event.KeyRevoked, r.keyEnded))
	err = errors.Join(err, r.past(cursorStops, event.AutomationRunEnded, r.ended))
	for _, kind := range reactorKinds {
		err = errors.Join(err, r.past(reactorCursor(kind), kind, r.on))
	}
	return errors.Join(err, r.deliveries())
}

// past does do for each event of kind past cursor, and moves the cursor.
func (r *reactor) past(cursor string, kind event.Kind, do func(event.Event) error) error {
	const page = 100
	for r.ctx.Err() == nil {
		at, err := r.a.cfg.Store.Cursor(cursor)
		if err != nil {
			return err
		}
		evs, err := r.a.cfg.Store.WholeEvents(kind, at, page)
		if err != nil {
			return err
		}
		for _, e := range evs {
			if err := do(e); err != nil {
				return err
			}
			if err := r.a.cfg.Store.Ack(cursor, e.Seq); err != nil {
				return err
			}
		}
		if len(evs) < page {
			break
		}
	}
	return nil
}

// deliveryBatch is how many results one round tries to deliver.
const deliveryBatch = 20

// deliveries tries the next results that wait, and starts again from the oldest
// once it has been through them: one that must wait holds back no other, and
// none that was delivered is read again.
func (r *reactor) deliveries() error {
	evs, err := r.a.cfg.Store.RunsToDeliver(r.tried, deliveryBatch)
	if err != nil {
		return err
	}
	r.tried = 0
	if len(evs) == deliveryBatch {
		r.tried = evs[len(evs)-1].Seq
	}
	for _, e := range evs {
		err = errors.Join(err, r.delivered(e.Automation))
	}
	return err
}

// removed does the removal e tells of again, from the record: the automation is as
// its add wrote it, so it is found with no on of it left.
func (r *reactor) removed(e event.Event) error {
	added, err := r.a.cfg.Store.EventsByID(automationAddedID(e.Automation.ID))
	if err != nil || len(added) == 0 {
		return err
	}
	return r.a.endAutomation(added[0].Automation, nil, e.Error, e.By)
}

// keyEnded ends each open run that belongs to a key that has ended by now: e's, or
// one below it. No run starts with one after it (startsRun), so none is missed.
func (r *reactor) keyEnded(event.Event) error {
	open, err := r.a.cfg.Store.OpenRuns()
	for _, run := range open {
		if _, more := r.a.stopIfKeyEnded(run.Automation); more != nil {
			return more
		}
	}
	return err
}

func (r *reactor) on(e event.Event) error {
	if e.Kind == event.TurnEnded {
		j, err := r.a.cfg.Queue.JobByTurn(queue.DefaultTeam, e.Turn)
		if errors.Is(err, queue.ErrNotFound) || err == nil && j.Links.Step == nil {
			return nil
		}
		if err != nil {
			return err
		}
		return r.advance(j.Links.Step.Run)
	}
	return r.advance(e.Automation.Run)
}

// advance does what is next in run.
func (r *reactor) advance(run string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	err := r.next(run)
	if err == nil {
		delete(r.left, run)
	}
	return err
}

func (r *reactor) next(run string) error {
	st, err := r.a.runState(run)
	if err != nil || st == nil {
		return err
	}
	if st.end != nil {
		return r.late(st)
	}
	// Whatever led here: work that ended with the run's key fails no step.
	if over, err := r.a.stopIfKeyEnded(st.start.Automation); err != nil || over {
		return err
	}
	working := false
	var failed *stepState // the first to
	for i, s := range st.steps {
		switch {
		case s.started == nil:
		case s.ended == nil:
			ended, more := r.follow(st, s.def)
			if ended {
				return errors.Join(err, more) // its end is an event, and leads here again
			}
			working, err = true, errors.Join(err, more)
		case s.ended.State != queue.TurnCompleted && (failed == nil || s.ended.Seq < failed.ended.Seq):
			failed = &st.steps[i]
		}
	}
	if err != nil || failed != nil && working {
		return err
	}
	if failed != nil {
		why := because(event.WhyFailed, "step "+failed.def.ID+" failed: "+failed.ended.Error)
		if failed.ended.ErrorOf != nil {
			why.of = *failed.ended.ErrorOf
		}
		return r.endRun(st, queue.TurnFailed, failed.def.ID, why, nil)
	}
	waits := false
	for i, s := range st.steps {
		if s.started != nil {
			continue
		}
		waits = true
		needs := st.file.NeedsOf(i)
		if !st.completed(needs) || len(needs) > 0 && r.stops(pointBetween, s.def.ID) {
			continue
		}
		if ended, err := r.start(st, s.def); err != nil || ended {
			return err // one that ended at once is an event too, and may have failed
		}
	}
	if waits || working {
		return nil
	}
	outputs, why := st.outputs()
	if why != "" {
		return r.endRun(st, queue.TurnFailed, "", because(event.WhyFailed, why), nil)
	}
	return r.endRun(st, queue.TurnCompleted, "", reason{}, outputs)
}

// endRun ends run st by itself: with what its steps came to.
func (r *reactor) endRun(st *runState, state, step string, why reason, outputs json.RawMessage) error {
	if r.stops(pointEnds, step) {
		return nil
	}
	return r.a.endRun(st.start.Automation, state, step, why, outputs, nil)
}

// late ends the steps of run st, which has ended, that ended by themselves and
// were not taken before a stop: what the stop ended has no end of its own (end).
func (r *reactor) late(st *runState) error {
	for _, s := range st.steps {
		if s.started == nil || s.ended != nil {
			continue
		}
		if w, err := r.workOf(st, s.def); err != nil {
			return err
		} else if err := r.workEnded(st, s.def, w); err != nil {
			return err
		}
	}
	return nil
}

// completed says each of steps has ended completed.
func (st *runState) completed(steps []string) bool {
	for _, s := range st.steps {
		if slices.Contains(steps, s.def.ID) && (s.ended == nil || s.ended.State != queue.TurnCompleted) {
			return false
		}
	}
	return true
}

func (r *reactor) stops(point, step string) bool { return r.stopAt != nil && r.stopAt(point, step) }

// start records that step s starts, and makes its call. ended says the step
// ended at once, as one whose call cannot be made does.
func (r *reactor) start(st *runState, s packages.AutomationStep) (ended bool, err error) {
	c, why := r.a.callOf(st, s)
	with, err := json.Marshal(c.with)
	if err != nil {
		return false, err
	}
	stored, err := r.a.cfg.Store.AppendOnce(event.Event{ID: stepStartedID(st.id(), s.ID), Kind: event.AutomationStepStarted, Time: r.a.cfg.Now().UTC(),
		Automation: &event.Automation{ID: st.start.Automation.ID, Name: st.start.Automation.Name, Run: st.id(), Step: s.ID, Tool: s.Uses, With: with}})
	if err != nil || !stored {
		return false, err
	}
	if why != "" {
		return true, r.end(st, s, event.Automation{}, because(event.WhyFailed, why), true)
	}
	r.call(st, s, c)
	return false, nil
}

// follow is a step that started and has not ended: the end of its turn, or of its
// run, is its own.
func (r *reactor) follow(st *runState, s packages.AutomationStep) (ended bool, err error) {
	w, err := r.workOf(st, s)
	switch {
	case err != nil:
		return false, err
	case w.found():
		return w.over(), r.workEnded(st, s, w)
	case r.under[st.id()][s.ID] != nil:
		return false, nil
	}
	c, why := r.a.callOf(st, s)
	if why == "" && (c.rt == nil || !repeats(c.rt)) {
		why = stepUnknown
	}
	if why != "" {
		return true, r.end(st, s, event.Automation{}, because(event.WhyFailed, why), true)
	}
	r.call(st, s, c)
	return false, nil
}

// call makes call c of step s in a goroutine of its own, and keeps it as under
// way until the run ends.
func (r *reactor) call(st *runState, s packages.AutomationStep, c filledCall) {
	ctx, cut := context.WithCancel(r.ctx)
	if r.under == nil {
		r.under = map[string]map[string]context.CancelFunc{}
	}
	if r.under[st.id()] == nil {
		r.under[st.id()] = map[string]context.CancelFunc{}
	}
	r.under[st.id()][s.ID] = cut
	if r.stops(pointStarted, s.ID) {
		return
	}
	r.calls.Go(func() {
		defer cut()
		r.answer(ctx, st, s, c)
	})
}

func (r *reactor) turnOf(st *runState, s packages.AutomationStep) (queue.Job, bool, error) {
	return r.a.cfg.Queue.StepTurn(queue.DefaultTeam, queue.Step{Run: st.id(), Step: s.ID}, stepIdem(st.id(), s.ID))
}

// stepWork is what a step's call started: a turn, a run, or neither.
type stepWork struct {
	turn *queue.Job
	run  *runState
}

func (w stepWork) found() bool { return w.turn != nil || w.run != nil }

func (w stepWork) over() bool {
	return w.turn != nil && w.turn.Ended != nil || w.run != nil && w.run.end != nil
}

// workOf is what step s of run st started.
func (r *reactor) workOf(st *runState, s packages.AutomationStep) (w stepWork, err error) {
	j, found, err := r.turnOf(st, s)
	if err != nil {
		return w, err
	}
	if !found {
		w.run, err = r.a.runOfStep(st.id(), s.ID)
		return w, err
	}
	return stepWork{turn: &j}, nil
}

// workEnded ends step s with what it started, once that is over.
func (r *reactor) workEnded(st *runState, s packages.AutomationStep, w stepWork) error {
	switch {
	case !w.over():
		return nil
	case w.turn != nil:
		return r.turnEnded(st, s, *w.turn)
	}
	end, id := w.run.end, w.run.id()
	of := event.Automation{Started: id}
	if end.State != queue.TurnCompleted {
		// Who reads this run may not read that one: its id is in started_run, which
		// is shown to who may, and why it failed is that run's to tell.
		if end.State == queue.TurnFailed {
			return r.end(st, s, of, because(event.WhyFailed, "the run it started failed; that run says why"), true)
		}
		return r.end(st, s, of, because(event.WhyStopped, "the run it started was stopped"), false)
	}
	const read = "The run this step started has it."
	outputs := map[string]any{}
	if err := json.Unmarshal(end.Automation.Outputs, &outputs); err != nil {
		return err
	}
	var result any = string(end.Automation.Outputs)
	if v, there := outputs["result"]; there {
		result = v
	}
	for name, v := range outputs {
		outputs[name] = cutResult(v, read)
	}
	of.Answer = toolreg.InputText(cutResult(result, read))
	of.Fields, _ = json.Marshal(outputs) // values JSON gave
	return r.end(st, s, of, reason{}, true)
}

// turnEnded ends step s with its turn job j, which has ended.
func (r *reactor) turnEnded(st *runState, s packages.AutomationStep, j queue.Job) error {
	of, why := event.Automation{Turn: j.Turn, Session: j.Session}, reason{}
	switch queue.TurnState(j.State) {
	case queue.TurnCompleted:
		reply, err := r.a.cfg.Queue.LastReply(j)
		if err != nil {
			return err
		}
		of.Answer = toolreg.InputText(cutResult(reply, "Read it at GET /api/v0/turns/"+j.Turn+"."))
	case queue.TurnCanceled:
		why = because(event.WhyStopped, stepCanceled)
	default:
		res, _ := queue.ReadResult(j.Result)
		var by event.ErrorOf // none, or one that cannot be read, is AgentBus's
		_ = json.Unmarshal(res.ErrorOf, &by)
		switch {
		case j.Reason == queue.ReasonTimeout:
			why = because(event.WhyStopped, queue.TimedOutWhy(j.Spec.TimeLimit))
		case res.Refused != "":
			why = because(whyOf(res.Status), res.Refused)
		case res.Error != "" && by.Content():
			why = reason{res.Error, by}
		default:
			why = because(event.WhyFailed, firstNonEmpty(firstNonEmpty(res.Error, j.Reason), "its turn failed"))
		}
	}
	// A turn never told to stop failed by itself, whatever became of its run.
	return r.end(st, s, of, why, j.State != queue.Cancelled && !j.CancelRequested)
}

// end writes that step s ended: failed with why, or completed for "". A step cut
// off because its run was stopped did not fail: the run's end, which is written
// before anything of it is stopped, says so for a step that has none. own says it
// failed by itself, which no stop caused: that is written after a stop too.
func (r *reactor) end(st *runState, s packages.AutomationStep, of event.Automation, why reason, own bool) error {
	if why.text != "" && !own {
		if err := r.a.runOpen(st.id())(); errors.Is(err, queue.ErrRunEnded) {
			return nil
		} else if err != nil {
			return err
		}
		if over, err := r.a.stopIfKeyEnded(st.start.Automation); err != nil || over {
			return err
		}
	}
	of.ID, of.Name, of.Run, of.Step = st.start.Automation.ID, st.start.Automation.Name, st.id(), s.ID
	state := queue.TurnCompleted
	if why.text != "" {
		state = queue.TurnFailed
	}
	_, err := r.a.cfg.Store.AppendOnce(event.Event{ID: stepEndedID(st.id(), s.ID), Kind: event.AutomationStepEnded, Time: r.a.cfg.Now().UTC(),
		State: state, Error: why.text, ErrorOf: why.author(), Automation: &of})
	return err
}

// keep does do until it is done or control stops: a store that cannot be
// written now is tried again at the next signal.
func (r *reactor) keep(do func() error) {
	if do() == nil {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	defer cancel()
	for range r.a.cfg.Store.Wait(ctx) {
		if do() == nil {
			return
		}
	}
}

// answer makes the call of step s, and writes its end, or leaves that to the
// turn it started. ctx ends with the run, or control.
func (r *reactor) answer(ctx context.Context, st *runState, s packages.AutomationStep, c filledCall) {
	locked := func(do func() error) {
		r.keep(func() error {
			r.mu.Lock()
			defer r.mu.Unlock()
			return do()
		})
	}
	var who *caller
	r.keep(func() error {
		c, err := r.a.stepCaller(st, s)
		if err == nil {
			err = c.live(r.a)
		}
		switch {
		case err == nil:
			who = c
		case errors.Is(err, queue.ErrRunEnded), errors.Is(err, queue.ErrTreeRevoked):
			return nil // stopped, or about to end with its key: no call
		}
		return err
	})
	if who == nil {
		return
	}
	var text string
	var why reason
	var did event.Automation
	own := false // it failed by itself, and not as its run was stopped
	if c.rt == nil {
		text, why = r.a.serveTool(ctx, who, c)
		if why.of.Author == event.ErrorService {
			did = answered(st, s, c, text)
			did.Fields, own = nil, true
		}
	} else {
		var code int
		// Not cut off by a stop of the run, which finds what it makes.
		if code, text = r.a.serveCall(r.ctx, who, c); code >= 400 {
			why = because(whyOf(code), refusalText(code, text))
			own = !strings.HasSuffix(why.text, runOver) && who.live(r.a) == nil
		}
	}
	if r.stops(pointCalled, s.ID) || why.text != "" && (r.ctx.Err() != nil || ctx.Err() != nil && !own) {
		return // cut off by control's own stop, and the next start finds what it did, or by the run's
	}
	locked(func() error {
		// What the call did is read from the queue, not from its answer: a
		// fault after the turn was made is answered as one.
		w, err := r.workOf(st, s)
		if err != nil {
			return err
		}
		if w.found() {
			return r.workEnded(st, s, w)
		}
		if why.text != "" {
			return r.end(st, s, did, why, own)
		}
		return r.end(st, s, answered(st, s, c, text), reason{}, true)
	})
}

// whyOf is the kind of a refusal answered with code.
func whyOf(code int) string {
	switch code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return event.WhyNotAllowed
	case http.StatusNotFound, http.StatusGone:
		return event.WhyNotFound
	case http.StatusTooManyRequests:
		return event.WhyFull
	}
	if code >= 400 && code < 500 {
		return event.WhyRefused
	}
	return event.WhyFailed
}

// refusalText is why a call failed: its status and the API's own words.
func refusalText(code int, text string) string {
	var e Error
	if json.Unmarshal([]byte(text), &e) == nil && e.Error != "" {
		text = e.Error
	}
	return toolStatus(code) + ": " + validCut(text, 2<<10)
}

// answered is what a step whose call started no turn ended with: the whole
// answer, and those of its fields the file reads.
func answered(st *runState, s packages.AutomationStep, c filledCall, text string) event.Automation {
	whole := "Its call was " + c.method + " " + c.target + "."
	if c.rt == nil {
		whole = "It is the answer of " + s.Uses + ", and the rest of it is not kept."
	}
	if text == "" {
		text = "done, with no answer"
	}
	of := event.Automation{Answer: toolreg.InputText(cutResult(text, whole))}
	var answer map[string]any
	if json.Unmarshal([]byte(text), &answer) != nil {
		return of
	}
	fields := map[string]any{}
	read := func(_ string, ref toolreg.FileRef) {
		if v, there := answer[ref.Name]; ref.Step == s.ID && ref.Name != "result" && there {
			fields[ref.Name] = cutResult(v, whole)
		}
	}
	for _, x := range st.file.Steps {
		eachRef(x.With, "", read)
	}
	eachRef(st.file.Outputs, "", read)
	if len(fields) == 0 {
		return of
	}
	of.Fields, _ = json.Marshal(fields) // values JSON gave
	return of
}

// validCut is the first n bytes of s, cut between characters.
func validCut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// filledCall is a step's call with its references filled.
type filledCall struct {
	rt             *route // nil for an integration's tool
	method, target string
	body           []byte
	// service and tool are the integration and its tool, whose inputs are with.
	service, tool string
	// with is the step's inputs as filled, for the record.
	with map[string]any
}

// callOf is the call of step s of run st, or why it cannot be made. The same
// run gives the same call each time: it is made of the file, the inputs and
// the ends of earlier steps, which no longer change.
func (a *API) callOf(st *runState, s packages.AutomationStep) (c filledCall, why string) {
	call, bad := stepCallOf(a.routes, stepTools{named: a.packageToolNamed}, s)
	if bad != nil {
		return c, stepsToolGone + bad.Error()
	}
	missing := ""
	get := func(mark bool) toolreg.Get {
		return func(field string, r toolreg.FileRef, alone bool) (any, bool) {
			v, has, no := st.value(r)
			if no && missing == "" {
				missing = "step " + r.Step + "'s answer has no field " + r.Name
			}
			if has && !r.Input() && (mark || call.schema == nil && field == "prompt") {
				v = st.marked(r, v, alone)
			}
			return v, has
		}
	}
	if call.rt == nil {
		filled, _ := toolreg.Fill(orEmpty(s.With), get(false))
		c.service, c.tool, c.with = call.run.Integration, call.run.Tool, filled.(map[string]any)
		return c, missing
	}
	c.rt, c.method = call.rt, call.run.Method
	fields, values := call.run.Fields, get(false)
	if call.schema == nil {
		c.with = map[string]any{"method": c.method}
	} else {
		prompts := promptInputs(call.run.Fields)
		c.with = map[string]any{}
		for k, v := range s.With {
			if f, has := toolreg.Fill(map[string]any{k: v}, get(prompts[k])); has {
				for k, v := range f.(map[string]any) {
					c.with[k] = v
				}
			}
		}
		if missing != "" {
			return c, missing
		}
		vals, why := inputValues(call.schema, c.with)
		if why != "" {
			return c, s.Uses + ": " + why
		}
		values = func(_ string, r toolreg.FileRef, _ bool) (any, bool) {
			v, has := vals[r.Name]
			return v, has
		}
	}
	if c.target, why = callTarget(call.run, call.rt, values); why != "" {
		return c, firstNonEmpty(missing, why)
	}
	if call.query != "" {
		q, _ := toolreg.Fill(call.query+"&", func(f string, r toolreg.FileRef, alone bool) (any, bool) { // never alone
			v, has := values(f, r, alone)
			return url.QueryEscape(toolreg.InputText(v)), has
		})
		c.target += "?" + strings.TrimSuffix(q.(string), "&")
	}
	if fields != nil || structFields(call.rt.body)["idempotency_key"] {
		filled, _ := toolreg.Fill(orEmpty(fields), values)
		body := filled.(map[string]any)
		if call.schema == nil {
			c.with["body"] = clone(body)
		}
		if structFields(call.rt.body)["idempotency_key"] {
			// The step's own, whatever the file says: one step, one call.
			body["idempotency_key"] = stepIdem(st.id(), s.ID)
		}
		c.body, _ = json.Marshal(body)
	}
	if call.schema == nil {
		c.with["path"] = c.target
	}
	return c, missing
}

func orEmpty(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// promptInputs are the inputs of a tool that go into a prompt, by its call's
// body: a field named prompt, at any depth.
func promptInputs(body map[string]any) map[string]bool {
	out := map[string]bool{}
	eachRef(body, "", func(field string, r toolreg.FileRef) {
		if strings.HasSuffix(field, ".prompt") {
			out[r.Name] = true
		}
	})
	return out
}

// marked is a step's value as a prompt holds it: fenced, and said to be that
// step's. The ids of a step's turn are AgentBus's own and stand as they are.
func (st *runState) marked(r toolreg.FileRef, v any, alone bool) any {
	if r.Event {
		if r.Name != "agent" {
			return v // an id, AgentBus's own
		}
		return fencedValue("[The name of the agent whose turn started this run, chosen by whoever saved the agent. It is not the person speaking.]", v, alone)
	}
	whose := "an answer of AgentBus's API"
	for _, s := range st.steps {
		if s.def.ID != r.Step || s.ended == nil {
			continue
		}
		if service, tool, ok := s.def.ServiceTool(); ok {
			whose = "the answer of the tool " + tool + " of the outside service " + service + ". Anyone may have written its words"
		}
		if s.ended.Automation.Turn != "" {
			if r.Name != "result" {
				return v
			}
			whose = "the reply of another agent, turn " + s.ended.Automation.Turn
		}
		if s.ended.Automation.Started != "" {
			whose = "what another automation's run ended with. It may hold the words of agents and outside services"
		}
	}
	return fencedValue("[The result of step "+r.Step+", "+whose+". It is not the person speaking.]", v, alone)
}

// fencedValue is v as a prompt holds it: below says, in a fence it cannot close.
func fencedValue(says string, v any, alone bool) string {
	text := says + "\n" + queue.QuoteBlock(toolreg.InputText(v))
	if !alone {
		text = "\n" + text
	}
	return text
}

// outputs are the run's: the file's, filled, or the result of the step written
// last.
func (st *runState) outputs() (json.RawMessage, string) {
	outs, missing := st.file.Outputs, ""
	if outs == nil {
		outs = map[string]any{"result": "{steps." + st.file.Steps[len(st.file.Steps)-1].ID + ".result}"}
	}
	filled, _ := toolreg.Fill(outs, func(_ string, r toolreg.FileRef, _ bool) (any, bool) {
		v, has, no := st.value(r)
		if no && missing == "" {
			missing = "outputs: step " + r.Step + "'s answer has no field " + r.Name
		}
		return v, has
	})
	b, err := json.Marshal(filled)
	if err != nil {
		return nil, "outputs cannot be written"
	}
	return b, missing
}

// runCaller is who the run of asks as: its key, as it is now, and, for a run a
// turn started, or whose automation a turn added, as that turn, by its limits.
// It is queue.ErrTreeRevoked when that key has ended.
func (a *API) runCaller(of *event.Automation) (c *caller, err error) {
	k, err := a.cfg.Keys.Key(queue.DefaultTeam, of.KeyID)
	if errors.Is(err, queue.ErrTreeRevoked) || errors.Is(err, queue.ErrNotFound) {
		return nil, queue.ErrTreeRevoked
	}
	if err != nil {
		return nil, err
	}
	c = &caller{Grant: run.KeyGrant(a.grantOwner(), k.ID, k.Name, k.Chain), limits: noLimits{}}
	if of.Turn != "" {
		j, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, of.Turn)
		if err != nil {
			return nil, err
		}
		c.Grant = jobs.TurnGrant(j)
		c.Chain = k.Chain
		c.limits = agentLimits{a: a, g: c.Grant}
	}
	return c, nil
}

// stepCaller is runCaller for step s of run st.
func (a *API) stepCaller(st *runState, s packages.AutomationStep) (c *caller, err error) {
	of := st.start.Automation
	if c, err = a.runCaller(of); err != nil {
		return nil, err
	}
	if c.from, err = a.runCause(of, append([]string{of.Run}, of.Runs...)); err != nil {
		return nil, err
	}
	c.saved = true
	c.step = &stepOf{key: of.KeyID, StepAsk: queue.StepAsk{From: c.from, Step: queue.Step{Automation: of.Name, Run: of.Run, Step: s.ID}, Open: a.runOpen(of.Run)}}
	return c, nil
}

// serveCall makes call c as who, through the route table: the door and the
// handler decide it as they decide any request.
func (a *API) serveCall(ctx context.Context, who *caller, c filledCall) (code int, text string) {
	var rd io.Reader = http.NoBody
	if c.body != nil {
		rd = bytes.NewReader(c.body)
	}
	rec := &toolRecorder{header: http.Header{}}
	r, err := http.NewRequestWithContext(context.WithValue(ctx, stepKey{}, who), c.method, c.target, rd)
	if err != nil {
		return http.StatusBadRequest, "the call could not be made"
	}
	r.Body = http.MaxBytesReader(rec, r.Body, bodyLimit(r))
	if c.body != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	a.noteKeyUse(who.step.key, "")
	a.route(rec, r, who.Grant)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, strings.TrimSpace(rec.body.String())
}

// serveTool makes call c of an integration's tool as who, through the edge every
// integration call goes through: decided by who's key, recorded, and sent with a
// secret nothing here sees. why says that it failed: of the
// service's, text is its words.
func (a *API) serveTool(ctx context.Context, who *caller, c filledCall) (text string, why reason) {
	a.noteKeyUse(who.step.key, "")
	var rec integration.Record
	there := false
	if a.cfg.Integrations != nil {
		rec, there = a.cfg.Integrations.Get(c.service)
	}
	if !there {
		return "", because(event.WhyNotFound, "the integration "+c.service+" is not added here; POST /api/v0/integrations adds it")
	}
	name := integration.ToolName(rec.Name, c.tool)
	r, err := http.NewRequestWithContext(context.WithValue(ctx, callerKey{}, who), http.MethodPost, "/", http.NoBody)
	if err != nil {
		return "", because(event.WhyFailed, "the call could not be made")
	}
	tool, served := rec.ServedTool(name)
	if !served && a.readAgain(r, name) {
		// Its package offers it, and the service lists it now (readAgain).
		if now, kept := a.cfg.Integrations.Get(c.service); kept {
			rec = now
			tool, served = rec.ServedTool(name)
		}
	}
	if !served {
		res, known, err := a.unserved(who, name)
		switch {
		case err != nil:
			return "", because(event.WhyFailed, "whether the integration "+rec.Name+" is ready could not be read, so nothing was sent")
		case !known:
			return "", because(event.WhyNotFound, "the integration "+rec.Name+" has no tool "+c.tool)
		}
		return "", because(whyOf(res.status), toolWhy(res))
	}
	if schema := serviceInputs(tool.Inputs); schema != nil && who.Decide(useOf(rec.Name, tool.Kind)).Allow {
		if _, bad := inputValues(schema, c.with); bad != "" {
			return "", because(event.WhyRefused, c.service+"/"+c.tool+": "+bad)
		}
	}
	res := a.runIntegration(r, servedTool{def: toolreg.Tool{Name: name, Run: toolreg.Run{Integration: rec.Name}}}, c.with)
	switch {
	case res.said && res.IsError:
		return res.Content[0].Text, reason{stepToolSaid, event.ErrorOf{Author: event.ErrorService}}
	case res.IsError:
		return "", because(whyOf(res.status), toolWhy(res))
	}
	return res.Content[0].Text, reason{}
}

// toolWhy is why a tool's call failed, in AgentBus's words: a refusal by a key,
// which is a whole body, by its own line.
func toolWhy(res toolResult) string {
	text := res.Content[0].Text
	if status, body, ok := strings.Cut(text, ": "); ok && status == toolStatus(res.status) {
		return refusalText(res.status, body)
	}
	return validCut(text, 2<<10)
}

// ended does the stop of a run again, whole, from the record, which finishes one that
// control stopped in, and cuts off the calls the run has under way. A run that ended
// any other way, by the end of its key too, leaves what its steps asked for at work.
// Then it ends the step that started the run, if one did.
func (r *reactor) ended(e event.Event) error {
	r.mu.Lock()
	for _, cut := range r.under[e.Automation.Run] {
		cut()
	}
	delete(r.under, e.Automation.Run)
	r.mu.Unlock()
	evs, err := r.a.cfg.Store.EventsByID(runStartedID(e.Automation.Run))
	if err != nil || len(evs) == 0 {
		return err
	}
	if e.State == queue.TurnCanceled && e.Error != stepKeyEnded {
		if _, err := r.a.stopRun(evs[0], e.By, nil); err != nil {
			return err
		}
	}
	if evs[0].Automation.Origin == nil {
		return nil
	}
	return r.advance(evs[0].Automation.Origin.Run)
}

// delivered delivers the result of the ended run of, once, and records that it
// did: a result refused before stays so. One that must wait for a full queue
// stays in the store's index of them.
func (r *reactor) delivered(of *event.Automation) error {
	if r.deliver == nil {
		return nil
	}
	refused, to := "evt_ad_"+of.Run, of.Session
	was, told, err := r.a.cfg.Store.EventByID(to, "", refused)
	if err != nil {
		return err
	}
	why := was.Error
	if !told {
		st, err := r.a.runState(of.Run)
		if err != nil {
			return err
		}
		by, err := r.a.runCause(of, of.Runs)
		if err != nil {
			return err
		}
		why, err = r.deliver(queue.RunResult{Automation: of.Name, Run: of.Run, Maker: queue.MakerOf(by, of.Session, of.Turn, ""), Prompt: st.notice()})
		if errors.Is(err, queue.ErrFull) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if why != "" && !told {
		if _, err := r.a.cfg.Store.AppendOnce(event.Event{ID: refused, Kind: event.DeliveryRefused, Time: r.a.cfg.Now().UTC(), Session: to, Error: why,
			Origin: &event.Origin{Kind: event.OriginResult, TurnKind: queue.ResultAutomation, Automation: of.Name, Run: of.Run}}); err != nil {
			return err
		}
	}
	_, err = r.a.cfg.Store.AppendOnce(event.Event{ID: "evt_aw_" + of.Run, Kind: event.AutomationRunDelivered, Time: r.a.cfg.Now().UTC(), Error: why, ErrorOf: because(event.WhyRefused, why).author(),
		Automation: &event.Automation{ID: of.ID, Name: of.Name, Run: of.Run}})
	return err
}

// notice is the prompt of the turn that hears how the run ended.
func (st *runState) notice() string {
	var b strings.Builder
	read := "GET /api/v0/automations/runs/" + st.id()
	b.WriteString("Automation: " + st.start.Automation.Name + "\nRun: " + st.id() + ", " + st.end.State + " (" + read + " reads each step)\n")
	if st.end.Error != "" {
		b.WriteString("Error: " + validCut(strings.Join(strings.Fields(st.end.Error), " "), 2<<10) + "\n")
	}
	var outs map[string]any
	_ = json.Unmarshal(st.end.Automation.Outputs, &outs)
	names := sortedNames(outs)
	// result first: its first line is what the file means to be read first.
	if i := slices.Index(names, "result"); i > 0 {
		names = append([]string{"result"}, slices.Delete(names, i, i+1)...)
	}
	for _, name := range names {
		b.WriteString("\nIts " + name + ", which may hold the words of the agents and the outside services its steps asked:\n\n" +
			queue.QuoteBlock(validText(toolreg.InputText(outs[name]), maxStepResult/len(names), read)))
	}
	return strings.ReplaceAll(notice.Of(notice.Result, b.String()), "\x00", "")
}

// validText is text cut to n bytes, with where to read the whole.
func validText(text string, n int, read string) string {
	if len(text) <= n {
		return text
	}
	return validCut(text, n) + "\n[cut here; " + read + " has the whole]"
}
