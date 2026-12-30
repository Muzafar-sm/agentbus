//go:build integration

package main

// A runner started with -finish-within lets its turns finish when its service
// restarts (#845), across processes: control and a runner of their own, the
// runner sent SIGTERM as systemd sends it on a restart. (Before, SIGTERM
// stopped every turn of agentbus runner at once, failed with runner_stopped,
// while a restart of agentbus up left its built-in runner's turns running.)

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner"
	"github.com/staysup/agentbus/testwait"
)

// finishRunner is control and one runner with -finish-within, owning folder,
// whose fake agent marks that it ran and holds a turn prompted "first" until
// the file release exists.
type finishRunner struct {
	x       *xproc
	home    string
	folder  string
	mark    string
	release string
}

func startFinishRunner(t *testing.T, within string) *finishRunner {
	t.Helper()
	return startFinishRunnerEnv(t, within, nil)
}

// startFinishRunnerEnv is startFinishRunner with more variables in control's
// environment.
func startFinishRunnerEnv(t *testing.T, within string, controlEnv []string) *finishRunner {
	t.Helper()
	dir := t.TempDir()
	f := &finishRunner{folder: t.TempDir(), home: t.TempDir(),
		mark: filepath.Join(dir, "ran"), release: filepath.Join(dir, "release")}
	f.x = startServerEnv(t, controlEnv, "claude")
	f.x.setAgentEnv("ABTEST_FAKE_STDOUT=done", "ABTEST_FAKE_MARK="+f.mark,
		"ABTEST_FAKE_WAIT_PROMPT=first", "ABTEST_FAKE_WAIT="+f.release)
	f.x.runnerArgs = []string{"-finish-within", within}
	f.x.startRunnerAt(f.x.base, "far", f.home, f.folder)
	return f
}

// turn sends a turn prompted prompt to the runner's machine.
func (f *finishRunner) turn(t *testing.T, prompt string) string {
	t.Helper()
	fs := f.x.folders()
	code, st := f.x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": prompt})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	return st.Turn
}

// running sends the turn prompted "first" and waits until its agent runs.
func (f *finishRunner) running(t *testing.T) string {
	t.Helper()
	turn := f.turn(t, "first")
	testwait.ForFile(f.mark)
	return turn
}

// term sends the runner SIGTERM and waits until it says it retires.
func (f *finishRunner) term(t *testing.T) {
	t.Helper()
	f.x.runnerCmd(t, "far").Process.Signal(syscall.SIGTERM)
	waitFor(t, "the runner retires on SIGTERM", func() bool {
		return strings.Contains(f.x.runnerLogOf("far"), "runner.retiring why=signal")
	})
}

// finishingHeld waits until control holds the runner's report that it is
// finishing (queue.Capabilities.Finishing): from then on control hands it no
// job. Read from control's queue, read-only.
func (f *finishRunner) finishingHeld(t *testing.T) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(f.x.serverHome, "jobs.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	waitFor(t, "control to hold the runner's report that it is finishing", func() bool {
		var n int
		err := db.QueryRow(`SELECT COUNT(*) FROM runners WHERE removed IS NULL AND json_extract(caps, '$.finishing') IS NOT NULL`).Scan(&n)
		return err == nil && n == 1
	})
}

// gone waits until the runner's process ended, and answers its exit code.
func (f *finishRunner) gone(t *testing.T) int {
	t.Helper()
	testwait.Recv2(t, "the runner to leave", f.x.runnerDone["far"])
	cmd := f.x.runnerCmd(t, "far")
	_ = cmd.Wait()
	return cmd.ProcessState.ExitCode()
}

// runnerCmd is the latest process of the runner name.
func (x *xproc) runnerCmd(t *testing.T, name string) *exec.Cmd {
	t.Helper()
	cmd := x.runnerCmds[name]
	if cmd == nil {
		t.Fatalf("no runner %s was started", name)
	}
	return cmd
}

