//go:build integration

package main

// A restart of agentbus up mid-turn, across real processes: up is the built
// binary, its built-in runner the process up starts, the agent the fake one.
// The turn runs while up is stopped and started again, briefly or for longer
// than a lease, and must finish normally with its result in control's record;
// a turn whose agent ends while up is away must finish too, its model call
// made in the gap held until control is back. (TODO-detail "Restart control
// mid-turn", 2026-11-25: before 0.6.7 every running turn ended with exit 143,
// runner_stopped.)

import (
	"bufio"
	"cmp"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctest"
	"github.com/staysup/agentbus/testchild"
	"github.com/staysup/agentbus/testwait"
)

// upProc is one agentbus up process.
type upProc struct {
	cmd   *exec.Cmd
	done  chan struct{}
	child *testchild.Child
	mu    sync.Mutex
	said  []string // its own lines, as it wrote them
	// addr is where it listens, from its listening line: set before
	// startUp returns.
	addr string
}

// listens is where p listens, or "" for an up that never listened (p nil):
// what a cleanup registered before startUp hands waitRunnerGone, which then
// waits on the runner's lock alone.
func (p *upProc) listens() string {
	if p == nil {
		return ""
	}
	return p.addr
}

// says tells whether up wrote a line holding text. Read it once up has
// stopped (done is closed): every line is in by then.
func (p *upProc) says(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, l := range p.said {
		if strings.Contains(l, text) {
			return true
		}
	}
	return false
}

// startUp starts agentbus up from bin and waits until it listens. addr is
// "" for a first start, which listens on a port the kernel picks, or the
// address an earlier up of the same data folder had (upProc.addr), so a
// restart is where its runner and clients left it. Either way p.addr is
// where it listens.
func startUp(t *testing.T, bin, tag, addr string, env []string, args ...string) *upProc {
	t.Helper()
	cmd := exec.Command(bin, append([]string{"up", "-listen", cmp.Or(addr, anyPort)}, args...)...)
	cmd.Env = withUpRunner(t, env)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = io.Discard
	testchild.Prepare(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &upProc{cmd: cmd, done: make(chan struct{})}
	p.child = testchild.Add(tag, cmd.Process.Pid, p.done, "")
	ready := make(chan struct{}, 1)
	go func() {
		defer close(p.done)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			testchild.Log(t.Logf, tag, sc.Text())
			p.mu.Lock()
			p.said = append(p.said, sc.Text())
			p.mu.Unlock()
			if m := reListening.FindStringSubmatch(sc.Text()); m != nil {
				p.mu.Lock()
				if p.addr == "" {
					p.addr = m[1]
				}
				p.mu.Unlock()
				select {
				case ready <- struct{}{}:
				default:
				}
			}
		}
	}()
	t.Cleanup(func() {
		if t.Failed() && p.cmd.ProcessState == nil {
			// Where it was when the test gave up: its goroutine stacks.
			p.child.Quit()
		}
		p.stop(t)
		p.child.Remove()
	})
	select {
	case <-ready:
	case <-p.done:
		t.Fatalf("%s exited before it listened", tag)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if addr != "" && p.addr != addr {
		t.Fatalf("%s listens on %s, want %s again", tag, p.addr, addr)
	}
	return p
}

// stop sends SIGTERM, as Ctrl-C or a restart does, and waits for up to exit.
func (p *upProc) stop(t *testing.T) {
	if p.cmd.ProcessState != nil {
		return
	}
	_ = p.cmd.Process.Signal(syscall.SIGTERM)
	testwait.Recv2(t, fmt.Sprintf("up (pid %d) to stop on SIGTERM", p.cmd.Process.Pid), p.done)
	_ = p.cmd.Wait()
}

// turnOf is GET /api/v0/turns/{id}: its state and error.
func (x *xproc) turnOf(id string) (state, errText string) {
	x.t.Helper()
	code, b := x.get("/api/v0/turns/" + id)
	if code != 200 {
		return "", ""
	}
	var v struct {
		Turn struct {
			State string `json:"state"`
			Error string `json:"error"`
		} `json:"turn"`
	}
	_ = json.Unmarshal(b, &v)
	return v.Turn.State, v.Turn.Error
}

// runnerLock is the lock up's built-in runner holds while it runs, up's
// data folder being home.
func runnerLock(home string) string { return filepath.Join(upRunnerState(home), "events.db.lock") }

// withUpRunner is env with a runner folder for up's built-in runner, beside
// up's data folder (runnerHomeOf), unless env names one of its own.
func withUpRunner(t *testing.T, env []string) []string {
	home, root := "", ""
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "AGENTBUS_HOME":
			home = v
		case runnerHomeEnv:
			root = v
		}
	}
	if filepath.IsAbs(root) || home == "" {
		return env
	}
	return append(append([]string{}, env...), runnerFolderEnv(runnerHomeOf(t, home)))
}

