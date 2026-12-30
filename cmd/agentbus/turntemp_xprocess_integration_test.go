//go:build integration

package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	engine "github.com/staysup/agentbus/run"
)

// fakeSocketName is the socket the fake agent binds in its TMPDIR
// (ABTEST_FAKE_BIND): 40 bytes, as long as the long names tools use
// (tmux-501/default is 16, an ssh-agent's folder and agent.<pid> about 27).
const fakeSocketName = "agentbus-test-socket-0123456789abcdef.sk"

// turnTempsOf is the folder of walled turns' temp folders of the runner
// whose folder is root, as the runner works it out from its own
// environment: its root (engine.TurnTempRootOfTestBuild) and its data
// folder. Every test that names a runner's temp folder asks this.
func (x *xproc) turnTempsOf(root string) string {
	env := append(ownEnv(x.t).Environ(), x.agentEnv...)
	getenv := func(k string) string {
		v := ""
		for _, kv := range env {
			if n, val, ok := strings.Cut(kv, "="); ok && n == k {
				v = val
			}
		}
		return v
	}
	// The test build's root (engine.TurnTempRootOfTestBuild), the one the
	// runner's process works out from this environment, and the runner's
	// folder in it as the runner picks it (engine.TurnTempsFor).
	tempRoot := engine.TurnTempRootOfTestBuild(getenv)
	if tempRoot == "" {
		x.t.Fatal("the runner's environment gives no root of turns' temp folders (ownEnv)")
	}
	return engine.TurnTempsFor(tempRoot, stateOf(root))
}

// A runner removes what a crash left in its own folder of turns' temp
// folders as it starts, and keeps another runner's beside it, with control
// and the runner in separate processes. A walled turn's TMPDIR is then a new
// folder in it, short enough that the agent binds a Unix socket there, and
// the folder is gone once the turn ends.
func TestXProcTurnTempsOfARunner(t *testing.T) {
	t.Parallel()
	x := startServer(t)
	x.setAgentEnv("ABTEST_FAKE_BIND=1", "ABTEST_FAKE_STDOUT=done", "CLAUDE_CONFIG_DIR=", "ABTEST_FAKE_HOME=1")
	root := t.TempDir()
	mine := x.turnTempsOf(root)
	otherRoot := t.TempDir()
	other := x.turnTempsOf(otherRoot)
	if mine == other || filepath.Dir(mine) != filepath.Dir(other) {
		t.Fatalf("two runners' folders %s and %s, want two in one root", mine, other)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	// Each folder as its runner makes it, with its owner file: what a crash
	// of each left.
	for _, at := range []struct{ dir, data string }{{mine, root}, {other, otherRoot}} {
		if got, err := engine.PickTurnTemps(filepath.Dir(mine), stateOf(at.data)); err != nil || got != at.dir {
			t.Fatalf("the runner's folder: %s %v, want %s", got, err, at.dir)
		}
	}
	for _, p := range []string{filepath.Join(mine, "0badc0de", "f"), filepath.Join(other, "0badc0de", "f")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("left by a crash"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	folder := folderWith(t)
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	x.startRunnerAt(x.base, "far", root, folder)
	if _, err := os.Lstat(filepath.Join(mine, "0badc0de")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("what a crash left in the runner's own folder is there after its start: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(other, "0badc0de", "f")); err != nil || string(b) != "left by a crash" {
		t.Errorf("another runner's turn's temp folder: %q %v, want it kept", b, err)
	}

	waitWallReport(t, x, "far")
	code, st := x.startTurnX(map[string]any{"folder": folder, "agent": "claude", "prompt": "bind", "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")
	// A runner inside a turn whose TMPDIR an older build made long has no
	// short root to give (engine.TurnTempRoot): the bind is not checked
	// there.
	if real, err := filepath.EvalSymlinks(filepath.Dir(mine)); err == nil && len(real)+1+8+1+8+1+len(fakeSocketName) <= 103 {
		if b, err := os.ReadFile(filepath.Join(folder, "bound.txt")); err != nil || string(b) != "ok" {
			t.Errorf("the walled turn could not bind a socket in its TMPDIR, in %s", mine)
		}
	} else {
		t.Logf("not checked: the bind, in a root %s too long for a socket (a runner inside an older build's turn)", filepath.Dir(mine))
	}
	if left, _ := os.ReadDir(mine); len(left) != 1 || left[0].Name() != ".owner" {
		t.Errorf("the runner's folder of turns' temp folders holds %v after its turn ended, want its owner file only", left)
	}
}
