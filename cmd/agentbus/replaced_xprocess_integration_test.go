//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A harness's replacement is refused on a separate runner's gateway on a Copy
// turn, which has no command rules: Claude Code's Bash with run_in_background
// true (harness.Info.Replacements). The record on control holds tool.refused
// with the replacement as its rule; the agent gets the call renamed, so it has
// no such tool; and its next call reaches the model with the refusal, naming
// run_command, in place of its own error. The same call without the mode runs.
func TestXProcReplacedOnACopyTurn(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	input := `{"command":"npm run dev","run_in_background":true}`
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, string(b))
		in := input
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(string(b), "tool_result") {
			io.WriteString(w, claudeReply)
			return
		}
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x",`+
			`"content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":`+in+`}],`+
			`"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":1}}`)
	}))
	defer upstream.Close()

	folder := t.TempDir()
	x := startServerUpstream(t, upstream.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_CALL=1", "ABTEST_FAKE_FOLLOW=1")
	x.addRunner("far", folder)
	fs := x.folders()

	type refusal struct {
		Kind     string `json:"kind"`
		Text     string `json:"text"`
		Rule     string `json:"rule"`
		ToolName string `json:"tool_name"`
	}
	turn := func() []refusal {
		t.Helper()
		code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
			"machine": fs[0].Machine, "prompt": "start the server", "mode": "direct"})
		if code/100 != 2 || st.Session == "" {
			t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
		}
		waitFor(t, "the copy turn ended", func() bool { return hasKind(x.recordKinds(st.Session), "run.ended") })
		code, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct {
			Events []refusal `json:"events"`
		}
		if code != 200 || json.Unmarshal(b, &page) != nil {
			t.Fatalf("GET events: %d %s", code, b)
		}
		var out []refusal
		for _, e := range page.Events {
			if e.Kind == "tool.refused" {
				out = append(out, e)
			}
		}
		return out
	}

	refused := turn()
	if len(refused) != 1 {
		t.Fatalf("tool.refused on control: %+v, want one", refused)
	}
	if r := refused[0]; r.Rule != "Bash run_in_background=true -> run_command" || r.ToolName != "Bash" ||
		!strings.Contains(r.Text, "Bash with run_in_background=true is replaced by run_command") {
		t.Errorf("tool.refused = %+v", r)
	}
	mu.Lock()
	calls := append([]string(nil), got...)
	mu.Unlock()
	// The agent followed up only because its reply named a tool it lacks; the
	// model gets the real name back and the refusal as the call's output.
	if len(calls) != 2 {
		t.Fatalf("model calls: %d, want the call and the agent's follow-up:\n%s", len(calls), strings.Join(calls, "\n"))
	}
	if next := calls[1]; strings.Contains(next, "AgentBusRefused_") || strings.Contains(next, "No such tool") ||
		!strings.Contains(next, "end your turn and the result comes back") || !strings.Contains(next, "run_command") {
		t.Errorf("the follow-up the model got: %s", next)
	}

	// Without the mode, Bash runs: nothing refused, and the agent has its
	// tool, so it makes no follow-up.
	mu.Lock()
	input, got = `{"command":"npm run dev"}`, nil
	mu.Unlock()
	if refused := turn(); len(refused) != 0 {
		t.Errorf("a foreground Bash call was refused: %+v", refused)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Errorf("model calls of the foreground turn: %d, want 1", len(got))
	}
}
