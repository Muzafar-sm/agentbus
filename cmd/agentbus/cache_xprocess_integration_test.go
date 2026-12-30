//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
)

// An agent's build cache on a runner (#848), with control and the runner a
// process each. What a turn leaves in it, the agent's next turns find, in
// sessions of their own: in scratch, in a folder as it is, in a copy, and in a
// command the agent hands over. Another agent's turn finds nothing of it. The
// agent's removal takes it, though the agent works in the person's home, and
// leaves the other agent's.
func TestXProcAnAgentsCacheStaysWarm(t *testing.T) {
	t.Parallel()
	folder, out := folderWith(t), t.TempDir()
	x := startServerEnv(t, nil, "claude")
	one, two := boxAgent(t, x, "One", ""), boxAgent(t, x, "Two", "")
	// Each turn says which turns' marks its cache holds, then leaves its own.
	mark := func(name string) string {
		return `mkdir -p "$GOCACHE"; ls "$GOCACHE" | tr '\n' ' ' > ` + filepath.Join(out, name) + `; : > "$GOCACHE/` + name + `"`
	}
	type step struct {
		Sh string `json:"sh"`
	}
	steps := map[string][]step{}
	for _, n := range []string{"a-scratch", "b-scratch", "c-folder", "d-again", "e-other", "f-asks"} {
		steps[n] = []step{{Sh: mark(n)}}
	}
	raw, _ := json.Marshal(steps)
	command, _ := json.Marshal(map[string]any{"name": "run_command", "arguments": map[string]any{"command": mark("g-command")}})
	answer := filepath.Join(t.TempDir(), "mcp-out")
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(raw), "ABTEST_FAKE_MCP_PROMPT=f-asks", "ABTEST_FAKE_MCP="+string(command), "ABTEST_FAKE_MCP_OUT="+answer)
	x.addRunner("far", folder)
	in := func(agent, prompt string) {
		t.Helper()
		body := map[string]any{"folder_ref": folders.Ref(folder), "machine": x.folders()[0].Machine, "agent": agent, "prompt": prompt}
		code, st := x.startTurnX(body)
		if code/100 != 2 {
			t.Fatalf("%s: %d %+v", prompt, code, st)
		}
		if state, why := waitEndedState(t, x, st.Turn); state != queue.TurnCompleted {
			t.Fatalf("%s: %s %q", prompt, state, why)
		}
	}
	saw := func(name, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(out, name))
		if got := strings.TrimSpace(string(b)); err != nil || got != want {
			t.Errorf("%s found %q (%v) in its cache, want %q", name, got, err, want)
		}
	}
	firstOf(t, x, one, "a-scratch")
	firstOf(t, x, one, "b-scratch")
	in(one, "c-folder")
	in(one, "d-again")
	firstOf(t, x, two, "e-other")
	firstOf(t, x, one, "f-asks")
	if state, why := waitEndedState(t, x, commandOf(t, answer)); state != queue.TurnCompleted {
		t.Fatalf("the command: %s %q", state, why)
	}
	saw("a-scratch", "")
	saw("b-scratch", "a-scratch")
	saw("c-folder", "a-scratch b-scratch")
	saw("d-again", "a-scratch b-scratch c-folder")
	saw("e-other", "")
	saw("f-asks", "a-scratch b-scratch c-folder d-again")
	saw("g-command", "a-scratch b-scratch c-folder d-again f-asks")

	caches := cachesIn(workOf(x.runnerHomes["far"]))
	if dirs, _ := os.ReadDir(caches); len(dirs) != 2 {
		t.Fatalf("caches %v, want one for each agent", dirs)
	}
	if code, b := doAs(t, x, x.tok, "DELETE", "/api/v0/agents/"+one, nil); code/100 != 2 {
		t.Fatalf("removing the agent: %d %s", code, b)
	}
	waitFor(t, "the removed agent's cache to go", func() bool {
		dirs, _ := os.ReadDir(caches)
		return len(dirs) == 1
	})
	if left, _ := filepath.Glob(filepath.Join(caches, "*", "go-build", "e-other")); len(left) != 1 {
		t.Errorf("the other agent's cache went: %v", left)
	}
}
