//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/testwait"
)

// Identity reaches the record on control through a separate runner process.
// Both apps are called with the first turn's token, as real agents call them.
func TestXProcTurnEventIdentity(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude", "codex")
	report, release := filepath.Join(t.TempDir(), "report"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", t.TempDir())
	save := func(name, harness string) string {
		t.Helper()
		code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": name, "harness": harness, "access": "subscription"})
		var a struct{ ID string }
		if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
			t.Fatalf("save agent: %d %s", code, raw)
		}
		return a.ID
	}
	caller, worker, reviewer := save("caller", "claude"), save("worker", "claude"), save("reviewer", "codex")
	fs := x.folders()
	code, root := x.startTurnX(map[string]any{"agent": caller, "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || root.Turn == "" {
		t.Fatalf("start turn: %d %+v", code, root)
	}
	var rep fakeReport
	testwait.Until(t, "the first turn's tool server report", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
	})
	app := func(id int, name string, args map[string]any) turnStart {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call",
			"params": map[string]any{"name": name, "arguments": args}})
		req, _ := http.NewRequest("POST", x.base+"/api/v0/mcp", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+rep.ToolsToken)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var reply struct {
			Error  json.RawMessage `json:"error"`
			Result struct {
				IsError bool                    `json:"isError"`
				Content []struct{ Text string } `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&reply); err != nil || resp.StatusCode != 200 || reply.Error != nil || reply.Result.IsError || len(reply.Result.Content) != 1 {
			t.Fatalf("%s: status=%d result=%+v err=%v", name, resp.StatusCode, reply, err)
		}
		var started turnStart
		if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &started); err != nil || started.Turn == "" {
			t.Fatalf("%s: no turn in result: %v", name, err)
		}
		return started
	}
	asked := app(1, "ask_agent", map[string]any{"agent": worker, "prompt": "hello", "report": "none"})
	review := app(2, "ask_agent", map[string]any{"agent": reviewer, "prompt": "Review PR #1 at commit abc"})
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	owner := ""
	for _, c := range []struct {
		turn  turnStart
		agent string
	}{
		{root, caller}, {asked, worker}, {review, reviewer},
	} {
		var events []event.Event
		testwait.Until(t, "turn's events to reach control", func() bool {
			code, raw := x.get("/api/v0/sessions/" + c.turn.Session + "/events")
			var page struct{ Events []event.Event }
			if code != 200 || json.Unmarshal(raw, &page) != nil {
				return false
			}
			events = page.Events
			for _, e := range events {
				if e.Turn == c.turn.Turn && e.Kind == event.RunEnded {
					return true
				}
			}
			return false
		})
		seen := map[event.Kind]bool{}
		for _, e := range events {
			if e.Turn != c.turn.Turn {
				continue
			}
			seen[e.Kind] = true
			if owner == "" {
				owner = e.Owner
			}
			if owner == "" || e.Owner != owner || e.To != ids.AgentID(c.agent) || e.For == nil || e.For.Kind != event.OwnerPerson || e.For.ID != ids.OwnerID(owner) || e.From == nil {
				t.Fatalf("%s: owner=%s from=%+v to=%s for=%+v", e.Kind, e.Owner, e.From, e.To, e.For)
			}
			if c.turn.Turn == root.Turn {
				if e.From.Kind != event.CallerPerson || e.From.ID != ids.CallerID(owner) || e.From.Turn != "" {
					t.Errorf("person's %s: %+v", e.Kind, e.From)
				}
			} else if e.From.Kind != event.CallerAgent || e.From.ID != ids.CallerID(caller) || e.From.Turn != ids.TurnID(root.Turn) {
				t.Errorf("agent's %s: %+v", e.Kind, e.From)
			}
		}
		if !seen[event.RunStarted] || !seen[event.TurnStarted] || !seen[event.RunEnded] {
			t.Fatalf("missing turn lifecycle events: %v", seen)
		}
	}
}
