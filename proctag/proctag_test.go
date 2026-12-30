package proctag

import (
	"fmt"
	"slices"
	"syscall"
	"testing"
	"time"
)

func TestEnvAndFrom(t *testing.T) {
	if got := Env("t_1", "ws_1"); !slices.Equal(got, []string{"AGENTBUS_TURN=t_1", "AGENTBUS_WORKSPACE=ws_1"}) {
		t.Fatalf("Env = %q", got)
	}
	if got := Env("c_1", ""); !slices.Equal(got, []string{"AGENTBUS_TURN=c_1"}) {
		t.Fatalf("Env with no workspace = %q", got)
	}
	env := []string{"PATH=/bin", "AGENTBUS_TURN=t_1", "AGENTBUS_TURNX=no", "AGENTBUS_WORKSPACE=ws_1", "HOME=/h"}
	if got := From(env); !slices.Equal(got, []string{"AGENTBUS_TURN=t_1", "AGENTBUS_WORKSPACE=ws_1"}) {
		t.Fatalf("From = %q", got)
	}
	if turn, ws := tagOf(env); turn != "t_1" || ws != "ws_1" {
		t.Fatalf("tagOf = %q %q", turn, ws)
	}
}

// stopScript stands in for the processes, the signals and the clock of Stop:
// each read of the processes returns the next of reads (the last one again
// once they run out) and moves the clock by step. sent records each signal.
type stopScript struct {
	reads [][]Proc
	n     int
	step  time.Duration
	clock time.Time
	sent  []string
}

// use puts s in place of the real hooks for the rest of t, and puts the
// real ones back through t.Cleanup. Call it before any other stand-in: a
// stand-in set before it would be what its cleanup puts back.
func (s *stopScript) use(t *testing.T) {
	t.Helper()
	l, k, n, p := lister, kill, now, pause
	t.Cleanup(func() { lister, kill, now, pause = l, k, n, p })
	s.clock = time.Unix(1000, 0)
	lister = s.read
	kill = func(pid int, _ int64, sig syscall.Signal) error {
		s.sent = append(s.sent, fmt.Sprintf("%d %s", pid, map[syscall.Signal]string{syscall.SIGTERM: "TERM", syscall.SIGKILL: "KILL"}[sig]))
		return nil
	}
	now = func() time.Time { return s.clock }
	pause = func(time.Duration) {}
}

// read is the next of s.reads, the last one again once they run out, and
// moves the clock by s.step.
func (s *stopScript) read() ([]Proc, error) {
	r := s.reads[min(s.n, len(s.reads)-1)]
	s.n++
	s.clock = s.clock.Add(s.step)
	return r, nil
}

// Stop signals only what match picks, and nothing when the processes
// cannot be read.
func TestStopPicksAndReadsAgain(t *testing.T) {
	s := &stopScript{reads: [][]Proc{
		{{PID: 10, Start: 1, Turn: "t_a"}, {PID: 11, Start: 2, Turn: "t_b"}},
		// The picked process is gone and another took a pid: nothing is
		// left to wait for or kill.
		{{PID: 11, Start: 9, Turn: "t_b"}},
	}, step: time.Millisecond}
	s.use(t)
	lister = func() ([]Proc, error) { return nil, ErrUnsupported }
	if st := Stop(func(Proc) bool { return true }, time.Millisecond); st != (Stopped{}) || len(s.sent) != 0 {
		t.Fatalf("Stop with no list: %+v, sent %q", st, s.sent)
	}
	lister = s.read
	if st := Stop(func(p Proc) bool { return p.Turn == "t_a" }, time.Hour); st != (Stopped{Signalled: 1}) {
		t.Fatalf("Stop: %+v, want 1 signalled, none left", st)
	}
	if !slices.Equal(s.sent, []string{"10 TERM"}) || s.n != 2 {
		t.Fatalf("Stop sent %q in %d reads, want 10 TERM in 2: once to pick, once to see it gone", s.sent, s.n)
	}
}

