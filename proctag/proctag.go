// Package proctag marks the processes of a turn and finds them again. The
// runner sets two variables in the environment of every turn and every
// command it runs: Turn, the turn's id (a command's c_ id), and Workspace,
// the workspace's id. A process keeps its environment across fork, exec,
// setsid and the loss of its parent, so a process that left its turn's
// process tree still carries them. List reads them back from the kernel,
// for processes of this user only: sysctl KERN_PROCARGS2 on macOS (what
// ps -E reads), /proc/<pid>/environ on Linux. GitHub Actions' runner does
// the same with RUNNER_TRACKING_ID (actions/runner, JobExtension.cs).
//
// A turn can start AgentBus itself, such as a scratch agentbus up a builder
// tests with. That runner's own turns and commands carry its turns' tags, and
// a third variable, Within, names the turns it runs inside: the tag of the
// runner's own environment, and whatever that was within. So the outer
// turn's end stops them too, after the inner runner that would have stopped
// them is gone.
//
// A process that clears or replaces its own environment is not found here;
// the runner's process tree (run/proctree.go) still catches most of those.
// The environment read is the one the process was started with: a variable
// it sets or unsets later is not seen, on either system.
//
// On Linux, a process in a user namespace cannot read the environment of a
// process in any other user namespace but those below its own: the kernel
// answers EPERM (commoncap's ptrace access check wants the caller in the
// target's namespace, or holding CAP_SYS_PTRACE there), though /proc/<pid>/stat
// and a signal still work (measured 2026-12-23, Linux 5.15). A runner runs in
// a namespace of its own, made again at each start, so a restarted runner
// could read no tag its earlier namespace left, nor any of its parent's. Its
// parent, outside, owns every namespace it made and reads them all; Through
// makes List read there. What the parent cannot read either (a process of a
// namespace not below the parent's own) is not found.
//
// It imports nothing of the module, so every package may use it.
package proctag

import (
	"cmp"
	"errors"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// The two variables. The runner strips every AGENTBUS_ variable it inherited
// before it sets them, so a turn carries its own, never its runner's. Within
// carries its runner's, when the runner runs inside a turn (Nested).
const (
	Turn      = "AGENTBUS_TURN"
	Workspace = "AGENTBUS_WORKSPACE"
	Within    = "AGENTBUS_WITHIN"
)

// Proc is one tagged process.
type Proc struct {
	PID int
	// Start is when it started, in the system's own unit. It is only
	// compared with another reading of the same pid, so a reused pid is not
	// taken for the process that had it.
	Start           int64
	Turn, Workspace string
	// Within is the turns its turn runs inside, outermost first: the turn of
	// the AgentBus that started its turn, when that ran inside a turn too.
	Within []string
	// Args is the command line it runs (argv), read with its tag: on macOS
	// from the same read, on Linux between two reads of its start time
	// that agree.
	Args []string
	// Started is when it started, on this machine's clock.
	Started time.Time
}

// errGone: the pid no longer names the process read with it. Fixed wording.
var errGone = errors.New("proctag: the process ended")

// ErrUnsupported: this system's processes cannot be read.
var ErrUnsupported = errors.New("proctag: processes cannot be read on this system")

// Env is the two variables as environment entries, for a turn or command of
// turn in workspace. An empty value is left out.
func Env(turn, workspace string) []string {
	var out []string
	if turn != "" {
		out = append(out, Turn+"="+turn)
	}
	if workspace != "" {
		out = append(out, Workspace+"="+workspace)
	}
	return out
}

// From is the tag entries env carries. A helper that builds a clean
// environment for a child adds them, so the child stays in its turn.
func From(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, Turn+"=") || strings.HasPrefix(kv, Workspace+"=") || strings.HasPrefix(kv, Within+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// Nested is the Within entry for a turn or command a runner starts whose own
// environment is runner: the turns the runner itself runs inside, its own
// Within and then its own Turn. None when the runner carries no tag.
func Nested(runner []string) []string {
	turn, _ := tagOf(runner)
	within := withinOf(runner)
	if turn != "" {
		within = append(within, turn)
	}
	if len(within) == 0 {
		return nil
	}
	return []string{Within + "=" + strings.Join(within, ",")}
}

// Of says whether p belongs to turn: its own tag, or a turn it runs inside.
func (p Proc) Of(turn string) bool {
	return turn != "" && (p.Turn == turn || slices.Contains(p.Within, turn))
}

// withinOf reads Within out of an environment.
func withinOf(env []string) []string {
	var out []string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, Within+"="); ok {
			out = out[:0]
			for _, t := range strings.Split(v, ",") {
				if t != "" {
					out = append(out, t)
				}
			}
		}
	}
	return out
}

// List is every running process of this user that carries a tag, but the
// caller itself. A process that cannot be read (it ended since the listing,
// or it is not this user's) is left out.
func List() ([]Proc, error) {
	read := list
	if f := through.Load(); f != nil {
		read = *f
	}
	ps, err := read()
	if err != nil {
		return nil, err
	}
	self := os.Getpid()
	out := ps[:0]
	for _, p := range ps {
		if p.PID != self && p.PID > 1 {
			out = append(out, p)
		}
	}
	return out, nil
}

// through, when set, reads the processes in list's place (Through).
var through atomic.Pointer[func() ([]Proc, error)]

// Through makes List read the processes with read, in place of this
// process's own read of the kernel: a runner in a user namespace reads them
// through its parent outside it. read answers every tagged process it can
// read, its own caller's process left out, or an error when it cannot read
// them at all; List leaves out this process itself. Call it before anything
// lists. Through(nil) makes List read the kernel itself again.
func Through(read func() ([]Proc, error)) {
	if read == nil {
		through.Store(nil)
		return
	}
	through.Store(&read)
}

