//go:build integration && (darwin || linux)

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// up hands its built-in runner the enrollment token on the runner's standard
// input, never in its environment or arguments: another process of the same
// user can read a process's start environment and arguments (procStart).
// Here a real up starts its runner as a process of its own, the runner
// enrolls with the token and runs a turn, and the runner's start environment
// and arguments hold no enrollment token.
func TestBuiltinRunnerTokenNotInItsEnvironment(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	f := newUpFixture(t)
	up1, x := f.up(t, "up1")
	defer up1.stop(t)
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want completed: the runner did not enroll", state, why)
	}
	b, err := os.ReadFile(filepath.Join(f.home, "logs", "service.log"))
	if err != nil {
		t.Fatal(err)
	}
	i := strings.LastIndex(string(b), "runner.spawned pid=")
	if i < 0 {
		t.Fatal("up's log names no runner it started")
	}
	var pid int
	if _, err := fmt.Sscanf(string(b)[i+len("runner.spawned pid="):], "%d", &pid); err != nil || pid <= 0 {
		t.Fatalf("up's log names its runner's pid badly: %v", err)
	}
	start := procStart(t, pid)
	if !bytes.Contains(start, []byte(builtinEnv+"="+builtinMark)) {
		t.Fatalf("the runner's start environment does not mark it as up's built-in runner (%d bytes read)", len(start))
	}
	if bytes.Contains(start, []byte(enrollTokenPrefix)) {
		t.Fatal("the runner's start environment or arguments hold an enrollment token")
	}
}
