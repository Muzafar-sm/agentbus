//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// A turn's saved process tree (0.7.1), across processes: control and a
// separate runner, which is stopped hard mid-turn. The turn's agent started
// /bin/sh with an empty environment, so it carries no tag on any system and
// only the saved tree finds it. A restarted runner leaves it while the record says the turn
// runs, and stops it once the record says the turn ended.
func TestXProcSavedTreeStopsAShellAfterARestart(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	clock := filepath.Join(t.TempDir(), "clock")
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir()}
	loginFake(t)
	addr := x.spawn(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"},
		append(ownEnv(t).Environ(), usedHome(t, x.serverHome), "AGENTBUS_TEST_CLOCK_SKEW_FILE="+clock), reListening)
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	// The shell reads a fifo only this test process writes to: it ends when
	// this process does, however it ends.
	shells := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(shells, "gate"), 0o600); err != nil {
		t.Fatal(err)
	}
	gate, err := os.OpenFile(filepath.Join(shells, "gate"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gate.Close() })
	release := filepath.Join(t.TempDir(), "go")
	x.setAgentEnv("ABTEST_FAKE_SHELL="+shells, "ABTEST_FAKE_WAIT="+release,
		`ABTEST_FAKE_STDOUT={"type":"result","session_id":"tree","result":"done"}`)
	home := t.TempDir()
	signInRunner(t, x.base, x.tok, home, "far")
	rn := x.startSweepRunner(t, home, folder)
	x.waitFolders(1)
	f := x.folders()[0]
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": f.Ref, "machine": f.Machine, "prompt": "work"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}

	// 1. The runner's saved tree names the shell.
	var sh int
	waitFor(t, "the agent to start its shell", func() bool {
		b, err := os.ReadFile(filepath.Join(shells, st.Turn+".sh"))
		sh, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		return err == nil && sh > 0
	})
	trees := filepath.Join(stateOf(home), "trees")
	waitFor(t, "the runner's saved tree to name the shell", func() bool { return savedMember(trees, st.Turn, sh) })
	// The shell has no environment, so the tag sweep cannot find it. Checked,
	// not assumed: if it could, this test would not show the saved tree's work.
	if ps, _ := proctag.List(); slices.ContainsFunc(ps, func(p proctag.Proc) bool { return p.PID == sh }) {
		t.Fatalf("the shell reads as tagged on %s: this test would not show the saved tree's work", runtime.GOOS)
	}

	// 2. The runner stops hard mid-turn; the agent, its runner gone, ends,
	// and the shell runs on with parent 1.
	rn.kill()
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. A new runner sweeps at once. The record says the turn runs, so the
	// shell stays.
	rn = x.startSweepRunner(t, home, folder)
	logged := func(line string) bool {
		b, _ := os.ReadFile(filepath.Join(stateOf(home), "logs", "service.log"))
		return strings.Contains(string(b), line)
	}
	waitFor(t, "the restarted runner to sweep the saved tree", func() bool { return logged("runner.sweep saved=1 ended=0") })
	if !alive(sh) {
		t.Fatal("the runner stopped a shell of a turn the record says still runs")
	}

	// 4. The lease runs out by control's clock, a step short of half a lease
	// at a time with a transaction after each (a stop asked again), so no step
	// reads as control away (queue.ExtendLeasesWhenAway).
	skew := time.Duration(0)
	if state, _ := waitEndedStateStepping(t, x, st.Turn, func() {
		skew += 10 * time.Second
		moveClockOn(t, clock, skew)
		x.post("/api/v0/turns/"+st.Turn+"/stop", nil)
	}); state == "completed" {
		t.Fatalf("the turn completed, though its runner was gone")
	}
	rn.stop()
	rn = x.startSweepRunner(t, home, folder)
	waitFor(t, "the restarted runner to stop the shell of the ended turn", func() bool { return !alive(sh) })
	waitFor(t, "the runner to log the saved tree it ended", func() bool { return logged("runner.sweep saved=1 ended=1") })
	waitFor(t, "the ended tree's file to go", func() bool { return !savedMember(trees, st.Turn, sh) })
}

// savedMember says whether a tree file of turn in dir names pid as a member.
func savedMember(dir, turn string, pid int) bool {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if !strings.HasPrefix(e.Name(), turn+".") || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
		var f struct {
			Members []struct {
				PID int `json:"pid"`
			} `json:"members"`
		}
		if json.Unmarshal(b, &f) == nil && slices.ContainsFunc(f.Members, func(m struct {
			PID int `json:"pid"`
		}) bool {
			return m.PID == pid
		}) {
			return true
		}
	}
	return false
}

// waitEndedStateStepping is waitEndedState that calls step before each look.
func waitEndedStateStepping(t *testing.T, x *xproc, turn string, step func()) (state, why string) {
	t.Helper()
	waitFor(t, "the turn ends", func() bool {
		step()
		state, why = x.turnOf(turn)
		return state != "working" && state != "submitted" && state != ""
	})
	return state, why
}
