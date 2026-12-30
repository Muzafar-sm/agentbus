//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/wall"
)

// agentbus up on a machine with no srt, across real processes: up is the
// built binary and its built-in runner the process up starts. up says, where
// it was started, that turns in the box cannot start on the runner's
// machine and why, in the words of the runner's wall report, before any
// turn; control lists the same report (GET /api/v0/runners, wall.problem);
// and a turn in the box ends failed
// with that reason before it starts. Before, a source build learned it only
// from its first failed turn (#451).
func TestXProcUpSaysTheWallProblem(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	home := t.TempDir()
	folder := t.TempDir()
	env := append(ownEnv(t).Environ(),
		usedHome(t, home),
		// The fake agents and the system's own folders: no srt.
		"PATH="+fakeAgentOnlyDir(t, "claude")+string(os.PathListSeparator)+"/usr/bin:/bin",
		"ABTEST_FAKE_AGENT=1", "ABTEST_FAKE_MARK=made.txt",
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=",
	)
	up := startUp(t, bin, "up", "", env)
	t.Cleanup(func() { waitRunnerGone(t, home, up.addr) })
	t.Cleanup(func() {
		if t.Failed() {
			for _, f := range []string{"service.log", "runner.out"} {
				b, _ := os.ReadFile(filepath.Join(home, "logs", f))
				t.Logf("%s:\n%s", f, b)
			}
		}
	})
	x := &xproc{t: t, bin: bin, serverHome: home, base: "http://" + up.addr, tok: readToken(t, home)}
	var name string
	var w map[string]any
	waitFor(t, "the runner's wall report", func() bool { name, w = onlyWall(t, x); return w != nil })
	if w["problem"] != wall.NotInstalled {
		t.Fatalf("control lists the runner's wall as %v", w)
	}
	said := "Turns in the box cannot start on " + name + ": " + wall.NotInstalled + ". Turns with no box still run"
	waitFor(t, "up to say the wall problem", func() bool { return up.says(said) })
	boxed := boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"})
	code, st := x.startTurnX(map[string]any{"agent": boxed, "folder": folder, "prompt": "hi"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	want := "this turn must run in a copy wall, and this runner cannot build one: " + wall.NotInstalled
	var state, why string
	waitFor(t, "the boxed turn to end", func() bool { state, why = x.turnOf(st.Turn); return state == "failed" || state == "completed" })
	if state != "failed" || why != want {
		t.Fatalf("the boxed turn: %s %q, want failed with %q", state, why, want)
	}
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); !os.IsNotExist(err) {
		t.Fatalf("the agent ran in %s", folder)
	}

	up.stop(t)
	n := 0
	for _, l := range up.said { // up has stopped: every line is in
		if strings.Contains(l, said) {
			n++
		}
	}
	if n != 1 {
		t.Errorf("up said the wall problem %d times, want once", n)
	}
}

// onlyWall is the name and the wall report of the one runner control lists;
// "" and nil before it is listed.
func onlyWall(t *testing.T, x *xproc) (string, map[string]any) {
	t.Helper()
	code, raw := x.get("/api/v0/runners")
	var l struct {
		Runners []struct {
			Name string         `json:"name"`
			Wall map[string]any `json:"wall"`
		} `json:"runners"`
	}
	if code != 200 || json.Unmarshal(raw, &l) != nil || len(l.Runners) > 1 {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	if len(l.Runners) == 0 {
		return "", nil
	}
	return l.Runners[0].Name, l.Runners[0].Wall
}
