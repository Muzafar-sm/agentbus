package main

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/agents/agentstest"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A delivered result is a turn of the session it is delivered into, so it
// runs on that session's agent as it is now, whatever the asking turn's spec
// names, its mode too (0.6.15), which the delivered turn is held to. A
// session with no agent takes the asking turn's. A removed agent
// says so, and a record that cannot be read is an error, so the result is
// tried again rather than refused for good.
func TestDeliveredResultRunsOnTheSessionsAgent(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := queuetest.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	chief, err := saved.Create(agents.Fields{Name: "Chief", Harness: "claude", Access: agents.Subscription, Model: "m-new", Mode: settings.ModeDirect})
	if err != nil {
		t.Fatal(err)
	}
	chief, saved = agentstest.SavedCopy(t, q, saved, chief.ID) // saved in Copy mode before 0.7.7
	gone, err := saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: "Gone", Harness: "codex", Access: agents.Subscription})
	if err != nil {
		t.Fatal(err)
	}
	gone, saved = agentstest.SavedCopy(t, q, saved, gone.ID) // saved in Copy mode before 0.7.7
	now := time.Now()
	if _, err := st.SetSessionAgent("s_chief", chief.ID, chief.Harness, now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetSessionAgent("s_gone", gone.ID, gone.Harness, now); err != nil {
		t.Fatal(err)
	}
	if err := saved.Remove(gone.ID); err != nil {
		t.Fatal(err)
	}
	s := &service{store: st, saved: saved}
	asking := queue.Spec{Harness: "codex", AgentID: "a_asker", Access: agents.Subscription, AgentModel: "m-old"}

	sp, why, err := s.deliveredAgent("s_chief", asking)
	if err != nil || why != "" || sp.AgentID != chief.ID || sp.Harness != "claude" || sp.AgentModel != "m-new" ||
		sp.AgentMode != settings.ModeCopy {
		t.Fatalf("into the chief's session: %+v %q %v", sp, why, err)
	}
	// The default codex is copy, so this one is delivered into a copy.
	if sp, why, err = s.deliveredAgent("s_none", queue.Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Isolate: true}); err != nil || why != "" || sp.Harness != "codex" {
		t.Fatalf("into a session with no agent: %+v %q %v", sp, why, err)
	}
	if _, why, err = s.deliveredAgent("s_gone", asking); err != nil || why == "" {
		t.Fatalf("into a session whose agent was removed: %q %v", why, err)
	}
	st.Close()
	if _, why, err = s.deliveredAgent("s_chief", asking); err == nil || why != "" {
		t.Fatalf("a record that cannot be read: %q %v, want an error", why, err)
	}
}

// A result delivered into a session with no agent runs on the asking turn's
// agent, which becomes the session's: a later turn runs on it too.
func TestDeliveredResultBindsAnUnboundSession(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	q, err := queuetest.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	asker, err := saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: "Asker", Harness: "claude", Access: agents.Subscription})
	if err != nil {
		t.Fatal(err)
	}
	asker, saved = agentstest.SavedCopy(t, q, saved, asker.ID) // saved in Copy mode before 0.7.7
	s := &service{store: st, saved: saved}
	sp, why, err := s.deliveredAgent("s_new", queue.Spec{Harness: "claude", AgentID: asker.ID, Folder: "/x", Isolate: true})
	if err != nil || why != "" || sp.AgentID != asker.ID {
		t.Fatalf("delivered: %+v %q %v", sp, why, err)
	}
	if a, found, err := st.SessionAgent("s_new"); err != nil || !found || a != asker.ID {
		t.Fatalf("the session's agent: %q %v %v, want %q", a, found, err, asker.ID)
	}
	// A command line's turn asked nothing of an agent: it binds none.
	if _, _, err := s.deliveredAgent("s_shell", queue.Spec{Harness: "shell"}); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.SessionAgent("s_shell"); found {
		t.Fatal("a command line gave the session an agent")
	}
}

// A result delivered into a session with no agent, in a workspace that gives
// the asking turn's agent more room than its mode (a Copy agent into a folder
// used as it is), is refused before the agent becomes the session's (review
// P2, 2026-12-08), so a Direct agent can still take the session.
func TestDeliveredResultRefusedByModeLeavesTheSessionFree(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	q, err := queuetest.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := saved.Create(agents.Fields{Name: "Worker", Harness: "claude", Access: agents.Subscription, Mode: settings.ModeDirect})
	if err != nil {
		t.Fatal(err)
	}
	worker, saved = agentstest.SavedCopy(t, q, saved, worker.ID) // saved in Copy mode before 0.7.7
	s := &service{store: st, saved: saved}
	_, why, err := s.deliveredAgent("s_direct", queue.Spec{Harness: "claude", AgentID: worker.ID, Folder: "/x"})
	if err != nil || why == "" {
		t.Fatalf("a Copy agent's result into a folder used as it is: %q %v, want refused", why, err)
	}
	if a, found, err := st.SessionAgent("s_direct"); err != nil || found {
		t.Fatalf("the refused agent became the session's: %q %v", a, err)
	}
}

// A turn AgentBus queues itself, a result or the go-on turn of a retry, does not
// run an agent with no box in scratch below a copy, though the agent was in the
// box when the copy's turn asked for it. Below the person, or in the box, it does.
func TestNoUnboxedResultInScratchBelowACopy(t *testing.T) {
	t.Parallel()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	q, err := queuetest.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	none := policy.BoxNone
	unboxed, err := saved.Create(agents.Fields{Name: "Open", Harness: "claude", Access: agents.Subscription, Mode: settings.ModeDirect, Box: &none})
	if err != nil {
		t.Fatal(err)
	}
	boxed, err := saved.Create(agents.Fields{Name: "Writer", Harness: "claude", Access: agents.Subscription, Mode: settings.ModeDirect})
	if err != nil {
		t.Fatal(err)
	}
	boxed, saved = agentstest.SavedCopy(t, q, saved, boxed.ID) // saved in Copy mode before 0.7.7
	yes := true
	for _, e := range []event.Event{
		{ID: "wc", Kind: event.WorkspaceCreated, Workspace: "ws_copy", Sandbox: &yes},
		{ID: "sc1", Kind: event.SessionCreated, Session: "s_copy", Workspace: "ws_copy"},
		{ID: "sc2", Kind: event.SessionCreated, Session: "s_mid", Workspace: "s_mid", Origin: &event.Origin{Kind: "asked", Session: "s_copy"}},
		{ID: "sc3", Kind: event.SessionCreated, Session: "s_low", Workspace: "s_mid", Origin: &event.Origin{Kind: "asked", Session: "s_mid"}},
		{ID: "sc4", Kind: event.SessionCreated, Session: "s_person", Workspace: "s_person"},
	} {
		e.Time = time.Now()
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	s := &service{store: st, saved: saved}
	for _, tc := range []struct {
		session, scratch string
		agent            ids.AgentID
		refused          bool
	}{
		{"s_mid", "s_mid", unboxed.ID, true},
		{"s_low", "s_mid", unboxed.ID, true},
		{"s_mid", "s_mid", boxed.ID, false},
		{"s_person", "s_person", unboxed.ID, false},
	} {
		_, why, err := s.deliveredAgent(ids.SessionID(tc.session), queue.Spec{Harness: "claude", AgentID: tc.agent, Scratch: ids.SessionID(tc.scratch)})
		if err != nil || (why == unboxedUnderCopy) != tc.refused || !tc.refused && why != "" {
			t.Errorf("%+v: %q %v", tc, why, err)
		}
	}
}
