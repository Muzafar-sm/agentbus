package queue

import (
	"slices"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// EndedOn names a turn or command once the runner that ran it holds no live
// attempt of it, and never one it did not run or one no job names.
func TestEndedOn(t *testing.T) {
	q, _ := open(t)
	rn := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	other := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: "con_other"})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	runJob(t, q, rn, Result{})
	ws, sess := ids.WorkspaceID(first.Session), first.Session
	asking := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(sess)})
	_, aa := startTaken(t, q, rn)
	c := commandIn(t, q, ws, sess, asking.Turn, "make gate")
	ask := []string{first.Turn, asking.Turn, c.Turn, "t_0000000000000000"}

	got, err := q.EndedOn(rn.ID, ask)
	if err != nil || !slices.Equal(got, []string{first.Turn}) {
		t.Fatalf("EndedOn while the second turn runs = %q (%v), want only the first", got, err)
	}
	if got, err := q.EndedOn(other.ID, ask); err != nil || len(got) != 0 {
		t.Fatalf("EndedOn for a runner that ran none = %q (%v), want none", got, err)
	}
	if _, err := q.End(rn.ID, aa.ID, aa.Number, Finish{Status: Finished, Result: mustResult(Result{})}); err != nil {
		t.Fatal(err)
	}
	_, ca := startTaken(t, q, rn)
	got, _ = q.EndedOn(rn.ID, ask)
	slices.Sort(got)
	want := []string{first.Turn, asking.Turn}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("EndedOn while the command runs = %q, want %q", got, want)
	}
	if _, err := q.End(rn.ID, ca.ID, ca.Number, Finish{Status: Finished}); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.EndedOn(rn.ID, ask); len(got) != 3 || !slices.Contains(got, c.Turn) {
		t.Fatalf("EndedOn once the command ended = %q, want the three", got)
	}
	if got, err := q.EndedOn(rn.ID, nil); err != nil || got != nil {
		t.Fatalf("EndedOn of nothing = %q (%v)", got, err)
	}
}
