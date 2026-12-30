//go:build integration

package main

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The runner manages its own disk (0.7.1 item 14, slice 1), with control
// and a separate runner process each. The runner's free space is read from a
// file the test writes (AGENTBUS_TEST_DISK_FREE as a path), so no disk is
// filled; the runner reads it again on each walk, once a probe interval.

// plenty is a free space above every mark of any disk.
const plenty = 1_000_000_000_000

// diskRunner is a runner "far" of folders, started with control, whose free
// space the test sets with setFree.
type diskRunner struct {
	x       *xproc
	real    string // the runner's own folder, links resolved
	cmd     *exec.Cmd
	setFree func(int64)
}

// startDiskRunner starts control with a short probe interval and a runner of
// folders whose free space starts at plenty. env goes to the runner's
// agents too.
func startDiskRunner(t *testing.T, folders []string, env ...string) *diskRunner {
	t.Helper()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_PROBE_MS=500"})
	file := filepath.Join(t.TempDir(), "free")
	setFree := func(n int64) {
		t.Helper()
		// Written whole and renamed, so the runner never reads half a number.
		tmp := file + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.FormatInt(n, 10)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	}
	setFree(plenty)
	x.setAgentEnv(append([]string{"AGENTBUS_TEST_DISK_FREE=" + file, "ABTEST_FAKE_STDOUT=done", "CLAUDE_CONFIG_DIR=", "ABTEST_FAKE_HOME=1",
		"ABTEST_FAKE_WRITE=made.txt=made by the turn\n"}, env...)...)
	root := t.TempDir()
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	cmd := x.startRunnerAt(x.base, "far", root, folders...)
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return &diskRunner{x: x, real: real, cmd: cmd, setFree: setFree}
}

