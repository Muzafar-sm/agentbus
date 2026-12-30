//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// A boxed scratch, with control and a runner each a process of its own: a
// key's scratch own whose agent runs in the box gets a wall started in the
// wall's own folder, with the scratch named for its starter, and its agent's
// write lands in the scratch. A scratch with no scratch own is walled as
// today, started in the scratch. Once its agent is changed to box: none, the
// boxed scratch's next turn ends failed, saying scratch: own on the record,
// and the agent never runs.
func TestXProcABoxedScratch(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_WALL_LOG="+log)
	x.addRunner("one")
	agent := boxAgent(t, x, "Builder", "")
	first := func(body map[string]any) (turnStart, wallLine) {
		t.Helper()
		before := len(wallLines(t, log))
		code, raw := x.post("/api/v0/turns", body)
		var st turnStart
		if code != 202 || json.Unmarshal(raw, &st) != nil || st.Turn == "" {
			t.Fatalf("POST /api/v0/turns %v: %d %s", body, code, raw)
		}
		if state, why := waitEndedState(t, x, st.Turn); state != queue.TurnCompleted {
			t.Fatalf("%v: %s %q", body, state, why)
		}
		walls := wallLines(t, log)
		if len(walls) != before+1 {
			t.Fatalf("%v: %d walls, want one more than %d", body, len(walls), before)
		}
		return st, walls[len(walls)-1]
	}

	own, w := first(map[string]any{"agent": agent, "prompt": "build", "scratch": "own"})
	// The runner works by its folder's real path (realRunnerFolder): on a
	// Mac the test's temp folder is under a link.
	spelled, there := scratchOn(x, "one", own.Session)
	if !there {
		t.Fatalf("no scratch of %s on the runner", own.Session)
	}
	dir, _ := filepath.EvalSymlinks(spelled)
	if w.In != dir {
		t.Errorf("the boxed scratch's starter was told %q, want %s", w.In, dir)
	}
	if wd, _ := filepath.EvalSymlinks(w.Dir); wd == dir || strings.HasPrefix(wd, dir+string(filepath.Separator)) {
		t.Errorf("the boxed scratch's wall started in %s, in the scratch, not in its own folder", w.Dir)
	}
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err != nil {
		t.Errorf("the agent's write is not in the scratch: %v", err)
	}

	plain, w := first(map[string]any{"agent": agent, "prompt": "plain"})
	pspelled, _ := scratchOn(x, "one", plain.Session)
	pdir, _ := filepath.EvalSymlinks(pspelled)
	if wd, _ := filepath.EvalSymlinks(w.Dir); w.In != "" || wd != pdir {
		t.Errorf("a scratch with no scratch own: wall in %s told %q, want started in %s as today", w.Dir, w.In, pdir)
	}

	if code, raw := x.do("PUT", "/api/v0/agents/"+agent, map[string]any{"name": "Builder", "mode": "direct", "harness": "claude", "access": "subscription", "box": "none"}); code != 200 {
		t.Fatalf("change the agent to box: none: %d %s", code, raw)
	}
	_ = os.Remove(filepath.Join(dir, "made.txt"))
	turn := startAs(t, x, x.tok, own.Session, agent, "again").Turn
	if state, _ := waitEndedState(t, x, turn); state != queue.TurnFailed {
		t.Fatalf("an agent of box: none in the boxed scratch: %s, want failed", state)
	}
	waitFor(t, "the refusal on the record", func() bool {
		return slices.ContainsFunc(x.onControl(event.TurnEnded), func(e event.Event) bool {
			return e.Turn == turn && strings.Contains(e.Error, "scratch: own")
		})
	})
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err == nil {
		t.Error("the agent of box: none ran in the boxed scratch")
	}
}

