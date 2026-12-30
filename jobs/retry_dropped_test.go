package jobs

import (
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// The ways a continue is dropped that retry_session_test.go does not hold: at
// the take, by a stop of the turn that failed, and what the record then says.

// unreachedTurn runs a new turn that fails on an unreachable vendor, and
// gives it and its continue.
func (e *retryEnv) unreachedTurn(t *testing.T) (failed, cont queue.Job) {
	t.Helper()
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	failed = e.run(t, agentFailed, e.unreached(t))
	return failed, e.continueOf(t, failed)
}

func (e *retryEnv) unreached(t *testing.T) func(queue.Job) {
	return func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) }
}

// continueOf is the one turn queued in failed's session, its continue.
func (e *retryEnv) continueOf(t *testing.T, failed queue.Job) queue.Job {
	t.Helper()
	w := e.queued(t, failed.Session)
	if len(w) != 1 || w[0].Links.Retry == nil || w[0].Links.Retry.Of != failed.Turn {
		t.Fatalf("queued after %s failed: %+v, want its continue", failed.Turn, w)
	}
	return w[0]
}

// send makes a turn in session, as the person's message does.
func (e *retryEnv) send(t *testing.T, session, prompt string) queue.Job {
	t.Helper()
	j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: prompt, Session: ids.SessionID(session)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// dropped holds that continue c ended cancelled with reason, never ran, and
// that its turn.ended says it was not needed and names turn.
func (e *retryEnv) dropped(t *testing.T, c queue.Job, reason, turn string) {
	t.Helper()
	got, err := e.q.Get(queue.DefaultTeam, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != queue.Cancelled || got.Reason != reason {
		t.Fatalf("the continue is %s (%s), want cancelled (%s)", got.State, got.Reason, reason)
	}
	if _, _, err := RecordTurnEnds(e.q, e.st, nil, e.now(), 100); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := e.st.EventByID("", c.Turn, endedID(c.ID))
	if err != nil || !ok || ev.State != queue.TurnCanceled || !strings.Contains(ev.Error, "not needed") || !strings.Contains(ev.Error, turn) {
		t.Fatalf("the continue's turn.ended: state %q error %q (%v %v), want canceled, not needed, naming %s", ev.State, ev.Error, ok, err, turn)
	}
}

// After an outage of some tries a continue waits 8 minutes. Two newer turns
// of its session run and end meanwhile. At its time nothing runs, and the
// record says why.
func TestContinueEightMinutesAheadIsDroppedForNewerTurns(t *testing.T) {
	e := newRetryEnv(t)
	failed, cont := e.unreachedTurn(t)
	for cont.Links.Retry.Try < 4 {
		e.skew.Add(int64(8 * time.Minute))
		failed = e.run(t, agentFailed, e.unreached(t))
		cont = e.continueOf(t, failed)
	}
	if wait := cont.NotBefore.Sub(*failed.Ended); wait != 8*time.Minute {
		t.Fatalf("the continue waits %v, want 8m", wait)
	}
	var newer [2]queue.Job
	for i := range newer {
		newer[i] = e.send(t, failed.Session, "go on")
		// The session was idle but for the continue: the message is a turn
		// at once, never hidden as a note for a working turn.
		if newer[i].Hidden() {
			t.Fatalf("message %d is hidden as a note (%s)", i, newer[i].Links.Steer)
		}
		if got := e.run(t, queue.Finish{Status: queue.Finished}, nil); got.ID != newer[i].ID {
			t.Fatalf("ran %s, want %s", got.ID, newer[i].ID)
		}
	}
	e.skew.Add(int64(9 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("at the continue's time %s was handed out (%v)", j.Turn, err)
	}
	e.dropped(t, cont, queue.ReasonSuperseded, newer[0].Turn)
}

// A runner holds the continue when the newer turn is made, so making the turn
// cannot end it. The runner is lost before it starts, and the continue goes
// back to the queue: the take that would hand it out again drops it, and
// hands out the newer turn.
func TestContinueGivenBackIsDroppedAtTheTake(t *testing.T) {
	e := newRetryEnv(t)
	failed, cont := e.unreachedTurn(t)
	e.skew.Add(int64(2 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || !ok || j.ID != cont.ID {
		t.Fatalf("took %s (%v %v), want the continue", j.ID, ok, err)
	}
	newer := e.send(t, failed.Session, "do this instead")
	e.skew.Add(int64(2 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || !ok || j.ID != newer.ID {
		t.Fatalf("took %s (%v %v), want the newer turn %s", j.ID, ok, err, newer.ID)
	}
	e.dropped(t, cont, queue.ReasonSuperseded, newer.Turn)
}

// The same, but the newer message was withdrawn before the continue came
// back: nothing else goes on with the work, so the continue runs.
func TestContinueGivenBackRunsWhenTheNewerMessageWasWithdrawn(t *testing.T) {
	e := newRetryEnv(t)
	failed, cont := e.unreachedTurn(t)
	e.skew.Add(int64(2 * time.Minute))
	if _, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, err := e.q.Cancel(queue.DefaultTeam, e.send(t, failed.Session, "never mind").ID); err != nil {
		t.Fatal(err)
	}
	e.skew.Add(int64(2 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || !ok || j.ID != cont.ID {
		t.Fatalf("took %q (%v %v), want the continue", j.ID, ok, err)
	}
}

// The person stops the turn after it failed, while its continue waits. The
// stop reaches the continue.
func TestStopOfTheFailedTurnDropsItsContinue(t *testing.T) {
	e := newRetryEnv(t)
	first, _ := e.unreachedTurn(t)
	e.skew.Add(int64(2 * time.Minute))
	cont := e.continueOf(t, e.run(t, agentFailed, e.unreached(t)))
	got, err := e.q.Cancel(queue.DefaultTeam, first.ID)
	if err != nil || got.ID != cont.ID {
		t.Fatalf("the stop reached %s (%v), want the continue %s", got.ID, err, cont.ID)
	}
	e.skew.Add(int64(time.Hour))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("after the stop %s was handed out (%v)", j.Turn, err)
	}
	e.dropped(t, cont, queue.ReasonNotContinued, first.Turn)
}

// A message given to the failing turn as a note is no turn that waits: its
// job ends with that turn, so the turn still gets its continue.
func TestContinueMadeWhenTheWaitingMessageWasGivenAsANote(t *testing.T) {
	e := newRetryEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(e.r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	e.send(t, j.Session, "and test it")
	notes, err := e.q.AttemptNotes(e.r.ID, a.ID, a.Number)
	if err != nil || len(notes) != 1 {
		t.Fatalf("notes %+v %v, want the message", notes, err)
	}
	f := agentFailed
	f.Unreached, f.Notes = true, []int64{notes[0].ID}
	f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}
	got, err := e.q.End(e.r.ID, a.ID, a.Number, f)
	if err != nil || got.Reason != queue.ReasonContinued {
		t.Fatalf("ended %s (%s) %v, want continued", got.State, got.Reason, err)
	}
	e.continueOf(t, got)
}

// A runner holds the continue, not started, when the failed turn is stopped,
// and is lost. The continue still says it was not needed, and why.
func TestStopOfTheFailedTurnReachesAHeldContinue(t *testing.T) {
	e := newRetryEnv(t)
	failed, cont := e.unreachedTurn(t)
	e.skew.Add(int64(2 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || !ok || j.ID != cont.ID {
		t.Fatalf("took %q (%v %v), want the continue", j.ID, ok, err)
	}
	if _, err := e.q.Cancel(queue.DefaultTeam, failed.ID); err != nil {
		t.Fatal(err)
	}
	e.skew.Add(int64(2 * time.Minute))
	if _, err := e.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	e.dropped(t, cont, queue.ReasonNotContinued, failed.Turn)
}

// The same, but the continue had started: it did work, so it is no dropped
// one, and says only that its runner was lost.
func TestStopOfTheFailedTurnWithItsContinueRunning(t *testing.T) {
	e := newRetryEnv(t)
	failed, cont := e.unreachedTurn(t)
	e.skew.Add(int64(2 * time.Minute))
	_, a, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, err := e.q.Cancel(queue.DefaultTeam, failed.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.q.Start(e.r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	e.skew.Add(int64(2 * time.Minute))
	if _, err := e.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	got, err := e.q.Get(queue.DefaultTeam, cont.ID)
	if err != nil || got.State != queue.Cancelled || got.Reason != queue.ReasonRunnerLost || strings.Contains(string(got.Result), "not needed") {
		t.Fatalf("the continue: %s (%s) %s %v, want cancelled (%s) and no word of not needed", got.State, got.Reason, got.Result, err, queue.ReasonRunnerLost)
	}
}
