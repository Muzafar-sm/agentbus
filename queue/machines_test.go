package queue

// One id per machine (machines.go): only letting a sign-in in moves a machine
// to it, never a runner's report.

import (
	"errors"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
)

// A runner's report cannot claim another machine: not one signed in as
// another machine, and not one that named none. The machine keeps its token,
// its copies and its sessions.
func TestReportCannotClaimAnotherMachine(t *testing.T) {
	q, _ := open(t)
	tok := HashToken(NewID("tok_"))
	owner, err := q.RegisterRunner(DefaultTeam, "a", nil, tok, &Capabilities{Wall: testWall(), Machine: conA})
	if err != nil {
		t.Fatal(err)
	}
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, owner, Result{})
	other := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	unnamed := capsRunner(t, q, nil, nil)
	for _, r := range []Runner{other, unnamed} {
		_, err := q.RunnerBeat(r.ID, Beat{Generation: 1, Report: &Capabilities{Wall: testWall(), Machine: conA}, Probed: true})
		if !errors.Is(err, ErrMachineHeld) {
			t.Fatalf("a report claiming %s: %v, want ErrMachineHeld", conA, err)
		}
	}
	if rn, err := q.RunnerByToken(tok); err != nil || rn.ID != owner.ID {
		t.Fatalf("the machine's own token: %+v %v", rn, err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != owner.ID {
		t.Fatalf("the machine's row: %+v %v", m, err)
	}
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	if got := takes(t, q, other); got != "" {
		t.Fatalf("the other runner took %s", got)
	}
	if got := takes(t, q, owner); got != next.ID {
		t.Fatalf("the machine took %q, want its session's next turn %s", got, next.ID)
	}
	// A report that names no machine keeps the one its sign-in holds.
	if _, err := q.RunnerBeat(owner.ID, Beat{Generation: 1, Report: &Capabilities{Wall: testWall()}, Probed: true}); err != nil {
		t.Fatal(err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != owner.ID {
		t.Fatalf("after a report naming none: %+v %v", m, err)
	}
}

// A sign-in retired by a newer one of its machine writes nothing, even when
// its beat was let in before the retirement: the newer one keeps the machine.
func TestRetiredSignInBeatsNothing(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, old, Result{})
	again := approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conA})
	if _, err := q.RunnerBeat(old.ID, Beat{Generation: 5, Report: &Capabilities{Wall: testWall(), Machine: conA}, Probed: true}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the retired sign-in's beat: %v, want ErrNotFound", err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != again.ID {
		t.Fatalf("the machine's row: %+v %v, want %s", m, err, again.ID)
	}
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	if got := takes(t, q, again); got != next.ID {
		t.Fatalf("the new sign-in took %q, want the session's next turn %s", got, next.ID)
	}
}

// A machine's attempts move with it to its new sign-in, so the runner can
// still send what its data folder holds of them: here a heartbeat and the
// finish of a turn the old sign-in started.
func TestAttemptsMoveWithTheMachine(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	j, a, ok, err := q.Take(old.ID, lease, LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := q.Start(old.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	again := approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conA})
	if _, _, err := q.Heartbeat(again.ID, a.ID, a.Number, lease); err != nil {
		t.Fatalf("the new sign-in's heartbeat of the old one's attempt: %v", err)
	}
	if _, err := q.End(again.ID, a.ID, a.Number, Finish{Status: Finished, Session: j.Session,
		Workspace: ranIn(j), Result: []byte(`{"changeset":"` + hexOf('1') + `"}`)}); err != nil {
		t.Fatalf("the new sign-in's finish of the old one's attempt: %v", err)
	}
}

