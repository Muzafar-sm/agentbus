package agents

import (
	"errors"
	"testing"
)

// An agent's home is person unless its creator says agent, is fixed once it
// is made, and survives a reopen (DESIGN_packages 16.4, 16.11).
func TestHomeIsSetOnCreateOnly(t *testing.T) {
	dir := t.TempDir()
	s, db := openAt(t, dir)
	own, err := s.Create(Fields{Name: "Reviewer", Harness: "claude", Access: Subscription, Mode: "direct", Home: HomeAgent})
	if err != nil || own.Home != HomeAgent {
		t.Fatalf("create home agent: %+v %v", own, err)
	}
	mine, err := s.Create(Fields{Name: "Mine", Harness: "claude", Access: Subscription, Mode: "direct"})
	if err != nil || mine.Home != HomePerson {
		t.Fatalf("create with no home: %+v %v", mine, err)
	}
	var inv *Invalid
	if _, err := s.Create(Fields{Name: "Odd", Harness: "claude", Access: Subscription, Mode: "direct", Home: "shared"}); !errors.As(err, &inv) || inv.Why != BadHome {
		t.Errorf("a home that names none: %v", err)
	}
	if _, err := s.Update(own.ID, Fields{Name: "Reviewer", Harness: "claude", Access: Subscription, Home: HomePerson}); !errors.As(err, &inv) || inv.Why != HomeFixed {
		t.Errorf("changing the home: %v", err)
	}
	// An update that leaves it out, or sends the same, keeps it.
	for _, h := range []string{"", HomeAgent} {
		got, err := s.Update(own.ID, Fields{Name: "Reviewer", Harness: "claude", Access: Subscription, Home: h})
		if err != nil || got.Home != HomeAgent {
			t.Errorf("update with home %q: %+v %v", h, got, err)
		}
	}
	db.Close()
	s, _ = openAt(t, dir)
	if got, _ := s.Get(own.ID); got.Home != HomeAgent {
		t.Errorf("after a reopen: home %q", got.Home)
	}
}
