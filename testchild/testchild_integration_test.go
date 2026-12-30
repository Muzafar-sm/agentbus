//go:build integration && unix

package testchild

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// roleEnv makes the test binary a child of this package's tests: "hang"
// waits in hangHere until its stdin closes; "timeout" runs
// TestHangWithAChild, which starts a "hang" child and never ends.
const roleEnv = "ABTEST_TESTCHILD_ROLE"

func TestMain(m *testing.M) {
	if os.Getenv(roleEnv) == "hang" {
		hang()
		os.Exit(0)
	}
	flag.Parse()
	Watch()
	os.Exit(m.Run())
}

// hang is the "hang" child: it says it is ready once a goroutine waits in
// hangHere, and reads stdin until it closes. Its parent holds the other end,
// so it ends with its parent, signalled or not.
//
// It looks for that goroutine in its own stacks first: Go prints no frames of
// a goroutine that is running when SIGQUIT comes, so one signalled between
// "ready" and its wait was missing from the dump (#731).
func hang() {
	go hangHere(make(chan struct{}))
	buf := make([]byte, 1<<16)
	for !waitsInHangHere(string(buf[:runtime.Stack(buf, true)])) {
		runtime.Gosched()
	}
	fmt.Fprintln(os.Stderr, "ready")
	_, _ = io.Copy(io.Discard, os.Stdin)
}

// waitsInHangHere says whether a goroutine of stacks waits for its channel in
// hangHere.
func waitsInHangHere(stacks string) bool {
	for _, g := range strings.Split(stacks, "\n\n") {
		head, frames, _ := strings.Cut(g, "\n")
		if strings.Contains(head, "[chan receive") && strings.Contains(frames, "testchild.hangHere(") {
			return true
		}
	}
	return false
}

// hangHere waits for never. Its name is what a dump of the child's stacks must
// show.
//
//go:noinline
func hangHere(never <-chan struct{}) { <-never }

// startHang starts a "hang" child as the cross-process tests start a
// control: Prepare, Add, its stderr through Log. It returns once the child
// waits in hangHere, so a SIGQUIT finds Go's handler in place.
func startHang(t *testing.T, logf func(string, ...any)) *Child {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), roleEnv+"=hang")
	Prepare(cmd)
	// Held open by this process: the child ends when this one does.
	if _, err := cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		first := true
		for sc.Scan() {
			if first && sc.Text() == "ready" {
				close(ready)
			} else {
				Log(logf, "hang", sc.Text())
			}
			first = false
		}
		_ = cmd.Wait()
	}()
	c := Add("hang", cmd.Process.Pid, done, "")
	select {
	case <-ready:
	case <-done:
		t.Fatal("the hang child ended before it was ready")
	}
	return c
}

// syncBuffer is a bytes.Buffer two goroutines may write.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// Dump has a listed child write its goroutine stacks, and its lines reach
// stderr, not the test's log, while it runs.
func TestDumpWritesAChildsStacks(t *testing.T) {
	var buf syncBuffer
	out = &buf
	t.Cleanup(func() { out = os.Stderr; dumping.Store(false) })
	var logged []string
	var lmu sync.Mutex
	c := startHang(t, func(f string, a ...any) { lmu.Lock(); logged = append(logged, fmt.Sprintf(f, a...)); lmu.Unlock() })
	Dump("a test of the dump")
	c.Remove()
	got := buf.String()
	for _, want := range []string{
		"testchild: a test of the dump: SIGQUIT to 1 child process(es)",
		"[hang] goroutine ",
		"testchild.hangHere",
		"testchild: hang (pid ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("the dump lacks %q:\n%s", want, got)
		}
	}
	lmu.Lock()
	defer lmu.Unlock()
	if len(logged) != 0 {
		t.Errorf("lines went to the test's log during the dump, where a test that never ends loses them: %q", logged)
	}
}

// TestHangWithAChild is the test binary's run that reaches its -timeout,
// in a child of TestTimeoutDumpsAChildsStacks. It does nothing otherwise.
func TestHangWithAChild(t *testing.T) {
	if os.Getenv(roleEnv) != "timeout" {
		t.Skip("run only as TestTimeoutDumpsAChildsStacks's child")
	}
	startHang(t, t.Logf)
	fmt.Fprintln(os.Stderr, "hanging")
	<-make(chan struct{}) // until the -timeout ends the run
}

// A test binary that reaches its -timeout first has its children write their
// goroutine stacks to its stderr, which Go's own timeout dump does not hold.
func TestTimeoutDumpsAChildsStacks(t *testing.T) {
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHangWithAChild$", "-test.timeout=20s", "-test.v")
	cmd.Env = append(os.Environ(), roleEnv+"=timeout")
	var buf syncBuffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { done <- cmd.Wait() }()
	if err := testwait.Recv(t, "the child binary to reach its -timeout", done); err == nil {
		t.Fatalf("the child binary passed:\n%s", buf.String())
	}
	got := buf.String()
	stack := strings.Index(got, "testchild.hangHere")
	panicAt := strings.Index(got, "panic: test timed out")
	if !strings.Contains(got, "testchild: the test binary's -timeout of 20s") || stack < 0 || panicAt < 0 || stack > panicAt {
		t.Fatalf("want the grandchild's stacks (testchild.hangHere) before Go's timeout panic:\n%s", got)
	}
}
