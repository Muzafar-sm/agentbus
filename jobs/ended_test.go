package jobs

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

const testLease = 30 * time.Second

func openQS(t *testing.T) (*queue.Queue, *store.Store) {
	t.Helper()
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	return q, st
}

// endTurn creates a turn job, runs it on r, and ends it with status/reason
// through q.End directly -- NOT control's finisher. So the job is ended in
// jobs.db with no turn.ended in the record, which is both the non-finisher end
// (a lost runner, a cancel) and the crash window the reconciler must close.
func endTurn(t *testing.T, q *queue.Queue, r queue.Runner, status, reason string) (turn, session string) {
	t.Helper()
	if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	jb, a, ok, err := q.Take(r.ID, testLease, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: ok=%v err=%v", ok, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, testLease); err != nil {
		t.Fatal(err)
	}
	res := json.RawMessage(`{"session":"` + jb.Session + `","state":"` + queue.TurnState(status) + `"}`)
	if _, err := q.End(r.ID, a.ID, a.Number, queue.Finish{Status: status, Reason: reason, Result: res}); err != nil {
		t.Fatalf("end %s: %v", status, err)
	}
	return jb.Turn, jb.Session
}

func newRunner(t *testing.T, q *queue.Queue) queue.Runner {
	t.Helper()
	// A machine of its own: a session's copy is its machine's (queue/machines.go).
	r, err := q.RegisterRunner(queue.DefaultTeam, "r", []string{"agent:claude"}, queue.HashToken(queue.NewID("tok_")),
		&queue.Capabilities{Machine: queue.NewID("con_")})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// RecordTurnEnds writes turn.ended for every ended turn job whatever its
// outcome (completed, failed, canceled from a cancel), the state mapped as the
// turn's; and it does so for jobs ended without the finisher (the crash and
// lost-runner cases), which have no turn.ended until it runs. A second pass
// stores none (idempotent by job id).
func TestRecordTurnEndsEveryStateIdempotent(t *testing.T) {
	q, st := openQS(t)
	r := newRunner(t, q)
	fin, _ := endTurn(t, q, r, queue.Finished, "")
	fail, _ := endTurn(t, q, r, queue.Failed, queue.ReasonRunnerLost)
	canc, _ := endTurn(t, q, r, queue.Cancelled, "")

	// The finisher never ran, so the record holds no turn.ended yet.
	for _, tn := range []string{fin, fail, canc} {
		if ok, err := st.TurnEnded(tn); err != nil || ok {
			t.Fatalf("turn %s has turn.ended before reconcile: ok=%v err=%v", tn, ok, err)
		}
	}
	n, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50)
	if err != nil || n != 3 {
		t.Fatalf("reconcile: n=%d err=%v; want 3", n, err)
	}
	for _, tn := range []string{fin, fail, canc} {
		if ok, err := st.TurnEnded(tn); err != nil || !ok {
			t.Fatalf("turn %s missing turn.ended after reconcile: ok=%v err=%v", tn, ok, err)
		}
	}
	if n, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil || n != 0 {
		t.Fatalf("second reconcile: n=%d err=%v; want 0 (idempotent)", n, err)
	}
	// Each turn.ended carries the turn's state: cancelled reads as canceled.
	want := map[string]string{fin: "completed", fail: "failed", canc: "canceled"}
	for tn, state := range want {
		recs, err := st.After(0, store.Filter{Turn: tn}, 10)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, rc := range recs {
			if rc.Kind == event.TurnEnded {
				var e event.Event
				if err := json.Unmarshal(rc.Data, &e); err != nil {
					t.Fatal(err)
				}
				got = e.State
			}
		}
		if got != state {
			t.Fatalf("turn %s turn.ended state = %q, want %q", tn, got, state)
		}
	}
}

// turn.ended is keyed on the turn and carries no session, so a turn refused
// before it ran (recorded only as turn.ended, with no run.started or
// turn.started) does NOT make its job's session "known" and does NOT appear as
// a phantom session in the snapshot (review P1, 2026-11-19).
func TestTurnEndedDoesNotCreateSession(t *testing.T) {
	q, st := openQS(t)
	r := newRunner(t, q)
	_, session := endTurn(t, q, r, queue.Failed, queue.ReasonSetup)
	if _, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil {
		t.Fatal(err)
	}
	if known, err := st.Known(session); err != nil || known {
		t.Fatalf("Known(%s) = %v, %v; want false (turn.ended must not create a session)", session, known, err)
	}
	snap, err := st.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snap.Sessions {
		if s.ID == session {
			t.Fatalf("snapshot has a phantom session %s conjured by turn.ended", session)
		}
	}
}

