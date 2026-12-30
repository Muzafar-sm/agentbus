//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A person's "!" line in a long session, across processes: control and a
// separate runner, Claude Code by own replay, with a history budget small
// enough that every turn is shortened. Every model turn after the line is
// shown its command, exit code and output: whole while the turn before it
// is kept whole, then in AgentBus's summary once the budget takes that turn
// (before, the summary kept only the model's words, so the line left the
// history while AgentBus's note after it still pointed at it).
func TestXProcPersonsLineSurvivesTheHistoryBudget(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	v := newXVendor(t)
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + v.srv.URL}, "claude")
	// 0.008 of claude-x's 1M window is 8,000 tokens, set on control only:
	// small enough that the turn before the line is summarised within a few
	// turns, large enough that the summary keeps its log.
	x.whileStopped(func() { seedPolicy(t, x.serverHome, `{"context.history_budget":0.008}`) })
	// Each turn runs one tool whose result is ~6 KB (~2,300 tokens).
	big, _ := json.Marshal(strings.Repeat("output line of kiwi\n", 300))
	loop := xFresh(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"cat log"}}]}`,
		`{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":`+string(big)+`,"is_error":false}]}`)
	bodies, _ := json.Marshal(map[string][]string{"*": {xFresh(), loop}})
	x.setAgentEnv("ABTEST_FAKE_BODIES=" + string(bodies))
	x.addRunner("far", folder)
	fs := x.folders()
	session := x.runTurns(fs[0].Ref, fs[0].Machine, "turn one", "turn two")

	// The person's line, in the same session.
	code, bang := x.startTurnX(map[string]any{"session": session, "agent": "shell", "prompt": "echo ran-marker-$((6*7))"})
	if code != http.StatusAccepted {
		t.Fatalf("the person's line: %d %+v", code, bang)
	}
	waitFor(t, "the line's turn to end", func() bool {
		_, b := x.get("/api/v0/turns/" + bang.Turn)
		return strings.Contains(string(b), `"state":"completed"`)
	})
	later := []string{"turn three", "turn four", "turn five", "turn six", "turn seven"}
	for _, p := range later {
		code, st := x.startTurnX(map[string]any{"session": session, "agent": "claude", "prompt": p})
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("%s: %d %+v", p, code, st)
		}
		waitFor(t, p+" to end", func() bool {
			_, b := x.get("/api/v0/turns/" + st.Turn)
			return strings.Contains(string(b), `"state":"completed"`)
		})
	}
	summarised := 0
	for _, p := range later {
		var got []string
		for _, b := range v.with(p) {
			if lastUserText(b) == p {
				got = append(got, b)
			}
		}
		if len(got) == 0 {
			t.Fatalf("%s reached no vendor", p)
		}
		for _, b := range got {
			for _, want := range []string{`$ echo ran-marker-$((6*7))`, "exit code: 0", "ran-marker-42", "turn " + bang.Turn} {
				if !strings.Contains(b, want) {
					t.Fatalf("a request of %s lacks %q: the line left the history:\n%s", p, want, b)
				}
			}
			var r struct {
				Messages []struct {
					Content json.RawMessage `json:"content"`
				} `json:"messages"`
			}
			if json.Unmarshal([]byte(b), &r) != nil {
				t.Fatalf("a request of %s is not JSON", p)
			}
			for _, m := range r.Messages {
				if c := string(m.Content); strings.Contains(c, "Earlier turns of this session, in short.") && strings.Contains(c, "ran-marker-42") {
					summarised++
				}
			}
		}
	}
	// The budget took the turn before the line into its summary at least
	// once, so the summary's path was the one that carried it.
	if summarised == 0 {
		t.Fatal("no request carried the line inside AgentBus's summary: the budget never took the turn before it")
	}
}

// lastUserText is the text of a request's last user message, whether its
// content is a string or text blocks; "" when it has none.
func lastUserText(b string) string {
	var r struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal([]byte(b), &r) != nil {
		return ""
	}
	for i := len(r.Messages) - 1; i >= 0; i-- {
		m := r.Messages[i]
		if m.Role != "user" {
			continue
		}
		var s string
		if json.Unmarshal(m.Content, &s) == nil {
			return s
		}
		var blocks []struct{ Type, Text string }
		if json.Unmarshal(m.Content, &blocks) == nil && len(blocks) > 0 {
			return blocks[len(blocks)-1].Text
		}
		return ""
	}
	return ""
}
