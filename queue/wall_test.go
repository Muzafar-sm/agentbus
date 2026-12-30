package queue

import (
	"encoding/json"
	"strings"
	"testing"
)

func walls(levels ...string) *Capabilities {
	return &Capabilities{Wall: &WallReport{Engine: "srt", Version: "0.0.83", Levels: levels}}
}

// Every turn of a Copy workspace runs in the Copy wall, which control sets
// and a caller cannot: a job with one goes to a runner whose wall probe lists
// it. When no fresh runner lists it, a runner that reported a probe takes it,
// to refuse it with the probe's reason. A runner that reported no probe (an
// older build, or one not probed yet) never takes it, and a job with no wall
// goes to any runner as before.
func TestTakeRoutesByWall(t *testing.T) {
	q, c := open(t)
	old := capsRunner(t, q, nil, &Capabilities{OS: "darwin"})
	none := capsRunner(t, q, nil, &Capabilities{Wall: &WallReport{Engine: "srt", Problem: "srt is not installed"}})
	built := capsRunner(t, q, nil, walls("copy"))

	j := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true})
	if j.Spec.Wall != WallCopy {
		t.Fatalf("a Copy workspace's turn has wall %q, want copy", j.Spec.Wall)
	}
	if got := takes(t, q, old); got != "" {
		t.Fatalf("a runner that reported no wall took walled job %s", got)
	}
	if got := takes(t, q, none); got != "" {
		t.Fatalf("a runner with no copy wall took %s while another lists it", got)
	}
	if got := takes(t, q, built); got != j.ID {
		t.Fatalf("the runner with the copy wall took %q, want %s", got, j.ID)
	}

	// No fresh runner lists the level (the one that does was not seen
	// lately): the runner that reported a probe takes it, to refuse it; the
	// older runner still does not.
	if _, err := q.db.Exec(`UPDATE runners SET seen = ? WHERE id = ?`, nanos(c.now().Add(-2*RunnerFresh)), built.ID); err != nil {
		t.Fatal(err)
	}
	j2 := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Isolate: true})
	if got := takes(t, q, old); got != "" {
		t.Fatalf("a runner that reported no wall took %s", got)
	}
	if got := takes(t, q, none); got != j2.ID {
		t.Fatalf("with no fresh runner listing the level, %q was taken, want %s", got, j2.ID)
	}

	// A job with no wall goes to the runner that reported none, and a wall a
	// caller names is not kept.
	j4 := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Wall: "copy"})
	if j4.Spec.Wall != "" {
		t.Fatalf("a caller's wall was kept: %q", j4.Spec.Wall)
	}
	if got := takes(t, q, old); got != j4.ID {
		t.Fatalf("a job with no wall: %q, want %s", got, j4.ID)
	}
}

// A Copy turn queued before control stamped the wall (a build before 0.6.9)
// still needs it: the rule reads the job's workspace, not the stamp, so a
// runner that reported no probe never takes it (found in review 2026-11-28).
func TestUnstampedCopyJobNeedsTheWall(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{OS: "darwin"})
	j := makeJob(t, q, Spec{Harness: "agy", AgentID: "agy", AgentBox: "asker", Folder: "/x", Isolate: true})
	if _, err := q.db.Exec(`UPDATE jobs SET spec = json_remove(spec, '$.wall') WHERE id = ?`, j.ID); err != nil {
		t.Fatal(err)
	}
	if got := takes(t, q, old); got != "" {
		t.Fatalf("a runner that reported no wall took the unstamped Copy job %s", got)
	}
}

// A runner of a4fad32 reports a probe with no levels and no problem, and
// refuses only a job whose spec names a wall. With no runner listing the
// level it takes an unstamped Copy job, to refuse it, so the job it is
// handed names the wall (found in review 2026-11-28).
func TestUnstampedCopyJobIsHandedItsWall(t *testing.T) {
	q, _ := open(t)
	old := capsRunner(t, q, nil, &Capabilities{Wall: &WallReport{Engine: "srt", Version: "0.0.83"}})
	j := makeJob(t, q, Spec{Harness: "opencode", AgentID: "opencode", Folder: "/x", Isolate: true})
	if _, err := q.db.Exec(`UPDATE jobs SET spec = json_remove(spec, '$.wall') WHERE id = ?`, j.ID); err != nil {
		t.Fatal(err)
	}
	got, _, ok, err := q.Take(old.ID, lease, laneOf(false))
	if err != nil || !ok || got.ID != j.ID {
		t.Fatalf("the runner with a probe and no levels took %q %v %v, want %s to refuse", got.ID, ok, err, j.ID)
	}
	if got.Spec.Wall != WallCopy {
		t.Fatalf("the unstamped Copy job was handed with wall %q, want copy", got.Spec.Wall)
	}
}

// A runner listing the level on another machine, or without the job's
// labels, does not hold the job back from the job's own runner, which then
// takes it to refuse it.
func TestWallRuleCountsOnlyEligibleRunners(t *testing.T) {
	q, _ := open(t)
	owner := capsRunner(t, q, nil, &Capabilities{Machine: conA, Wall: &WallReport{Engine: "srt", Problem: "x"}})
	capsRunner(t, q, nil, &Capabilities{Machine: conB, Wall: &WallReport{Engine: "srt", Levels: []string{"copy"}}})
	j := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Isolate: true})
	if got := takes(t, q, owner); got != j.ID {
		t.Fatalf("the folder's runner took %q, want %s", got, j.ID)
	}
	plain := capsRunner(t, q, []string{"cuda"}, &Capabilities{Wall: &WallReport{Engine: "srt", Problem: "x"}})
	capsRunner(t, q, nil, walls("copy"))
	j2 := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Labels: []string{"cuda"}, Isolate: true})
	if got := takes(t, q, plain); got != j2.ID {
		t.Fatalf("the only runner with the label took %q, want %s", got, j2.ID)
	}
}

// The wall report is bounded, and a spec's wall survives the wire.
func TestWallReportWire(t *testing.T) {
	if msg := (Capabilities{Wall: &WallReport{Engine: "srt", Problem: strings.Repeat("x", 513)}}).Check(); msg == "" {
		t.Fatal("a 513-byte problem passed the check")
	}
	if msg := (Capabilities{Wall: &WallReport{Engine: "srt", Levels: []string{strings.Repeat("x", 33)}}}).Check(); msg == "" {
		t.Fatal("a 33-byte level passed the check")
	}
	if msg := walls("copy").Check(); msg != "" {
		t.Fatalf("a plain report: %s", msg)
	}
	b, err := json.Marshal(Spec{Prompt: "p", Wall: "copy"})
	if err != nil {
		t.Fatal(err)
	}
	var back Spec
	if err := json.Unmarshal(b, &back); err != nil || back.Wall != "copy" {
		t.Fatalf("spec wire: %s -> %+v %v", b, back, err)
	}
}
