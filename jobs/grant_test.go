package jobs

import (
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// 0.6.15 step 2: one function builds a turn's grant from its job, and the
// job says whether it works in a folder.
func TestTurnGrantIsTheJobs(t *testing.T) {
	for _, c := range []struct {
		name string
		spec queue.Spec
		mode string
		wall string
	}{
		{"direct", queue.Spec{Folder: "/x"}, settings.ModeDirect, queue.WallCopy},
		{"direct, no box", queue.Spec{Folder: "/x", AgentBox: policy.BoxNone}, settings.ModeDirect, ""},
		{"copy", queue.Spec{Folder: "/x", Isolate: true}, settings.ModeCopy, queue.WallCopy},
		{"scratch", queue.Spec{Scratch: "s1", Workspace: "s1"}, "", queue.WallCopy},
		{"worktree", queue.Spec{RepoRef: "fld_0123456789abcdef"}, settings.ModeCopy, queue.WallCopy},
	} {
		j := queue.Job{Kind: queue.KindTurn, Session: "s1", Turn: "t_1", Tree: "s0", Owner: "own_0123456789abcdef", Spec: c.spec,
			Links: queue.Links{Chain: &queue.Chain{Depth: 2}}}
		g := TurnGrant(j)
		if g.InFolder != (c.mode == settings.ModeDirect) || modeOf(j) != c.mode {
			t.Errorf("%s: in a folder %v, mode %q, want %q", c.name, g.InFolder, modeOf(j), c.mode)
		}
		if w := queue.WallOf(j.Kind, j.Spec); w != c.wall {
			t.Errorf("%s: wall %q, want %q", c.name, w, c.wall)
		}
		if g.Owner != ids.OwnerID("own_0123456789abcdef") || g.Session != "s1" || g.Turn != "t_1" || g.Root != "s0" || g.Depth != 2 ||
			g.Chain != nil {
			t.Errorf("%s: grant %+v", c.name, g)
		}
	}
	// A job that is no turn has no mode, and no grant of it is in a folder.
	if j := (queue.Job{Kind: queue.KindFolder, Spec: queue.Spec{Folder: "/x"}}); modeOf(j) != "" || TurnGrant(j).InFolder {
		t.Errorf("a folder's check: mode %q, in a folder %v, want neither", modeOf(j), TurnGrant(j).InFolder)
	}
}

// The policy names the modes in the same words as settings, which imports nothing.
func TestModeNamesAgree(t *testing.T) {
	if policy.Direct != settings.ModeDirect || policy.Copy != settings.ModeCopy {
		t.Fatal("policy's and settings' mode names differ")
	}
}
