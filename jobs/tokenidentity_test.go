package jobs

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// Only a turn's token does anything on the API: a job that is no turn, such as a
// command a turn handed over (KindExec), names no session to its token, so
// attemptJob gives it no grant.
func TestOnlyATurnsTokenHoldsAGrant(t *testing.T) {
	for _, kind := range []string{queue.KindExec, queue.KindFolder, queue.KindRemove} {
		if s := assignedSession(queue.Job{Kind: kind, Session: "s1", Turn: "c_1"}); s != "" {
			t.Errorf("a %s job's token is of session %q, want none", kind, s)
		}
	}
	if s := assignedSession(queue.Job{Kind: queue.KindTurn, Session: "s1", Turn: "t_1"}); s != "s1" {
		t.Errorf("a turn's token is of session %q, want s1", s)
	}
}

// A turn's token carries the identity it acts with (0.6.14 step 6): the
// saved agent its turn runs as, and for whom, the owner, both read from
// control's job (jobs.TurnGrant, 0.6.15). A turn named by harness alone
// carries no agent.
func TestTurnTokenCarriesTheAgent(t *testing.T) {
	const owner ids.OwnerID = "own_0123456789abcdef"
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok})
	if err != nil {
		t.Fatal(err)
	}
	rn, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken("tok"), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		agent ids.AgentID
	}{
		{"a saved agent's turn", "ag_0123456789abcdef"},
		{"a general agent's turn", "claude"},
	} {
		if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: c.agent, AgentBox: "none", Folder: "/x", Prompt: "hi"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		_, a, ok, err := q.Take(rn.ID, 30*time.Second, queue.LaneInteractive)
		if err != nil || !ok {
			t.Fatalf("%s: take: %v %v", c.name, ok, err)
		}
		if _, _, err := q.Start(rn.ID, a.ID, a.Number, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		g, live := s.TurnGrant(s.mint(rn.ID, a.ID, a.Number))
		if !live || g.Agent != c.agent || g.Owner != owner || g.Chain != nil {
			t.Fatalf("%s: live %v, agent %q, want %q, owner %q, chain %v", c.name, live, g.Agent, c.agent, g.Owner, g.Chain)
		}
		// The job is in the folder as it is: a Direct turn.
		if !g.InFolder {
			t.Fatalf("%s: a turn in no folder, want one in it", c.name)
		}
		if _, err := q.End(rn.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished}); err != nil {
			t.Fatal(err)
		}
	}
}
