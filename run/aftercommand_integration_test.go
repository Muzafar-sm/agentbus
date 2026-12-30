//go:build integration

package run

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
)

// A session that ran only a command so far has its first agent turn start as
// a first turn does, shown that command as text, which says that the files are in
// the folder.
func TestFirstAgentTurnAfterACommand(t *testing.T) {
	const ws, session = "ws_00000000000000aa", "s0000001"
	var walls []Wall
	e, _ := toolsEngine(t, t.TempDir(), &walls)
	e.cfg.ReplayBase = func(string, string) (ReplayPlan, error) { return ReplayPlan{}, nil }
	code := 0
	for _, ev := range []event.Event{
		{ID: "e1", Kind: event.TurnStarted, Session: session, Turn: "t_sh", Workspace: ws, Harness: "shell", Text: "echo x > out.txt", Continuity: ByNone},
		{ID: "e2", Kind: event.RunStarted, Session: session, Turn: "t_sh", Hold: "h1", Harness: "shell"},
		{ID: "e3", Kind: event.RunEnded, Session: session, Turn: "t_sh", Hold: "h1", ExitCode: &code},
	} {
		if _, _, err := e.cfg.Store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	turn, err := e.Start(Request{Harness: "claude", NewSession: session, Workspace: ws, Folder: realDir(t), Boxed: true,
		Prompt: "what is in out.txt?", Token: testTurnKey, APIURL: testAPIURL, Note: func(string) {}})
	if err != nil {
		t.Fatal(err)
	}
	<-turn.Done()
	recs, err := e.cfg.Store.After(0, store.Filter{Kinds: []string{string(event.TurnStarted)}, Session: session, Only: true}, 10)
	if err != nil || len(recs) != 2 {
		t.Fatalf("%d turns started: %v", len(recs), err)
	}
	var started event.Event
	if err := json.Unmarshal(recs[1].Data, &started); err != nil {
		t.Fatal(err)
	}
	if got := started.Context; !strings.Contains(got, "echo x > out.txt") || !strings.Contains(got, filesHere) {
		t.Errorf("the turn is not shown the command, or where its files are:\n%s", got)
	}
}
