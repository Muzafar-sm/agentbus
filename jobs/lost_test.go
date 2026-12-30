package jobs

import (
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// stoppedRemoval queues the removal of session's files and stops it before a
// runner takes it: it ends with no finish.
func stoppedRemoval(t *testing.T, e *outcomeEnv, session string) queue.Job {
	t.Helper()
	if n, _, err := e.q.QueueRemoval(queue.DefaultTeam, queue.Removal{Event: "evt_" + session, Seq: 1, Why: "person", Session: session}, testConnector); err != nil || n != 1 {
		t.Fatalf("queue the removal: %d %v", n, err)
	}
	all, err := e.q.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindRemove}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range all {
		if j.Spec.Remove.Session == session {
			if j, err = e.q.Cancel(queue.DefaultTeam, j.ID); err != nil || j.State != queue.Cancelled {
				t.Fatalf("stop it: %s %v", j.State, err)
			}
			return j
		}
	}
	t.Fatal("no removal")
	return queue.Job{}
}

// A removal that ended with no finish gets its files.removed, once, saying
// why nothing went. The job then names the event, and a write that fails is
// tried again on the next call (0.5.1).
func TestLostRemovalGetsFilesRemoved(t *testing.T) {
	e, rec, _ := newFailingEnv(t)
	j := stoppedRemoval(t, e, "s_1")
	rec.set(1, 0)
	if n, err := CloseLostRemovals(e.q, rec); err == nil || n != 0 {
		t.Fatalf("with the record failing: %d %v", n, err)
	}
	if k := e.kinds(t, "s_1"); k[event.FilesRemoved] != 0 {
		t.Fatalf("the record holds %v", k)
	}
	if n, err := CloseLostRemovals(e.q, rec); err != nil || n != 1 {
		t.Fatalf("closed %d, %v; want the removal", n, err)
	}
	if n, err := CloseLostRemovals(e.q, rec); err != nil || n != 0 {
		t.Fatalf("closed %d again, %v", n, err)
	}
	j, _ = e.q.Get(queue.DefaultTeam, j.ID)
	if res, _ := queue.ReadResult(j.Result); res.RemovedEvent != removedID(j) || res.OutcomeDue {
		t.Fatalf("the job keeps %s", j.Result)
	}
	ev, ok, err := e.st.EventByID("s_1", "", removedID(j))
	if err != nil || !ok || ev.Removed == nil || ev.Removed.Home || ev.Removed.Error != "it was stopped before it finished; send it again" {
		t.Fatalf("files.removed %+v %v %v", ev.Removed, ok, err)
	}
}

// Due outcomes are read a page at a time, so a write that keeps failing
// holds up none after it.
func TestLostRemovalsReadPastFailures(t *testing.T) {
	old := lostPage
	lostPage = 1
	t.Cleanup(func() { lostPage = old })
	e, rec, clock := newFailingEnv(t)
	var last queue.Job
	for _, s := range []string{"s_1", "s_2", "s_3"} {
		last = stoppedRemoval(t, e, s)
		clock.add(1)
	}
	rec.set(2, 0) // the first two writes fail
	if n, err := CloseLostRemovals(e.q, rec); err == nil || n != 1 {
		t.Fatalf("closed %d, %v; want the third", n, err)
	}
	last, _ = e.q.Get(queue.DefaultTeam, last.ID)
	if res, _ := queue.ReadResult(last.Result); res.RemovedEvent == "" {
		t.Fatalf("the third removal waits behind the failed ones: %s", last.Result)
	}
	if n, err := CloseLostRemovals(e.q, rec); err != nil || n != 2 {
		t.Fatalf("closed %d, %v; want the other two", n, err)
	}
}
