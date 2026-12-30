package jobs

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// A turn's start carries its saved agent's name and description as control
// holds them then: an edit of the description shows from the next turn, and
// a turn that names no saved agent gets none.
func TestTurnStartNamesItsAgent(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	db, err := settings.OpenDB(filepath.Join(t.TempDir(), settings.DBFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: "o_test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	desc := "Reviews Go changes."
	ag, err := saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: "Reviewer", Description: &desc, Harness: "claude", Access: agents.Subscription})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: db, Agents: saved})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); db.Close() })
	r := enroll(t, srv, 3)
	start := func(spec queue.Spec) AttemptStarted {
		t.Helper()
		makeJob(t, q, spec)
		var taken TakenWork
		if code := send(t, srv, r.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 || taken.Attempt == nil {
			t.Fatalf("take: %d", code)
		}
		var st AttemptStarted
		if code := send(t, srv, r.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1}, &st); code != 200 {
			t.Fatalf("start: %d", code)
		}
		return st
	}
	first := start(queue.Spec{Harness: "claude", AgentID: ag.ID, AgentBox: "none", Folder: "/x", Prompt: "one"})
	if first.Agent == nil || *first.Agent != (TurnAgent{Name: "Reviewer", Description: desc}) {
		t.Fatalf("first turn's agent: %+v", first.Agent)
	}
	edited := "Reviews Go and SQL changes."
	if _, err := saved.Update(ag.ID, agents.Fields{Name: "Reviewer", Description: &edited, Harness: "claude", Access: agents.Subscription}); err != nil {
		t.Fatal(err)
	}
	next := start(queue.Spec{Harness: "claude", AgentID: ag.ID, AgentBox: "none", Folder: "/x", Prompt: "two"})
	if next.Agent == nil || *next.Agent != (TurnAgent{Name: "Reviewer", Description: edited}) {
		t.Fatalf("next turn's agent after the edit: %+v", next.Agent)
	}
	if none := start(queue.Spec{Harness: "shell", Folder: "/x", Prompt: "ls"}); none.Agent != nil {
		t.Errorf("a command got an agent: %+v", none.Agent)
	}
}
