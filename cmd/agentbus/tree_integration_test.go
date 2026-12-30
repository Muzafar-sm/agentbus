//go:build integration && (darwin || linux)

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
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

	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/proctest"
	engine "github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// alive says pid names a running process. A zombie is not running: kill(2)
// still reaches it, so its state is read from the kernel (proctest), never
// with ps, which a Copy turn's wall does not allow.
func alive(pid int) bool { return proctest.Alive(pid) }

// startToolRun starts a run whose fake agent starts a tool that outlives it,
// and returns the session, the agent's pid and the tool's pid. An unrelated
// `sleep` the test starts itself is returned too: stopping the run must not
// touch it.
func startToolRun(t *testing.T, svc *service, tok string, setsid bool) (string, int, int, int) {
	t.Helper()
	tool := filepath.Join(t.TempDir(), "tool")
	ownEnv(t).Setenv("ABTEST_FAKE_TOOL", tool)
	ownEnv(t).Setenv("ABTEST_FAKE_TOOL_SETSID", map[bool]string{true: "1"}[setsid])
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", filepath.Join(t.TempDir(), "never"))
	// The unrelated process reads a pipe the test holds open, so it ends only
	// when the test ends it. It was `sleep 30`, which a run slower than 30 s
	// outlived, and the check then read its own end as a stop that reached
	// outside the turn's tree (TestStopRouteEndsTheTurnsTree, 39.7 s at load
	// 42, 2026-12-06).
	other := exec.Command("cat")
	other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	hold, err := other.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Close(); other.Process.Kill(); other.Wait() })
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "codex", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	var agent, toolPID int
	waitFor(t, "the tool's pid", func() bool {
		b, err := os.ReadFile(tool)
		return err == nil && func() bool { _, err := fmt.Sscanf(string(b), "%d %d", &agent, &toolPID); return err == nil }()
	})
	t.Cleanup(func() { syscall.Kill(toolPID, syscall.SIGKILL) })
	return out["session"].(string), agent, toolPID, other.Process.Pid
}

func waitGone(t *testing.T, what string, pid int) {
	t.Helper()
	waitFor(t, fmt.Sprintf("%s (pid %d) to end", what, pid), func() bool { return !alive(pid) })
}

// Acceptance soak, 2026-11-06: after SIGTERM to codex, its `sleep 120` kept
// running with parent 1, in a process group of its own; the service
// signalled only the child's group. Stopping a turn now ends the child's
// whole tree, a tool in a session of its own included, and nothing else.
func TestStoppedTurnEndsItsTools(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		setsid bool
	}{
		// A tool in a group of its own stays in the child's session, which
		// counts at once.
		{"own group, stopped at once", false},
		// A tool in a session of its own is found through its parent, by a
		// poll that sees it before its agent stops.
		{"own session", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			svc := runService(t, home, nil, time.Second)
			tok := readToken(t, home)
			id, agent, tool, other := startToolRun(t, svc, tok, tc.setsid)
			if tc.setsid {
				tracked(t, svc, home, tok, id, tool)
			}
			// Stopped from outside, as the soak stopped codex.
			if err := syscall.Kill(agent, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			c := waitClosed(t, svc.store, id)
			if c.ExitCode == nil || *c.ExitCode != 143 {
				t.Fatalf("run.ended %+v, want exit 143", c)
			}
			// run.ended is stored after the tree has ended.
			if alive(tool) {
				t.Fatalf("the tool (pid %d) outlived its stopped agent", tool)
			}
			if !alive(other) {
				t.Fatal("a process outside the run's tree was stopped")
			}
		})
	}
}