// A restart of the runner's service lets its running turn finish: on SIGTERM
// the runner takes no more jobs, its turn ends on its own and its result
// reaches control, and it leaves. A turn sent meanwhile is not taken by it;
// the next runner, on the same machine, takes and runs it.
func TestXProcRunnerFinishesItsTurnOnSIGTERM(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "3h")
	x := f.x
	first := f.running(t)
	f.term(t)
	// Sent once control holds the runner's report that it is finishing: no
	// take hands it the turn, so it is queued.
	f.finishingHeld(t)
	second := f.turn(t, "second")
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.gone(t); code != 0 {
		t.Errorf("the runner exited %d, want 0", code)
	}
	// Read once the runner is gone: all of its stderr is collected then.
	if !strings.Contains(x.logText(), finishingLine(3*time.Hour)) {
		t.Error("the runner did not say it lets its turn finish")
	}
	if state, why := x.turnOf(first); state != "completed" {
		t.Fatalf("the running turn ended %s (%s), want completed", state, why)
	}
	if state, _ := x.turnOf(second); state != "submitted" {
		t.Fatalf("the turn sent while the runner finished is %s, want submitted (queued)", state)
	}
	if n := x.attemptsOf(second); n != 0 {
		t.Fatalf("the retiring runner took the turn sent meanwhile: %d attempts", n)
	}
	x.runRunnerAt(x.base, "far", f.home, f.folder)
	if state, why := waitEndedState(t, x, second); state != "completed" {
		t.Fatalf("the queued turn ended %s (%s) on the next runner, want completed", state, why)
	}
	if n := x.attemptsOf(second); n != 1 {
		t.Fatalf("the queued turn has %d attempts, want 1, on the next runner", n)
	}
}

// At -finish-within the runner stops the turns still running, as a stop
// always did: failed, runner_stopped, recorded on control before it leaves.
// The turn is held until the test releases it, which it never does, so only
// the limit ends it.
func TestXProcRunnerStopsItsTurnsAtTheFinishLimit(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "1ms")
	x := f.x
	first := f.running(t)
	f.term(t)
	if code := f.gone(t); code != 0 {
		t.Errorf("the runner exited %d, want 0", code)
	}
	if !strings.Contains(x.runnerLogOf("far"), "runner.finish_stopped why=limit running=1") {
		t.Error("the runner did not log that its limit stopped the turn")
	}
	if state, why := x.turnOf(first); state != "failed" {
		t.Fatalf("the turn ended %s (%s), want failed", state, why)
	}
	if reason := x.jobReasonOf(first); reason != runner.ReasonRunnerStopped {
		t.Fatalf("the turn's job ended %q, want %q", reason, runner.ReasonRunnerStopped)
	}
}

// A second SIGTERM stops the turns at once, as a runner without
// -finish-within does on the first.
func TestXProcRunnerStopsItsTurnsOnASecondSIGTERM(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "3h")
	x := f.x
	first := f.running(t)
	f.term(t)
	x.runnerCmd(t, "far").Process.Signal(syscall.SIGTERM)
	f.gone(t)
	if !strings.Contains(x.runnerLogOf("far"), "runner.finish_stopped why=signal running=1") {
		t.Error("the runner did not log that a signal stopped the turn")
	}
	if reason := x.jobReasonOf(first); reason != runner.ReasonRunnerStopped {
		t.Fatalf("the turn's job ended %q, want %q", reason, runner.ReasonRunnerStopped)
	}
}

// A runner with -finish-within and no job leaves at once on SIGTERM: the
// test would wait out the 3 hours, to the binary's timeout, if it did not.
// What it says names no count of jobs, which a take answered as it retires
// could make wrong (CodeRabbit on #856: it said "no job is running").
func TestXProcRunnerWithNoTurnLeavesAtOnceOnSIGTERM(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "3h")
	f.term(t)
	if code := f.gone(t); code != 0 {
		t.Errorf("the runner exited %d, want 0", code)
	}
	// Read once the runner is gone: all of its stderr is collected then.
	if log := f.x.logText(); !strings.Contains(log, finishingLine(3*time.Hour)) || strings.Contains(log, "no job is running") {
		t.Error("the runner did not say it takes no more jobs, or claimed a count of none")
	}
}