// A process that appears while Stop stops (one a process started on its
// SIGTERM) gets SIGTERM too, and Stop returns only once none is found.
// Found by Codex's review of the runner's probe stop, t_6933e9a29a7e9be7:
// the stop signalled only what its first read found.
func TestStopSignalsWhatAppearsWhileItStops(t *testing.T) {
	s := &stopScript{reads: [][]Proc{
		{{PID: 10, Start: 1, Turn: "t_a"}},
		{{PID: 10, Start: 1, Turn: "t_a"}, {PID: 20, Start: 2, Turn: "t_a"}},
		{{PID: 20, Start: 2, Turn: "t_a"}, {PID: 30, Start: 3, Turn: "t_a"}},
		// 20 is gone and 30's pid went to a new process of the same turn.
		{{PID: 30, Start: 4, Turn: "t_a"}},
		{},
	}, step: time.Millisecond}
	s.use(t)
	if st := Stop(func(p Proc) bool { return p.Turn == "t_a" }, time.Hour); st != (Stopped{Signalled: 4}) {
		t.Fatalf("Stop: %+v, want 4 signalled, none left", st)
	}
	if want := []string{"10 TERM", "20 TERM", "30 TERM", "30 TERM"}; !slices.Equal(s.sent, want) {
		t.Fatalf("Stop sent %q, want %q", s.sent, want)
	}
}

// After grace Stop sends SIGKILL every read to all it still finds, newcomers
// too, and after KillWait it gives up and says how many are left.
func TestStopKillsThenSaysWhatIsLeft(t *testing.T) {
	stuck := Proc{PID: 10, Start: 1, Turn: "t_a"}
	s := &stopScript{reads: [][]Proc{
		{stuck},
		{stuck},
		{stuck, {PID: 20, Start: 2, Turn: "t_a"}},
		{stuck},
	}, step: 600 * time.Millisecond}
	s.use(t)
	// Reads at 0.6s (TERM), 1.2s (past grace: KILL), 1.8s (KILL both, the
	// newcomer with no TERM first), 2.4s (past grace and KillWait: give up).
	if st := Stop(func(p Proc) bool { return p.Turn == "t_a" }, time.Second); st != (Stopped{Signalled: 2, Left: 1}) {
		t.Fatalf("Stop: %+v, want 2 signalled, 1 left", st)
	}
	if want := []string{"10 TERM", "10 KILL", "10 KILL", "20 KILL"}; !slices.Equal(sorted(s.sent, 2, 4), want) {
		t.Fatalf("Stop sent %q, want %q", s.sent, want)
	}
}

// sorted is ss with ss[i:j] sorted: one read's signals go in map order.
func sorted(ss []string, i, j int) []string {
	out := slices.Clone(ss)
	if j <= len(out) {
		slices.Sort(out[i:j])
	}
	return out
}

// noPID is above every pid limit (macOS 99998, Linux 4194304), so no
// process has it.
const noPID = 1 << 30

// A runner inside a turn passes that turn on, after whatever it was within,
// and a process of the inner turn belongs to every outer one.
func TestNestedAndOf(t *testing.T) {
	if got := Nested([]string{"PATH=/bin"}); got != nil {
		t.Fatalf("Nested with no tag = %q, want none", got)
	}
	if got := Nested([]string{"AGENTBUS_TURN=t_b", "AGENTBUS_WITHIN=t_a"}); !slices.Equal(got, []string{"AGENTBUS_WITHIN=t_a,t_b"}) {
		t.Fatalf("Nested = %q", got)
	}
	env := []string{"AGENTBUS_TURN=t_c", "AGENTBUS_WITHIN=t_a,t_b"}
	if got := From(env); !slices.Equal(got, env) {
		t.Fatalf("From = %q, want the Within entry too", got)
	}
	p := Proc{Turn: "t_c", Within: withinOf(env)}
	for _, turn := range []string{"t_a", "t_b", "t_c"} {
		if !p.Of(turn) {
			t.Errorf("a process of t_c within t_a,t_b is not %s's", turn)
		}
	}
	if p.Of("t_d") || p.Of("") {
		t.Error("a process is taken for a turn it is not in")
	}
}

