package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/harness"
	engine "github.com/staysup/agentbus/run"
)

// A test's own environment. Go refuses t.Parallel in a test that calls
// t.Setenv, since a process has one environment. So a test sets its
// variables here, and hands them on itself: to a service it starts in this
// process through config.getenv and config.environ (runServiceVendors), and
// to a process it starts through its exec.Cmd.Env (ownEnv(t).Environ()). The
// process's own environment is never changed, so tests that set different
// values run at the same time.
type testEnv struct {
	mu  sync.Mutex
	set map[string]string
}

// testEnvs holds each test's environment, by its *testing.T, from its first
// ownEnv to its end.
var testEnvs sync.Map

// ownEnv is t's own environment: the process's, with what t set over it.
// A subtest has its own, which starts empty: a subtest that sets a variable
// for a service its parent started sets it in its parent's.
func ownEnv(t testing.TB) *testEnv {
	t.Helper()
	if e, ok := testEnvs.Load(t); ok {
		return e.(*testEnv)
	}
	e, loaded := testEnvs.LoadOrStore(t, &testEnv{set: map[string]string{}})
	if !loaded {
		t.Cleanup(func() { testEnvs.Delete(t) })
		e.(*testEnv).Setenv(engine.TurnTempRootVar, testTurnTempRoot(t))
		e.(*testEnv).Setenv("AGENTBUS_TEST_DISK_FREE", testDiskFreeDefault)
	}
	return e.(*testEnv)
}

// testDiskFreeDefault is the free space every runner a test starts reports
// (AGENTBUS_TEST_DISK_FREE), well above the marks (the tight mark is at
// most 20 GB): no test depends on the free space of the machine it runs on.
// A runner under the tight mark clears what it may, a session's run log
// between its turns too (found 12-22: a Mac with 17 GB free failed the logs
// test 3 of 3). A disk test that wants a tight or full disk sets its own,
// which comes later in its runner's environment and so wins.
const testDiskFreeDefault = "1000000000000"

// testTurnTempRoot is a test's own root of walled turns' temp folders, which
// every process and service it starts gets (ownEnv, engine.TurnTempRootVar):
// a new folder in /tmp, short as the machine's real root is, or in the
// temp folder where /tmp is not writable (a test run inside a turn). It is
// removed when the test ends. No test writes the real root (review P3,
// 2026-12-21), and the test build refuses it (agentbusBinary).
func testTurnTempRoot(t testing.TB) string {
	t.Helper()
	d, err := os.MkdirTemp("/tmp", "ab")
	if err != nil {
		if d, err = os.MkdirTemp("", "ab"); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.RemoveAll(d) })
	return d
}

// Setenv sets k to v in this test's environment, as t.Setenv would in the
// process's: an empty v is a variable set to "", not one unset. A service
// already started reads the new value at its next read (a turn's start).
func (e *testEnv) Setenv(k, v string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.set[k] = v
}

// Getenv is os.Getenv over this test's environment.
func (e *testEnv) Getenv(k string) string {
	e.mu.Lock()
	v, ok := e.set[k]
	e.mu.Unlock()
	if ok {
		return v
	}
	return os.Getenv(k)
}

// Environ is os.Environ over this test's environment: the process's
// variables with each one this test set replaced, then those the process
// has not, in name order.
func (e *testEnv) Environ() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		_, ok := e.set[k]
		return ok
	})
	keys := make([]string, 0, len(e.set))
	for k := range e.set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+e.set[k])
	}
	return out
}

