package agents

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/settings"
)

// A new agent needs a mode: one with none, or a word that names no mode, is
// refused with BadMode and nothing is stored: copy and sandbox too. An
// update that names none keeps the agent's mode.
func TestAgentModeOnCreateAndUpdate(t *testing.T) {
	s, _ := openAt(t, t.TempDir())
	for _, m := range []string{"", "admin", "sandbox", settings.ModeCopy} {
		var bad *Invalid
		if _, err := s.Create(Fields{Name: "Plain", Harness: Claude, Access: Subscription, Mode: m}); !errors.As(err, &bad) || bad.Why != BadMode {
			t.Fatalf("a new agent with mode %q: %v, want %q", m, err, BadMode)
		}
	}
	if len(s.List()) != 0 {
		t.Fatalf("a refused agent was saved: %+v", s.List())
	}
	b, err := s.Create(Fields{Name: "Lead", Harness: Claude, Access: Subscription, Mode: settings.ModeDirect})
	if err != nil || b.Mode != settings.ModeDirect {
		t.Fatalf("a direct agent: %q %v", b.Mode, err)
	}
	if b, err = s.Update(b.ID, Fields{Name: "Lead two", Harness: Claude, Access: Subscription}); err != nil || b.Mode != settings.ModeDirect {
		t.Fatalf("an update naming no mode: %q %v, want direct kept", b.Mode, err)
	}
}

// An agent is made with its mode and keeps it. One a release before 0.7.7 saved
// in Copy mode can be renamed and edited; no edit changes its mode.
func TestAnAgentsModeIsFixed(t *testing.T) {
	dir := t.TempDir()
	s, n := openAt(t, dir)
	b, err := s.Create(Fields{Name: "Lead", Harness: Claude, Access: Subscription, Mode: settings.ModeDirect})
	if err != nil {
		t.Fatal(err)
	}
	edits := func(s *Store, has, other string) {
		t.Helper()
		var bad *Invalid
		if _, err := s.Update(b.ID, Fields{Name: "Other", Harness: Claude, Access: Subscription, Mode: other}); !errors.As(err, &bad) || bad.Why != ModeFixed {
			t.Fatalf("an update of a %s agent to %s: %v, want %q", has, other, err, ModeFixed)
		}
		if got, _ := s.Get(b.ID); got.Mode != has || got.Name == "Other" {
			t.Fatalf("after the refused update: %+v, want it as it was", got)
		}
		for _, mode := range []string{"", has} {
			if got, err := s.Update(b.ID, Fields{Name: "Lead " + mode, Harness: Claude, Access: Subscription, Model: "haiku", Mode: mode}); err != nil || got.Mode != has || got.Model != "haiku" {
				t.Fatalf("an edit of a %s agent with mode %q: %+v %v, want it saved, its mode kept", has, mode, got, err)
			}
		}
	}
	edits(s, settings.ModeDirect, settings.ModeCopy)
	b.Mode = settings.ModeCopy
	row, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Queue.SetAgent(string(b.ID), row, agentrow.Change{}); err != nil {
		t.Fatal(err)
	}
	n.Close()
	s, _ = openAt(t, dir)
	edits(s, settings.ModeCopy, settings.ModeDirect)
	if err := s.Remove(b.ID); err != nil {
		t.Fatalf("remove it: %v", err)
	}
}