// A job control hands a runner in the moment it is told to stop is not lost:
// the runner reads the take's answer and runs the job, once, and then leaves.
// Control holds a claimed turn's take answer (AGENTBUS_TEST_TAKE_HOLD) while
// the runner retires, and lets it go once the runner said so. (Before, the
// retiring runner hung up on its take: the job was taken by no runner and
// waited for its lease to run out, and the runner left without it.)
func TestXProcRetiringRunnerRunsTheJobHandedAsItRetires(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	hold := filepath.Join(t.TempDir(), "take-hold")
	f := startFinishRunnerEnv(t, "3h", []string{"AGENTBUS_TEST_TAKE_HOLD=" + hold})
	x := f.x
	turn := f.turn(t, "last")
	waitFor(t, "control to hold the take that claimed the turn", func() bool {
		return strings.Contains(x.logText(), "test.take_hold")
	})
	f.term(t)
	// Said after the runner retired: its takes have seen the retire by now.
	waitFor(t, "the runner to say it takes no more jobs", func() bool {
		return strings.Contains(x.logText(), finishingLine(3*time.Hour))
	})
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.gone(t); code != 0 {
		t.Errorf("the runner exited %d, want 0", code)
	}
	if state, why := x.turnOf(turn); state != "completed" {
		t.Fatalf("the turn handed as the runner retired is %s (%s), want completed by that runner", state, why)
	}
	if n := x.attemptsOf(turn); n != 1 {
		t.Fatalf("the turn has %d attempts, want 1", n)
	}
	if _, err := os.Stat(f.mark); err != nil {
		t.Fatal("the turn's agent never ran")
	}
}

// finishingOf is the finishing section of the one runner's row in GET
// /api/v0/runners, nil when it has none.
func (x *xproc) finishingOf(t *testing.T) *queue.Finishing {
	t.Helper()
	code, body := x.get("/api/v0/runners")
	var list struct {
		Runners []struct {
			Finishing *queue.Finishing `json:"finishing"`
		} `json:"runners"`
	}
	if code != 200 || json.Unmarshal(body, &list) != nil || len(list.Runners) != 1 {
		t.Fatalf("GET /api/v0/runners: %d %s", code, body)
	}
	return list.Runners[0].Finishing
}

// waitOf is a turn's wait_reason and wait_why in GET /api/v0/turns/{id}.
func (x *xproc) waitOf(t *testing.T, turn string) (reason, why string) {
	t.Helper()
	code, body := x.get("/api/v0/turns/" + turn)
	var one struct {
		Turn struct {
			WaitReason string `json:"wait_reason"`
			WaitWhy    string `json:"wait_why"`
		} `json:"turn"`
	}
	if code != 200 || json.Unmarshal(body, &one) != nil {
		t.Fatalf("GET /api/v0/turns/%s: %d %s", turn, code, body)
	}
	return one.Turn.WaitReason, one.Turn.WaitWhy
}

