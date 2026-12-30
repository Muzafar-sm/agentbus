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

// A session belongs to the keys of the turn that opened it, across control and a
// runner: that agent's turn in another session goes on with it, and an agent beside
// it does not, though the person's key is above both. Opened with report none, it
// is below no session, so an archive of the one that opened it leaves it.
func TestXProcASessionBelongsToItsOpenersKey(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	dir := t.TempDir()
	report, gate := filepath.Join(dir, "report"), filepath.Join(dir, "gate")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+gate, "ABTEST_FAKE_WAIT_PROMPT=root")
	x.addRunner("far", t.TempDir(), t.TempDir(), t.TempDir())
	lead, beside, helper := saveAgentOf(t, x, "Lead", "direct"), saveAgentOf(t, x, "Beside", "direct"), saveAgentOf(t, x, "Helper", "boxed")
	// at is a turn of agent at work in folder i: its session, and its token.
	at := func(i int, agent string) (session, tok string) {
		t.Helper()
		os.Remove(report)
		session, _ = sessionIn(t, x, x.folders()[i])
		startAs(t, x, x.tok, session, agent, "root")
		var rep fakeReport
		waitFor(t, "the turn's token", func() bool {
			raw, err := os.ReadFile(report)
			return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
		})
		return session, rep.ToolsToken
	}
	first, firstTok := at(0, lead)
	refused, text := mcpTool(t, x, firstTok, "ask_agent", map[string]any{"agent": helper, "prompt": "help", "report": "none"})
	if refused {
		t.Fatal(text)
	}
	child := askedTurn(t, text)
	waitFor(t, "the asked turn's end", func() bool { return x.turnState(child.Turn) == queue.TurnCompleted })

	_, otherTok := at(1, beside)
	more := map[string]any{"agent": helper, "prompt": "more", "session": child.Session}
	if refused, text := mcpTool(t, x, otherTok, "ask_agent", more); !refused || !strings.Contains(text, "belong to its agent's key") {
		t.Errorf("another agent's turn: refused %v, %s", refused, text)
	}
	if refused, text := mcpTool(t, x, otherTok, "ask_agent", map[string]any{"agent": lead, "prompt": "x", "session": first}); !refused {
		t.Errorf("another agent's turn, to the person's session: %s", text)
	}
	_, leadTok := at(2, lead)
	if refused, text := mcpTool(t, x, leadTok, "ask_agent", more); refused {
		t.Errorf("the same agent in another session: %s", text)
	}

	made := ofKind(lifeEvents(t, x, child.Session), event.SessionCreated)
	if len(made) != 1 || made[0].Origin == nil || made[0].Origin.Session != "" || made[0].Origin.MadeIn != first {
		t.Fatalf("made %+v", made)
	}
	_, raw := x.get("/api/v0/agents/" + lead)
	var a struct {
		Key string `json:"key_id"`
	}
	if json.Unmarshal(raw, &a) != nil || a.Key == "" || len(made[0].Owners) != 2 || !slices.Contains(made[0].Owners, a.Key) {
		t.Errorf("it belongs to %v, want the person's key and %s", made[0].Owners, a.Key)
	}
	lifeArchive(t, x, first, true)
	if got := ofKind(lifeEvents(t, x, child.Session), event.SessionArchived); len(got) != 0 {
		t.Errorf("the child went with the archive: %+v", got)
	}
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