// Through makes List read the processes with its reader, in place of the
// kernel: a runner in a user namespace reads them through its parent. List
// still leaves out its own process and pid 1, and passes the reader's error
// on; Through(nil) puts the kernel's read back.
func TestListReadsThrough(t *testing.T) {
	t.Cleanup(func() { Through(nil) })
	self := syscall.Getpid()
	Through(func() ([]Proc, error) {
		return []Proc{{PID: 1, Turn: "t_1"}, {PID: self, Turn: "t_1"}, {PID: self + 100000, Start: 7, Turn: "t_2"}}, nil
	})
	ps, err := List()
	if err != nil || len(ps) != 1 || ps[0].PID != self+100000 || ps[0].Start != 7 || ps[0].Turn != "t_2" {
		t.Fatalf("List through = %+v, %v; want the one other process", ps, err)
	}
	unread := fmt.Errorf("unread")
	Through(func() ([]Proc, error) { return nil, unread })
	if _, err := List(); err != unread {
		t.Fatalf("List through a reader that failed: %v, want its error", err)
	}
	Through(nil)
	if through.Load() != nil {
		t.Fatal("Through(nil) left a reader")
	}
}

// Signal hands on the process as it was read, its start time too, and says
// when the signal did not go out.
func TestProcSignal(t *testing.T) {
	was := kill
	t.Cleanup(func() { kill = was })
	var sent []string
	kill = func(pid int, start int64, sig syscall.Signal) error {
		sent = append(sent, fmt.Sprintf("%d %d %d", pid, start, int(sig)))
		return errGone
	}
	if err := (Proc{PID: 10, Start: 7}).Signal(syscall.SIGTERM); err != errGone {
		t.Errorf("Signal to a process that has gone: %v, want errGone", err)
	}
	if want := []string{fmt.Sprintf("10 7 %d", int(syscall.SIGTERM))}; !slices.Equal(sent, want) {
		t.Errorf("Signal sent %q, want %q", sent, want)
	}
}

// A process Stop found is waited for until it has ended, though its tag can
// no longer be read, and one that took its pid since is never taken for it.
func TestStopWaitsForWhatNoLongerShowsItsTag(t *testing.T) {
	s := &stopScript{reads: [][]Proc{{{PID: 10, Start: 1, Turn: "t_a"}}, {}, {}, {}}, step: 600 * time.Millisecond}
	s.use(t)
	r := runs
	t.Cleanup(func() { runs = r })
	var asked []int64
	runs = func(p Proc) bool { asked = append(asked, p.Start); return len(asked) < 3 }
	if st := Stop(func(p Proc) bool { return p.Turn == "t_a" }, time.Second); st != (Stopped{Signalled: 1}) {
		t.Fatalf("Stop: %+v, want 1 signalled, none left", st)
	}
	if want := []string{"10 TERM", "10 KILL", "10 KILL"}; !slices.Equal(s.sent, want) || !slices.Equal(asked, []int64{1, 1, 1}) {
		t.Fatalf("Stop sent %q and asked for starts %v, want %q and 1 three times", s.sent, asked, want)
	}
	seen := Seen{10: {PID: 10, Start: 1}}
	if got := seen.With([]Proc{{PID: 10, Start: 2}}); len(got) != 1 || got[0].Start != 2 {
		t.Fatalf("a pid taken since reads %+v", got)
	}
}

// Stop signals what started first before what started later, so a script comes
// before the command it runs, on SIGTERM and on SIGKILL, whatever their pids.
func TestStopSignalsAParentFirst(t *testing.T) {
	ps := []Proc{{PID: 10, Start: 5, Turn: "t_a"}, {PID: 11, Start: 3, Turn: "t_a"}, {PID: 12, Start: 4, Turn: "t_a"}, {PID: 9, Start: 5, Turn: "t_a"}}
	s := &stopScript{reads: [][]Proc{ps, ps, {}}, step: 600 * time.Millisecond}
	s.use(t)
	Stop(func(Proc) bool { return true }, time.Second)
	if want := []string{"11 TERM", "12 TERM", "9 TERM", "10 TERM", "11 KILL", "12 KILL", "9 KILL", "10 KILL"}; !slices.Equal(s.sent, want) {
		t.Fatalf("Stop sent %q, want %q", s.sent, want)
	}
}
