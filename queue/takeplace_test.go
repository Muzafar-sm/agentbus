package queue

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

// runJob takes the next job on r and finishes it with res: the session's
// first turn also records its copy.
func runJob(t *testing.T, q *Queue, r Runner, res Result) Job {
	t.Helper()
	return runKind(t, q, r, res, false)
}

// runKind is runJob of a turn (folders false) or of a folder job.
func runKind(t *testing.T, q *Queue, r Runner, res Result, folders bool) Job {
	t.Helper()
	take := take
	if folders {
		take = takeFolder
	}
	j, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	f := Finish{Status: Finished, Result: b}
	if j.Spec.Session == "" && j.Kind == KindTurn {
		f.Session, f.Workspace = j.Session, ranIn(j)
	}
	done, err := q.End(r.ID, a.ID, a.Number, f)
	if err != nil {
		t.Fatal(err)
	}
	return done
}

func hexOf(c byte) string { return strings.Repeat(string(c), 64) }

// A session runs on the machine that holds its folder: its first turn, an
// isolated copy included, goes only to that machine's runner, never to
// another's or to a runner of no machine. Folder jobs (a snapshot, an apply)
// go only to that runner's folder places, and turns only to its turn places.
// A connector of a build before 0.5 takes nothing, and none can report
// itself one now.
func TestTakeRoutesByMachine(t *testing.T) {
	q, _ := open(t)
	plain := capsRunner(t, q, nil, nil)
	onB := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	legacy := capsRunner(t, q, nil, &Capabilities{Role: RoleConnector, Machine: conA})
	onA := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	turn := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Isolate: true})
	for _, r := range []Runner{plain, onB, legacy} {
		if got := takes(t, q, r); got != "" {
			t.Fatalf("a runner off the folder's machine took the turn %s", got)
		}
	}
	if got := takesFolder(t, q, onA); got != "" {
		t.Fatalf("a folder place took the turn %s", got)
	}
	if got := takes(t, q, onA); got != turn.ID {
		t.Fatalf("the folder's machine took %q, want %s", got, turn.ID)
	}
	// A next turn of the session stays on the session's runner.
	makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(turn.Session)})
	if got := takes(t, q, onB); got != "" {
		t.Fatalf("another machine took the next turn %s", got)
	}
	if (Capabilities{Role: "x"}).Check() == "" || (Capabilities{Role: RoleConnector, Machine: conA}).Check() == "" ||
		(Capabilities{Machine: conA}).Check() != "" {
		t.Fatal("a role is not refused")
	}
}

// A session made before 0.5 whose first turn another machine's runner built
// from a snapshot keeps going there: its next turn goes to the session's
// runner, though its folder is elsewhere. Its apply goes to the folder's
// machine only.
func TestSessionFromBeforeKeepsItsRunner(t *testing.T) {
	q, _ := open(t)
	far := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	home := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Isolate: true})
	// As 0.4 took it: bound to the far runner.
	j, a, ok, err := q.Take(home.ID, lease, LaneInteractive)
	if err != nil || !ok || j.ID != first.ID {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, err := q.db.Exec(`UPDATE attempts SET runner = ? WHERE id = ?`, far.ID, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Start(far.ID, a.ID, 1, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(far.ID, a.ID, 1, Finish{Status: Finished, Session: j.Session, Result: []byte(`{"changeset":"` + hexOf('1') + `"}`),
		Workspace: ranIn(j)}); err != nil {
		t.Fatal(err)
	}
	next := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)})
	if got := takes(t, q, home); got != "" {
		t.Fatalf("the folder's machine took the next turn of a session another runner holds: %s", got)
	}
	if got := takes(t, q, far); got != next.ID {
		t.Fatalf("the session's runner took %q, want %s", got, next.ID)
	}
	check, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/x"}})
	if err != nil {
		t.Fatal(err)
	}
	if got := takesFolder(t, q, far); got != "" {
		t.Fatalf("the session's far runner took the folder job %s", got)
	}
	if got := takesFolder(t, q, home); got != check.ID {
		t.Fatalf("the folder's machine took %q, want the folder job %s", got, check.ID)
	}
}