func TestServiceStopEndsToolsOfRuns(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, time.Second)
	tok := readToken(t, home)
	id, _, tool, other := startToolRun(t, svc, tok, true)
	tracked(t, svc, home, tok, id, tool)
	svc.stop()
	waitGone(t, "the tool", tool) // stop returned, so this should hold at once
	if !alive(other) {
		t.Fatal("a process outside the run's tree was stopped")
	}
	st, err := store.Open(filepath.Join(home, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if c := closedEvent(runEvents(t, st, id)); c == nil || c.ExitCode == nil || *c.ExitCode != 143 {
		t.Fatalf("run.ended %+v, want exit 143", c)
	}
}

// A child that ends by itself ends what it left running too (0.6.16, the
// process sweep): a turn's end is the end of all it started. Before, only a
// stop ended the tree, and a finished turn's servers ran on. The tool here
// stays in the child's session, which the tree reads at the end; one that
// left the session is the process sweep's (TestXProcProcessSweep): /bin/sleep
// is one of Apple's, whose tag macOS does not show.
func TestFinishedTurnEndsItsTools(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, time.Second)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	tool := filepath.Join(t.TempDir(), "tool")
	ownEnv(t).Setenv("ABTEST_FAKE_TOOL", tool)
	ownEnv(t).Setenv("ABTEST_FAKE_TOOL_SETSID", "")
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "codex", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	waitClosed(t, svc.store, out["session"].(string))
	var agent, pid int
	b, _ := os.ReadFile(tool)
	if _, err := fmt.Sscanf(string(b), "%d %d", &agent, &pid); err != nil {
		t.Fatalf("tool file %q", b)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	// run.ended is stored after the tree has ended.
	if alive(pid) {
		t.Fatalf("a finished turn's tool (pid %d) outlived it", pid)
	}
}

// tracked waits until the tree of the session's running turn has taken the
// tool in: its poll saw it through its parent, the agent. The runner, a
// process of its own, says so in its log.
func tracked(t *testing.T, svc *service, home, tok, session string, tool int) {
	t.Helper()
	line := fmt.Sprintf("run.tree session=%s turn=%s pid=%d joined", session, turnOf(t, svc, tok, session).ID, tool)
	waitFor(t, "the turn's tree to take the tool in", func() bool {
		b, _ := os.ReadFile(filepath.Join(upRunnerState(home), "logs", "runner.log"))
		return strings.Contains(string(b), line)
	})
}

// turnOf is the one turn of session, from GET /api/v0/turns.
func turnOf(t *testing.T, svc *service, tok, session string) store.Turn {
	t.Helper()
	code, out := getAPI(t, svc, tok, "/api/v0/turns?session="+session)
	var list store.TurnList
	if err := json.Unmarshal([]byte(out), &list); code != http.StatusOK || err != nil || len(list.Turns) != 1 {
		t.Fatalf("GET /turns: %d %s", code, out)
	}
	return list.Turns[0]
}

// POST /api/v0/turns/{id}/stop ends the turn's whole tree, a tool in a
// session of its own included, and nothing else. Its run.ended and the
// turn list say the person stopped it. A child that ignores SIGTERM gets
// SIGKILL after the grace period. Once it has ended, a stop gets 409; a turn
// no event names gets 404.
func TestStopRouteEndsTheTurnsTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		ignoreTerm bool // the agent ignores SIGTERM, and so its tool
		toolOnly   bool // only the tool does
		want       int
	}{
		{"agent stops on SIGTERM", false, false, 143},
		{"agent ignores SIGTERM", true, false, 137},
		{"only the tool ignores SIGTERM", false, true, 143},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			svc := runService(t, home, nil, time.Second)
			tok := readToken(t, home)
			if tc.ignoreTerm {
				ownEnv(t).Setenv("ABTEST_FAKE_IGNORE_TERM", "1")
			}
			if tc.toolOnly {
				ownEnv(t).Setenv("ABTEST_FAKE_TOOL_IGNORE_TERM", "1")
			}
			id, agent, tool, other := startToolRun(t, svc, tok, true)
			tracked(t, svc, home, tok, id, tool)
			turn := turnOf(t, svc, tok, id).ID
			// A process with the turn's tag that is not in its tree: only
			// the tag sweep finds it. The test starts it, so no poll of the
			// tree can have taken it in.
			stray := tagged(t, proctag.Turn+"="+turn)
			// Two stops at once, and the turn stops once. The first to
			// arrive gets 202. Nothing makes the second arrive before the
			// turn ends: an agent that obeys SIGTERM ends within about one
			// heartbeat of the first stop, and a stop after that gets 409.
			// One that ignores SIGTERM runs on for the grace period, so
			// there both get 202.
			codes := make(chan int, 2)
			for i := 0; i < 2; i++ {
				go func() {
					code, _, _ := postAPI(t, svc, tok, "/api/v0/turns/"+turn+"/stop", nil)
					codes <- code
				}()
			}
			accepted := 0
			for i := 0; i < 2; i++ {
				switch code := <-codes; {
				case code == http.StatusAccepted:
					accepted++
				case code == http.StatusConflict && !tc.ignoreTerm:
				default:
					t.Errorf("stop: %d, want 202", code)
				}
			}
			if accepted == 0 {
				t.Error("no stop got 202")
			}
			c := waitClosed(t, svc.store, id)
			if c.ExitCode == nil || *c.ExitCode != tc.want || !c.Stopped {
				t.Fatalf("run.ended %+v, want exit %d and stopped", c, tc.want)
			}
			if alive(agent) || alive(tool) {
				t.Fatalf("the agent (pid %d) or its tool (pid %d) outlived the stop", agent, tool)
			}
			if alive(stray) {
				t.Fatalf("a process that carries the turn's tag (pid %d) outlived the stop", stray)
			}
			b, err := os.ReadFile(filepath.Join(upRunnerState(home), "logs", "runner.log"))
			if err != nil {
				t.Fatal(err)
			}
			ignores := 0
			if tc.ignoreTerm || tc.toolOnly {
				ignores = tool
			}
			endedAtOneDeadline(t, string(b), turn, "stop", ignores, stray)
			if !alive(other) {
				t.Fatal("a process outside the turn's tree was stopped")
			}
			if tr := turnOf(t, svc, tok, id); !tr.Stopped || tr.State != store.TurnCanceled {
				t.Errorf("listed turn %+v, want stopped", tr)
			}
			if code, _, raw := postAPI(t, svc, tok, "/api/v0/turns/"+turn+"/stop", nil); code != http.StatusConflict {
				t.Errorf("stop after it ended: %d %s, want 409", code, raw)
			}
			if code, _, raw := postAPI(t, svc, tok, "/api/v0/turns/t_0000000000000000/stop", nil); code != http.StatusNotFound {
				t.Errorf("stop of an unknown turn: %d %s, want 404", code, raw)
			}
		})
	}
}

