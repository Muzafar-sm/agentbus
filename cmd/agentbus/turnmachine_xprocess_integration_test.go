//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// turnMachine is turn's state and machine on control, read alone and in the
// list, which must agree on the machine.
func (x *xproc) turnMachine(turn string) (state, machine string) {
	x.t.Helper()
	type row struct {
		ID      string `json:"id"`
		State   string `json:"state"`
		Machine string `json:"machine"`
	}
	var one struct {
		Turn row `json:"turn"`
	}
	var list struct {
		Turns []row `json:"turns"`
	}
	if code, b := x.get("/api/v0/turns/" + turn); code != 200 || json.Unmarshal(b, &one) != nil {
		x.t.Fatalf("GET the turn: %d %s", code, b)
	}
	code, b := x.get("/api/v0/turns")
	if code != 200 || json.Unmarshal(b, &list) != nil {
		x.t.Fatalf("GET the turns: %d %s", code, b)
	}
	for _, r := range list.Turns {
		if r.ID == turn {
			if r.Machine != one.Turn.Machine {
				x.t.Fatalf("turn %s: machine %q in the list, %q alone", turn, r.Machine, one.Turn.Machine)
			}
			return one.Turn.State, one.Turn.Machine
		}
	}
	x.t.Fatalf("the list lacks turn %s: %s", turn, b)
	return "", ""
}

// Across control and two separate runners, a turn names the machine it runs
// on while it runs, the one behind it in its workspace while it waits, and
// both once ended and once that machine is removed.
func TestXProcATurnNamesItsMachine(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clock, release := filepath.Join(dir, "clock"), filepath.Join(dir, "release")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock})
	x.setAgentEnv("ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_WAIT_PROMPT=hold",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	heard := x.follow()
	far := x.startRunner(x.base, "far", t.TempDir())
	f := x.folders()[0]
	x.addRunner("near", t.TempDir())

	session, ws := sessionIn(t, x, f)
	code, runs := x.startTurnX(map[string]any{"session": session, "agent": "claude", "prompt": "hold"})
	if code/100 != 2 {
		t.Fatalf("the first turn: %d %+v", code, runs)
	}
	// The list holds a turn a runner started on from its turn.started; before
	// that, while its place is made, only the single read does.
	waitFor(t, "the first turn to start", func() bool {
		return slices.ContainsFunc(heard(), func(e event.Event) bool { return e.Kind == event.TurnStarted && e.Turn == runs.Turn })
	})
	if _, m := x.turnMachine(runs.Turn); m != f.Machine {
		t.Fatalf("the running turn: machine %q, want %q", m, f.Machine)
	}
	code, b := x.post("/api/v0/sessions", map[string]any{"workspace": ws})
	var second struct {
		Session string `json:"session"`
	}
	if code != 201 || json.Unmarshal(b, &second) != nil {
		t.Fatalf("a second session: %d %s", code, b)
	}
	code, waits := x.startTurnX(map[string]any{"session": second.Session, "agent": "claude", "prompt": "behind it"})
	if code/100 != 2 {
		t.Fatalf("the second turn: %d %+v", code, waits)
	}
	if s, m := x.turnMachine(waits.Turn); s != "submitted" || m != f.Machine {
		t.Fatalf("the waiting turn: %s, machine %q, want submitted, %q", s, m, f.Machine)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(runs.Turn, "completed")
	x.waitTurnEnd(waits.Turn, "completed")

	_ = far.Process.Signal(syscall.SIGTERM)
	_, _ = far.Process.Wait()
	moveClockOn(t, clock, 2*time.Minute)
	if code, b := x.do("POST", "/api/v0/runners/"+f.Machine+"/remove", nil); code != 204 {
		t.Fatalf("remove the machine: %d %s", code, b)
	}
	for _, turn := range []string{runs.Turn, waits.Turn} {
		if s, m := x.turnMachine(turn); s != "completed" || m != f.Machine {
			t.Fatalf("turn %s once its machine is removed: %s, machine %q, want completed, %q", turn, s, m, f.Machine)
		}
	}
}
