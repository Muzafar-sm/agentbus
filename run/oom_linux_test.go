//go:build linux

package run

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The root is raised, and so is every process that started under it before
// the value was written: one in its session, one only its parent link names
// (a tool in a session of its own). Nothing else is touched.
func TestRaiseOOMReachesWhatRootStarted(t *testing.T) {
	const root = 100
	table := []proc{
		{pid: root, ppid: 1, sid: root},
		{pid: 101, ppid: root, sid: root}, // its child
		{pid: 102, ppid: 1, sid: root},    // left its parent, kept the session
		{pid: 103, ppid: root, sid: 103},  // its own session, under root
		{pid: 200, ppid: 1, sid: 200},     // the runner's, or anyone's
		{pid: 201, ppid: 200, sid: 200},
		{pid: 105, ppid: 104, sid: 105}, // its own session, two below, listed first
		{pid: 104, ppid: 101, sid: 104},
	}
	wrote := map[int]int{}
	raiseOOMWith(root, 600, func(int64) ([]proc, error) { return table, nil }, func(pid, v int) (bool, bool) { was := wrote[pid]; wrote[pid] = v; return was != v, true })
	var pids []int
	for pid, v := range wrote {
		if v != 600 {
			t.Errorf("pid %d set to %d, want 600", pid, v)
		}
		pids = append(pids, pid)
	}
	slices.Sort(pids)
	if want := []int{100, 101, 102, 103, 104, 105}; !slices.Equal(pids, want) {
		t.Errorf("raised %v, want %v", pids, want)
	}
}

// A process's value is only ever raised: one that set its own higher keeps
// it. A made-up file stands in for /proc/<pid>/oom_score_adj.
func TestRaiseOOMFileOnlyRaises(t *testing.T) {
	path := filepath.Join(t.TempDir(), "oom_score_adj")
	for _, c := range []struct{ was, want string }{{"0\n", "600"}, {"800\n", "800\n"}, {"600\n", "600\n"}} {
		if err := os.WriteFile(path, []byte(c.was), 0o644); err != nil {
			t.Fatal(err)
		}
		raiseOOMFile(path, 600)
		if b, _ := os.ReadFile(path); string(b) != c.want {
			t.Errorf("from %q: %q, want %q", c.was, b, c.want)
		}
	}
}

// A process that forks between the table's read and the write leaves a child
// with the old value: the next pass finds it. A table that never settles ends
// after oomPasses.
func TestRaiseOOMReadsAgainUntilAllAreRaised(t *testing.T) {
	const root = 100
	table := []proc{{pid: root, ppid: 1, sid: root}, {pid: 101, ppid: root, sid: 101}}
	wrote := map[int]bool{}
	raiseOOMWith(root, 600, func(int64) ([]proc, error) { return slices.Clone(table), nil }, func(pid, _ int) (bool, bool) {
		if pid == 101 && !wrote[pid] {
			table = append(table, proc{pid: 102, ppid: 101, sid: 101})
		}
		was := wrote[pid]
		wrote[pid] = true
		return !was, true
	})
	if !wrote[102] {
		t.Fatal("a process forked before its parent was raised keeps the runner's value")
	}
	reads, next := 0, 200
	raiseOOMWith(root, 600, func(int64) ([]proc, error) {
		reads, next = reads+1, next+1
		return []proc{{pid: next, ppid: root, sid: root}}, nil
	}, func(int, int) (bool, bool) { return true, true })
	if reads != oomPasses {
		t.Fatalf("a table that never settles was read %d times, want %d", reads, oomPasses)
	}
}

// The count is read from memory.events of the cgroup /proc/self/cgroup names
// (cgroup v2), and from nowhere else: made-up files stand in for both.
func TestMemoryKillsAt(t *testing.T) {
	root := t.TempDir()
	group := filepath.Join(root, "user.slice", "agentbus-runner.service")
	if err := os.MkdirAll(group, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(path, s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(group, "memory.events"), "low 0\nhigh 0\nmax 0\noom 2\noom_kill 3\noom_group_kill 0\n")
	self := filepath.Join(t.TempDir(), "cgroup")
	for _, c := range []struct {
		cgroup string
		want   int64
		ok     bool
	}{
		{"0::/user.slice/agentbus-runner.service\n", 3, true},
		// cgroup v1 lines beside the v2 one (a hybrid tree) change nothing.
		{"12:memory:/user.slice\n0::/user.slice/agentbus-runner.service\n", 3, true},
		{"12:memory:/user.slice\n", 0, false},                  // v1 only
		{"0::/../../elsewhere\n", 0, false},                    // outside a cgroup namespace
		{"0::/user.slice\n", 0, false},                         // no memory controller there
		{"0::/user.slice/agentbus-runner.service/x", 0, false}, // no such cgroup
	} {
		write(self, c.cgroup)
		if n, ok := memoryKillsAt(self, root); n != c.want || ok != c.ok {
			t.Errorf("memoryKillsAt with %q = %d, %t; want %d, %t", c.cgroup, n, ok, c.want, c.ok)
		}
	}
	write(filepath.Join(group, "memory.events"), "low 0\noom 1\n")
	write(self, "0::/user.slice/agentbus-runner.service\n")
	if _, ok := memoryKillsAt(self, root); ok {
		t.Error("memory.events with no oom_kill line read as a count")
	}
}