// LookPath is exec.LookPath over this test's PATH: a service in this
// process finds a program where the test's own processes would, and not one
// the test kept off its PATH (withoutHarnesses). exec.LookPath reads the
// process's PATH, which no test changes. A folder that is not absolute is
// skipped, as exec.LookPath refuses what it finds there (exec.ErrDot).
func (e *testEnv) LookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(e.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// withoutHarnesses is path with the harness programs installed on this
// machine out of reach, so a test never runs a real vendor program: each
// folder of the machine's own PATH (machine, the process's) that holds one, such as
// ~/.local/bin with claude and agy, is replaced by a folder of the test's
// holding a link to everything else in it, so the other programs there (git,
// the wall's srt) are still found. A folder the test put on path itself is
// kept as it is: it holds the test's fakes. Found 2026-12-17: a service in a
// test probed the real agy on this Mac's PATH, whose background updater
// wrote to the test's home while it was being removed.
func withoutHarnesses(t testing.TB, path, machine string) string {
	t.Helper()
	installed := filepath.SplitList(machine)
	names := harness.Names()
	links := map[string]string{}
	dirs := filepath.SplitList(path)
	for i, dir := range dirs {
		if !slices.Contains(installed, dir) {
			continue
		}
		if l, ok := links[dir]; ok {
			dirs[i] = l
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil || !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return slices.Contains(names, e.Name()) }) {
			links[dir] = dir
			continue
		}
		l := t.TempDir()
		for _, e := range entries {
			if slices.Contains(names, e.Name()) {
				continue
			}
			if err := os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(l, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		links[dir], dirs[i] = l, l
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}

// startT is start for a test: a service in this process that reads t's own
// environment (ownEnv) where c names none of its own, and finds programs on
// t's own PATH.
func startT(t testing.TB, c config) (*service, error) {
	t.Helper()
	if c.getenv == nil {
		c.getenv = ownEnv(t).Getenv
	}
	if c.environ == nil {
		c.environ = ownEnv(t).Environ
	}
	if c.lookPath == nil {
		c.lookPath = ownEnv(t).LookPath
	}
	// A service in this process takes the free space its runner reports
	// from t's environment, as run does from the process's for a service
	// started as a program (testDiskFreeDefault).
	if c.diskFree == nil {
		v := c.getenv("AGENTBUS_TEST_DISK_FREE")
		free, ok := testDiskFree(v)
		if v != "" && !ok {
			t.Fatalf("AGENTBUS_TEST_DISK_FREE=%q is not a number of bytes or a file's path", v)
		}
		c.diskFree = free
	}
	// up's built-in runner keeps everything in a runner folder of its own:
	// one beside the test's data folder, never the person's.
	if c.mode == modeUp && c.runnerRoot == "" {
		c.runnerRoot = runnerHomeOf(t, c.home)
	}
	if c.home != "" {
		saveGeneral(t, c.home)
	}
	svc, err := start(c)
	switch {
	case err != nil:
	case c.mode == modeUp:
		runnerCopies.Store("http://"+svc.addr, newCopies(c.runnerRoot))
	case c.mode == modeRunner && c.work != "":
		runnerCopies.Store(c.server, copiesIn(c.work))
	}
	return svc, err
}

// runnerHomeOf is the runner's own folder a test gives up or a runner whose
// control keeps its data folder at home: beside it, never in it, and removed
// with the test.
func runnerHomeOf(t testing.TB, home string) string {
	r := upRunnerRoot(home)
	t.Cleanup(func() { os.RemoveAll(r) })
	return r
}

// upRunnerRoot is the runner folder runnerHomeOf gives a test's up with
// data folder home, and upRunnerState its state folder, where up's built-in
// runner keeps its log, store, identity and folders.
// Its real path, as the runner uses it (realRunnerFolder): the folder holding
// home is read through its links (macOS's /var is /private/var).
func upRunnerRoot(home string) string {
	home = filepath.Clean(home)
	dir := filepath.Dir(home)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	return filepath.Join(dir, filepath.Base(home)+"-runner")
}

func upRunnerState(home string) string { return stateOf(upRunnerRoot(home)) }

// logOf is the log named name of a test's up with data folder home: up's
// runner.log is in its runner's state folder, the rest in up's logs/.
func logOf(home, name string) string {
	if name == "runner.log" {
		return filepath.Join(upRunnerState(home), "logs", name)
	}
	return filepath.Join(home, "logs", name)
}

// runnerFolders opens the folders.json of the runner with its own folder at
// root, before the runner starts, as a test that needs its machine id does.
func runnerFolders(root string) (*folders.Registry, error) {
	if err := os.MkdirAll(stateOf(root), 0o700); err != nil {
		return nil, err
	}
	return folders.Open(filepath.Join(stateOf(root), "folders.json"))
}

// runnerFolderEnv is the variable that gives a process up or runner starts the
// runner folder root.
func runnerFolderEnv(root string) string { return runnerHomeEnv + "=" + root }

// withoutHarnesses keeps the machine's harness programs off a test's PATH,
// and keeps the rest of their folder and the test's own fakes on it.
func TestWithoutHarnesses(t *testing.T) {
	t.Parallel()
	program := func(dir, name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	bin, other, fakes := t.TempDir(), t.TempDir(), t.TempDir()
	program(bin, "agy")
	program(bin, "claude")
	srt := program(bin, "srt")
	git := program(other, "git")
	fake := program(fakes, "claude")
	sep := string(os.PathListSeparator)
	machine := bin + sep + other + sep + bin
	var e testEnv
	e.set = map[string]string{"PATH": withoutHarnesses(t, fakes+sep+machine, machine)}
	for name, want := range map[string]string{"agy": "", "claude": fake, "srt": srt, "git": git} {
		got, err := e.LookPath(name)
		if want == "" {
			if err == nil {
				t.Errorf("%s: found %s on the test's PATH", name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		// Both sides resolved: on macOS t.TempDir is under /var, a link
		// to /private/var, so a resolved got never equals an unresolved want.
		r, _ := filepath.EvalSymlinks(got)
		w, _ := filepath.EvalSymlinks(want)
		if r != w && got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	if dirs := filepath.SplitList(e.set["PATH"]); len(dirs) != 4 || dirs[0] != fakes || dirs[2] != other || dirs[1] != dirs[3] || dirs[1] == bin {
		t.Errorf("the test's PATH: %q", dirs)
	}
}

// Every process a test starts gets a root of turns' temp folders of the
// test's own (ownEnv), never the machine's real one (review P3, 2026-12-21).
func TestOwnEnvHasItsOwnTurnTempRoot(t *testing.T) {
	got := ownEnv(t).Getenv(engine.TurnTempRootVar)
	real := engine.TurnTempRoot(func(k string) string {
		if k == engine.TurnTempRootVar {
			return ""
		}
		return os.Getenv(k)
	})
	if !filepath.IsAbs(got) || got == real {
		t.Fatalf("a test's processes get the root %q, want one of its own, not %q", got, real)
	}
	if !slices.Contains(ownEnv(t).Environ(), engine.TurnTempRootVar+"="+got) {
		t.Error("the test's processes' environment has no root of its own")
	}
	// A test names its runners' root as their test build does, never by
	// engine.TurnTempRoot, which a test process (no test build) answers
	// with the real root (found 2026-12-21).
	if r := engine.TurnTempRootOfTestBuild(ownEnv(t).Getenv); r != got {
		t.Errorf("the test build's root from the test's environment is %q, want %q", r, got)
	}
}

// runnerCopies is where the runner of each control startT started keeps its
// copies, by control's address: up's built-in runner, or a runner startT
// started for that control. A test helper that has only control finds the
// runner's copies there (copySession).
var runnerCopies sync.Map

// machineCopies is where the runner of a machine keeps its copies, by the
// machine's id, for a test with several runners of one control: copySession
// reads it before runnerCopies.
var machineCopies sync.Map
