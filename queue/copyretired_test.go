package queue

import (
	"errors"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/workspace"
)

// oldCopySession is a session whose first turn ran in a copy on machine conA, as
// 0.7.6 left it.
func oldCopySession(t *testing.T, q *Queue, r Runner) Job {
	t.Helper()
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Isolate: true})
	runJob(t, q, r, Result{})
	return first
}

func mustRefuse(t *testing.T, what string, err error) string {
	t.Helper()
	var no *ModeRefused
	if !errors.As(err, &no) || !no.Gone {
		t.Fatalf("%s: %v, want it refused for good", what, err)
	}
	return no.Why
}

// No turn and no command is made for a copy, whether the request says isolate or
// only the workspace's row does. The refusal makes
// nothing: no job, and an archived session is not brought back.
func TestNoTurnIsMadeForACopy(t *testing.T) {
	q, _ := open(t)
	r := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := oldCopySession(t, q, r)
	woken := 0
	q.LifecycleWith(Lifecycle{Archived: func(string) (bool, error) { return true, nil }, Wake: func(string) error { woken++; return nil },
		At: func() int64 { return 1 }, InUse: func(ids.WorkspaceID, int64) (bool, error) { return false, nil }})
	jobs := func() (n int) {
		if err := q.db.QueryRow(`SELECT COUNT(*) FROM jobs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := jobs()
	session := ids.SessionID(first.Session)
	for name, sp := range map[string]Spec{
		"a turn that says isolate":    {Harness: "claude", AgentID: "claude", AgentMode: policy.Direct, FolderRef: refX, Machine: conA, Isolate: true},
		"a turn with the row alone":   {Harness: "claude", AgentID: "claude", AgentMode: policy.Direct, FolderRef: refX, Machine: conA},
		"a command that says isolate": {Harness: harness.Shell, Access: harness.None, FolderRef: refX, Machine: conA, Isolate: true},
		"a command, the row alone":    {Harness: harness.Shell, Access: harness.None, FolderRef: refX, Machine: conA},
	} {
		sp.Session, sp.Prompt = session, "go on"
		_, _, err := q.Create(DefaultTeam, KindTurn, "", sp, Links{})
		if why := mustRefuse(t, name, err); why != CopySessionRetired {
			t.Errorf("%s: %q, want %q", name, why, CopySessionRetired)
		}
	}
	_, _, err := q.CreateCommand(DefaultTeam, "", Spec{Harness: "claude", Session: session, Workspace: CopyKey("", first.Session), Command: "true"},
		Links{Chain: &Chain{Root: first.Session, Depth: 1, By: first.Turn}}, nil)
	mustRefuse(t, "an old run_command", err)
	if n := jobs(); n != before || woken != 0 {
		t.Errorf("the refusals made %d jobs and woke the session %d times", n-before, woken)
	}
}

// Each way an older build's job says it is one of a copy is refused: by its spec, or
// by its workspace's row alone. A scratch, and the folder itself, are none.
func TestWorksInCopyKnowsEveryOldJob(t *testing.T) {
	folder := Spec{FolderRef: refX, Machine: conA}
	with := func(f func(*Spec)) Spec {
		s := folder
		f(&s)
		return s
	}
	for name, c := range map[string]struct {
		spec Spec
		w    *Workspace
		want bool
	}{
		"isolate":              {with(func(s *Spec) { s.Isolate = true }), nil, true},
		"a repo by path":       {with(func(s *Spec) { s.Repo = "/r" }), nil, true},
		"a repo by reference":  {with(func(s *Spec) { s.RepoRef = refX }), nil, true},
		"a fork":               {with(func(s *Spec) { s.Fork = &Fork{Workspace: "ws_1"} }), nil, true},
		"several folders":      {with(func(s *Spec) { s.Folders = []workspace.Place{{Name: "a", Ref: refX}, {Name: "b", Ref: refX}} }), nil, true},
		"one listed folder":    {with(func(s *Spec) { s.FolderRef, s.Folders = "", []workspace.Place{{Ref: refX}} }), nil, true},
		"a copy's row":         {folder, &Workspace{Kind: WorkspaceCopy}, true},
		"a worktree's row":     {folder, &Workspace{Kind: WorkspaceWorktree}, true},
		"the folder":           {folder, nil, false},
		"the folder, its row":  {folder, &Workspace{Kind: WorkspaceFolder}, false},
		"a scratch, isolate":   {Spec{Scratch: "s_1", Isolate: true}, nil, false},
		"a scratch, a row too": {Spec{Scratch: "s_1"}, &Workspace{Kind: WorkspaceCopy}, false},
	} {
		if got := WorksInCopy(c.spec, c.w); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
		if in := InFolder(KindTurn, c.spec); in && (c.want && c.w == nil || c.spec.Scratch != "") {
			t.Errorf("%s: it reads as a turn in the person's folder", name)
		}
	}
}

// A request sent again whose key made a turn before Copy was retired gets that
// turn, as the key promises.
func TestAKeyThatMadeACopysTurnStillFindsIt(t *testing.T) {
	q, _ := open(t)
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}
	first, _, err := q.Create(DefaultTeam, KindTurn, "k", spec, Links{})
	if err != nil {
		t.Fatal(err)
	}
	spec.Isolate = true
	hash, err := requestHashOf(KindTurn, spec, hashLinks(Links{}), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.db.Exec(`UPDATE jobs SET request_hash = ?, spec = json_set(spec, '$.isolate', json('true')) WHERE id = ?`, hash, first.ID); err != nil {
		t.Fatal(err)
	}
	again, created, err := q.Create(DefaultTeam, KindTurn, "k", spec, Links{})
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("the retry: %v, made %v, %s; want the first job %s", err, created, again.ID, first.ID)
	}
}

// A result is not delivered into a session that worked in a copy: the on's fire
// says why, in the words a person gets, before any agent is made the session's.
func TestNoResultIsDeliveredIntoACopy(t *testing.T) {
	q, _ := open(t)
	r := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	hears := oldCopySession(t, q, r)
	work := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	on, err := q.RegisterOn(DefaultTeam, OnTurnCompleted, work.Turn, hears.Session, "", Maker{})
	if err != nil {
		t.Fatal(err)
	}
	runJob(t, q, r, Result{Session: work.Session, State: "finished"})
	read := false
	agent := func(ids.SessionID, Spec) (Spec, string, error) { read = true; return Spec{}, "", nil }
	if _, err := q.FireOns(DefaultTeam, jobEnded(q), nil, nil, agent); err != nil {
		t.Fatal(err)
	}
	var why string
	if err := q.db.QueryRow(`SELECT error FROM on_fires WHERE on_id = ?`, on.ID).Scan(&why); err != nil || why != CopySessionRetired {
		t.Fatalf("the on's fire: %q %v, want the retired session's words", why, err)
	}
	if read || len(deliveriesOf(t, q, hears.Session)) != 0 {
		t.Error("the session's agent was read, or a turn was made")
	}
}

// A turn of a copy whose vendor could not be reached as control was updated is not
// tried again.
func TestATurnInACopyIsNotTriedAgain(t *testing.T) {
	q, _ := open(t)
	q.SetRetry(RetryPolicy{First: time.Second, Most: time.Second, Tries: 3})
	r := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := oldCopySession(t, q, r)
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session), FolderRef: refX, Machine: conA, Isolate: true})
	_, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(r.ID, a.ID, a.Number, Finish{Status: Failed, Reason: ReasonAgent, Unreached: true, Result: mustResult(Result{State: "failed"})}); err != nil {
		t.Fatal(err)
	}
	w, err := q.Waiting(DefaultTeam)
	if err != nil || len(w) != 0 {
		t.Fatalf("waiting %+v %v, want no turn that goes on", w, err)
	}
	if got := get(t, q, next.ID); got.State != Failed || got.Reason != ReasonUnreachable {
		t.Errorf("the turn: %s %s, want failed %s", got.State, got.Reason, ReasonUnreachable)
	}
}