// endedAtOneDeadline checks the log of a turn or command that has ended. why
// is the line its end began with ("stop" for run.stop), or "" when its child
// ended by itself. Every deadline its lines name is the same instant, so
// nothing got a second grace period, whether its tree found the process
// (run.kill, issue #302) or its tag did (run.sweep). stray, which only the tag
// finds, got SIGTERM (when, is run.TestEndTellsWhatOnlyItsTagFinds). tool, when not 0, ignores
// SIGTERM and got SIGKILL. Each line is written before the end is, so all of
// them are there by then. The deadlines are compared with each other, as the
// log holds them; no clock is read.
func endedAtOneDeadline(t *testing.T, log, turn, why string, tool, stray int) {
	t.Helper()
	var deadline string
	began, warned, killed, swept := 0, false, false, false
	for _, k := range regexp.MustCompile(`run\.(\w+) (?:session=\S+ )?turn=`+turn+` (.*)`).FindAllStringSubmatch(log, -1) {
		f := map[string]string{}
		for _, kv := range strings.Fields(k[2]) {
			name, v, _ := strings.Cut(kv, "=")
			f[name] = v
		}
		at := f["kill_at"] + f["due"] // a line has one of the two
		if at == "" {
			continue // no line of its end
		}
		if deadline == "" {
			deadline = at
		}
		if at != deadline {
			t.Errorf("a second deadline, %s, after %s: %s", at, deadline, k[0])
		}
		has := func(pid int) bool { return slices.Contains(strings.Split(f["pids"], ","), strconv.Itoa(pid)) }
		switch k[1] {
		case why:
			began++
		case "term":
			warned = warned || has(stray)
		case "kill":
			if f["pids"] == "" {
				t.Errorf("a run.kill line names no process: %s", k[0])
			}
			killed = killed || has(tool)
		case "sweep":
			swept = true
		}
	}
	if why != "" && began != 1 {
		t.Errorf("%d run.%s lines with a deadline, want 1", began, why)
	}
	if !warned {
		t.Errorf("no run.term line names the process outside the tree (pid %d): it got no SIGTERM", stray)
	}
	if tool != 0 && !killed {
		t.Errorf("no run.kill line names the tool (pid %d), which ignores SIGTERM", tool)
	}
	if !swept {
		t.Error("no run.sweep line: the tag sweep did not see the process outside the tree end")
	}
	if t.Failed() {
		t.Logf("the log:\n%s", log)
	}
}

