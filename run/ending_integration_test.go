//go:build integration && (darwin || linux)

package run

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/proctest"
	"github.com/staysup/agentbus/testwait"
)

// strayEnv makes this test binary a stray: it says it is ready in the file
// named, with ".ready" added, and on SIGTERM writes the file and exits. With
// strayIgnores set it ignores SIGTERM. A Go binary, since macOS leaves the
// environment of its own programs, such as /bin/sh, out of what proctag reads.
const (
	strayEnv     = "RUN_TEST_STRAY"
	strayIgnores = "RUN_TEST_STRAY_IGNORES"
	strayRuns    = "RUN_TEST_STRAY_RUNS" // on SIGTERM it runs a command and waits for it, as a script's trap does
)

func TestMain(m *testing.M) {
	if file := os.Getenv(strayEnv); file != "" {
		c := make(chan os.Signal, 1)
		if os.Getenv(strayIgnores) != "" {
			signal.Ignore(syscall.SIGTERM)
			signal.Notify(c, syscall.SIGUSR2) // never sent: c waits for good
		} else {
			signal.Notify(c, syscall.SIGTERM)
		}
		if os.WriteFile(file+".ready", nil, 0o600) != nil {
			os.Exit(1)
		}
		<-c
		if os.Getenv(strayRuns) != "" {
			_ = exec.Command("sleep", "100000").Run()
		}
		if os.WriteFile(file, nil, 0o600) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// stray starts a process that carries turn's tag and is in no tree. told is
// the file it writes when it gets SIGTERM.
func stray(t *testing.T, turn string, ignores bool) (pid int, told string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	told = filepath.Join(t.TempDir(), "told")
	cmd := exec.Command(exe, "stray")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "AGENTBUS_") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(append(cmd.Env, strayEnv+"="+told), proctag.Env(turn, "")...)
	if ignores {
		cmd.Env = append(cmd.Env, strayIgnores+"=1")
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reaped := make(chan struct{})
	go func() { _ = cmd.Wait(); close(reaped) }()
	t.Cleanup(func() { _ = cmd.Process.Kill(); <-reaped })
	testwait.Until(t, "the stray to be ready", func() bool { return exists(told + ".ready") })
	return cmd.Process.Pid, told
}

func exists(path string) bool { _, err := os.Stat(path); return err == nil }

// endLog holds the lines an end logs.
type endLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *endLog) logf(f string, a ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.b, f+"\n", a...)
}

func (l *endLog) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// noTree is the tree of a child that has gone and left nothing.
func noTree() *procTree {
	return &procTree{root: 1 << 30, rootStart: 1, rootGone: true, members: map[int]int64{}, stop: make(chan struct{}),
		read: func(int64) ([]proc, error) { return nil, nil }}
}

func testTurn() string { return fmt.Sprintf("t_%016x", time.Now().UnixNano()) }

// A process only the tag finds gets SIGTERM when the end begins, while the
// child still runs and long before the deadline: here an hour. It says so
// itself, in a file: the log line comes before the signal and proves none.
func TestEndTellsWhatOnlyItsTagFinds(t *testing.T) {
	turn := testTurn()
	pid, told := stray(t, turn, false)
	var log endLog
	exited := make(chan struct{})
	d := newEnding(noTree(), turn, "turn="+turn, time.Hour, log.logf, exited)
	d.begin(endStop)
	testwait.Until(t, "the stray to get SIGTERM", func() bool { return exists(told) })
	close(exited)
	d.finish()
	if proctest.Alive(pid) {
		t.Errorf("the stray (pid %d) outlived the end", pid)
	}
	if s := log.String(); strings.Contains(s, "run.kill") {
		t.Errorf("a SIGKILL was logged, and the stray obeyed SIGTERM:\n%s", s)
	}
}

// What the tag sweep sends SIGKILL to is named on a run.kill line, with the
// end's one deadline.
func TestTagSweepNamesWhatGetsSIGKILL(t *testing.T) {
	turn := testTurn()
	pid, _ := stray(t, turn, true)
	var log endLog
	exited := make(chan struct{})
	close(exited)
	newEnding(noTree(), turn, "turn="+turn, 50*time.Millisecond, log.logf, exited).finish()
	if proctest.Alive(pid) {
		t.Errorf("the stray (pid %d) outlived the end", pid)
	}
	s := log.String()
	term := regexp.MustCompile(`run\.term turn=` + turn + ` kill_at=(\S+) pids=` + strconv.Itoa(pid) + `\n`).FindStringSubmatch(s)
	kill := regexp.MustCompile(`run\.kill turn=`+turn+` due=(\S+) pids=`+strconv.Itoa(pid)+`\n`).FindAllStringSubmatch(s, -1)
	if term == nil || len(kill) != 1 || kill[0][1] != term[1] {
		t.Errorf("want one run.kill line that names pid %d, due at its run.term line's kill_at:\n%s", pid, s)
	}
}