// Folder jobs have places of their own: a check is taken while every
// delegated place is busy, and at most FolderCapacity folder jobs run at once.
func TestFolderPlacesBesideTurns(t *testing.T) {
	q, _ := open(t)
	r, err := q.RegisterRunner(DefaultTeam, "r", nil, HashToken(NewID("tok_")), &Capabilities{Wall: testWall(), Machine: conA})
	if err != nil {
		t.Fatal(err)
	}
	r = setAtOnce(t, q, r, 1)
	for range 2 {
		if _, _, err := q.CreateTurnLinked(DefaultTeam, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Prompt: "hi"},
			asked("p", NewID("t_"), "p", 1), nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := takeLane(t, q, r, LaneDelegated); !ok {
		t.Fatal("a runner of capacity 1 took no delegated turn")
	}
	if _, ok := takeLane(t, q, r, LaneDelegated); ok {
		t.Fatal("a runner of capacity 1 took a second delegated turn")
	}
	for i := range FolderCapacity + 1 {
		if _, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/p/" + string(rune('a'+i))}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range FolderCapacity {
		if takesFolder(t, q, r) == "" {
			t.Fatalf("folder job %d was not taken while the turn runs", i+1)
		}
	}
	if got := takesFolder(t, q, r); got != "" {
		t.Fatalf("a folder job past FolderCapacity was taken: %s", got)
	}
}

func mustAttempt(t *testing.T, q *Queue, job string) string {
	t.Helper()
	j, err := q.Get(DefaultTeam, job)
	if err != nil || j.Attempt == "" {
		t.Fatalf("job %s has no attempt: %v", job, err)
	}
	return j.Attempt
}

// An isolated first turn stays on its folder's machine whatever harness
// another runner has: the folder's runner takes it, and its engine says how
// to install the program.
func TestTakeIsolatedStaysOnItsMachine(t *testing.T) {
	q, _ := open(t)
	found := func(name string) []harness.Report {
		return []harness.Report{{Name: name, Installed: true, Login: harness.LoginUnknown}}
	}
	here := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA, CLIs: found("claude")})
	away := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB, CLIs: found("codex")})
	j := makeJob(t, q, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", FolderRef: refX, Machine: conA, Isolate: true})
	if got := takes(t, q, away); got != "" {
		t.Fatalf("the runner of another machine took %s", got)
	}
	if got := takes(t, q, here); got != j.ID {
		t.Fatalf("the folder's runner took %q", got)
	}
}

// A session whose first turn ends without an accepted finish is ended,
// however that turn ended and whatever its isolation: the turn queued
// behind it ends with SessionEnded, no runner gets it, and a new turn is
// refused. One rule (sessionEnded) decides every case.
func TestSessionEndsWithItsFirstTurn(t *testing.T) {
	for name, c := range map[string]struct {
		spec Spec
		end  func(t *testing.T, q *Queue, c *clock, rn Runner, first Job)
	}{
		"lease lost, isolated":        {Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true}, loseLease},
		"lease lost, folder as it is": {Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"}, loseLease},
		"finish refused after the lease": {Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true}, func(t *testing.T, q *Queue, c *clock, rn Runner, first Job) {
			_, a := take(t, q, rn)
			if _, _, err := q.Start(rn.ID, a.ID, a.Number, lease); err != nil {
				t.Fatal(err)
			}
			c.add(lease + time.Second)
			if _, err := q.End(rn.ID, a.ID, a.Number, Finish{Status: Finished, Session: first.Session,
				Workspace: ranIn(first)}); err == nil {
				t.Fatal("a finish after the lease was taken")
			}
		}},
		"cancelled while queued": {Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true}, func(t *testing.T, q *Queue, c *clock, rn Runner, first Job) {
			if _, err := q.Cancel(DefaultTeam, first.ID); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			q, clk := open(t)
			rn := capsRunner(t, q, nil, &Capabilities{Wall: testWall()})
			c.spec.Prompt = "hi"
			first, err := oldJob(q, c.spec, Links{})
			if err != nil {
				t.Fatal(err)
			}
			clk.add(time.Millisecond) // made after the first, as on a real clock
			next, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session), Prompt: "next"}, Links{})
			if err != nil {
				t.Fatalf("behind the first turn: %v", err)
			}
			c.end(t, q, clk, rn, first)
			if j, _, ok, err := q.Take(rn.ID, lease, LaneInteractive); err != nil || ok {
				t.Fatalf("a runner took a turn: %v %v: %s (first %s, next %s)", ok, err, j.ID, first.ID, next.ID)
			}
			got := state(t, q, next.ID)
			r, _ := ReadResult(got.Result)
			if got.State != Failed || got.Reason != ReasonSetup || r.Refused != SessionEnded {
				t.Fatalf("the queued next turn: %s %s %q", got.State, got.Reason, r.Refused)
			}
			if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session), Prompt: "again"}, Links{}); !errors.Is(err, ErrSessionEnded) {
				t.Fatalf("a new turn: %v", err)
			}
		})
	}
}

