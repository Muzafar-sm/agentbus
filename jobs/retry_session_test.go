package jobs

import (
	"testing"
	"time"

	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// A continue never runs over what happened to its session after the failure:
// a stop the person asked for, or a later turn of the session (queue/retry.go).

// The person stops a turn whose vendor cannot be reached, and its agent gives
// up by itself before the runner hears the stop (it hears it on its next
// beat), so the runner finishes the turn failed, not cancelled. The stop
// holds: no turn continues it.
func TestStoppedUnreachedTurnIsNotContinued(t *testing.T) {
	e := newRetryEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(e.r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	e.call(t, j, 1, 502, gateway.Unreached)
	if c, err := e.q.Cancel(queue.DefaultTeam, j.ID); err != nil || !c.CancelRequested {
		t.Fatalf("stop: %+v %v", c, err)
	}
	f := agentFailed
	f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}
	if _, _, err := e.q.Accept(e.r.ID, a.ID, a.Number, f); err != nil {
		t.Fatal(err)
	}
	got, err := endAccepted(e.st, e.q, queue.AcceptedFinish{Runner: e.r.ID, Attempt: a.ID, Number: a.Number, Job: j, Finish: f})
	if err != nil {
		t.Fatal(err)
	}
	if got.Reason == queue.ReasonContinued {
		t.Errorf("the stopped turn ended %s (%s), want it not continued", got.State, got.Reason)
	}
	if next := e.queued(t, got.Session); len(next) != 0 {
		t.Fatalf("%d turn(s) queued to continue a turn the person stopped: %+v", len(next), next[0].Links.Retry)
	}
}

// A turn fails on an unreachable vendor and its continue waits a minute.
// Meanwhile the person sends the work again in the session, and that turn
// runs and finishes. The continue never runs after it (it would tell the model
// its last turn could not reach the vendor, and do the work again): the
// person's turn ended it, and its record says so.
func TestLaterTurnEndsAWaitingContinue(t *testing.T) {
	e := newRetryEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	first := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
	if first.Reason != queue.ReasonContinued {
		t.Fatalf("the failed turn ended %s (%s), want continued", first.State, first.Reason)
	}
	waiting := e.queued(t, first.Session)
	if len(waiting) != 1 || waiting[0].Links.Retry == nil {
		t.Fatalf("queued after the failure: %+v, want its continue", waiting)
	}
	e.skew.Add(int64(10 * time.Second))
	again, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it",
		Session: ids.SessionID(first.Session)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	cont, err := e.q.Get(queue.DefaultTeam, waiting[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if cont.State != queue.Cancelled || cont.Reason != queue.ReasonSuperseded {
		t.Errorf("the continue after the person's turn was made: %s (%s), want cancelled (%s)", cont.State, cont.Reason, queue.ReasonSuperseded)
	}
	if got := e.run(t, queue.Finish{Status: queue.Finished}, nil); got.ID != again.ID || got.State != queue.Finished {
		t.Fatalf("ran %s (%s), want the person's turn %s", got.ID, got.State, again.ID)
	}
	e.skew.Add(int64(2 * time.Minute))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("after the person's turn finished, %s ran (retry %+v, prompt %q)", j.Turn, j.Links.Retry, j.Spec.Prompt)
	}
}

// A turn fails on an unreachable vendor while the person's next turn already
// waits behind it in the session. That turn continues the session: no
// continue is made to run after it.
func TestNoContinueWhenTheSessionHasATurnWaiting(t *testing.T) {
	e := newRetryEnv(t)
	session := ids.SessionID("s_retry_waiting")
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it", Session: session}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(e.r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	next, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "and test it", Session: session}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	e.call(t, j, 1, 502, gateway.Unreached)
	f := agentFailed
	f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}
	if _, _, err := e.q.Accept(e.r.ID, a.ID, a.Number, f); err != nil {
		t.Fatal(err)
	}
	got, err := endAccepted(e.st, e.q, queue.AcceptedFinish{Runner: e.r.ID, Attempt: a.ID, Number: a.Number, Job: j, Finish: f})
	if err != nil {
		t.Fatal(err)
	}
	if got.Reason != queue.ReasonContinued {
		t.Errorf("the failed turn ended %s (%s), want continued by the turn that waits", got.State, got.Reason)
	}
	// The person's message is hidden until a runner takes it (queue/notes.go),
	// so the list shows only a continue, if one was made.
	for _, w := range e.queued(t, string(session)) {
		t.Errorf("queued: %s retry %+v prompt %q", w.ID, w.Links.Retry, w.Spec.Prompt)
	}
	if got := e.run(t, queue.Finish{Status: queue.Finished}, nil); got.ID != next.ID {
		t.Fatalf("ran %s, want the person's %s", got.ID, next.ID)
	}
	e.skew.Add(int64(time.Hour))
	if j, _, ok, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("after the person's turn finished, %s ran (retry %+v): %v", j.Turn, j.Links.Retry, err)
	}
}
