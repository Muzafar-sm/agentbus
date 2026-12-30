package run

import (
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestParseStat(t *testing.T) {
	// The command may hold spaces and ')': fields count after the last ')'.
	line := "4242 (we ird) (x)) S 4100 4242 4100 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 10 18446744073709551615\n"
	want := proc{ppid: 4100, sid: 4100, start: 987654}
	if p, ok := parseStat(line); !ok || p != want {
		t.Fatalf("parseStat = %+v %v, want %+v true", p, ok, want)
	}
	want.ended = true
	if p, ok := parseStat(strings.Replace(line, ") S ", ") Z ", 1)); !ok || p != want {
		t.Fatalf("parseStat of a zombie = %+v %v, want %+v true", p, ok, want)
	}
	// Its main thread exited and two others run on: it has not ended.
	want.ended = false
	line = strings.Replace(strings.Replace(line, ") S ", ") Z ", 1), " 20 0 1 0 ", " 20 0 3 0 ", 1)
	if p, ok := parseStat(line); !ok || p != want {
		t.Fatalf("parseStat of a process whose main thread exited = %+v %v, want %+v true", p, ok, want)
	}
	if _, ok := parseStat("12 (short) S 1 2"); ok {
		t.Fatal("a short line was read")
	}
}

func members(tr *procTree) []int {
	var out []int
	for pid := range tr.members {
		out = append(out, pid)
	}
	sort.Ints(out)
	return out
}

func same(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The tree's rules, on tables written by hand. The child is pid 100,
// started at time 50, in its own session 100.
func TestProcTreeMembers(t *testing.T) {
	tr := &procTree{root: 100, rootStart: 50, members: map[int]int64{}}
	tr.update([]proc{
		{pid: 1, ppid: 0, sid: 1, start: 0},
		{pid: 100, ppid: 90, sid: 100, start: 50},  // the child
		{pid: 101, ppid: 100, sid: 100, start: 51}, // its tool
		{pid: 102, ppid: 101, sid: 102, start: 52}, // a grandchild in a session of its own
		{pid: 103, ppid: 1, sid: 100, start: 53},   // orphaned, still in the child's session
		{pid: 104, ppid: 102, sid: 102, start: 54}, // under the grandchild
		{pid: 200, ppid: 90, sid: 90, start: 60},   // the child's sibling: not in the tree
		{pid: 201, ppid: 100, sid: 100, start: 40}, // older than the child: a reused pid
	})
	if got := members(tr); !same(got, []int{101, 102, 103, 104}) {
		t.Fatalf("members %v, want 101 102 103 104", got)
	}
	// The child is stopped and reaped: 101 exits, 102 moves to pid 1 and
	// leaves the session. Seen once, it stays a member, and so does 104.
	tr.rootGone = true
	tr.update([]proc{
		{pid: 1, ppid: 0, sid: 1, start: 0},
		{pid: 102, ppid: 1, sid: 102, start: 52},
		{pid: 103, ppid: 1, sid: 100, start: 53},
		{pid: 104, ppid: 102, sid: 102, start: 54},
		{pid: 105, ppid: 104, sid: 102, start: 70}, // started after: its parent is a member
		{pid: 200, ppid: 90, sid: 90, start: 60},
	})
	if got := members(tr); !same(got, []int{102, 103, 104, 105}) {
		t.Fatalf("members after the child exited %v, want 102 103 104 105", got)
	}
	// A member's pid reused by an unrelated process (another start time)
	// no longer counts, and the child's pid taken by a new session leader
	// stops the session from counting.
	tr.update([]proc{
		{pid: 1, ppid: 0, sid: 1, start: 0},
		{pid: 100, ppid: 1, sid: 100, start: 80}, // a new process with the child's pid
		{pid: 106, ppid: 100, sid: 100, start: 81},
		{pid: 102, ppid: 1, sid: 102, start: 90}, // 102 reused
		{pid: 103, ppid: 1, sid: 100, start: 53},
	})
	if got := members(tr); !same(got, []int{103}) {
		t.Fatalf("members after pid reuse %v, want 103", got)
	}
}

// A member that ended and was not reaped stays a member, so the group it
// leads is still signalled, and does not count as running: with no init to
// reap it, the end of the tree would wait on it for nothing.
func TestProcTreeZombieIsNotRunning(t *testing.T) {
	tr := &procTree{root: 100, rootStart: 50, rootGone: true, members: map[int]int64{}}
	tr.update([]proc{
		{pid: 101, ppid: 1, sid: 100, start: 51, ended: true},
		{pid: 102, ppid: 1, sid: 100, start: 52},
	})
	if got := members(tr); !same(got, []int{101, 102}) || !tr.ended[101] || tr.ended[102] {
		t.Fatalf("members %v, ended %v; want 101 102, 101 ended", got, tr.ended)
	}
}

// A SIGKILL that has nothing to go to is not told: a stopped turn's timer and
// its end can both come to the deadline, and the second may find none left.
func TestProcTreeKillOfNoneTellsNothing(t *testing.T) {
	tr := &procTree{root: 100, rootStart: 50, rootGone: true, members: map[int]int64{},
		read: func(int64) ([]proc, error) { return nil, nil }}
	tr.kill(graceEnds(0), func(_ time.Time, pids []int) { t.Errorf("told of a SIGKILL to %v", pids) })
}

// A process table that cannot be read leaves the tree empty.
func TestProcTreeUnreadable(t *testing.T) {
	tr := &procTree{root: 100, rootStart: -1, members: map[int]int64{}}
	tr.update([]proc{{pid: 101, ppid: 100, sid: 100, start: 51}})
	if len(tr.members) != 0 {
		t.Fatalf("members %v, want none", members(tr))
	}
}

func TestStoppedBySignal(t *testing.T) {
	for code, want := range map[int]bool{0: false, 1: false, 128: false, 130: true, 137: true, 143: true, 160: false, 255: false} {
		if got := stoppedBySignal(code); got != want {
			t.Errorf("stoppedBySignal(%d) = %v, want %v", code, got, want)
		}
	}
}

// A tool that calls setsid after its fork joins through the child's session
// when a poll reads it between the two, and is in a session of its own at
// the next. It is told as joined then, once: before, it was never told,
// and TestStopRouteEndsTheTurnsTree waited on the line for good (gate,
// 2026-12-19, under -race at -p 10).
func TestProcTreeJoinedAfterSetsid(t *testing.T) {
	var told []int
	tr := &procTree{root: 100, rootStart: 50, members: map[int]int64{}, joined: func(pid int) { told = append(told, pid) }}
	root := proc{pid: 100, ppid: 90, sid: 100, start: 50}
	tr.update([]proc{root, {pid: 101, ppid: 100, sid: 100, start: 51}}) // forked, not yet setsid
	if !same(members(tr), []int{101}) || len(told) != 0 {
		t.Fatalf("after the fork: members %v, told %v; want 101 and none", members(tr), told)
	}
	tr.update([]proc{root, {pid: 101, ppid: 100, sid: 101, start: 51}}) // its own session now
	tr.update([]proc{root, {pid: 101, ppid: 100, sid: 101, start: 51}})
	if !same(told, []int{101}) {
		t.Fatalf("told %v, want 101 once", told)
	}
}

// A member is signalled after its parent, whatever their pids: a script whose
// command is stopped before it would go on to its next line.
func TestAParentIsSignalledBeforeItsChildren(t *testing.T) {
	tr := &procTree{root: 100, rootStart: 50, members: map[int]int64{}}
	// 100 runs 900, which runs 300, which runs 700 and 200. 400 left its
	// parent: init has it, and only its session says whose it is.
	tr.update([]proc{{pid: 100, ppid: 1, sid: 100, start: 50}, {pid: 200, ppid: 300, sid: 100, start: 54}, {pid: 300, ppid: 900, sid: 100, start: 52},
		{pid: 400, ppid: 1, sid: 100, start: 53}, {pid: 700, ppid: 300, sid: 100, start: 53}, {pid: 900, ppid: 100, sid: 100, start: 51}})
	if got := tr.parentsFirst(); !slices.Equal(got, []int{400, 900, 300, 200, 700}) {
		t.Fatalf("signalled in the order %v", got)
	}
	// A reused pid can make two members each other's parent: it still ends.
	tr.parent[900] = 700
	if got := tr.parentsFirst(); len(got) != 5 {
		t.Fatalf("with a loop: %v", got)
	}
}

// What joins the tree after its first SIGTERM gets one too, once, a parent
// before its children, and a process that took a member's pid is a new one.
// Before the first SIGTERM a reading signals nothing. The pids are past any a
// system gives.
func TestWhatJoinsAfterSIGTERMGetsIt(t *testing.T) {
	const base = 1 << 30
	table := []proc{{pid: base, ppid: 1, sid: base, start: 50}, {pid: base + 1, ppid: base, sid: base, start: 51}}
	var got []int
	tr := &procTree{root: base, rootStart: 50, members: map[int]int64{},
		read: func(int64) ([]proc, error) { return table, nil },
		sent: func(pid int, sig syscall.Signal) {
			if sig != syscall.SIGTERM {
				t.Errorf("sent %v to %d", sig, pid)
			}
			if pid > 0 {
				got = append(got, pid-base)
			}
		}}
	step := func(what string, do func(), want ...int) {
		t.Helper()
		got = nil
		do()
		if !slices.Equal(got, want) {
			t.Fatalf("%s: SIGTERM went to %v, want %v", what, got, want)
		}
	}
	step("before the end", tr.termNew)
	step("the end begins", func() { tr.signal(syscall.SIGTERM) }, 1)
	step("nothing joined", tr.termNew)
	// 5 joins, and 3, which 5 runs.
	table = append(table, proc{pid: base + 3, ppid: base + 5, sid: base, start: 61}, proc{pid: base + 5, ppid: base + 1, sid: base, start: 60})
	// Another reading finds them first: they still hear.
	tr.refresh()
	step("two joined", tr.termNew, 5, 3)
	step("read again", tr.termNew)
	table[3].start = 70 // another process has 5's pid now
	step("a reused pid", tr.termNew, 5)
}

// After the child has exited, the wait for the tree's end tells what joins
// too. The readings are counted: an end that waits for its deadline, an hour
// away, reads again and again, and the count ends the wait.
func TestTheEndTellsWhatJoinsWhileItWaits(t *testing.T) {
	const base, enough = 1 << 30, 20
	reads, told := 0, false
	first := proc{pid: base + 1, ppid: 1, sid: base + 1, start: 51}
	tr := &procTree{root: base, rootStart: 50, rootGone: true, members: map[int]int64{first.pid: first.start}}
	joins := false
	tr.read = func(int64) ([]proc, error) {
		if reads++; told || reads > enough {
			return nil, nil
		}
		if joins {
			return []proc{first, {pid: base + 2, ppid: first.pid, sid: base + 1, start: 60}}, nil
		}
		return []proc{first}, nil
	}
	tr.sent = func(pid int, sig syscall.Signal) {
		joins = true
		told = told || pid == base+2 && sig == syscall.SIGTERM
	}
	tr.end(time.Hour)
	if !told {
		t.Fatal("a process that joined while the end waited got no SIGTERM")
	}
}
