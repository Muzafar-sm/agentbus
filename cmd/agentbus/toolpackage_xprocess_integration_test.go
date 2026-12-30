//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// ask_agent is a package, with control and a runner each a process of its own,
// in a build with nothing packed by hand: a turn's call answers at once, the
// same call sent again after control was away opens no second session, and the
// result reaches the asker once.
func TestXProcAskAgentIsAPackage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	report, gate := filepath.Join(dir, "report"), filepath.Join(dir, "gate")
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+gate, "ABTEST_FAKE_WAIT_PROMPT=root",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	x.addRunner("far", t.TempDir())
	lead := saveAgentOf(t, x, "Lead", "boxed")
	saveAgentOf(t, x, "Helper", "boxed")
	session, _ := sessionIn(t, x, x.folders()[0])
	startAs(t, x, x.tok, session, lead, "root")
	var rep fakeReport
	waitFor(t, "the asking turn's token", func() bool {
		raw, err := os.ReadFile(report)
		return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
	})
	tok := rep.ToolsToken

	var tool struct {
		From struct{ Package string }
	}
	if code, raw := x.get("/api/v0/tools/ask_agent"); code != 200 || json.Unmarshal(raw, &tool) != nil || tool.From.Package != "ask_agent" {
		t.Fatalf("ask_agent: %d %s, want it from its package", code, raw)
	}
	before := countSessions(t, x)
	ask := func() turnStart {
		t.Helper()
		refused, text := mcpTool(t, x, tok, "ask_agent", map[string]any{"agent": "Helper", "prompt": "help"})
		if refused {
			t.Fatalf("ask_agent: %s", text)
		}
		return askedTurn(t, text)
	}
	first := ask()
	// The asking turn runs on through a restart of control, and asks again.
	x.whileStopped(func() {})
	again := ask()
	if first.Turn != again.Turn || first.Session != again.Session {
		t.Errorf("sent again it answered %+v, first %+v", again, first)
	}
	if n := countSessions(t, x); n != before+1 {
		t.Errorf("two sends opened %d sessions, want 1", n-before)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	var heard []hearTurn
	waitFor(t, "the result in the asking session", func() bool { heard = x.heard(session, first.Turn); return len(heard) > 0 })
	x.waitTurnEnd(heard[0].ID, queue.TurnCompleted)
	if n := len(x.heard(session, first.Turn)); n != 1 {
		t.Errorf("the asker heard %d times, want once", n)
	}
}