// A session whose first turn finished with its workspace goes on.
func TestSessionGoesOnAfterItsFirstFinish(t *testing.T) {
	q, _ := open(t)
	rn := capsRunner(t, q, nil, &Capabilities{Machine: conA})
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"})
	runJob(t, q, rn, Result{})
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session), Prompt: "next"}, Links{}); err != nil {
		t.Fatal(err)
	}
	if j, _ := take(t, q, rn); j.Workspace == nil {
		t.Fatal("the next turn has no workspace")
	}
}

// loseLease starts the first turn and lets its lease run out.
func loseLease(t *testing.T, q *Queue, c *clock, rn Runner, first Job) {
	t.Helper()
	_, a := take(t, q, rn)
	if _, _, err := q.Start(rn.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	c.add(lease + time.Second)
}

// A runner's folder places are its report's (inventory.folder_jobs), not a
// number of control's: one that reports 2 runs 2 folder jobs at once, and
// one that reports none (its enroll, before a report) the default.
func TestFolderPlacesFromReport(t *testing.T) {
	q, _ := open(t)
	r := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	if _, err := q.RunnerBeat(r.ID, Beat{Generation: 1, Probed: true, Report: &Capabilities{Wall: testWall(), Machine: conA,
		Inventory: &Inventory{FolderJobs: Class{Total: 2}, CPUs: 4}}}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/p/" + string(rune('a'+i))}}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 {
		if takesFolder(t, q, r) == "" {
			t.Fatalf("folder job %d was not taken", i+1)
		}
	}
	if got := takesFolder(t, q, r); got != "" {
		t.Fatalf("a third folder job was taken by a runner that reports 2 places: %s", got)
	}
	if got := (&Capabilities{}).folderPlaces(); got != FolderCapacity {
		t.Fatalf("no report: %d places, want %d", got, FolderCapacity)
	}
}

// End and Cancel answer the job as their own write left it, and read nothing
// after it has committed: by then the one who waited for a preview may have
// dropped it (DropPreview), and a runner whose finish was taken was told
// "not found" (TestSessionChangesBusyNotReused in the Mac gate, 2026-12-23).
// Here nothing can be read outside the write.
func TestEndReadsNothingAfterItsWrite(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 1)
	turn, waits := job(t, q, "one"), job(t, q, "two")
	j, at := take(t, q, r)
	if j.ID != turn.ID {
		turn, waits = waits, turn
	}
	if _, _, err := q.Start(r.ID, at.ID, at.Number, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := q.rd.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := q.End(r.ID, at.ID, at.Number, Finish{Status: Finished}); err != nil || got.ID != turn.ID || got.State != Finished || len(got.Attempts) != 1 {
		t.Errorf("End: %+v, %v", got, err)
	}
	if got, err := q.Cancel(DefaultTeam, waits.ID); err != nil || got.ID != waits.ID || got.State != Cancelled {
		t.Errorf("Cancel: %+v, %v", got, err)
	}
}