// tagOf reads the two variables out of an environment.
func tagOf(env []string) (turn, workspace string) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, Turn+"="); ok {
			turn = v
		} else if v, ok := strings.CutPrefix(kv, Workspace+"="); ok {
			workspace = v
		}
	}
	return turn, workspace
}

// poll is how often Stop reads the processes again while it waits.
const poll = 50 * time.Millisecond

// KillWait is how long Stop goes on sending SIGKILL, after its grace, to
// what still carries the tag, before it gives up and says how many are left.
// A process that SIGKILL does not end at once is stuck in the kernel (such
// as on a hung network disk); nothing a program can do ends it sooner.
const KillWait = time.Second

// StopTakes is the longest Stop can take with grace, but for the time its
// reads of the processes take.
func StopTakes(grace time.Duration) time.Duration { return grace + KillWait + poll }

// lister is List, kill is signalAt, and now and pause are time.Now and
// time.Sleep, or stand-ins in tests.
var (
	lister = List
	kill   = signalAt
	now    = time.Now
	pause  = time.Sleep
)

// Seen holds the processes a stop found, by pid, until each has ended. A
// listing alone does not say so: as a process exits, the kernel drops its
// memory, and the tag with it, before its files and folder and before it
// counts as ended (seen on Linux 5.15, 2026-12-23, about one read in four taken
// as a process exits).
type Seen map[int]Proc

// With is found and every process an earlier call was given that still runs,
// by its pid and start time.
func (s Seen) With(found []Proc) []Proc {
	listed := map[int]bool{}
	for _, p := range found {
		listed[p.PID] = true
	}
	for pid, p := range s {
		switch {
		case listed[pid]:
		case runs(p):
			found = append(found, p)
		default:
			delete(s, pid)
		}
	}
	for _, p := range found {
		s[p.PID] = p
	}
	return found
}

// runs says whether p has not ended yet: signal 0 is sent to no one, and
// signalAt answers it only for the process that was read.
var runs = func(p Proc) bool { return signalAt(p.PID, p.Start, 0) == nil }

// Stopped is what Stop did: how many processes it signalled, and how many it
// found still running when it gave up, at grace and KillWait. Left is 0
// when nothing match picks runs any more.
type Stopped struct {
	Signalled, Left int
}

// Stop stops every tagged process match picks, also one that appears while
// it stops (one a process started on its SIGTERM): it reads the processes
// again every poll, and sends SIGTERM to each it has not signalled yet. Once
// grace has passed it sends SIGKILL to every one it still finds, every
// poll. It returns once a read finds none and what it found before has ended
// (Seen), or when KillWait has passed
// after grace with some still found: those are Left, and the caller says so.
// A process is signalled by the pid and start time of the read that found
// it, so a process that took a pid since an earlier read is signalled as
// itself, by its own tag, never as the one before it. The start time is read
// again right before each signal (signalAt), and on Linux the signal goes
// through a pidfd opened before that read, so a process that took the pid
// since the read that found it is never signalled. When processes cannot
// be read it stops nothing; a read that fails later ends the stop, with
// what the read before found as Left.
func Stop(match func(Proc) bool, grace time.Duration) Stopped {
	seen := Seen{}
	picked := func() ([]Proc, bool) {
		ps, err := lister()
		if err != nil {
			return nil, false
		}
		var matched []Proc
		for _, p := range ps {
			if match(p) {
				matched = append(matched, p)
			}
		}
		matched = seen.With(matched)
		ParentsFirst(matched)
		return matched, true
	}
	var out Stopped
	termed := map[int]int64{}
	killFrom := now().Add(grace)
	giveUp := killFrom.Add(KillWait)
	for {
		found, ok := picked()
		if !ok {
			return out
		}
		out.Left = len(found)
		if len(found) == 0 {
			return out
		}
		t := now()
		if out.Signalled > 0 && !t.Before(giveUp) {
			return out
		}
		for _, p := range found {
			pid, start := p.PID, p.Start
			if s, ok := termed[pid]; !ok || s != start {
				termed[pid] = start
				out.Signalled++
				if t.Before(killFrom) {
					_ = kill(pid, start, syscall.SIGTERM)
					continue
				}
			}
			if !t.Before(killFrom) {
				_ = kill(pid, start, syscall.SIGKILL)
			}
		}
		pause(poll)
	}
}

// ParentsFirst sorts ps by when each started, so a parent comes before its
// children: a script whose command is signalled before it could go on to its
// next line. Two that started within one unit of the clock (10 ms on Linux) go
// by pid, which is the wrong order only when the pids began again between them.
func ParentsFirst(ps []Proc) {
	slices.SortFunc(ps, func(a, b Proc) int { return cmp.Or(cmp.Compare(a.Start, b.Start), a.PID-b.PID) })
}

// Signal sends sig to p only while its pid still names the process that was
// read, as Stop does (signalAt).
func (p Proc) Signal(sig syscall.Signal) error { return kill(p.PID, p.Start, sig) }

// StatEnded says a process has ended, from two fields of its Linux
// /proc/<pid>/stat line (proc(5)): state, field 3, and threads, field 20. It
// has when it is on its way out (X), or a zombie (Z) with no other thread. The
// state is the main thread's: one that exited before the others reads Z while
// they run on. threads counts those, and for a moment also ones that have
// exited and are not released yet; it is 0 once the kernel let the process go.
func StatEnded(state, threads string) bool {
	return state == "X" || state == "x" || state == "Z" && (threads == "0" || threads == "1")
}