// waitRunnerGone waits for up's built-in runner to leave, as it does once up
// is stopped and it runs nothing, and for every runner up started to have
// ended. A free lock alone does not say it: a runner up started just before
// it stopped takes the lock only as it starts, and then makes its folders in
// a data folder the test has begun to remove ("directory not empty",
// TestRestartUpNewOptions, 2026-12-19; most runs before this left such a
// folder behind, after the cleanup). Up logs each runner it starts
// (runner.spawned pid=N); a pid is waited on while it is still a runner of
// this test's up: in runner mode, serving control at addr, whatever build
// started it (TestRestartUpNewBuild's runs from a copy). A pid another
// process took after the runner ended, another test's runner included, has
// another command line and is not waited on (Codex review, 2026-12-20). A
// runner up has just started may still be in its exec, reading as up itself
// (`agentbus up ...`, its vfork parent) or as nothing (agy's review,
// 2026-12-20): proctest.Args says so, and such a pid is waited on until it
// reads as what it is. An unsure reading of another program's command line
// is no runner of up's: it is not waited on, so a pid another program took
// and forked without exec never holds the wait.
func waitRunnerGone(t *testing.T, home, addr string) {
	t.Helper()
	waitFor(t, "the built-in runner leaves", func() bool {
		if held(runnerLock(home)) {
			return false
		}
		b, _ := os.ReadFile(logOf(home, "service.log"))
		for _, m := range reSpawned.FindAllStringSubmatch(string(b), -1) {
			pid, _ := strconv.Atoi(m[1])
			args, r := proctest.Args(pid)
			switch {
			case r == proctest.Read && runnerOf(args, addr):
				return false
			case r == proctest.InExec && mayBecomeRunner(args, addr):
				return false
			}
		}
		return true
	})
}

// mayBecomeRunner says an unsure reading (proctest.InExec) may be a runner up
// started, still in its exec: nothing read yet, a runner's, or the command
// line startUp gives this test's up (what up's vfork child reads as before its
// exec is through): `.../agentbus up -listen <addr or anyPort> ...`. Another
// program's, or another up's, is not (Codex review, 2026-12-20).
func mayBecomeRunner(args []string, addr string) bool {
	if len(args) == 0 || runnerOf(args, addr) {
		return true
	}
	return len(args) >= 4 && filepath.Base(args[0]) == "agentbus" && args[1] == "up" &&
		args[2] == "-listen" && (args[3] == addr || args[3] == anyPort)
}

var reSpawned = regexp.MustCompile(`runner\.spawned pid=(\d+)`)

// runnerOf says a command line is a runner up started for control at addr:
// `agentbus runner -server http://<addr> ...` (spawnRunner).
func runnerOf(args []string, addr string) bool {
	if len(args) < 2 || args[1] != modeRunner {
		return false
	}
	i := slices.Index(args, "-server")
	return i > 0 && i+1 < len(args) && args[i+1] == "http://"+addr
}

type restartCase struct {
	down     time.Duration // how long up is away, as control's clock sees it
	endsAway bool          // the agent ends, after one model call, while up is away
	newBuild bool          // up comes back from another build
}

