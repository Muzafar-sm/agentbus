//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// An ask with scratch own, with control and two runners each a process of its
// own: the asked agent gets an empty scratch of its own on the asking turn's
// machine, never on the other, though the other is free and makes scratch
// folders too. An API key's scratch own with on goes to the machine it names.
func TestXProcScratchOwnOpensOnTheAskersMachine(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	lead, helper := boxAgent(t, x, "Lead", ""), boxAgent(t, x, "Helper", "")
	args, _ := json.Marshal(map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": helper, "prompt": "help", "scratch": "own"}})
	out := filepath.Join(t.TempDir(), "mcp-out")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_MCP_PROMPT=ask it", "ABTEST_FAKE_MCP="+string(args), "ABTEST_FAKE_MCP_OUT="+out)
	folder := t.TempDir()
	// The asker works in a folder only "one" holds, so its turn runs there.
	x.addRunner("one", folder)
	x.addRunner("two")
	f := x.folders()[0]
	session, _ := sessionIn(t, x, f)
	asker := startAs(t, x, x.tok, session, lead, "ask it")
	if state, why := waitEndedState(t, x, asker.Turn); state != queue.TurnCompleted {
		t.Fatalf("the asking turn: %s %q", state, why)
	}
	if _, m := x.turnMachine(asker.Turn); m != f.Machine {
		t.Fatalf("the asking turn ran on %q, want %q", m, f.Machine)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(b), " ")
	isErr, text := mcpReply(t, 200, []byte(body))
	if isErr {
		t.Fatalf("ask_agent with scratch own: %s", text)
	}
	asked := askedTurn(t, text)
	if state, why := waitEndedState(t, x, asked.Turn); state != queue.TurnCompleted {
		t.Fatalf("the asked turn: %s %q", state, why)
	}
	if _, m := x.turnMachine(asked.Turn); m != f.Machine {
		t.Errorf("the asked turn ran on %q, want the asker's machine %q", m, f.Machine)
	}
	dir, there := scratchOn(x, "one", asked.Session)
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); !there || err != nil {
		t.Errorf("what the asked turn wrote is not in its scratch on the asker's machine: %v", err)
	}
	if _, there := scratchOn(x, "two", asked.Session); there {
		t.Error("the scratch own is on the other machine")
	}
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); err != nil {
		t.Errorf("the asker's own turn wrote nothing in its folder: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("the scratch own holds %d entries, want the asked turn's one file alone", len(entries))
	}

	// An API key's, sent to the other machine by on.
	code, raw := x.post("/api/v0/turns", map[string]any{"agent": helper, "prompt": "there", "scratch": "own", "on": "two"})
	var st turnStart
	if code != 202 || json.Unmarshal(raw, &st) != nil || st.Turn == "" {
		t.Fatalf("scratch own on two: %d %s", code, raw)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != queue.TurnCompleted {
		t.Fatalf("the turn on two: %s %q", state, why)
	}
	if _, there := scratchOn(x, "two", st.Session); !there {
		t.Error("scratch own with on two is not on two")
	}
	if _, there := scratchOn(x, "one", st.Session); there {
		t.Error("scratch own with on two is on one")
	}
}
