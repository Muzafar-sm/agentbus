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

	"github.com/staysup/agentbus/proctag"
)

// A turn's processes, across processes: control and a separate runner.
// GET /api/v0/turns/{id}/processes lists a process the turn left running,
// one that left its tree, with its command line, while the turn runs; once
// the turn has ended, which stops it, the route reads it as not running: it
// is no longer listed.
func TestXProcTurnProcesses(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	pids, gate := t.TempDir(), filepath.Join(t.TempDir(), "go")
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir()}
	loginFake(t)
	addr := x.spawn(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"},
		append(ownEnv(t).Environ(), usedHome(t, x.serverHome)), reListening)
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	x.setAgentEnv("ABTEST_FAKE_DETACH="+pids, "ABTEST_FAKE_WAIT="+gate,
		`ABTEST_FAKE_STDOUT={"type":"result","session_id":"procs","result":"done"}`)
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
	// The agent leaves a holder that has left its tree, then waits for gate.
	pidFile := filepath.Join(pids, st.Turn+".pid")
	waitFor(t, "the turn's holder to start", func() bool { _, err := os.Stat(pidFile); return err == nil })
	b, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	holder, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if holder == 0 {
		t.Fatalf("the holder's pid file reads %q", b)
	}
	t.Cleanup(func() { _ = syscall.Kill(holder, syscall.SIGKILL) })
	// Its command line as its machine reads it, to compare with the route's.
	var want string
	for _, p := range mustList(t) {
		if p.PID == holder {
			want = strings.Join(p.Args, " ")
		}
	}
	if want == "" {
		t.Fatalf("the holder (pid %d) carries no tag of its turn", holder)
	}

	type proc struct {
		PID     int    `json:"pid"`
		Command string `json:"command"`
		Started string `json:"started"`
		Seconds int64  `json:"seconds"`
	}
	var got struct {
		Turn      string `json:"turn"`
		Machine   string `json:"machine"`
		Ended     bool   `json:"ended"`
		Processes []proc `json:"processes"`
	}
	read := func() {
		t.Helper()
		code, raw := x.get("/api/v0/turns/" + st.Turn + "/processes")
		got.Processes = nil
		if code != 200 || json.Unmarshal(raw, &got) != nil {
			t.Fatalf("GET processes: %d %s", code, raw)
		}
	}
	listed := func() (proc, bool) {
		for _, p := range got.Processes {
			if p.PID == holder {
				return p, true
			}
		}
		return proc{}, false
	}

	read()
	p, ok := listed()
	if !ok || got.Ended || got.Turn != st.Turn || got.Machine != f.Machine {
		t.Fatalf("while the turn runs: %+v, want the holder (pid %d) running on %s", got, holder, f.Machine)
	}
	if p.Command != want || p.Started == "" || p.Seconds < 0 {
		t.Fatalf("the holder as listed: %+v, want command %q with its start", p, want)
	}

	// The turn ends, and its end stops what it started.
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn to finish", func() bool { return x.turnState(st.Turn) == "completed" })
	read()
	if _, ok := listed(); ok || !got.Ended {
		t.Fatalf("after the turn's end: %+v, want ended with the holder (pid %d) not listed", got, holder)
	}
	if alive(holder) {
		t.Fatalf("the holder (pid %d) outlived its turn", holder)
	}
}

func mustList(t *testing.T) []proctag.Proc {
	t.Helper()
	ps, err := proctag.List()
	if err != nil {
		t.Fatal(err)
	}
	return ps
}