// An end returns when the processes cannot be listed, and its log says that
// one may still run, never that none is left. A listing that never answers is
// waited for until the end's one limit, which here passes when the test says
// so: begin's listing and finish's all give up at it. One that fails at once
// is tried a few times, and needs no limit.
func TestEndSaysWhenNothingCouldBeListed(t *testing.T) {
	for _, tc := range []struct {
		name    string
		answers bool // with an error, at once
	}{{"no answer", false}, {"an error", true}} {
		t.Run(tc.name, func(t *testing.T) {
			asked, never := make(chan struct{}, 1), make(chan struct{})
			proctag.Through(func() ([]proctag.Proc, error) {
				select {
				case asked <- struct{}{}:
				default:
				}
				if !tc.answers {
					<-never
				}
				return nil, errors.New("unread")
			})
			t.Cleanup(func() { proctag.Through(nil) })
			t.Cleanup(func() { close(never) })
			var log endLog
			exited := make(chan struct{})
			close(exited)
			turn := testTurn()
			d := newEnding(noTree(), turn, "turn="+turn, 0, log.logf, exited)
			limit := make(chan time.Time)
			var limits atomic.Int32
			d.after = func(time.Duration) <-chan time.Time { limits.Add(1); return limit }
			d.begin(endStop)
			finished := make(chan struct{})
			go func() { d.finish(); close(finished) }()
			testwait.Recv(t, "a listing to be asked for", asked)
			if !tc.answers {
				limit <- time.Time{}
			}
			testwait.Recv(t, "the end to return with no listing", finished)
			if n := limits.Load(); n != 1 {
				t.Errorf("the end's listings had %d limits, want 1", n)
			}
			s := log.String()
			stop := regexp.MustCompile(`run\.stop turn=` + turn + ` kill_at=(\S+)\n`).FindStringSubmatch(s)
			unswept := regexp.MustCompile(`run\.unswept turn=`+turn+` due=(\S+): `).FindAllStringSubmatch(s, -1)
			if stop == nil || len(unswept) != 1 || unswept[0][1] != stop[1] {
				t.Errorf("want one run.unswept line, due at the run.stop line's kill_at:\n%s", s)
			}
			if strings.Contains(s, "run.sweep") {
				t.Errorf("the end says how many are left, and could not list them:\n%s", s)
			}
		})
	}
}

// A listing that fails is made again, so a failure that passes leaves nothing
// running: here the first two fail.
func TestEndListsAgainAfterAFailure(t *testing.T) {
	turn := testTurn()
	pid, _ := stray(t, turn, true)
	var self []proctag.Proc
	testwait.Until(t, "the stray to read as tagged", func() bool {
		ps, _ := proctag.List()
		self = slices.DeleteFunc(ps, func(p proctag.Proc) bool { return p.PID != pid })
		return len(self) == 1
	})
	var asks atomic.Int32
	proctag.Through(func() ([]proctag.Proc, error) {
		if asks.Add(1) <= 2 {
			return nil, errors.New("unread")
		}
		if !proctest.Alive(pid) {
			return nil, nil
		}
		return slices.Clone(self), nil
	})
	t.Cleanup(func() { proctag.Through(nil) })
	var log endLog
	exited := make(chan struct{})
	close(exited)
	newEnding(noTree(), turn, "turn="+turn, 0, log.logf, exited).finish()
	s := log.String()
	if proctest.Alive(pid) {
		t.Errorf("the stray (pid %d) outlived an end whose later listings answered:\n%s", pid, s)
	}
	if !strings.Contains(s, "run.sweep") || strings.Contains(s, "run.unswept") {
		t.Errorf("want a run.sweep line and no run.unswept line:\n%s", s)
	}
}