// A first turn cancelled while still queued never starts, so it has no
// turn.started. Its turn.ended still names the job's session, apart from the
// event's own session, and says canceled. A cancelled queued turn of a
// session the record does not hold (a turn refused before its session
// existed) makes no session.
func TestQueuedTurnStoppedEnds(t *testing.T) {
	q, st := openQS(t)
	made := func() queue.Job {
		j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	j, none := made(), made()
	if j.Session == "" || j.Session == none.Session {
		t.Fatalf("sessions %q and %q", j.Session, none.Session)
	}
	// POST /api/v0/sessions made j's session; none's is only in jobs.db.
	if _, _, err := st.Append(event.Event{ID: "sc_" + j.Session, Kind: event.SessionCreated, Time: time.Now().UTC(), Session: j.Session}); err != nil {
		t.Fatal(err)
	}
	for _, jb := range []queue.Job{j, none} {
		if _, err := q.Cancel(queue.DefaultTeam, jb.ID); err != nil {
			t.Fatal(err)
		}
	}
	if n, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil || n != 2 {
		t.Fatalf("stored %d turn.ended, err %v; want 2", n, err)
	}
	for _, jb := range []queue.Job{j, none} {
		recs, err := st.After(0, store.Filter{Turn: jb.Turn}, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != 1 || recs[0].Kind != event.TurnEnded {
			t.Fatalf("turn %s records %+v", jb.Turn, recs)
		}
		var e event.Event
		if err := json.Unmarshal(recs[0].Data, &e); err != nil {
			t.Fatal(err)
		}
		if e.Session != "" || e.JobSession != jb.Session || e.State != queue.TurnCanceled {
			t.Fatalf("turn.ended %+v", e)
		}
	}
	if known, err := st.Known(none.Session); err != nil || known {
		t.Fatalf("Known(%s) = %v, %v; want false", none.Session, known, err)
	}
}

// A turn stopped before it started has no turn.started. Its turn.ended names the
// workspace control gave its job, so what reads the end finds where it was to run
// (store.EventsOfKind).
func TestTurnStoppedBeforeItStartedNamesItsWorkspace(t *testing.T) {
	q, st := openQS(t)
	const ws = ids.WorkspaceID("ws_a000000000000001")
	j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi", Workspace: ws}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	if j.Spec.Workspace != ws {
		t.Fatalf("the job's workspace is %q, want %s", j.Spec.Workspace, ws)
	}
	if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
		t.Fatal(err)
	}
	if n, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil || n != 1 {
		t.Fatalf("stored %d turn.ended, err %v; want 1", n, err)
	}
	evs, err := st.EventsOfKind(string(event.TurnEnded), 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Turn != j.Turn || evs[0].Workspace != string(ws) {
		t.Fatalf("turn.ended: %+v, want turn %s in workspace %s", evs, j.Turn, ws)
	}
}

// A turn that ended failed (its runner lost) still delivers its reply: the
// reconciler records turn.ended, and FireOns -- reading the end from the
// record (store.TurnEnded), not from the jobs table -- queues the delivery.
// Nothing delivers until the end is in the record.
func TestFailedTurnStillDelivers(t *testing.T) {
	q, st := openQS(t)
	r := newRunner(t, q)
	turn, session := endTurn(t, q, r, queue.Failed, queue.ReasonRunnerLost)
	q.ReadReplyWith(func(s, tn string) (string, error) {
		if s == session && tn == turn {
			return "it ended: the runner was lost", nil
		}
		return "", nil
	})
	if _, err := q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, turn, "s_target", "", queue.Maker{}); err != nil {
		t.Fatal(err)
	}
	// Before the end is recorded, FireOns reads no end and delivers nothing.
	if n, err := q.FireOns(queue.DefaultTeam, st.TurnEnded, nil, nil, nil); err != nil || n != 0 {
		t.Fatalf("before reconcile: n=%d err=%v; want 0", n, err)
	}
	if _, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil {
		t.Fatal(err)
	}
	if n, err := q.FireOns(queue.DefaultTeam, st.TurnEnded, nil, nil, nil); err != nil || n != 1 {
		t.Fatalf("after reconcile: n=%d err=%v; want 1 (the failed turn delivers)", n, err)
	}
	list, err := q.List(queue.DefaultTeam, queue.Filter{Session: "s_target"}, 10)
	if err != nil {
		t.Fatal(err)
	}
	got := 0
	for _, j := range list {
		if j.Links.ResultOf != nil {
			got++
		}
	}
	if got != 1 {
		t.Fatalf("deliveries queued in s_target = %d, want 1", got)
	}
}

// A turn's turn.ended carries the job's end number, the queue's order of ends,
// and its job's session.
func TestTurnEndedCarriesEndNumber(t *testing.T) {
	q, st := openQS(t)
	r := newRunner(t, q)
	first, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	turn, session := first.Turn, first.Session
	// A second request of the session, queued: the first end awaits it.
	if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "again", Session: ids.SessionID(session)}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	jb, a, ok, err := q.Take(r.ID, testLease, queue.LaneInteractive)
	if err != nil || !ok || jb.ID != first.ID {
		t.Fatalf("take: %s ok=%v err=%v", jb.ID, ok, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, testLease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished,
		Result: json.RawMessage(`{"session":"` + session + `","state":"finished"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := RecordTurnEnds(q, st, nil, time.Now().Add(time.Hour), 50); err != nil {
		t.Fatal(err)
	}
	j, err := q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatal(err)
	}
	recs, err := st.After(0, store.Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var e event.Event
	for _, r := range recs {
		var x event.Event
		if err := json.Unmarshal(r.Data, &x); err != nil {
			t.Fatal(err)
		}
		if x.Kind == event.TurnEnded && x.Turn == turn {
			e = x
		}
	}
	if j.EndSeq == 0 || e.EndSeq != j.EndSeq || e.JobSession != session {
		t.Fatalf("turn.ended end_seq %d session %q; job end number %d, want it and %s", e.EndSeq, e.JobSession, j.EndSeq, session)
	}
}
