//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/testwait"
)

// An ask has its own message id, on every event of the asked turn, and the
// answer AgentBus delivers back to the asking thread names that id
// (origin.reply_to), on control's record, with the turns run by a separate
// runner process. The ask goes through ask_agent with the asking turn's own
// token, as a real agent calls it.
func TestXProcAskAndAnswerByMessageID(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	report, release := filepath.Join(t.TempDir(), "report"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", t.TempDir())
	save := func(name string) string {
		t.Helper()
		code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": name, "harness": "claude", "access": "subscription"})
		var a struct{ ID string }
		if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
			t.Fatalf("save agent: %d %s", code, raw)
		}
		return a.ID
	}
	chief, builder := save("chief"), save("builder")
	fs := x.folders()
	code, root := x.startTurnX(map[string]any{"agent": chief, "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || root.Turn == "" || !strings.HasPrefix(root.Message, "m_") {
		t.Fatalf("start turn: %d %+v", code, root)
	}
	var rep fakeReport
	testwait.Until(t, "the first turn's tool server report", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
	})
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": builder, "prompt": "build it"}}})
	req, _ := http.NewRequest("POST", x.base+"/api/v0/mcp", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+rep.ToolsToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var reply struct {
		Result struct {
			IsError bool                    `json:"isError"`
			Content []struct{ Text string } `json:"content"`
		} `json:"result"`
	}
	err = json.NewDecoder(resp.Body).Decode(&reply)
	resp.Body.Close()
	if err != nil || reply.Result.IsError || len(reply.Result.Content) != 1 {
		t.Fatalf("ask_agent: %+v %v", reply, err)
	}
	var ask turnStart
	if err := json.Unmarshal([]byte(reply.Result.Content[0].Text), &ask); err != nil || ask.Turn == "" || !strings.HasPrefix(ask.Message, "m_") || ask.Message == root.Message {
		t.Fatalf("ask_agent's reply names no message of its own: %s %v", reply.Result.Content[0].Text, err)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// The answer comes back to the thread that asked, as a result that
	// replies to the ask by its id.
	type turnRow struct {
		ID      string        `json:"id"`
		State   string        `json:"state"`
		Message string        `json:"message"`
		Origin  *event.Origin `json:"origin"`
	}
	var answer turnRow
	testwait.Until(t, "the answer to reach the asking thread and end", func() bool {
		code, raw := x.get("/api/v0/turns?session=" + root.Session)
		var page struct{ Turns []turnRow }
		if code != 200 || json.Unmarshal(raw, &page) != nil {
			return false
		}
		for _, tr := range page.Turns {
			if tr.Origin != nil && tr.Origin.Kind == event.OriginResult && tr.Origin.Turn == ask.Turn && tr.State != "working" && tr.State != "submitted" {
				answer = tr
				return true
			}
		}
		return false
	})
	if answer.Origin.ReplyTo != ids.MessageID(ask.Message) || !strings.HasPrefix(answer.Message, "m_") ||
		answer.Message == ask.Message || answer.Message == root.Message {
		t.Fatalf("the answer: message %q, origin %+v; want reply_to %q", answer.Message, answer.Origin, ask.Message)
	}

	// Every event of each turn carries its message on control's record, and
	// the answer's origin carries what it replies to. (Control's own
	// turn.ended is in no session's list; jobs/retry_test.go reads its
	// message.)
	for _, c := range []struct {
		session, turn, message string
		replyTo                ids.MessageID
	}{
		{root.Session, root.Turn, root.Message, ""},
		{ask.Session, ask.Turn, ask.Message, ""},
		{root.Session, answer.ID, answer.Message, ids.MessageID(ask.Message)},
	} {
		var events []event.Event
		testwait.Until(t, "the turn's events to reach control", func() bool {
			code, raw := x.get("/api/v0/sessions/" + c.session + "/events")
			var page struct{ Events []event.Event }
			if code != 200 || json.Unmarshal(raw, &page) != nil {
				return false
			}
			events = page.Events
			for _, e := range events {
				if e.Turn == c.turn && e.Kind == event.RunEnded {
					return true
				}
			}
			return false
		})
		seen := map[event.Kind]bool{}
		for _, e := range events {
			if e.Turn != c.turn {
				continue
			}
			seen[e.Kind] = true
			if e.Message != ids.MessageID(c.message) {
				t.Errorf("%s of %s: message %q, want %q", e.Kind, c.turn, e.Message, c.message)
			}
			// Every event that names the turn's origin (each the runner sends
			// on, bound by control to the job) names what it replies to.
			if c.replyTo != "" && (e.Kind == event.TurnStarted || e.Origin != nil) && (e.Origin == nil || e.Origin.ReplyTo != c.replyTo) {
				t.Errorf("%s of the answer: origin %+v, want reply_to %q", e.Kind, e.Origin, c.replyTo)
			}
		}
		if !seen[event.RunStarted] || !seen[event.TurnStarted] || !seen[event.RunEnded] {
			t.Fatalf("%s: missing turn lifecycle events: %v", c.turn, seen)
		}
	}
}
