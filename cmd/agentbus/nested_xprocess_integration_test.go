//go:build integration

package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// AgentBus started inside a turn, across processes: control and a separate
// runner whose own environment carries an outer turn's tag, as a scratch
// agentbus up a builder starts from its turn does. That runner's turn leaves
// a process that has left its tree. The process carries its own turn's tag,
// and the outer turn as AGENTBUS_WITHIN, so the outer turn's end (its
// runner's stopTagged, done here by the test) stops it, even while the inner
// runner that would have stopped it is still there or long gone. Before, the
// inner runner dropped every AGENTBUS_ variable it inherited, so nothing
// started under a scratch up carried the outer turn, and five scratch
// services' work ran on for 80 minutes after the builder's turn (2026-12-14).
func TestXProcNestedTurnCarriesTheOuterTurn(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "notes.md"), []byte("notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	outer := "t_" + hex.EncodeToString(b)
	pids, gate := t.TempDir(), filepath.Join(t.TempDir(), "go")
	t.Cleanup(func() { _ = os.WriteFile(gate, nil, 0o600) })
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir()}
	loginFake(t)
	// Its own control, which the test may stop and start (whileStopped).
	ctlEnv := append(ownEnv(t).Environ(), usedHome(t, x.serverHome))
	addr, ctl, ctlDone := x.spawnProc(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"}, ctlEnv, reListening)
	x.control = &xControl{env: ctlEnv, cmd: ctl, done: ctlDone, more: []string{"-replay=false"}}
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	// The runner's environment carries the outer turn's tag (the agent gets
	// no AGENTBUS_ variable of the runner's: turnEnv).
	x.setAgentEnv(proctag.Turn+"="+outer, "ABTEST_FAKE_DETACH="+pids, "ABTEST_FAKE_WAIT="+gate,
		`ABTEST_FAKE_STDOUT={"type":"result","session_id":"nested","result":"done"}`)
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
	pidFile := filepath.Join(pids, st.Turn+".pid")
	waitFor(t, "the inner turn's holder to start", func() bool { _, err := os.Stat(pidFile); return err == nil })
	pb, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	holder, _ := strconv.Atoi(strings.TrimSpace(string(pb)))
	if holder == 0 {
		t.Fatalf("the holder's pid file reads %q", pb)
	}
	t.Cleanup(func() { _ = syscall.Kill(holder, syscall.SIGKILL) })

	var got proctag.Proc
	waitFor(t, "the holder to read as tagged", func() bool {
		ps, _ := proctag.List()
		for _, p := range ps {
			if p.PID == holder {
				got = p
				return true
			}
		}
		return false
	})
	if got.Turn != st.Turn || !slices.Contains(got.Within, outer) {
		t.Fatalf("the holder carries turn %q within %q, want its own turn %s within the outer turn %s", got.Turn, got.Within, st.Turn, outer)
	}
	// The outer turn ends: its runner stops what carries it.
	if st := proctag.Stop(func(p proctag.Proc) bool { return p.Of(outer) }, 2*time.Second); st.Signalled == 0 {
		t.Fatal("the outer turn's end stopped nothing")
	}
	waitFor(t, "the holder to be stopped", func() bool { return !alive(holder) })
}
