package queue

import (
	"testing"
)

// Every turn runs in the Copy wall, one whose job says nothing of the box too,
// but one in the folder as it is that asks for none.
func TestWallOf(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		spec Spec
		want string
	}{
		{"in the folder", KindTurn, Spec{Folder: "/x"}, WallCopy},
		{"in the folder, no box", KindTurn, Spec{Folder: "/x", AgentBox: "none"}, ""},
		{"another word is the box", KindTurn, Spec{Folder: "/x", AgentBox: "None"}, WallCopy},
		{"a copy keeps its box", KindTurn, Spec{Folder: "/x", Isolate: true, AgentBox: "none"}, WallCopy},
		{"a worktree keeps its box", KindTurn, Spec{RepoRef: "fld_0123456789abcdef", AgentBox: "none"}, WallCopy},
		{"copy", KindTurn, Spec{Folder: "/x", Isolate: true}, WallCopy},
		{"not a turn", KindRemove, Spec{Isolate: true}, ""},
	} {
		if got := WallOf(tc.kind, tc.spec); got != tc.want {
			t.Errorf("%s: wall %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A turn job a release before 0.7.4 queued for a Sandbox workspace, its mode
// and its wall on the job, runs as a Copy turn: it goes only to a runner that
// lists the Copy wall, never to one that reported no wall, and it is held to
// its agent, whose mode was sandbox, as a Copy agent's turn is.
func TestStoredSandboxJobIsCopy(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{OS: "darwin"})
	r := capsRunner(t, q, nil, walls(WallCopy))
	j := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true})
	if _, err := q.db.Exec(`UPDATE jobs SET spec = json_set(spec, '$.mode', 'sandbox', '$.wall', 'sandbox', '$.agent_mode', 'sandbox') WHERE id = ?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if got := takes(t, q, old); got != "" {
		t.Fatalf("a runner that reported no wall took %s", got)
	}
	got, _, ok, err := q.Take(r.ID, lease, laneOf(false))
	if err != nil || !ok || got.ID != j.ID {
		t.Fatalf("the runner with the Copy wall took %q %v %v, want %s", got.ID, ok, err, j.ID)
	}
	if InFolder(got.Kind, got.Spec) || WallOf(got.Kind, got.Spec) != WallCopy || ModeRefusal(got.Kind, got.Spec) != nil {
		t.Errorf("in the folder %v, wall %q, refusal %+v; want a turn of a copy", InFolder(got.Kind, got.Spec), WallOf(got.Kind, got.Spec), ModeRefusal(got.Kind, got.Spec))
	}
	direct := got.Spec
	direct.Isolate = false
	if ModeRefusal(KindTurn, direct) == nil {
		t.Error("an agent stored as sandbox may work in the folder as it is")
	}
}
