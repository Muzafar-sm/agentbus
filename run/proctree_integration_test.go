//go:build integration

package run

import (
	"os/exec"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctest"
	"github.com/staysup/agentbus/testwait"
)

// With the process table unreadable when a run started, its tree was marked
// as if the child had exited, so a stop sent nothing to the running child
// and StopRuns waited on it for good. Without the table, a stop still
// reaches the child's own group, and later failures to read the table
// change nothing.
func TestStopWithoutProcTableReachesTheChild(t *testing.T) {
	for _, tc := range []struct {
		name  string
		start bool // the table fails from the start, not only later
	}{{"unreadable at start", true}, {"unreadable later", false}} {
		t.Run(tc.name, func(t *testing.T) {
			// The tree keeps the stand-in it began with; whether it fails is
			// an atomic, so its poll never races the test.
			var failing atomic.Bool
			failing.Store(tc.start)
			defer func(f func(int64) ([]proc, error)) { procTable = f }(procTable)
			procTable = func(min int64) ([]proc, error) {
				if failing.Load() {
					return nil, errNoProcTable
				}
				return readProcs(min)
			}
			cmd := exec.Command("sleep", "30")
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			var rs runs
			code, msg, lt := rs.start(cmd, cmd.Start, "s", "t_1", nil, nil)
			if code != 0 {
				t.Fatalf("start: %d %s", code, msg)
			}
			defer cmd.Process.Kill()
			defer lt.end.tree.exited() // stops the poll
			failing.Store(true)
			waited := make(chan error, 1)
			go func() { waited <- cmd.Wait() }()
			lt.end.tree.signal(syscall.SIGTERM)
			testwait.Recv(t, "the child to end on its signal with the process table unreadable", waited)
			if code := ExitCode(cmd.ProcessState, nil); code != 128+15 {
				t.Fatalf("exit %d, want 143", code)
			}
		})
	}
}

// A member that ended and is never reaped, as where pid 1 reaps nothing,
// does not hold the end of its tree for the grace period. The grace here is
// an hour, and the readings of the table are counted: an end that waits
// reads it again and again, and the count ends the wait.
func TestTreeEndDoesNotWaitOnAZombie(t *testing.T) {
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Wait() // reaped only here
	pid := cmd.Process.Pid
	testwait.Until(t, "the child to be a zombie", func() bool { return proctest.Of(pid) == proctest.Zombie })
	ps, err := readProcs(0)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(ps, func(p proc) bool { return p.pid == pid })
	if i < 0 {
		t.Fatalf("the zombie %d is not in the process table", pid)
	}
	const enough = 10
	reads := 0
	// Its root is a pid no process has, so the zombie is the one member.
	tr := &procTree{root: 1 << 30, rootStart: ps[i].start, rootGone: true, members: map[int]int64{pid: ps[i].start},
		read: func(min int64) ([]proc, error) {
			if reads++; reads > enough {
				return nil, nil // the member reads as gone: the wait ends
			}
			return readProcs(min)
		}}
	tr.end(time.Hour)
	if reads > enough {
		t.Fatal("the end of the tree waited on a member that had ended")
	}
}

// The poll of a real tree says so after each reading, while its child runs.
func TestThePollSaysItRead(t *testing.T) {
	cmd := exec.Command("sleep", "100000")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	tr := newProcTree(cmd.Process.Pid, nil, nil)
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait(); tr.exited() })
	for range 2 {
		testwait.Recv(t, "a poll", tr.polled)
	}
}
