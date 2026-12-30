package store

import (
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// Once a machine removed what an archived session held, the vendor's resume its
// home kept is gone: the next turn gets the earlier turns as text, as after a
// turn that ran no model. A run since gives a resume that holds again. The
// removal is no activity of the session.
func TestRemovedHomeEndsItsResume(t *testing.T) {
	s := newStore(t)
	at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	n := 0
	add := func(e event.Event) {
		n++
		e.ID, e.Session, e.Time = "e"+string(rune('a'+n)), "s1", at.Add(time.Duration(n)*time.Minute)
		mustAppend(t, s, e)
	}
	text := func() bool {
		t.Helper()
		c, err := s.Continuation("s1")
		if err != nil || c.ResumeID == "" {
			t.Fatalf("continuation %+v %v", c, err)
		}
		return c.RanSinceResume
	}
	add(event.Event{Kind: event.TurnStarted, Turn: "t1", Harness: "agy", Text: "hi"})
	add(event.Event{Kind: event.RunStarted, Turn: "t1", Hold: "h1", Harness: "agy", SessionHome: true})
	add(event.Event{Kind: event.RunEnded, Turn: "t1", Hold: "h1", ResumeID: "r1"})
	if text() {
		t.Fatal("a session whose home is there does not resume")
	}
	add(event.Event{Kind: event.FilesRemoved, Machine: "con_a", Removed: &event.Removed{Why: event.ArchivePerson, Event: "x", Home: true}})
	if !text() {
		t.Error("a session whose home was removed still resumes")
	}
	add(event.Event{Kind: event.TurnStarted, Turn: "t2", Harness: "agy", Text: "again", Continuity: "transcript"})
	add(event.Event{Kind: event.RunStarted, Turn: "t2", Hold: "h2", Harness: "agy", SessionHome: true})
	add(event.Event{Kind: event.RunEnded, Turn: "t2", Hold: "h2", ResumeID: "r2"})
	if text() {
		t.Error("the run since does not resume")
	}
}

// Only a home that is gone ends the resume it held (Agy review, P2): one that
// stayed or could not be removed keeps it, and so does a session that ran in the
// person's own home, whose copy alone was removed. A removal done again after
// its first end was lost finds no home, and still ends it.
func TestOnlyAGoneHomeEndsItsResume(t *testing.T) {
	for name, tc := range map[string]struct {
		own  bool // the run used the session's own home
		rm   event.Removed
		text bool
	}{
		"removed":               {true, event.Removed{Home: true, HomeGone: true}, true},
		"gone before":           {true, event.Removed{HomeGone: true}, true},
		"kept":                  {true, event.Removed{Kept: "a later turn used it"}, false},
		"failed":                {true, event.Removed{Error: "it could not be removed"}, false},
		"the person's own home": {false, event.Removed{HomeGone: true, Copy: true}, false},
	} {
		t.Run(name, func(t *testing.T) {
			s := newStore(t)
			at := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
			for i, e := range []event.Event{
				{Kind: event.TurnStarted, Turn: "t1", Harness: "agy", Text: "hi"},
				{Kind: event.RunStarted, Turn: "t1", Hold: "h1", Harness: "agy", SessionHome: tc.own},
				{Kind: event.RunEnded, Turn: "t1", Hold: "h1", ResumeID: "r1"},
				{Kind: event.FilesRemoved, Machine: "con_a", Removed: &tc.rm},
			} {
				e.ID, e.Session, e.Time = "e"+string(rune('a'+i)), "s1", at.Add(time.Duration(i)*time.Minute)
				mustAppend(t, s, e)
			}
			if c, err := s.Continuation("s1"); err != nil || c.RanSinceResume != tc.text {
				t.Errorf("continues as text %v (%v), want %v", c.RanSinceResume, err, tc.text)
			}
		})
	}
}