// folderWith is a new folder holding a.txt.
func folderWith(t *testing.T) string {
	t.Helper()
	f := realTemp(t)
	if err := os.WriteFile(filepath.Join(f, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}

// folderTurn runs a turn in folder to its end, and answers its session
// and workspace.
func (d *diskRunner) folderTurn(t *testing.T, folder, prompt string) (session, ws string) {
	t.Helper()
	return d.folderTurnOf(t, newAgent(t, d.x, "Boxed", "direct", ""), folder, prompt) // in the box, so it has a cache
}

// folderTurnOf is folderTurn with agent's turn.
func (d *diskRunner) folderTurnOf(t *testing.T, agent, folder, prompt string) (session, ws string) {
	t.Helper()
	code, st := d.x.startTurnX(map[string]any{"folder": folder, "agent": agent, "prompt": prompt})
	if code/100 != 2 {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	d.x.waitTurnEnd(st.Turn, "completed")
	return st.Session, workspaceOf(t, d.x, st.Session)
}

// caches are the agents' caches on the runner, but those of not.
func (d *diskRunner) caches(not ...string) []string {
	dirs, _ := filepath.Glob(filepath.Join(d.real, "work", "caches", "*"))
	return slices.DeleteFunc(dirs, func(p string) bool { return slices.Contains(not, p) })
}

// theCache is the one agent's cache on the runner that is none of not.
func (d *diskRunner) theCache(t *testing.T, not ...string) string {
	t.Helper()
	got := d.caches(not...)
	if len(got) != 1 {
		t.Fatalf("agents' caches %v, want one but %v", got, not)
	}
	return got[0]
}

// plantBuild writes a build output in an agent's cache, as a tool
// of its turn would: an empty cache folder takes no blocks on APFS.
func (d *diskRunner) plantBuild(t *testing.T, cache string) {
	t.Helper()
	p := filepath.Join(cache, "go-build", "ab", "out")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
}

// tightFree is a free space under the tight mark and above the full one of
// the disk s reports.
func tightFree(t *testing.T, s *xStorage) int64 {
	t.Helper()
	if s.TightMark <= s.FullMark || s.FullMark <= 0 {
		t.Fatalf("marks: tight %d full %d, want tight above full above 0", s.TightMark, s.FullMark)
	}
	return (s.TightMark + s.FullMark) / 2
}

// Under the tight mark the runner clears a quiet agent's cache. It still takes
// turns.
func TestXProcDiskTightClearsQuietCache(t *testing.T) {
	t.Parallel()
	folder := folderWith(t)
	d := startDiskRunner(t, []string{folder})
	session, _ := d.folderTurn(t, folder, "hi")
	// A build output in its agent's cache, and a turn after it: the walk
	// measures a part again once a job that names it ended.
	cache := d.theCache(t)
	d.plantBuild(t, cache)
	code, second := d.x.startTurnX(map[string]any{"session": session, "prompt": "build"})
	if code/100 != 2 {
		t.Fatalf("the second turn: %d %+v", code, second)
	}
	d.x.waitTurnEnd(second.Turn, "completed")
	ok := waitStorage(t, d.x, "far", "ok with the agent's cache", func(s *xStorage) bool {
		b, _ := s.kind("caches")
		return s.State == "ok" && b > 0
	})
	if _, err := os.Stat(cache); err != nil {
		t.Fatalf("the agent's cache before: %v", err)
	}

	d.setFree(tightFree(t, ok))
	tight := waitStorage(t, d.x, "far", "tight with the cache cleared", func(s *xStorage) bool {
		b, _ := s.kind("caches")
		return s.State == "tight" && b == 0 && s.freed("caches") > 0
	})
	if !tight.takes() || !tight.Low {
		t.Errorf("taking %v low %v, want turns taken under tight, and low", tight.Taking, tight.Low)
	}
	if tight.FreedBytes < tight.freed("caches") {
		t.Errorf("freed_bytes %d, less than the caches' %d", tight.FreedBytes, tight.freed("caches"))
	}
	if !strings.Contains(tight.Why, "tight mark") {
		t.Errorf("why %q, want it to name the tight mark", tight.Why)
	}
	if _, err := os.Lstat(cache); !os.IsNotExist(err) {
		t.Errorf("the quiet agent's cache: %v, want it cleared", err)
	}
	// The next turn runs.
	code, again := d.x.startTurnX(map[string]any{"session": session, "prompt": "again"})
	if code/100 != 2 {
		t.Fatalf("the next turn: %d %+v", code, again)
	}
	d.x.waitTurnEnd(again.Turn, "completed")
}

// Under the tight mark an agent whose turn runs keeps its cache, and the turn
// its temp folder, while a quiet agent's cache goes.
func TestXProcDiskTightKeepsRunningCache(t *testing.T) {
	t.Parallel()
	quietFolder, runFolder := folderWith(t), folderWith(t)
	release := filepath.Join(t.TempDir(), "release")
	d := startDiskRunner(t, []string{quietFolder, runFolder}, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_WAIT_PROMPT=hold")
	d.folderTurnOf(t, newAgent(t, d.x, "Quiet", "direct", ""), quietFolder, "hi")
	quiet := d.theCache(t)
	d.plantBuild(t, quiet)

	code, held := d.x.startTurnX(map[string]any{"folder": runFolder, "agent": newAgent(t, d.x, "Busy", "direct", ""), "prompt": "hold", "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the held turn: %d %+v", code, held)
	}
	waitFor(t, "the held turn running", func() bool { return d.x.turnState(held.Turn) == "working" })
	waitFor(t, "the running agent's cache", func() bool { return len(d.caches(quiet)) == 1 })
	running := d.theCache(t, quiet)
	d.plantBuild(t, running)
	// The running turn's own temp folder, in the runner's folder of them
	// (engine.TurnTemps), outside the copies.
	turnTemps := d.x.turnTempsOf(d.real)
	var ownTemp string
	ents, _ := os.ReadDir(turnTemps)
	ents = slices.DeleteFunc(ents, func(e os.DirEntry) bool { return !e.IsDir() }) // its owner and turn files
	if len(ents) == 1 {
		ownTemp = filepath.Join(turnTemps, ents[0].Name())
	} else {
		t.Fatalf("the runner's folder of turns' temp folders %s holds %v, want the running turn's", turnTemps, ents)
	}
	ok := waitStorage(t, d.x, "far", "ok", func(s *xStorage) bool { return s.State == "ok" })

	d.setFree(tightFree(t, ok))
	waitStorage(t, d.x, "far", "tight with a cache cleared", func(s *xStorage) bool {
		return s.State == "tight" && s.freed("caches") > 0
	})
	if _, err := os.Lstat(quiet); !os.IsNotExist(err) {
		t.Errorf("the quiet agent's cache: %v, want it cleared", err)
	}
	if _, err := os.Stat(filepath.Join(running, "go-build", "ab", "out")); err != nil {
		t.Errorf("the running agent's cache: %v, want it kept", err)
	}
	if _, err := os.Stat(ownTemp); err != nil {
		t.Errorf("the running turn's temp folder: %v, want it kept", err)
	}
	if st := d.x.turnState(held.Turn); st != "working" {
		t.Errorf("the held turn: %s, want it still running", st)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	d.x.waitTurnEnd(held.Turn, "completed")
}

// Under the full mark the runner asks for no new turns: a turn waits,
// submitted, while a folder job runs; once free space is back the turn runs.
func TestXProcDiskFullHoldsTurnsRunsFolderJobs(t *testing.T) {
	t.Parallel()
	folder, other := folderWith(t), folderWith(t)
	d := startDiskRunner(t, []string{folder})
	session, _ := d.folderTurn(t, folder, "hi")
	waitStorage(t, d.x, "far", "ok, taking turns", func(s *xStorage) bool { return s.State == "ok" && s.takes() })

	d.setFree(1000)
	full := waitStorage(t, d.x, "far", "full, taking no turns", func(s *xStorage) bool {
		return s.State == "full" && s.Taking != nil && !*s.Taking
	})
	if !strings.Contains(full.Why, "full mark") || !strings.Contains(full.Why, "no new turns") {
		t.Errorf("why %q, want it to name the full mark and say no new turns", full.Why)
	}
	code, waiting := d.x.startTurnX(map[string]any{"session": session, "prompt": "again"})
	if code/100 != 2 {
		t.Fatalf("the turn under full: %d %+v", code, waiting)
	}

	// A folder job runs: the check of a path typed for a new workspace.
	if code, raw := d.x.postWorkspace(map[string]any{"folder": other, "mode": "direct"}); code != http.StatusCreated {
		t.Fatalf("a folder's check under full: %d %s", code, raw)
	}
	if st := d.x.turnState(waiting.Turn); st != "submitted" {
		t.Errorf("the turn under full: %s, want it submitted, waiting for a runner", st)
	}

	d.setFree(plenty)
	waitStorage(t, d.x, "far", "ok, taking turns again", func(s *xStorage) bool { return s.State == "ok" && s.takes() })
	d.x.waitTurnEnd(waiting.Turn, "completed")
}

// The report names how the disk stands and why: the state, whether turns
// are taken, the marks worked out from the disk's size, and in words the
// free space and the mark it is under.
func TestXProcDiskReportNamesWhy(t *testing.T) {
	t.Parallel()
	d := startDiskRunner(t, []string{folderWith(t)})
	ok := waitStorage(t, d.x, "far", "ok", func(s *xStorage) bool { return s.State == "ok" })
	tight := min(ok.DiskTotal*15/100, 20_000_000_000)
	full := min(ok.DiskTotal*5/100, 5_000_000_000)
	if ok.TightMark != tight || ok.FullMark != full {
		t.Errorf("marks %d and %d, want %d and %d from the disk's %d bytes", ok.TightMark, ok.FullMark, tight, full, ok.DiskTotal)
	}
	if !ok.takes() || ok.Low || !strings.Contains(ok.Why, "above the tight mark") {
		t.Errorf("ok: taking %v low %v why %q outside %v", ok.Taking, ok.Low, ok.Why, ok.Outside)
	}
	for _, c := range []struct {
		free         int64
		state        string
		taking       bool
		says, amount string
	}{
		{tightFree(t, ok), "tight", true, "under the tight mark", gbOf(tightFree(t, ok))},
		{1000, "full", false, "under the full mark", "0.0 GB"},
	} {
		d.setFree(c.free)
		s := waitStorage(t, d.x, "far", c.state, func(s *xStorage) bool { return s.State == c.state })
		if s.takes() != c.taking || !s.Low || s.DiskFree != c.free {
			t.Errorf("%s: taking %v low %v free %d, want taking %v, low, free %d", c.state, s.Taking, s.Low, s.DiskFree, c.taking, c.free)
		}
		if s.Outside == nil || *s.Outside <= 0 {
			t.Errorf("%s: outside_bytes %v, want what else uses the disk", c.state, s.Outside)
		}
		if !strings.Contains(s.Why, c.says) || !strings.Contains(s.Why, c.amount+" free") {
			t.Errorf("%s: why %q, want %q and %q", c.state, s.Why, c.says, c.amount+" free")
		}
	}
}

// gbOf is n bytes as the runner says them in why.
func gbOf(n int64) string { return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + " GB" }
