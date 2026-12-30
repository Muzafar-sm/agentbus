package queue

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

// Control's rule in SQL and the runner's in Go are one answer, for every pair of
// jobs one workspace may hold.
func TestPassesInSQL(t *testing.T) {
	q, _ := open(t)
	var jobs []Job
	for _, kind := range []string{KindTurn, KindExec, KindRemove} {
		for _, name := range []string{"", "claude", harness.Shell} {
			for _, scratch := range []ids.SessionID{"", "s_1"} {
				for _, session := range []string{"", "s_1", "s_2"} {
					for _, l := range []Links{{}, {Chain: &Chain{Root: "t_1"}}, {Chain: &Chain{By: "t_1"}}, {Chain: &Chain{By: "t_1"}, Step: &Step{Run: "r_1"}}} {
						jobs = append(jobs, Job{Kind: kind, Session: session, Spec: Spec{Harness: name, Scratch: scratch}, Links: l})
					}
				}
			}
		}
	}
	passed := 0
	st, err := q.db.Prepare(`SELECT ` + passes("j", "o") + ` FROM (SELECT ? AS kind, ? AS spec, NULLIF(?, '') AS session) j,
		(SELECT ? AS kind, ? AS spec, NULLIF(?, '') AS session, ? AS links) o`)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i, j := range jobs {
		if i%4 != 0 {
			continue // the rule asks nothing of the links of the one that waits
		}
		for _, o := range jobs {
			js, _ := json.Marshal(j.Spec)
			os, _ := json.Marshal(o.Spec)
			ol, _ := json.Marshal(o.Links)
			var got bool
			if err := st.QueryRow(j.Kind, string(js), j.Session, o.Kind, string(os), o.Session, string(ol)).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := Passes(j, o); got != want {
				t.Fatalf("%s %s %q beside %s %s %q: SQL says %v, Go %v", j.Kind, js, j.Session, o.Kind, os, o.Session, got, want)
			} else if want {
				passed++
			}
		}
	}
	if passed == 0 {
		t.Fatal("nothing passes anything")
	}
}

// commandTurn is a command the turn asking of session handed over, in a new
// session where that turn works, as POST /api/v0/turns makes it.
func commandTurn(t *testing.T, q *Queue, asking Job) Job {
	t.Helper()
	s := asking.Spec
	return laneTurn(t, q, Spec{Harness: harness.Shell, Access: harness.None, Session: ids.SessionID(NewID("s_")), Workspace: s.Workspace, Scratch: s.Scratch,
		FolderRef: s.FolderRef, Machine: s.Machine}, asked(asking.Session, asking.Turn, asking.Session, 1))
}