// A boxed scratch named as a person's folder, by its own path or through a
// link, takes no turn with no box: control's mark is on the scratch, and a
// folder's session does not see it, so the runner refuses by the real path
// (Codex on #863). A folder that is no scratch still takes the agent with no
// box.
func TestXProcABoxedScratchIsNoUnboxedFolder(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt")
	plain := t.TempDir()
	x.addRunner("one", plain)
	boxed, free := boxAgent(t, x, "Builder", ""), boxAgent(t, x, "Free", "none")
	code, raw := x.post("/api/v0/turns", map[string]any{"agent": boxed, "prompt": "build", "scratch": "own"})
	var own turnStart
	if code != 202 || json.Unmarshal(raw, &own) != nil || own.Turn == "" {
		t.Fatalf("scratch own: %d %s", code, raw)
	}
	if state, why := waitEndedState(t, x, own.Turn); state != queue.TurnCompleted {
		t.Fatalf("scratch own: %s %q", state, why)
	}
	dir, there := scratchOn(x, "one", own.Session)
	if !there {
		t.Fatal("no scratch on the runner")
	}
	made := filepath.Join(dir, "made.txt")
	link, sub := filepath.Join(t.TempDir(), "link"), filepath.Join(dir, "sub")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	machine := x.folders()[0].Machine
	run := func(folder, agent string) (state, why string) {
		t.Helper()
		code, st := x.startTurnX(map[string]any{"folder": folder, "machine": machine, "mode": "direct", "agent": agent, "prompt": "go"})
		if code/100 != 2 {
			t.Fatalf("a turn in %s: %d", folder, code)
		}
		return waitEndedState(t, x, st.Turn)
	}
	if err := os.Remove(made); err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{dir, link, sub} {
		if state, why := run(folder, free); state != queue.TurnFailed || !strings.Contains(why, "scratch") {
			t.Errorf("no box in %s: %s %q, want refused as a scratch", folder, state, why)
		}
		for _, p := range []string{made, filepath.Join(sub, "made.txt")} {
			if _, err := os.Stat(p); err == nil {
				t.Errorf("the agent with no box ran in %s", folder)
			}
		}
	}
	if state, why := run(plain, free); state != queue.TurnCompleted {
		t.Errorf("no box in a person's folder: %s %q, want completed as before", state, why)
	}
}

// A delivered result can be the first turn in a scratch own. It marks the
// scratch and runs on the machine the scratch was put on, as a first turn that
// was asked for does (Codex on #863).
func TestXProcADeliveryMarksTheBoxedScratch(t *testing.T) {
	t.Parallel()
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_WALL_LOG=" + log)
	x.addRunner("one", t.TempDir())
	x.addRunner("two", t.TempDir())
	agent := boxAgent(t, x, "Builder", "")
	open := func(body map[string]any) string {
		t.Helper()
		code, raw := x.post("/api/v0/sessions", body)
		var s struct {
			Session string `json:"session"`
		}
		if code != 201 || json.Unmarshal(raw, &s) != nil || s.Session == "" {
			t.Fatalf("POST /api/v0/sessions %v: %d %s", body, code, raw)
		}
		return s.Session
	}
	// One target on each machine, so a delivery that lost the machine cannot
	// pass on both.
	var targets []string
	machines := map[string]string{}
	for _, f := range x.folders() {
		s := open(map[string]any{"agent": agent, "scratch": "own", "machine": f.Machine})
		targets, machines[s] = append(targets, s), f.Machine
	}
	if len(targets) != 2 {
		t.Fatalf("%d machines, want 2", len(targets))
	}
	source := open(map[string]any{"agent": agent, "scratch": "own"})
	for _, s := range targets {
		if code, raw := x.post("/api/v0/ons", map[string]any{"event": "turn.completed", "filter": map[string]any{"session": source}, "session": s}); code != 201 {
			t.Fatalf("POST /api/v0/ons: %d %s", code, raw)
		}
	}
	startAs(t, x, x.tok, source, agent, "work")
	for _, s := range targets {
		var turn string
		waitFor(t, "the delivered turn", func() bool {
			for _, e := range x.sessionEvents(s) {
				if e.Kind == event.TurnStarted {
					turn = e.Turn
				}
			}
			return turn != ""
		})
		if state, why := waitEndedState(t, x, turn); state != queue.TurnCompleted {
			t.Fatalf("the delivered turn: %s %q", state, why)
		}
		if _, m := x.turnMachine(turn); m != machines[s] {
			t.Errorf("the delivery ran on %q, want the scratch's machine %q", m, machines[s])
		}
		next := startAs(t, x, x.tok, s, agent, "more").Turn
		if state, why := waitEndedState(t, x, next); state != queue.TurnCompleted {
			t.Fatalf("the next turn: %s %q", state, why)
		}
	}
	// Each target's wall, the delivery's and the next turn's, is lifted.
	lifted := map[string]int{}
	for _, w := range wallLines(t, log) {
		if w.In != "" {
			lifted[filepath.Base(w.In)]++
		}
	}
	for _, s := range targets {
		if lifted[s] != 2 {
			t.Errorf("session %s: %d walls started for a boxed scratch, want its 2 turns", s, lifted[s])
		}
	}
}
