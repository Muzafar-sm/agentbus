//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// A turn held open by its own background process, across processes: control
// and a separate runner. The agent writes its harness's end of the turn (its
// result line), then waits on a process it started, as Claude Code waited 36
// minutes on a background make gate after its turn's result and held the
// workspace's lane (2026-12-12). The run ends a grace after that line
// (run.DoneGrace, made short here), as its harness ended it: the turn reads
// completed, its run.ended says lingered, and the process it waited on is
// stopped with it. Before, the run waited for the agent's exit, which never
// came, so the turn read working until the test's own timeout.
func TestXProcLingeringTurnEndsAfterItsResult(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "notes.md"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(t.TempDir(), "holder.pid")
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir()}
	loginFake(t)
	// Its own control, which the test may stop and start (whileStopped).
	ctlEnv := append(ownEnv(t).Environ(), usedHome(t, x.serverHome))
	addr, ctl, ctlDone := x.spawnProc(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"}, ctlEnv, reListening)
	x.control = &xControl{env: ctlEnv, cmd: ctl, done: ctlDone, more: []string{"-replay=false"}}
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	// The runner's grace, read by the runner (the agent gets no AGENTBUS_
	// variable), and the agent's linger.
	x.setAgentEnv("AGENTBUS_TEST_DONE_GRACE_MS=200", "ABTEST_FAKE_LINGER="+pidFile,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","session_id":"linger","result":"done"}`+"\n")
	home := t.TempDir()
	signInRunner(t, x.base, x.tok, home, "far")
	x.startSweepRunner(t, home, folder)
	x.waitFolders(1)
	f := x.folders()[0]

	var w struct{ Workspace string }
	w.Workspace = x.directWorkspace(f)
	var code int
	var raw []byte
	code, raw = x.post("/api/v0/sessions", map[string]any{"workspace": w.Workspace})
	var s struct {
		Session string `json:"session"`
	}
	if code != 201 || json.Unmarshal(raw, &s) != nil {
		t.Fatalf("session: %d %s", code, raw)
	}
	code, st := x.startTurnX(map[string]any{"session": s.Session, "agent": "claude", "prompt": "work"})
	if code/100 != 2 {
		t.Fatalf("turn: %d %+v", code, st)
	}
	waitFor(t, "the agent's background process to start", func() bool { _, err := os.Stat(pidFile); return err == nil })
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	holder, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if holder == 0 {
		t.Fatalf("the holder's pid file reads %q", b)
	}
	t.Cleanup(func() { _ = syscall.Kill(holder, syscall.SIGKILL) })

	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the lingering turn ended %s (%s), want completed: its harness ended it", state, why)
	}
	waitFor(t, "the process the agent waited on to be stopped", func() bool { return !alive(holder) })

	code, raw = x.get("/api/v0/sessions/" + s.Session + "/events")
	var page struct {
		Events []struct {
			Kind     string `json:"kind"`
			Turn     string `json:"turn"`
			Lingered bool   `json:"lingered"`
			State    string `json:"state"`
		} `json:"events"`
	}
	if code != 200 || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("events: %d %s", code, raw)
	}
	found := false
	for _, e := range page.Events {
		if e.Kind == "run.ended" && e.Turn == st.Turn {
			found = true
			if !e.Lingered || e.State != "finished" {
				t.Fatalf("run.ended: lingered %t state %q, want lingered and finished", e.Lingered, e.State)
			}
		}
	}
	if !found {
		t.Fatalf("no run.ended of %s in the record: %s", st.Turn, raw)
	}
}
