package queue

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
)

// queueRemoval queues r on machine conA and answers its job.
func queueRemoval(t *testing.T, q *Queue, r Removal) Job {
	t.Helper()
	r.Event, r.Seq, r.Why = "evt_"+NewID(""), 1<<40, "person"
	if n, gone, err := q.QueueRemoval(DefaultTeam, r, conA); err != nil || n != 1 || len(gone) != 0 {
		t.Fatalf("queue the removal: %d made, gone %v, %v", n, gone, err)
	}
	all, err := q.List(DefaultTeam, Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range all {
		if j.Kind == KindRemove && j.Spec.Remove.Event == r.Event {
			return j
		}
	}
	t.Fatal("no remove job")
	return Job{}
}

// endAs takes the job want on a and ends it with status and res.
func endAs(t *testing.T, q *Queue, a Runner, want, status string, res Result) {
	t.Helper()
	j, att, ok, err := q.Take(a.ID, lease, LaneInteractive)
	if err != nil || !ok || j.ID != want {
		t.Fatalf("taken %v %s %q (%v), want %s", ok, j.Kind, j.ID, err, want)
	}
	if _, _, err := q.Start(a.ID, att.ID, att.Number, lease); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	f := Finish{Status: status, Result: b}
	if status == Failed {
		f.Reason = ReasonSetup
	}
	if _, err := q.End(a.ID, att.ID, att.Number, f); err != nil {
		t.Fatal(err)
	}
}

// A turn a full disk held is passed by its session's removal, even one that
// takes the home only, and ends with it: it is older than the archive, so it
// never makes the home again in an archived session (Agy review, P2). A turn
// of another session of the workspace, which is open, stays.
func TestHomeOnlyRemovalEndsTheHeldTurnOfItsSession(t *testing.T) {
	q, a, ws, session, held, beat := heldWorkspace(t)
	other := wsTurn(t, q, string(ws), "s_other", "", false)
	rm := queueRemoval(t, q, Removal{Session: session, Workspace: ws, Shared: true})
	endAs(t, q, a, rm.ID, Finished, Result{Removed: &RemovedFiles{Home: true}})
	if st, why := jobState(t, q, held.ID); st != Failed || why != ArchivedBeforeStart {
		t.Errorf("the held turn: %s %q, want failed with %q", st, why, ArchivedBeforeStart)
	}
	if st, _ := jobState(t, q, other.ID); st != Queued {
		t.Errorf("another session's held turn: %s, want still queued", st)
	}
	beat(true)
	endAs(t, q, a, other.ID, Finished, Result{})
}

// A removed agent's home goes though a full disk holds a turn of that agent,
// which would wait for the room the removal makes (Agy review, P2). The held
// turn does not start beside the removal when room comes back, and ends with it.
func TestAgentRemovalPassesAHeldTurn(t *testing.T) {
	q, a, ws, session, plain, beat := heldWorkspace(t)
	const agent = ids.AgentID("a_0123456789abcdef")
	saveAgents(t, q, string(agent))
	beat(true)
	endAs(t, q, a, plain.ID, Finished, Result{})
	mk := func() Job {
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", FolderRef: refX, Machine: conA, Workspace: ws,
			Session: ids.SessionID(session), Prompt: "hi", AgentID: agent, AgentBox: "none", AgentHome: HomeAgent}, Links{})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	endAs(t, q, a, mk().ID, Finished, Result{})
	beat(false)
	held := mk()
	rm := queueRemoval(t, q, Removal{Agent: agent})
	j, att, ok, err := q.Take(a.ID, lease, LaneInteractive)
	if err != nil || !ok || j.ID != rm.ID {
		t.Fatalf("taken %v %s (%v), want the removal %s past the held turn", ok, j.ID, err, rm.ID)
	}
	beat(true)
	if j, _, ok, err := q.Take(a.ID, lease, LaneInteractive); err != nil || ok {
		t.Fatalf("taken %s (%v) while its agent's home is being removed", j.ID, err)
	}
	endJobOf(t, q, a, att)
	if st, why := jobState(t, q, held.ID); st != Failed || why != AgentRemovedBeforeStart {
		t.Errorf("the held turn: %s %q, want failed with %q", st, why, AgentRemovedBeforeStart)
	}
}

// A session with no workspace and no copy recorded is found by where its turns
// ran, and its removal still stands in its lane, behind a turn that waits
// (Agy review, P3).
func TestRemovalOfALegacySessionStandsInItsLane(t *testing.T) {
	q, _ := open(t)
	a := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	endAs(t, q, a, first.ID, Finished, Result{})
	if _, err := q.db.Exec(`DELETE FROM copies`); err != nil {
		t.Fatal(err)
	}
	if n, _, err := q.QueueRemoval(DefaultTeam, Removal{Event: "evt_legacy", Seq: 1, Why: "person", Session: first.Session}, ""); err != nil || n != 1 {
		t.Fatalf("queue the removal: %d %v", n, err)
	}
	var key string
	if err := q.db.QueryRow(`SELECT COALESCE(` + jobCopyKey("jobs") + `, '') FROM jobs WHERE kind = 'remove'`).Scan(&key); err != nil || key != first.Session {
		t.Errorf("the removal's lane is %q (%v), want the session's %q", key, err, first.Session)
	}
}

// barrier queues an archive's removal of another session in the workspace ws, the
// lane job no turn passes (barrierKinds), on machine conA. notBefore is nil for
// at once.
func barrier(t *testing.T, q *Queue, ws ids.WorkspaceID, notBefore *time.Time) Job {
	t.Helper()
	j, _, err := q.createAt(DefaultTeam, KindRemove, "", Spec{Workspace: ws, Machine: conA,
		Remove: &Removal{Event: "evt_" + NewID(""), Seq: 1, Why: "person", Session: "s_gone", Workspace: ws}}, Links{}, "", nil, notBefore, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return j
}