func laneTurn(t *testing.T, q *Queue, sp Spec, l Links) Job {
	t.Helper()
	sp.Prompt = "make gate"
	j, _, err := q.CreateTurnLinked(DefaultTeam, "", sp, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// waitsBehind checks the jobs j waits for in its workspace's lane.
func waitsBehind(t *testing.T, q *Queue, what string, j Job, want ...string) {
	t.Helper()
	got, err := q.TurnsAhead(DefaultTeam, j.ID)
	slices.Sort(got)
	slices.Sort(want)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%s waits for %v (%v), want %v", what, got, err, want)
	}
}

// A command waits for the turn that handed it over. While it runs, a turn the
// person sends to that session passes it, and so does a result an agent's work
// brings there. A second command waits, and a close. The same once control has
// started again.
func TestATurnPassesACommand(t *testing.T) {
	_, c := open(t)
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := openRooted(path, c.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	rn := setAtOnce(t, q, capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA}), 8)
	place := Spec{Harness: "claude", AgentID: "a_1", FolderRef: refX, Machine: conA, Workspace: "ws_1", Session: "s_1"}
	asking := laneTurn(t, q, place, Links{})
	_, aa := startTaken(t, q, rn)
	cmd := commandTurn(t, q, asking)
	waitsBehind(t, q, "the command", cmd, asking.ID)
	if got := takes(t, q, rn); got != "" {
		t.Fatalf("took %s beside the turn that asked", got)
	}
	endTurn(t, q, rn, aa, Finish{Status: Finished})
	cj, ca := startTaken(t, q, rn)
	if cj.ID != cmd.ID {
		t.Fatalf("took %s, want the command", cj.ID)
	}
	result := Links{ResultOf: &ResultOf{Job: asking.ID, Kind: KindTurn}}
	for name, l := range map[string]Links{"the person's turn": {}, "a result": result} {
		next := laneTurn(t, q, place, l)
		waitsBehind(t, q, name, next)
		j, a := startTaken(t, q, rn)
		if j.ID != next.ID {
			t.Fatalf("took %s, want %s", j.ID, name)
		}
		endTurn(t, q, rn, a, Finish{Status: Finished})
	}
	second := commandTurn(t, q, asking)
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if q, err = openRooted(path, c.now, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	waitsBehind(t, q, "a second command", second, cmd.ID)
	next := laneTurn(t, q, place, Links{})
	waitsBehind(t, q, "the person's turn after a restart", next)
	if j, a := startTaken(t, q, rn); j.ID != next.ID {
		t.Fatalf("took %s, want the person's turn", j.ID)
	} else {
		endTurn(t, q, rn, a, Finish{Status: Finished})
	}
	if got := takes(t, q, rn); got != "" {
		t.Fatalf("took %s beside the running command", got)
	}
	endTurn(t, q, rn, ca, Finish{Status: Finished})
	if j, _ := startTaken(t, q, rn); j.ID != second.ID {
		t.Fatalf("took %s, want the second command", j.ID)
	}
}

// In a scratch the next turn waits for a command, as in 0.7.5.
func TestATurnInAScratchWaitsForACommand(t *testing.T) {
	q, _ := open(t)
	rn := setAtOnce(t, q, capsRunner(t, q, nil, scratchCaps(conA, true)), 8)
	asking := laneTurn(t, q, scratchTurn("s1", "s1"), Links{})
	_, aa := startTaken(t, q, rn)
	cmd := commandTurn(t, q, asking)
	endTurn(t, q, rn, aa, Finish{Status: Finished})
	startTaken(t, q, rn)
	waitsBehind(t, q, "the next turn", laneTurn(t, q, scratchTurn("s1", "s1"), Links{}), cmd.ID)
}

// A person's "!" line keeps its place in its own session, which runs one turn at
// a time: the turn sent after it waits, queued or running, and one sent before
// it goes first. Another session's turn on the same files waits for it too: the
// line records the copy, as any turn does.
func TestAPersonsLineKeepsItsPlaceInItsSession(t *testing.T) {
	q, _ := open(t)
	rn := setAtOnce(t, q, capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA}), 8)
	chat := Spec{Harness: "claude", AgentID: "a_1", FolderRef: refX, Machine: conA, Workspace: "ws_1", Session: "s_1"}
	line, other := chat, chat
	line.Harness, line.AgentID, line.Access = harness.Shell, "", harness.None
	other.Session = "s_2"
	first := laneTurn(t, q, chat, Links{})
	bang := laneTurn(t, q, line, Links{})
	after := laneTurn(t, q, chat, Links{})
	waitsBehind(t, q, "the line", bang, first.ID)
	waitsBehind(t, q, "the turn after it", after, first.ID, bang.ID)
	_, fa := startTaken(t, q, rn)
	endTurn(t, q, rn, fa, Finish{Status: Finished})
	if j, _ := startTaken(t, q, rn); j.ID != bang.ID {
		t.Fatalf("took %s, want the line", j.ID)
	}
	waitsBehind(t, q, "the turn after it, while it runs", after, bang.ID)
	waitsBehind(t, q, "another session's turn", laneTurn(t, q, other, Links{}), bang.ID, after.ID)
}
