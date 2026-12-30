//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Asked work reports back once, when done, across processes (control and a
// separate runner). His call for 0.6.11, after a trace on 2026-12-02 found 8
// of a coordinator's last 20 wake-ups were a builder reading its own review,
// command or gate results. Here a coordinator asks a builder; the builder asks
// a review (ask_agent), reads it and runs a command (run_command), reads that
// and finishes. The coordinator is woken once, with the builder's last turn.
func TestXProcAskedWorkReportsOnceWhenDone(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	reviewOut := filepath.Join(t.TempDir(), "review-out")
	commandOut := filepath.Join(t.TempDir(), "command-out")
	x := startServer(t, "claude")
	code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "Reviewer", "harness": "claude", "access": "subscription"})
	var reviewer struct {
		ID string `json:"id"`
	}
	if code != http.StatusCreated || json.Unmarshal(raw, &reviewer) != nil || reviewer.ID == "" {
		t.Fatalf("save the reviewer: %d %s", code, raw)
	}
	review, _ := json.Marshal(map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": reviewer.ID, "prompt": "reviewing"}})
	command, _ := json.Marshal(map[string]any{"name": "run_command", "arguments": map[string]any{"command": "echo gate ok"}})
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"build it"}`,
		"ABTEST_FAKE_ASK_BARE=1",
		"ABTEST_FAKE_ASKED="+asked,
		// The builder's own turn asks the review.
		"ABTEST_FAKE_MCP_PROMPT=build it", "ABTEST_FAKE_MCP="+string(review), "ABTEST_FAKE_MCP_OUT="+reviewOut,
		// The builder's turn that reads the review runs the command.
		"ABTEST_FAKE_MCP2_CONTAINS=Agent: Reviewer", "ABTEST_FAKE_MCP2="+string(command), "ABTEST_FAKE_MCP2_OUT="+commandOut,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	builder, _ := askedSession(t, asked)

	fromBuilder := func() []hearTurn {
		var out []hearTurn
		for _, tt := range x.turnsIn(asker) {
			if tt.Origin != nil && tt.Origin.Kind == "result" && tt.Origin.Session == builder {
				out = append(out, tt)
			}
		}
		return out
	}
	// The builder's three turns: its own, the one reading the review, the one
	// reading the command, each ended.
	waitFor(t, "the builder's three turns", func() bool {
		ts := x.turnsIn(builder)
		if len(ts) < 3 {
			return false
		}
		for _, tt := range ts {
			if tt.State == "submitted" || tt.State == "working" {
				return false
			}
		}
		return true
	})
	for _, f := range []string{reviewOut, commandOut} {
		if b, _ := os.ReadFile(f); !strings.HasPrefix(string(b), "200 ") || strings.Contains(string(b), `"isError":true`) {
			t.Fatalf("the builder's tool call: %s", b)
		}
	}
	waitFor(t, "the builder's result in the coordinator's session", func() bool { return len(fromBuilder()) > 0 })
	// Give the control loop a few more ticks to wake the coordinator again,
	// were it going to.
	time.Sleep(2 * time.Second)
	got := fromBuilder()
	ts := x.turnsIn(builder)
	if len(ts) != 3 {
		t.Fatalf("the builder ran %d turns, want 3: %+v", len(ts), ts)
	}
	if len(got) != 1 || got[0].Origin.Turn != ts[0].ID {
		t.Fatalf("the coordinator was woken %d times by the builder (%+v), want once, with its last turn %s", len(got), got, ts[0].ID)
	}
}
