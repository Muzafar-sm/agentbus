package queue

import (
	"errors"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

func scratchCaps(machine string, makes bool) *Capabilities {
	return &Capabilities{Wall: testWall(), Machine: machine, Scratch: makes}
}

// scratchTurn is a turn of session in owner's scratch.
func scratchTurn(session, owner string) Spec {
	return Spec{Harness: "claude", AgentID: "a_1", AgentMode: policy.Copy, Session: ids.SessionID(session), Workspace: ids.WorkspaceID(owner), Scratch: ids.SessionID(owner)}
}

// machineOfScratch is the machine owner's scratch is on, or "".
func machineOfScratch(t *testing.T, q *Queue, owner ids.SessionID) string {
	t.Helper()
	all, err := q.ScratchMachines(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	return all[owner]
}

func endTurn(t *testing.T, q *Queue, r Runner, a Attempt, f Finish) {
	t.Helper()
	if _, err := q.End(r.ID, a.ID, a.Number, f); err != nil {
		t.Fatal(err)
	}
}

// A turn with no folder goes only to a runner that says it makes a scratch. One
// of a build before protocol 21 says nothing, and never takes it: it waits.
func TestScratchGoesToARunnerThatMakesOne(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, scratchCaps(conA, false))
	j := makeJob(t, q, scratchTurn("s1", "s1"))
	if got := takes(t, q, old); got != "" {
		t.Fatalf("an older runner took %s", got)
	}
	if got := takes(t, q, capsRunner(t, q, nil, scratchCaps(conB, true))); got != j.ID {
		t.Fatalf("a runner that makes scratch took %q, want %s", got, j.ID)
	}
}

// The machine that starts the first turn keeps the session: its next turn, and
// one of a session opened by asking from it, go there and nowhere else, one at a
// time, even when the first turn's runner was lost before it ended.
func TestScratchStaysOnTheMachineThatStartedIt(t *testing.T) {
	q, c := open(t)
	a, b := capsRunner(t, q, nil, scratchCaps(conA, true)), capsRunner(t, q, nil, scratchCaps(conB, true))
	first := makeJob(t, q, scratchTurn("s1", "s1"))
	startTaken(t, q, a)
	if m := machineOfScratch(t, q, "s1"); m != conA {
		t.Fatalf("the session's machine is %q, want %s", m, conA)
	}
	child := makeJob(t, q, scratchTurn("s2", "s1"))
	if got := takes(t, q, a); got != "" {
		t.Fatalf("%s ran beside the first turn of its scratch", got)
	}
	c.add(lease + time.Second) // the runner is lost in the middle of its turn
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if got := takes(t, q, b); got != "" {
		t.Fatalf("the other machine took %s", got)
	}
	// Whatever is next in the line, the turn again or the child's, is a's.
	got := takes(t, q, a)
	if got != first.ID && got != child.ID {
		t.Fatalf("its machine took %q, want %s or %s", got, first.ID, child.ID)
	}
	if other := takes(t, q, a); other != "" {
		t.Fatalf("%s runs beside %s in one scratch", other, got)
	}
}

// A first turn refused at its setup ran nothing, so it holds the session on no
// machine; once a turn ran, a later refusal does not let it go.
func TestScratchRefusedAtSetupHoldsNoMachine(t *testing.T) {
	q, _ := open(t)
	a, b := capsRunner(t, q, nil, scratchCaps(conA, true)), capsRunner(t, q, nil, scratchCaps(conB, true))
	refused := Finish{Status: Failed, Reason: ReasonSetup, Result: []byte(`{"refused":"no program"}`)}
	makeJob(t, q, scratchTurn("s1", "s1"))
	_, at := startTaken(t, q, a)
	endTurn(t, q, a, at, refused)
	if m := machineOfScratch(t, q, "s1"); m != "" {
		t.Fatalf("a refused first turn holds the session on %s", m)
	}
	makeJob(t, q, scratchTurn("s1", "s1"))
	_, at = startTaken(t, q, b)
	endTurn(t, q, b, at, Finish{Status: Finished, Session: "s1"})
	makeJob(t, q, scratchTurn("s1", "s1"))
	_, at = startTaken(t, q, b)
	endTurn(t, q, b, at, refused)
	if m := machineOfScratch(t, q, "s1"); m != conB {
		t.Fatalf("the session is on %q after a later refusal, want %s", m, conB)
	}
}

// A session whose machine was removed takes no more turns, as a copy's does.
func TestScratchOfARemovedMachine(t *testing.T) {
	q, c := open(t)
	a := capsRunner(t, q, nil, scratchCaps(conA, true))
	makeJob(t, q, scratchTurn("s1", "s1"))
	_, at := startTaken(t, q, a)
	endTurn(t, q, a, at, Finish{Status: Finished, Session: "s1"})
	c.add(2 * RunnerFresh) // only a machine that is offline is removed
	if err := q.RemoveRunner(DefaultTeam, a.MachineID()); err != nil {
		t.Fatal(err)
	}
	sp := scratchTurn("s1", "s1")
	sp.Prompt = "more"
	var removed *RunnerRemovedError
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", sp, Links{}); !errors.As(err, &removed) {
		t.Fatalf("a turn on a removed machine: %v", err)
	}
}

// Scratch says nothing of the agent's mode: every agent may run there. The box
// is as for any turn, and the turn works in no folder of the person's.
func TestScratchModeAndBox(t *testing.T) {
	for _, mode := range []string{policy.Copy, policy.Direct} {
		sp := scratchTurn("s1", "s1")
		sp.AgentMode = mode
		if no := ModeRefusal(KindTurn, sp); no != nil {
			t.Errorf("a %s agent: %s", mode, no.Why)
		}
		if InFolder(KindTurn, sp) || WallOf(KindTurn, sp) != WallCopy {
			t.Errorf("a %s agent: in a folder %v, wall %q", mode, InFolder(KindTurn, sp), WallOf(KindTurn, sp))
		}
		sp.AgentBox = policy.BoxNone
		if !NoBox(KindTurn, sp) || WallOf(KindTurn, sp) != "" {
			t.Errorf("a %s agent that asks for no box has one", mode)
		}
	}
}

// A runner that names no machine takes no such turn: the session would stay on
// it, and nothing could send it there again.
func TestScratchNeedsAMachine(t *testing.T) {
	q, _ := open(t)
	makeJob(t, q, scratchTurn("s1", "s1"))
	if got := takes(t, q, capsRunner(t, q, nil, scratchCaps("", true))); got != "" {
		t.Fatalf("a runner with no machine took %s", got)
	}
}