// Every way a turn ends has one deadline, with an agent that ends on SIGTERM
// and leaves a tool that ignores it, and with one that ignores it too. Before,
// only a stop had: the rest gave what outlived the child a second grace
// period, logged no SIGKILL, and a process only the tag finds got its first
// signal after the tree had ended.
func TestEveryEndHasOneDeadline(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		why string // "" for a child that ends by itself
		end func(e *engine.Engine, turn string)
	}{
		{"stop", func(e *engine.Engine, turn string) { e.Stop(turn) }},
		{"interrupt", func(e *engine.Engine, turn string) { e.Interrupt(turn) }},
		{"shutdown", func(e *engine.Engine, _ string) { e.StopAll() }},
		{"lingered", nil},
		{"", nil},
	} {
		for _, stubborn := range []bool{false, true} {
			if tc.why == "" && stubborn {
				continue // it ends by itself: no signal reaches it
			}
			t.Run(fmt.Sprintf("why=%s stubborn=%t", tc.why, stubborn), func(t *testing.T) {
				folder := realTemp(t)
				// The tool says through the fifo that it ignores SIGTERM;
				// only then is its pid written, and the result after that.
				script := "mkfifo ready; (trap '' TERM; echo > ready; exec sleep 100000) >/dev/null 2>&1 & read x < ready; echo $! > pid.tmp; mv pid.tmp pid; "
				if stubborn {
					script = "trap '' TERM; " + script
				}
				doneGrace := time.Hour
				switch tc.why {
				case "lingered":
					doneGrace = 50 * time.Millisecond
					script += `echo '{"type":"result","session_id":"s1","result":"done"}'; wait`
				case "":
					script += "exit 0"
				default:
					script += "wait"
				}
				st, err := store.Open(filepath.Join(realTemp(t), "events.db"))
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { st.Close() })
				var mu sync.Mutex
				var log strings.Builder
				eng, err := engine.New(engine.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: t.TempDir() + "/ab", TurnTempOwner: "test",
					Settings: settings.NewFiles(realTemp(t)), RunGrace: 200 * time.Millisecond, DoneGrace: doneGrace,
					Logf: func(f string, a ...any) { mu.Lock(); fmt.Fprintf(&log, f+"\n", a...); mu.Unlock() },
					Wire: func(string, string, engine.Access) (engine.Launch, error) {
						return engine.Launch{Path: "/bin/sh", Args: []string{"-c", script}}, nil
					}})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(eng.StopAll)
				turn := "t_1" + turnSuffix(t)
				// Outside the turn's tree, with its tag, before the turn
				// starts: it is there whenever the end begins.
				stray := tagged(t, proctag.Turn+"="+turn)
				tn, err := eng.Start(engine.Request{Harness: "claude", NewSession: "s1", Turn: turn, Folder: folder, Prompt: "hi"})
				if err != nil {
					t.Fatal(err)
				}
				tool := 0
				waitFor(t, "the turn's tool to ignore SIGTERM", func() bool {
					if b, err := os.ReadFile(filepath.Join(folder, "pid")); err == nil {
						tool, _ = strconv.Atoi(strings.TrimSpace(string(b)))
					}
					return tool > 0
				})
				t.Cleanup(func() { _ = syscall.Kill(tool, syscall.SIGKILL) })
				if tc.end != nil {
					tc.end(eng, turn)
				}
				testwait.Recv(t, "the turn to end", tn.Done())
				if end := tn.Ended(); end.Stopped != (tc.why == "stop") {
					t.Errorf("the turn ended %+v, want stopped only for a stop", end)
				}
				if alive(tool) || alive(stray) {
					t.Fatalf("the turn's tool (pid %d) or a process with its tag (pid %d) outlived it", tool, stray)
				}
				mu.Lock()
				defer mu.Unlock()
				endedAtOneDeadline(t, log.String(), turn, tc.why, tool, stray)
			})
		}
	}
}

// A stopped command has one deadline as a stopped turn has: what it started
// that ignores SIGTERM, and a process only its tag finds, are both due their
// SIGKILL then. Before, its tree got a second grace period once its shell had
// exited, and its tag a third.
func TestStoppedCommandHasOneDeadline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	turn := fmt.Sprintf("c_%016x", time.Now().UnixNano())
	stray := tagged(t, proctag.Turn+"="+turn)
	var mu sync.Mutex
	var log strings.Builder
	stop, ended := make(chan struct{}), make(chan engine.CommandEnd, 1)
	go func() {
		// The child says through the fifo that it ignores SIGTERM; only then
		// is its pid written, which is what the stop waits for. It holds
		// none of the command's output: one that does keeps the command from
		// ending until the deadline, and the tree's own end finds nothing.
		ended <- engine.RunCommand(context.Background(), engine.Command{Dir: dir, Turn: turn, Grace: 100 * time.Millisecond, OutputMax: 1024,
			Line: "mkfifo ready; (trap '' TERM; echo > ready; exec sleep 100000) >/dev/null 2>&1 & read x < ready; echo $! > pid.tmp; mv pid.tmp pid; wait",
			Logf: func(f string, a ...any) { mu.Lock(); fmt.Fprintf(&log, f+"\n", a...); mu.Unlock() }}, stop)
	}()
	var child int
	waitFor(t, "the command's child to ignore SIGTERM", func() bool {
		b, err := os.ReadFile(filepath.Join(dir, "pid"))
		if err == nil {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		return child > 0
	})
	t.Cleanup(func() { _ = syscall.Kill(child, syscall.SIGKILL) })
	close(stop)
	if end := testwait.Recv(t, "the command to end", ended); !end.Stopped {
		t.Fatalf("the command ended %+v, want stopped", end)
	}
	if alive(child) || alive(stray) {
		t.Fatalf("the command's child (pid %d) or a process with its tag (pid %d) outlived the stop", child, stray)
	}
	mu.Lock()
	defer mu.Unlock()
	endedAtOneDeadline(t, log.String(), turn, "stop", child, stray)
}
