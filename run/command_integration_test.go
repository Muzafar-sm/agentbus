//go:build integration

package run

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctest"
)

// A command past its time limit is stopped and says so; one that leaves a
// child running in the background does not leave it behind; and the output
// kept is its end, with every byte counted.
func TestRunCommandLimitsAndTree(t *testing.T) {
	dir := t.TempDir()
	// The command never ends by itself: only its limit ends it.
	end := RunCommand(context.Background(), Command{Line: "echo before; sleep 100000", Dir: dir, Timeout: 300 * time.Millisecond,
		Grace: time.Second, OutputMax: 1024}, nil)
	if !end.Started || !end.TimedOut || end.Stopped || end.ExitCode != 128+int(syscall.SIGTERM) || !strings.Contains(end.Output, "before") {
		t.Fatalf("a command past its time: %+v", end)
	}

	pidFile := filepath.Join(dir, "pid")
	end = RunCommand(context.Background(), Command{Line: "sleep 100000 & echo $! > " + pidFile + "; echo done", Dir: dir,
		Grace: time.Second, OutputMax: 1024}, nil)
	if end.ExitCode != 0 || !strings.Contains(end.Output, "done") {
		t.Fatalf("a command with a background child: %+v", end)
	}
	endedWithCommand(t, pidFile)

	// The end begins when the shell exits, not once what holds its output has
	// let go of it: a child that holds it, and would for a day, gets SIGTERM
	// at once. The grace is an hour, so a wait for the output would show as a
	// test that never ends. What the child says on its way out is kept.
	end = RunCommand(context.Background(), Command{Line: "mkfifo hold; (trap 'echo bye; exit 0' TERM; echo > hold; while :; do sleep 0.05; done) & echo $! > " + pidFile + "; read x < hold; echo done",
		Dir: dir, Grace: time.Hour, OutputMax: 1024}, nil)
	if end.ExitCode != 0 || !strings.Contains(end.Output, "done") || !strings.Contains(end.Output, "bye") {
		t.Fatalf("a command whose child holds its output: %+v", end)
	}
	endedWithCommand(t, pidFile)

	// One that ignores SIGTERM is ended by SIGKILL, and has ended too by the
	// time the command returns. The command ends only once the child ignores
	// it: the child says so through the fifo.
	end = RunCommand(context.Background(), Command{Line: "mkfifo ready; (trap '' TERM; echo > ready; exec sleep 100000) & echo $! > " + pidFile + "; read x < ready; echo done",
		Dir: dir, Grace: 100 * time.Millisecond, OutputMax: 1024}, nil)
	if end.ExitCode != 0 || !strings.Contains(end.Output, "done") {
		t.Fatalf("a command with a background child that ignores SIGTERM: %+v", end)
	}
	endedWithCommand(t, pidFile)

	end = RunCommand(context.Background(), Command{Line: "yes line | head -n 5000; echo last", Dir: dir, Grace: time.Second, OutputMax: 100}, nil)
	if end.OutputBytes != 5000*5+5 || len(end.Output) != 100 || !strings.HasSuffix(end.Output, "last\n") {
		t.Fatalf("the kept output: %d of %d bytes, %q", len(end.Output), end.OutputBytes, end.Output)
	}
	// The command's folder is its PWD, and AgentBus's own variables are left out.
	t.Setenv("AGENTBUS_TOKEN", "abr_secret")
	end = RunCommand(context.Background(), Command{Line: `echo "pwd=$PWD tok=${AGENTBUS_TOKEN:-none}"`, Dir: dir, Grace: time.Second, OutputMax: 1024}, nil)
	if !strings.Contains(end.Output, "pwd="+dir+" tok=none") {
		t.Fatalf("the command's environment: %q", end.Output)
	}
}

// endedWithCommand fails the test when the process pidFile names still runs.
// It reads once and never waits: RunCommand returns only once what the
// command left has ended. A zombie has ended: when it is reaped is up to the
// system's pid 1, not to AgentBus, and kill(pid, 0) still finds it until then
// (issue #204).
func endedWithCommand(t *testing.T, pidFile string) {
	t.Helper()
	b, _ := os.ReadFile(pidFile)
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 {
		t.Fatalf("no child pid: %q", b)
	}
	if proctest.Alive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Fatalf("the background child %d still ran when its command returned", pid)
	}
}