// The tree gets SIGKILL at the deadline while a listing of the tagged
// processes does not answer, both when the end begins and when it finishes.
// The listing here answers only once the process has gone, so an end that
// waits on it never comes to the SIGKILL.
func TestDeadlineWaitsOnNoListing(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"begin", "trap '' TERM; echo $$ > pid.tmp; mv pid.tmp pid; while :; do sleep 0.05; done"},
		{"finish", "mkfifo ready; (trap '' TERM; echo > ready; exec sleep 100000) & read x < ready; echo $! > pid.tmp; mv pid.tmp pid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			answer := make(chan struct{})
			release := sync.OnceFunc(func() { close(answer) })
			proctag.Through(func() ([]proctag.Proc, error) { <-answer; return nil, errors.New("unread") })
			t.Cleanup(func() { proctag.Through(nil) })
			t.Cleanup(release)
			dir := t.TempDir()
			cmd := exec.Command("/bin/sh", "-c", tc.script)
			cmd.Dir, cmd.SysProcAttr = dir, &syscall.SysProcAttr{Setsid: true}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			tree := newProcTree(cmd.Process.Pid, nil, nil)
			exited := make(chan struct{})
			go func() { _ = cmd.Wait(); close(exited) }()
			pid := 0
			testwait.Until(t, "the process that ignores SIGTERM", func() bool {
				b, _ := os.ReadFile(filepath.Join(dir, "pid"))
				pid, _ = strconv.Atoi(strings.TrimSpace(string(b)))
				return pid > 0
			})
			t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
			var log endLog
			turn := testTurn()
			d := newEnding(tree, turn, "turn="+turn, 50*time.Millisecond, log.logf, exited)
			if tc.name == "begin" {
				d.begin(endStop)
			}
			finished := make(chan struct{})
			go func() { <-exited; d.finish(); close(finished) }()
			testwait.Until(t, "the process to get SIGKILL with no listing answered", func() bool { return !proctest.Alive(pid) })
			release()
			testwait.Recv(t, "the end to finish", finished)
			if s := log.String(); !regexp.MustCompile(`run\.kill .* pids=(\d+,)*` + strconv.Itoa(pid) + `[,\n]`).MatchString(s) {
				t.Errorf("no run.kill line names pid %d:\n%s", pid, s)
			}
		})
	}
}

// A process the tag found is waited for until it has ended, though a later
// listing does not show it: on Linux an exiting process loses its tag before
// its files and folder. Here it is listed once and ignores SIGTERM, so an end
// that took the empty listing's word would leave it running.
func TestEndWaitsForWhatNoLongerShowsItsTag(t *testing.T) {
	turn := testTurn()
	pid, _ := stray(t, turn, true)
	ps, err := proctag.List()
	if err != nil {
		t.Fatal(err)
	}
	ps = slices.DeleteFunc(ps, func(p proctag.Proc) bool { return p.PID != pid })
	if len(ps) != 1 {
		t.Fatalf("the stray is listed %d times", len(ps))
	}
	var once atomic.Bool
	proctag.Through(func() ([]proctag.Proc, error) {
		if once.Swap(true) {
			return nil, nil
		}
		return slices.Clone(ps), nil
	})
	t.Cleanup(func() { proctag.Through(nil) })
	var log endLog
	exited := make(chan struct{})
	close(exited)
	newEnding(noTree(), turn, "turn="+turn, 50*time.Millisecond, log.logf, exited).finish()
	if proctest.Alive(pid) {
		t.Errorf("the stray (pid %d) outlived the end:\n%s", pid, log.String())
	}
}

// A command that a stopped turn starts, as a script that traps the stop does,
// gets SIGTERM too: the script goes on once it has ended, and the turn ends
// long before its grace period, an hour here. Before, the command heard
// nothing until SIGKILL.
func TestACommandStartedAfterTheStopHearsIt(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	told := filepath.Join(t.TempDir(), "told")
	cmd := exec.Command(exe, "script")
	cmd.Env = append(os.Environ(), strayEnv+"="+told, strayRuns+"=1")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); <-exited })
	testwait.Until(t, "the script to be ready", func() bool { return exists(told + ".ready") })
	var log endLog
	d := newEnding(newProcTree(cmd.Process.Pid, nil, nil), "", "command", time.Hour, log.logf, exited)
	d.begin(endStop)
	testwait.Recv(t, "the script to end", exited)
	d.finish()
	if !exists(told) || strings.Contains(log.String(), "run.kill") {
		t.Fatalf("the script did not go on after its command, or got SIGKILL:\n%s", log.String())
	}
}

// A process only the tag finds that starts after the stop gets SIGTERM while
// the child still runs, not only once it has exited.
func TestATaggedProcessStartedAfterTheStopHearsIt(t *testing.T) {
	turn := testTurn()
	var log endLog
	exited, listed := make(chan struct{}), make(chan struct{})
	tree := noTree()
	tree.polled = make(chan struct{}) // the test is the poll
	d := newEnding(tree, turn, "turn="+turn, time.Hour, log.logf, exited)
	list, once := d.listed, sync.Once{}
	d.listed = func() ([]proctag.Proc, error) {
		defer once.Do(func() { close(listed) })
		return list()
	}
	d.begin(endStop)
	testwait.Recv(t, "the stop's first listing", listed)
	_, told := stray(t, turn, false)
	tree.polled <- struct{}{}
	testwait.Until(t, "the later process to get SIGTERM", func() bool { return exists(told) })
	close(exited)
	d.finish()
	if strings.Contains(log.String(), "run.kill") {
		t.Fatalf("it got SIGKILL:\n%s", log.String())
	}
}