func runRestart(t *testing.T, rc restartCase) {
	bin := agentbusBinary(t)
	home := t.TempDir()
	v, vendorURL := newVendor(t)
	scratch := t.TempDir()
	release := filepath.Join(scratch, "go")
	callOut, ran := filepath.Join(scratch, "call"), filepath.Join(scratch, "ran")
	env := append(ownEnv(t).Environ(),
		usedHome(t, home),
		"ABTEST_FAKE_AUTH_EXIT=0", "CLAUDE_CODE_OAUTH_TOKEN="+fakeSubscription,
		"PATH="+fakeAgentDir(t, "claude")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1",
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=",
		"AGENTBUS_TEST_UPSTREAM="+vendorURL,
		"ABTEST_FAKE_WAIT="+release,
		"ABTEST_FAKE_STDOUT=done",
		// The turn's own prompt, so own replay can continue the session.
		"ABTEST_FAKE_CALL_AFTER="+freshClaudeBody("hello"),
		"ABTEST_FAKE_CALL_OUT="+callOut,
		"ABTEST_FAKE_MARK="+ran,
	)
	up1 := startUp(t, bin, "up1", "", env)
	addr := up1.addr
	x := &xproc{t: t, bin: bin, serverHome: home, base: "http://" + addr, tok: readToken(t, home)}
	t.Cleanup(func() { waitRunnerGone(t, home, addr) })
	t.Cleanup(func() {
		if t.Failed() {
			for _, f := range []string{"service.log", "runner.log", "runner.out"} {
				b, _ := os.ReadFile(logOf(home, f))
				t.Logf("%s:\n%s", f, b)
			}
		}
	})

	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the turn runs", func() bool { s, _ := x.turnOf(st.Turn); return s == "working" })
	// The agent itself runs: the turn reads running from its start in
	// control's record, before the agent (run.Request.Recorded).
	waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })

	up1.stop(t)
	if !held(runnerLock(home)) {
		t.Fatal("the built-in runner left with up: its turn was stopped")
	}
	if rc.endsAway {
		// The agent makes its model call while up is away.
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// The runner's gateway has the call: its own record holds the
		// call's model.requested, written as the call came in, while up is
		// still away.
		waitFor(t, "the agent's model call at the runner while up is away", func() bool {
			return runnerHasCall(t, home, st.Turn)
		})
	}
	// up was away rc.down: control's clock moves that far on, in place of
	// waiting it out.
	env2 := append(env[:len(env):len(env)], fmt.Sprintf("AGENTBUS_TEST_CLOCK_SKEW_MS=%d", rc.down.Milliseconds()))

	upBin := bin
	if rc.newBuild {
		// Another build: the same program with one byte more, so its content,
		// which names a build, differs.
		upBin = filepath.Join(t.TempDir(), "agentbus")
		b, err := os.ReadFile(bin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(upBin, append(b, 0), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	startUp(t, upBin, "up2", addr, env2)
	if !rc.endsAway {
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var state, why string
	waitFor(t, "the turn ends", func() bool {
		state, why = x.turnOf(st.Turn)
		return state != "working" && state != "submitted" && state != ""
	})
	if state != "completed" {
		t.Fatalf("the turn ended %s (%s), want finished", state, why)
	}
	if b, _ := os.ReadFile(callOut); string(b) != "200" {
		t.Fatalf("the agent's model call got %q, want 200", b)
	}
	kinds := x.recordKinds(st.Session)
	for _, k := range []string{"turn.started", "model.responded", "run.ended"} {
		if !hasKind(kinds, k) {
			t.Fatalf("control's record of the session lacks %s: %v", k, kinds)
		}
	}
	reached := false
	v.mu.Lock()
	bodies := append([]string(nil), v.bodies...)
	v.mu.Unlock()
	for _, b := range bodies {
		reached = reached || strings.Contains(b, `"text":"hello"`)
	}
	if !reached {
		t.Fatal("the call made around the restart never reached the vendor")
	}

	if rc.newBuild {
		// The runner of the earlier build retired once its turn was done; the
		// next turn runs on one up started from its own build.
		// A runner retires once: a retire for any other reason means
		// new_build never comes, so it fails here, naming the reason, rather
		// than wait until the binary's timeout.
		var retired string
		waitFor(t, "the earlier runner retires", func() bool {
			b, _ := os.ReadFile(filepath.Join(upRunnerState(home), "logs", "runner.log"))
			if i := strings.Index(string(b), "runner.retiring why="); i >= 0 {
				retired, _, _ = strings.Cut(string(b)[i:], "\n")
				return true
			}
			return false
		})
		if !strings.HasPrefix(retired, "runner.retiring why=new_build ") {
			t.Fatalf("the earlier runner retired with %q, want why=new_build", retired)
		}
	}
	// The session goes on after the restart.
	{
		code, st2 := x.startTurnX(map[string]any{"session": st.Session, "agent": "claude", "prompt": "again"})
		if code/100 != 2 || st2.Turn == "" {
			t.Fatalf("second turn: %d %+v", code, st2)
		}
		waitFor(t, "the second turn ends", func() bool {
			state, why = x.turnOf(st2.Turn)
			return state != "working" && state != "submitted" && state != ""
		})
		if state != "completed" {
			t.Fatalf("the second turn ended %s (%s), want finished", state, why)
		}
	}
}

// up away 5 seconds while the agent works: the turn goes on.
func TestRestartUpShort(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	runRestart(t, restartCase{down: 5 * time.Second})
}

// up away a minute, two leases: the turn goes on, and control does not call
// it lost when it is back (queue.RenewLeases).
func TestRestartUpMinute(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	runRestart(t, restartCase{down: 60 * time.Second})
}

// The agent ends while up is away, after a model call made in the gap: the
// call waits for control, and the turn's end reaches the record once up is
// back, never left running.
func TestRestartUpEndsAway(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	runRestart(t, restartCase{down: 10 * time.Second, endsAway: true})
}

// The same for longer than a lease.
func TestRestartUpEndsAwayLong(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	runRestart(t, restartCase{down: 40 * time.Second, endsAway: true})
}

// up comes back from another build, as an upgrade: the running turn finishes
// on the earlier build's runner, which then retires, and the next turn runs on
// the new build's.
func TestRestartUpNewBuild(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	runRestart(t, restartCase{down: 3 * time.Second, newBuild: true})
}

// upFixture is one agentbus up's data folder and environment, the fake agent
// on its PATH waiting for release.
type upFixture struct {
	// addr is "" until its first up listens, then where every up listens.
	bin, home, addr, release string
	env                      []string
}

func newUpFixture(t *testing.T, extra ...string) *upFixture {
	t.Helper()
	f := &upFixture{bin: agentbusBinary(t), home: t.TempDir()}
	_, vendorURL := newVendor(t)
	f.release = filepath.Join(t.TempDir(), "go")
	f.env = append(append(ownEnv(t).Environ(),
		usedHome(t, f.home),
		"ABTEST_FAKE_AUTH_EXIT=0", "CLAUDE_CODE_OAUTH_TOKEN="+fakeSubscription,
		"PATH="+fakeAgentDir(t, "claude")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1",
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=",
		"AGENTBUS_TEST_UPSTREAM="+vendorURL,
		"ABTEST_FAKE_WAIT="+f.release,
		"ABTEST_FAKE_STDOUT=done"), extra...)
	f.env = append(f.env, runnerFolderEnv(runnerHomeOf(t, f.home)))
	t.Cleanup(func() { waitRunnerGone(t, f.home, f.addr) })
	t.Cleanup(func() {
		if t.Failed() {
			for _, n := range []string{"service.log", "runner.log", "runner.out"} {
				b, _ := os.ReadFile(logOf(f.home, n))
				t.Logf("%s:\n%s", n, b)
			}
		}
	})
	return f
}

func (f *upFixture) up(t *testing.T, tag string, args ...string) (*upProc, *xproc) {
	t.Helper()
	return f.upEnv(t, tag, nil, args...)
}

// upEnv is up with more environment for this start only.
func (f *upFixture) upEnv(t *testing.T, tag string, env []string, args ...string) (*upProc, *xproc) {
	t.Helper()
	p := startUp(t, f.bin, tag, f.addr, append(f.env[:len(f.env):len(f.env)], env...), args...)
	f.addr = p.addr // a later up of this folder listens where this one did
	return p, &xproc{t: t, bin: f.bin, serverHome: f.home, base: "http://" + f.addr, tok: readToken(t, f.home)}
}

// runnerHasCall says whether up's built-in runner's own record holds a
// model.requested of turn: its gateway took the agent's call.
func runnerHasCall(t *testing.T, home, turn string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(upRunnerState(home), "events.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM events WHERE turn = ? AND kind = 'model.requested'`, turn).Scan(&n); err != nil {
		return false // not made yet
	}
	return n > 0
}

// firstAttemptEnded says whether control ended turn's first attempt, read
// from its queue as it is now.
func (f *upFixture) firstAttemptEnded(t *testing.T, turn string) bool {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.home, "jobs.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM attempts a JOIN jobs j ON a.job = j.id
		WHERE j.turn = ? AND a.number = 1 AND a.ended IS NOT NULL`, turn).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func (f *upFixture) runnerLog() string {
	b, _ := os.ReadFile(filepath.Join(upRunnerState(f.home), "logs", "runner.log"))
	return string(b)
}

// kept counts the turns' ends waiting on disk for control.
func (f *upFixture) kept() int {
	n := 0
	es, _ := os.ReadDir(filepath.Join(upRunnerState(f.home), finishesDir))
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".json") {
			n++
		}
	}
	return n
}

func waitEndedState(t *testing.T, x *xproc, turn string) (state, why string) {
	t.Helper()
	waitFor(t, "the turn ends", func() bool {
		state, why = x.turnOf(turn)
		return state != "working" && state != "submitted" && state != ""
	})
	return state, why
}

// up stopped while a turn runs says the turn is still running and how to stop
// it: the built-in runner goes on with it, so without the line a Ctrl-C reads
// as having stopped the agent. An up stopped with no turn running says it
// stopped, and nothing of turns (#482: it said nothing at all).
func TestStopUpSaysItsTurnsStillRun(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	const line = "1 turn is still running: stopping agentbus up does not stop it"
	ran := filepath.Join(t.TempDir(), "ran")
	f := newUpFixture(t, "ABTEST_FAKE_MARK="+ran)
	up0, _ := f.up(t, "up0")
	up0.stop(t)
	if !up0.says("agentbus up stopped") {
		t.Fatal("up stopped with no turn running and did not say it stopped")
	}
	if up0.says("still running") {
		t.Fatal("up stopped with no turn running and spoke of running turns")
	}
	up1, x := f.up(t, "up1")
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	// Whatever this test finds, its agent is let go, so the runner leaves.
	t.Cleanup(func() { _ = os.WriteFile(f.release, nil, 0o600) })
	waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })
	up1.stop(t)
	if !up1.says(line) {
		t.Fatalf("up stopped with a turn running and did not say %q", line)
	}
	if !held(runnerLock(f.home)) {
		t.Fatal("the built-in runner left with up: its turn was stopped")
	}
	// The way the line names: up again, and the turn is there to stop.
	_, x = f.up(t, "up2")
	if code, b := x.post("/api/v0/turns/"+st.Turn+"/stop", nil); code != 202 {
		t.Fatalf("stop the turn after up is back: %d %s", code, b)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "canceled" {
		t.Fatalf("the turn ended %s (%s), want canceled", state, why)
	}
}

// up stopped for good, not restarted: its turn's agent ends while up is away,
// and the built-in runner leaves at once, its end kept on disk, so a stopped
// up leaves no process behind. When up is started again, the next runner
// sends the end and the turn reads finished. (Review evt_69f6f1c76f03b195 P1:
// the runner waited in the finish for control, so it never left.)
func TestStopUpLeavesNoRunner(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	ran := filepath.Join(t.TempDir(), "ran")
	f := newUpFixture(t, "ABTEST_FAKE_MARK="+ran)
	up1, x := f.up(t, "up1")
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	// The agent itself runs: the turn reads running from its start in
	// control's record, before the agent (run.Request.Recorded).
	waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })
	up1.stop(t)
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the runner leaves with up stopped", func() bool { return !held(runnerLock(f.home)) })
	if n := f.kept(); n != 1 {
		t.Fatalf("%d ends kept on disk, want 1", n)
	}
	_, x = f.up(t, "up2")
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want finished", state, why)
	}
	waitFor(t, "the kept end is sent", func() bool { return f.kept() == 0 })
	if !strings.Contains(f.runnerLog(), "sending the end a runner before kept") {
		t.Fatal("the end did not come from the kept file")
	}
}

// A turn taken in the moment before up stops, with up back a minute later,
// longer than a lease: the turn runs as soon as up is back. Nothing was spent
// on the taken attempt, so control queues it again when it starts
// (queue.RenewLeases), and a runner takes it at once. (Review P2: the turn
// waited for that attempt's lease to run out on control, 30 s, before a
// runner took it again.)
func TestRestartUpBetweenTakeAndStart(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	hold := filepath.Join(t.TempDir(), "start")
	f := newUpFixture(t, "AGENTBUS_TEST_START_HOLD="+hold)
	up1, x := f.up(t, "up1")
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the runner takes the turn", func() bool { return strings.Contains(f.runnerLog(), "test.start_hold") })
	up1.stop(t)
	// Back a minute later, as control's clock sees it.
	_, x = f.upEnv(t, "up2", []string{"AGENTBUS_TEST_CLOCK_SKEW_MS=60000"})
	// up queued the turn again as it started, before it served: the taken
	// attempt is ended, not left to its lease.
	if !f.firstAttemptEnded(t, st.Turn) {
		t.Fatal("the taken attempt still holds its lease after up is back")
	}
	// The held start goes on now, and control answers it as stale.
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want finished", state, why)
	}
}

// up stopped for good between a turn's take and its start: the built-in
// runner drops the start it could not send and leaves, and when up is started
// again control queues the turn again at once (queue.RenewLeases), so it runs
// then. (Found merging onto H1, 2026-11-27: the runner retried the start for
// as long as up was away, so it never left.)
func TestStopUpBetweenTakeAndStartLeavesNoRunner(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	hold := filepath.Join(t.TempDir(), "start")
	f := newUpFixture(t, "AGENTBUS_TEST_START_HOLD="+hold)
	up1, x := f.up(t, "up1")
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the runner takes the turn", func() bool { return strings.Contains(f.runnerLog(), "test.start_hold") })
	up1.stop(t)
	// The held start goes on now, with up away: the runner drops it.
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the runner leaves with up stopped", func() bool { return !held(runnerLock(f.home)) })
	_, x = f.up(t, "up2")
	// up queued the turn again as it started, before it served: the taken
	// attempt is ended at once, while its lease still had most of its time
	// (Review P2: the turn waited 30 s for that lease to run out).
	if !f.firstAttemptEnded(t, st.Turn) {
		t.Fatal("the taken attempt still holds its lease after up is back: the turn waits for it")
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want finished", state, why)
	}
}

// up started again, the same build, with another option for its runner
// (-replay=false): the runner it finds, kept by a running turn, finishes that
// turn and retires, and up starts one with the new option. (Review
// t_f1724c4b98986fcb P2: the runner kept replay.)
func TestRestartUpNewOptions(t *testing.T) {
	t.Parallel() // its own up, runner and data folder
	ran := filepath.Join(t.TempDir(), "ran")
	f := newUpFixture(t, "ABTEST_FAKE_MARK="+ran)
	up1, x := f.up(t, "up1")
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })
	up1.stop(t)
	_, x = f.up(t, "up2", "-replay=false")
	waitFor(t, "the earlier runner retires for the new options", func() bool {
		return strings.Contains(f.runnerLog(), "runner.retiring why=new_build")
	})
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want finished", state, why)
	}
	log := func() string { b, _ := os.ReadFile(filepath.Join(f.home, "logs", "service.log")); return string(b) }
	waitFor(t, "a runner of the new options runs", func() bool {
		return strings.Count(log(), "runner.spawned pid=") >= 2 && held(runnerLock(f.home))
	})
	if b, _ := os.ReadFile(filepath.Join(upRunnerState(f.home), buildFile)); !strings.HasSuffix(string(b), "+replay=false") {
		t.Fatalf("the build up wants: %q", b)
	}
}

// runnerOf tells a runner of this test's up from one of another test's, and
// from any other program that took its pid.
func TestRunnerOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"/a/agentbus", "runner", "-server", "http://127.0.0.1:5000", "-replay=false"}, true},
		{[]string{"/b/agentbus", "runner", "-server", "http://127.0.0.1:5000"}, true}, // another build
		{[]string{"/a/agentbus", "runner", "-server", "http://127.0.0.1:5001"}, false},
		{[]string{"/a/agentbus", "up", "-server", "http://127.0.0.1:5000"}, false},
		{[]string{"/a/agentbus", "runner", "-server"}, false},
		{[]string{"cat", "-u", "-"}, false},
		{nil, false},
	} {
		if got := runnerOf(tc.args, "127.0.0.1:5000"); got != tc.want {
			t.Errorf("runnerOf(%q) = %v, want %v", tc.args, got, tc.want)
		}
	}
}