// A runner that finishes its turns before it stops says so in its row, with
// how many turns it still runs, and a turn that waits for its machine says
// why, in its row and in words (#851). The next runner's row is as any
// runner's again. (Before, the row looked like any online machine's, and the
// turn said nothing of why it waited.)
func TestXProcFinishingRunnerShowsInItsRowAndTheWaitingTurn(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "3h")
	x := f.x
	first := f.running(t)
	if fin := x.finishingOf(t); fin != nil {
		t.Fatalf("a runner not told to stop reads finishing %+v", fin)
	}
	f.term(t)
	f.finishingHeld(t)
	if fin := x.finishingOf(t); fin == nil || fin.Turns != 1 {
		t.Fatalf("the finishing runner's row reads finishing %+v, want 1 turn", fin)
	}
	second := f.turn(t, "second")
	reason, why := x.waitOf(t, second)
	if reason != "runner_finishing" || !strings.Contains(why, "is being replaced: new turns start when its running turns end (1 still running)") {
		t.Fatalf("the turn waiting for the finishing runner says %q: %q", reason, why)
	}
	if reason, _ := x.waitOf(t, first); reason != "" {
		t.Fatalf("the running turn says it waits: %q", reason)
	}
	if err := os.WriteFile(f.release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if code := f.gone(t); code != 0 {
		t.Errorf("the runner exited %d, want 0", code)
	}
	// Its last report, sent before it left: no turn runs.
	if fin := x.finishingOf(t); fin == nil || fin.Turns != 0 {
		t.Fatalf("the runner that left reads finishing %+v, want 0 turns", fin)
	}
	x.runRunnerAt(x.base, "far", f.home, f.folder)
	if state, why := waitEndedState(t, x, second); state != "completed" {
		t.Fatalf("the queued turn ended %s (%s) on the next runner, want completed", state, why)
	}
	if fin := x.finishingOf(t); fin != nil {
		t.Fatalf("the next runner's row reads finishing %+v", fin)
	}
	if reason, _ := x.waitOf(t, second); reason != "" {
		t.Fatalf("the turn that ran still says it waits: %q", reason)
	}
}

// takesAnswered204 counts control's answers of nothing to a runner's take, in
// control's log.
func (x *xproc) takesAnswered204() int {
	b, _ := os.ReadFile(logOf(x.serverHome, "service.log"))
	return strings.Count(string(b), "path=/api/v0/runner/take status=204")
}

// fileThere says something is at path.
func fileThere(path string) bool { _, err := os.Lstat(path); return err == nil }

// What a runner process reports of its own finishing speaks for that process
// only. Control holds the report of a runner that finished and left; the next
// runner process on the machine, whose first probe is held
// (AGENTBUS_TEST_PROBE_HOLD), takes a turn that waits before that probe ends,
// with no take answered nothing meanwhile, and neither its row nor the turn
// says finishing. It holds because a process's first report, sent in Enroll
// before any take, replaces the last process's whole report: with that report
// taken out, control read the old finishing and answered 15 takes 204 in
// 12 ms, until the wall probe's beat replaced it.
func TestXProcNextRunnerIsNotFinishing(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	f := startFinishRunner(t, "3h")
	x := f.x
	f.term(t)
	if code := f.gone(t); code != 0 {
		t.Fatalf("the finishing runner exited %d, want 0", code)
	}
	f.finishingHeld(t)
	waiting := f.turn(t, "after")
	if reason, _ := x.waitOf(t, waiting); reason != "runner_finishing" {
		t.Fatalf("the turn sent while control holds the finishing report says %q, want runner_finishing", reason)
	}
	hold := filepath.Join(t.TempDir(), "probe-hold")
	x.setAgentEnv("AGENTBUS_TEST_PROBE_HOLD=" + hold)
	before := x.takesAnswered204()
	x.runRunnerAt(x.base, "far", f.home, f.folder)
	const tight = 5
	waitFor(t, "the waiting turn to be taken, or the next runner's takes to be answered nothing", func() bool {
		return x.attemptsOf(waiting) > 0 || x.takesAnswered204()-before >= tight
	})
	if n := x.takesAnswered204() - before; n > 0 {
		t.Fatalf("the next runner's takes were answered nothing %d times before the waiting turn was taken: it read the last process's finishing", n)
	}
	if fin := x.finishingOf(t); fin != nil {
		t.Fatalf("the next runner's row reads finishing %+v", fin)
	}
	if state, why := waitEndedState(t, x, waiting); state != "completed" {
		t.Fatalf("the waiting turn ended %s (%s), want completed on the next runner", state, why)
	}
	if fileThere(hold) {
		t.Fatal("the probe hold ended before the turn ran")
	}
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
