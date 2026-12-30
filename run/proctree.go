package run

import (
	"cmp"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// A run's child can start tools that leave its process group, and that
// outlive it: codex-cli 0.164.0 starts each tool in a process group of its
// own, so after SIGTERM to codex its `sleep 120` kept running with parent 1
// (acceptance soak, 2026-11-06). Signalling the child's group misses them.
//
// procTree tracks the child's whole tree instead. A process belongs to it
// when it started no earlier than the child and either
//   - its parent is the child or a process already in the tree, or
//   - it is in the child's session (the child is started with Setsid, so
//     its session id is its own pid; a descendant keeps that session unless
//     it calls setsid itself).
//
// The parent link breaks when a parent exits and its children move to pid 1,
// so the tree is read again every procPoll while the child runs, and a
// process once seen stays a member while its pid and start time match. A
// process that both leaves the session and loses its parent within one poll
// is missed; nothing on macOS records a descendant past that without
// kernel help. The start time also stops a reused pid from counting: a new
// process with an old member's pid has another start time.
//
// The process table comes from /proc/<pid>/stat on Linux and from the
// kern.proc.all sysctl plus getsid on macOS (proctable_*.go). Elsewhere it
// cannot be read, the tree stays empty, and only the child's group is
// signalled, as before.
type procTree struct {
	mu        sync.Mutex
	root      int
	rootStart int64 // in the table's own unit; only compared within it
	rootGone  bool  // the child was reaped: its pid may name another process
	members   map[int]int64
	ended     map[int]bool                         // of the child and the members, those that had ended at the last reading: zombies
	parent    map[int]int                          // each member's parent, at the last reading
	termed    map[int]int64                        // the members that got SIGTERM, with their start times; nil until the first SIGTERM
	read      func(minStart int64) ([]proc, error) // procTable, when the tree began
	sent      func(pid int, sig syscall.Signal)    // stands in for syscall.Kill in tests; nil: the system's
	// joined, when set, hears of each member in a session of its own: one
	// only the parent link finds, and only while the poll still sees it.
	// It hears once per member, when a reading first finds it in a session
	// of its own: a tool read between its fork and its setsid joins through
	// the child's session, and is told at the next reading. told holds the
	// members it heard of.
	joined func(pid int)
	told   map[int]bool
	// file, when set, is where the tree is saved (treefile.go): at its
	// start, and when a reading adds a member. loaded: the tree was read
	// back from a file; its root is a member, and its session counts only
	// while the root runs.
	file      *treeFile
	loaded    bool
	unchecked bool          // loaded, and its last read of the table failed
	polled    chan struct{} // holds one word when the poll has read the tree since it was last taken; nil: no poll
	stop      chan struct{}
	stopOnce  sync.Once
}

// proc is one process table row. readProcs(minStart) fills sid only for a
// process started at minStart or later (getsid is a call per process on
// macOS); an older one has sid -1, and is never a member anyway.
// ended: it is a zombie, which nobody has reaped yet.
type proc struct {
	pid, ppid, sid int
	start          int64
	ended          bool
}

// procPoll is how often a running child's tree is read again.
const procPoll = 200 * time.Millisecond

// errNoProcTable: this platform's process table cannot be read.
var errNoProcTable = errors.New("run: the process table cannot be read here")

// procTable reads the process table: readProcs, or a stand-in in tests.
var procTable = readProcs

// newProcTree starts tracking the tree of root, a child already started and
// not yet reaped (so it is in the table, as a zombie at worst). joined and
// file may be nil; file is called with root and its start time.
func newProcTree(root int, joined func(pid int), file func(root int, start int64) *treeFile) *procTree {
	t := &procTree{root: root, rootStart: -1, members: map[int]int64{}, polled: make(chan struct{}, 1), stop: make(chan struct{}), read: procTable, joined: joined}
	// No session ids yet: only the child's start time is wanted.
	if ps, err := t.read(math.MaxInt64); err == nil {
		for _, p := range ps {
			if p.pid == root {
				t.rootStart = p.start
			}
		}
	}
	if t.rootStart < 0 {
		// Not readable: the tree stays empty, and signal still reaches the
		// child's own group. The child is running, so it is not marked
		// gone: only exited says that (marked gone here, the child got no
		// signal at all and StopRuns waited on it for good).
		return t
	}
	if file != nil {
		t.file = file(root, t.rootStart)
	}
	t.save()
	go func() {
		tick := time.NewTicker(procPoll)
		defer tick.Stop()
		for {
			select {
			case <-t.stop:
				return
			case <-tick.C:
				t.termNew()
				select {
				case t.polled <- struct{}{}:
				default: // the last one is not taken yet
				}
			}
		}
	}()
	return t
}

// refresh reads the table and updates the members, and says whether it
// could. A tree loaded from a file is unchecked until a read succeeds again:
// it keeps its members, so a later read still finds them, and signals none,
// since no pid of them was checked against its start time.
func (t *procTree) refresh() bool {
	ps, err := t.read(t.rootStart)
	if err != nil {
		t.mu.Lock()
		t.unchecked = t.loaded
		t.mu.Unlock()
		return false
	}
	t.mu.Lock()
	t.unchecked = false
	added := t.update(ps)
	t.mu.Unlock()
	if added {
		t.save()
	}
	return true
}

// update applies one reading of the table, and says whether it added a
// member. Call with mu held.
func (t *procTree) update(ps []proc) (added bool) {
	if t.rootStart < 0 {
		return false
	}
	by := make(map[int]proc, len(ps))
	for _, p := range ps {
		by[p.pid] = p
	}
	for pid, start := range t.members {
		if p, ok := by[pid]; !ok || p.start != start {
			delete(t.members, pid)
			delete(t.told, pid)
		}
	}
	rootAlive := false
	if p, ok := by[t.root]; ok && !t.rootGone && p.start == t.rootStart {
		rootAlive = true
	}
	// The child's session counts while its pid cannot name another process:
	// before it is reaped, or right after when nothing has taken its pid.
	session := !t.rootGone || by[t.root].pid == 0
	if t.loaded {
		// Its root still runs, as a member; once it has gone, its pid may
		// come to name a new session.
		_, session = t.members[t.root]
	}
	self := os.Getpid()
	for changed := true; changed; {
		changed = false
		for _, p := range ps {
			if p.pid == t.root || p.pid == self || p.pid <= 1 || p.start < t.rootStart {
				continue
			}
			if _, ok := t.members[p.pid]; ok {
				continue
			}
			_, parentIn := t.members[p.ppid]
			if (rootAlive && p.ppid == t.root) || parentIn || (session && p.sid == t.root) {
				t.members[p.pid] = p.start
				changed, added = true, true
			}
		}
	}
	t.ended, t.parent = map[int]bool{}, map[int]int{}
	for pid := range t.members {
		t.parent[pid] = by[pid].ppid
		if by[pid].ended {
			t.ended[pid] = true
		}
	}
	if rootAlive && by[t.root].ended {
		t.ended[t.root] = true
	}
	if t.joined != nil {
		for _, p := range ps {
			if _, in := t.members[p.pid]; in && p.sid != t.root && !t.told[p.pid] {
				if t.told == nil {
					t.told = map[int]bool{}
				}
				t.told[p.pid] = true
				t.joined(p.pid)
			}
		}
	}
	return added
}

// exited records that the child was reaped: one last reading, then the
// session no longer counts and polling stops.
func (t *procTree) exited() {
	t.stopOnce.Do(func() { close(t.stop) })
	t.mu.Lock()
	gone := t.rootGone
	t.rootGone = true
	t.mu.Unlock()
	if gone {
		return
	}
	if ps, err := t.read(t.rootStart); err == nil {
		t.mu.Lock()
		// rootGone is set, so the session is used only if nothing took the
		// child's pid in the moment since it was reaped.
		added := t.update(ps)
		t.mu.Unlock()
		if added {
			t.save()
		}
	}
}

// parentsFirst lists the members, each after its parent. A script waits for the
// command it runs: were the command signalled first, the script would see it
// end and could start its next line before its own signal came (a Linux CI run
// of TestShellTurnEndsWhatItStarted, 2026-12-25). Call with mu held.
func (t *procTree) parentsFirst() []int {
	depth := func(pid int) (n int) {
		// The bound ends a loop a reused pid could make.
		for p := t.parent[pid]; n <= len(t.members); p = t.parent[p] {
			if _, in := t.members[p]; !in {
				break
			}
			n++
		}
		return n
	}
	pids := make([]int, 0, len(t.members))
	deep := make(map[int]int, len(t.members))
	for pid := range t.members {
		pids, deep[pid] = append(pids, pid), depth(pid)
	}
	slices.SortFunc(pids, func(a, b int) int { return cmp.Or(deep[a]-deep[b], a-b) })
	return pids
}

// signal reads the tree again and sends sig to the child's own group, while
// the child lives, and to every member and the group each member leads, a
// parent before its children.
func (t *procTree) signal(sig syscall.Signal) {
	t.refresh()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unchecked {
		return
	}
	if !t.rootGone {
		t.send(-t.root, sig)
	}
	if sig == syscall.SIGTERM && t.termed == nil {
		t.termed = map[int]int64{}
	}
	for _, pid := range t.parentsFirst() {
		t.sendMember(pid, sig)
	}
}

// termNew reads the tree again and, once the tree has had its first SIGTERM,
// sends it to each member that joined since, a parent before its children. A
// script that traps its SIGTERM can start another command, which would else
// hear nothing before SIGKILL and could use up the grace period. A member that
// got its SIGTERM gets no second one here.
func (t *procTree) termNew() {
	t.refresh()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.termed == nil || t.unchecked {
		return
	}
	for _, pid := range t.parentsFirst() {
		if start, ok := t.termed[pid]; !ok || start != t.members[pid] {
			t.sendMember(pid, syscall.SIGTERM)
		}
	}
}

// sendMember sends sig to the member pid and to the group it leads, and notes
// a SIGTERM. Call with mu held.
func (t *procTree) sendMember(pid int, sig syscall.Signal) {
	if sig == syscall.SIGTERM {
		t.termed[pid] = t.members[pid]
	}
	t.send(pid, sig)
	// A pid that names a group names the group its process leads; the
	// kernel never gives a live group's id to another process.
	t.send(-pid, sig)
}

// send sends sig to pid, or to the group -pid names.
func (t *procTree) send(pid int, sig syscall.Signal) {
	if t.sent != nil {
		t.sent(pid, sig)
		return
	}
	_ = syscall.Kill(pid, sig)
}

// kill sends SIGKILL as signal does, because due, the end of a grace period,
// has come. tell, when set, hears due and each pid that still runs, before
// the first signal: whatever a process's end brings about comes after. It
// hears nothing when none runs, and the tree is not locked meanwhile, so a
// process started in that moment is signalled and not named.
func (t *procTree) kill(due time.Time, tell func(due time.Time, pids []int)) {
	if tell != nil {
		if pids := t.runningPids(); len(pids) > 0 {
			tell(due, pids)
		}
	}
	t.signal(syscall.SIGKILL)
}

// runningPids reads the tree again and lists what of it runs: the child,
// while it does, then the members in order.
func (t *procTree) runningPids() []int {
	t.refresh()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unchecked {
		return nil
	}
	var pids []int
	for pid := range t.members {
		if !t.ended[pid] {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	if !t.rootGone && !t.ended[t.root] {
		pids = append([]int{t.root}, pids...)
	}
	return pids
}

// has says whether the process with pid that started at start is the child,
// not reaped yet, or a member, as of the last reading. A member's pid may name
// another process by now; the child's cannot before it is reaped.
func (t *procTree) has(pid int, start int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	s, in := t.members[pid]
	return (in && s == start) || (pid == t.root && !t.rootGone)
}

// left is how many members are still running. One that ended and was not
// reaped does not count: where pid 1 reaps nothing it stays for good, and no
// signal changes that.
func (t *procTree) left() int {
	t.refresh()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.unchecked {
		return 0 // nothing to signal until a read checks them again
	}
	n := 0
	for pid := range t.members {
		if !t.ended[pid] {
			n++
		}
	}
	return n
}

// graceEnds is the instant a grace period that starts now ends, on the real
// clock. What ends a turn or a command is handed that instant, never the
// length: a length handed on after some of it has passed is a longer grace.
func graceEnds(grace time.Duration) time.Time { return time.Now().Add(grace) }

// end is endBy with a grace period that starts now.
func (t *procTree) end(grace time.Duration) { t.endBy(graceEnds(grace), nil) }

// endBy stops what is left of the tree after the child exited: SIGTERM, then
// SIGKILL at killAt for whatever still runs (kill, which tells tell). It
// returns once none of it runs. SIGKILL ends a process a moment after it is
// sent, and a member may have started another just before, so it is sent
// again until a reading finds none running, for proctag.KillWait at most:
// what is left then is stuck in the kernel. Before, it returned as soon as
// it had sent SIGKILL, and a child that ignores SIGTERM still ran when
// RunCommand returned, 66 times in 69 (macOS 13, 2026-12-23).
func (t *procTree) endBy(killAt time.Time, tell func(due time.Time, pids []int)) {
	t.signal(syscall.SIGTERM) // also to the group of a member that has ended
	t.gone(killAt, tell)
}

// gone is endBy after its first signal. Until killAt, what joins the tree gets
// its SIGTERM too (termNew).
func (t *procTree) gone(killAt time.Time, tell func(due time.Time, pids []int)) {
	var giveUp time.Time
	for ; t.left() > 0; time.Sleep(50 * time.Millisecond) {
		now := time.Now()
		switch {
		case now.Before(killAt):
			t.termNew()
		case giveUp.IsZero():
			t.kill(killAt, tell)
			giveUp = now.Add(proctag.KillWait)
		case now.Before(giveUp):
			t.signal(syscall.SIGKILL)
		default:
			return
		}
	}
}

// stoppedBySignal says a child's exit code is one a signal gives: 128 plus
// the signal, as ExitCode and a shell report it, and as codex exits on
// SIGTERM (143).
func stoppedBySignal(code int) bool { return code > 128 && code < 128+32 }

// parseStat reads one /proc/<pid>/stat line (proc(5)): the command sits in
// parentheses and may hold spaces or ')', so fields are counted after the
// last ')'. It returns the row without its pid: ppid, session, starttime
// (clock ticks after boot), and whether it has ended (proctag.StatEnded).
func parseStat(line string) (p proc, ok bool) {
	i := strings.LastIndexByte(line, ')')
	if i < 0 {
		return proc{}, false
	}
	f := strings.Fields(line[i+1:])
	// f[0] is state (field 3); ppid is field 4, session 6, num_threads 20,
	// starttime 22.
	if len(f) < 20 {
		return proc{}, false
	}
	var err1, err2, err3 error
	p.ppid, err1 = strconv.Atoi(f[1])
	p.sid, err2 = strconv.Atoi(f[3])
	p.start, err3 = strconv.ParseInt(f[19], 10, 64)
	p.ended = proctag.StatEnded(f[0], f[17])
	return p, err1 == nil && err2 == nil && err3 == nil
}