// The machine's turns at once moves with it once, when the new sign-in is let
// in. A value set after that, null among them, holds: a report does not bring
// the old one back.
func TestTurnsAtOnceMovesOnceWithTheMachine(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA, Inventory: inventoryOf(6)})
	setAtOnce(t, q, old, 5)
	again := approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conA, Inventory: inventoryOf(6)})
	if again.Capacity != 5 || !again.CapacitySet {
		t.Fatalf("the new sign-in: capacity %d set %v, want the machine's 5", again.Capacity, again.CapacitySet)
	}
	if got, err := q.SetTurnsAtOnce(DefaultTeam, conA, nil); err != nil || got.Capacity != 3 || got.CapacitySet {
		t.Fatalf("back to the default: %+v %v", got, err)
	}
	if _, err := q.RunnerBeat(again.ID, Beat{Generation: 1, Report: &Capabilities{Wall: testWall(), Machine: conA, Inventory: inventoryOf(6)}, Probed: true}); err != nil {
		t.Fatal(err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.Capacity != 3 || m.CapacitySet {
		t.Fatalf("after its report: %+v %v, want the default 3", m, err)
	}
}

// approvedSignIn is a new sign-in of caps' machine that the person approved
// (agentbus join): the one step that moves a machine whose runner is live.
func approvedSignIn(t *testing.T, q *Queue, caps *Capabilities) Runner {
	t.Helper()
	l, err := q.StartLogin(DefaultTeam, "again", nil, HashToken(NewID("tok_")), "BCDFGHJK", caps)
	if err != nil {
		t.Fatal(err)
	}
	rn, err := q.ApproveLogin(DefaultTeam, l.ID, "BCDFGHJK")
	if err != nil {
		t.Fatal(err)
	}
	return rn
}

// An enroll with control's enrollment token does not take a machine whose
// runner is live: it is refused, and the machine keeps its sign-in, its
// token and its sessions. Once that runner has not been seen for
// RunnerFresh, an enroll takes the machine as before.
func TestEnrollDoesNotTakeALiveMachine(t *testing.T) {
	q, c := open(t)
	tok := HashToken(NewID("tok_"))
	owner, err := q.RegisterRunner(DefaultTeam, "a", nil, tok, &Capabilities{Wall: testWall(), Machine: conA})
	if err != nil {
		t.Fatal(err)
	}
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, owner, Result{})
	if _, err := q.RegisterRunner(DefaultTeam, "b", nil, HashToken(NewID("tok_")), &Capabilities{Wall: testWall(), Machine: conA}); !errors.Is(err, ErrMachineHeld) {
		t.Fatalf("an enroll naming a live machine: %v, want ErrMachineHeld", err)
	}
	if rn, err := q.RunnerByToken(tok); err != nil || rn.ID != owner.ID {
		t.Fatalf("the machine's own token: %+v %v", rn, err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != owner.ID {
		t.Fatalf("the machine's row: %+v %v", m, err)
	}
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	if got := takes(t, q, owner); got != next.ID {
		t.Fatalf("the machine took %q, want its session's next turn %s", got, next.ID)
	}
	c.add(RunnerFresh + time.Second)
	again, err := q.RegisterRunner(DefaultTeam, "c", nil, HashToken(NewID("tok_")), &Capabilities{Wall: testWall(), Machine: conA})
	if err != nil {
		t.Fatalf("an enroll naming a machine whose runner is gone: %v", err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != again.ID {
		t.Fatalf("the machine's row after: %+v %v, want %s", m, err, again.ID)
	}
}

// asV070Row rewrites runner row id as AgentBus 0.7.0 stored it: its runner
// reported the machine under connector alone (0.7.0's runner/caps.go sets
// Capabilities.Connector and never Machine), so the row has no machine key.
// The runners table is otherwise the same in 0.7.0 and now.
func asV070Row(t *testing.T, q *Queue, id string) {
	t.Helper()
	if _, err := q.db.Exec(`UPDATE runners SET caps = json_remove(json_set(caps, '$.connector', json_extract(caps, '$.machine')), '$.machine') WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
}

// A 0.7.0 runner that keeps its sign-in through the upgrade (its runner.json
// moved to the runner's new folder) names its machine in its first report,
// and its session's next turn is taken: no 0.7.0 key is read for it.
func TestV070SignInKeptServesItsSessions(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, old, Result{})
	asV070Row(t, q, old.ID)
	if _, err := q.RunnerBeat(old.ID, Beat{Generation: 1, Report: &Capabilities{Wall: testWall(), Machine: conA}, Probed: true}); err != nil {
		t.Fatalf("the kept sign-in's first report: %v", err)
	}
	if m, err := q.Machine(DefaultTeam, conA); err != nil || m.ID != old.ID {
		t.Fatalf("the machine's row: %+v %v", m, err)
	}
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	if got := takes(t, q, old); got != next.ID {
		t.Fatalf("the kept sign-in took %q, want the session's next turn %s", got, next.ID)
	}
}

// A new sign-in of a machine whose sessions' copies an older sign-in still
// holds, one adopt does not take over, says how many, by approval and by
// enroll alike: here a 0.7.0 row, which names its machine under a key
// nothing reads, and a row that names none. Before (2026-12-20) nothing was
// said, and every turn of those sessions waited for a runner.
func TestSignInCountsCopiesHeldElsewhere(t *testing.T) {
	for _, c := range []struct{ name, how string }{{"v070", "approved"}, {"v070", "enrolled"}, {"none", "approved"}} {
		t.Run(c.name+" "+c.how, func(t *testing.T) {
			q, clk := open(t)
			old := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
			makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
			runJob(t, q, old, Result{})
			if c.name == "v070" {
				asV070Row(t, q, old.ID)
			} else if _, err := q.db.Exec(`UPDATE runners SET caps = json_remove(caps, '$.machine') WHERE id = ?`, old.ID); err != nil {
				t.Fatal(err)
			}
			caps := &Capabilities{Wall: testWall(), Machine: conA}
			var again Runner
			if c.how == "approved" {
				again = approvedSignIn(t, q, caps)
			} else {
				clk.add(RunnerFresh + time.Second)
				var err error
				if again, err = q.RegisterRunner(DefaultTeam, "again", nil, HashToken(NewID("tok_")), caps); err != nil {
					t.Fatal(err)
				}
			}
			if again.Stranded != 1 {
				t.Fatalf("copies held elsewhere: %d, want 1", again.Stranded)
			}
			// Another machine's sign-in counts none of them.
			if other := approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conB}); other.Stranded != 0 {
				t.Fatalf("another machine counts %d", other.Stranded)
			}
		})
	}
}

// A copy of a machine's session held by a live row of another machine is
// served by that row (machineTake takes a turn by its copy), so a sign-in
// does not count it.
func TestSignInDoesNotCountACopyAnotherMachineServes(t *testing.T) {
	q, _ := open(t)
	b := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conB})
	j := runJob(t, q, b, Result{})
	if _, err := q.db.Exec(`UPDATE jobs SET spec = json_set(spec, '$.machine', ?) WHERE id = ?`, conA, j.ID); err != nil {
		t.Fatal(err)
	}
	if a := approvedSignIn(t, q, &Capabilities{Wall: testWall(), Machine: conA}); a.Stranded != 0 {
		t.Fatalf("copies held elsewhere: %d, want 0", a.Stranded)
	}
}
