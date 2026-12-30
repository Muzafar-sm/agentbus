package store

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// SetArchived records a session.archived event; the snapshot reads archived
// from the latest one. It is a no-op when the state is unchanged (keeping the
// first archive time), un-archive is the same event with archived=false (the
// latest wins), archiving is not activity, and it works on a session that has
// no turn yet (its first turn still queued).
func TestSetArchived(t *testing.T) {
	s := newStore(t)
	base := time.Date(2026, 11, 19, 10, 0, 0, 0, time.UTC)
	mustAppend(t, s, event.Event{ID: "t1", Kind: event.TurnStarted, Session: "s1", Turn: "t1", Text: "hi", Time: base})
	find := func(id string) *Session {
		snap, err := s.Sessions(-1, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for i := range snap.Sessions {
			if snap.Sessions[i].ID == id {
				return &snap.Sessions[i]
			}
		}
		return nil
	}

	if x := find("s1"); x == nil || x.Archived != nil {
		t.Fatalf("before archive: %+v", x)
	}
	lastBefore := find("s1").Last

	// Archive. Its last activity is unchanged: archiving is not activity.
	at := base.Add(time.Minute)
	if _, changed, err := s.SetArchived(event.Event{ID: "a1", Session: "s1", Time: at, Archived: true}); err != nil || !changed {
		t.Fatalf("archive: changed %v %v", changed, err)
	}
	if x := find("s1"); x.Archived == nil || !x.Archived.Equal(at) || !x.Last.Equal(lastBefore) {
		t.Fatalf("after archive: archived %v last %v (was %v)", x.Archived, x.Last, lastBefore)
	}

	// Re-archive later is a no-op: the first archive time stays.
	if _, changed, err := s.SetArchived(event.Event{ID: "a2", Session: "s1", Time: at.Add(time.Hour), Archived: true}); err != nil || changed {
		t.Fatalf("re-archive should be a no-op: changed %v %v", changed, err)
	}
	if x := find("s1"); x.Archived == nil || !x.Archived.Equal(at) {
		t.Fatalf("re-archive changed the time: %v, want %v", x.Archived, at)
	}

	// Un-archive is the same event with archived=false; the latest wins.
	if _, changed, err := s.SetArchived(event.Event{ID: "a3", Session: "s1", Time: at.Add(2 * time.Hour), Archived: false}); err != nil || !changed {
		t.Fatalf("un-archive: changed %v %v", changed, err)
	}
	if x := find("s1"); x.Archived != nil {
		t.Fatalf("after un-archive: %v", x.Archived)
	}

	// Archive again: the latest event wins, with its own time.
	at2 := at.Add(3 * time.Hour)
	if _, _, err := s.SetArchived(event.Event{ID: "a4", Session: "s1", Time: at2, Archived: true}); err != nil {
		t.Fatal(err)
	}
	if x := find("s1"); x.Archived == nil || !x.Archived.Equal(at2) {
		t.Fatalf("re-archive after un-archive: %v, want %v", x.Archived, at2)
	}

	// A session with no turn (only a session.archived event, as one whose first
	// turn is still queued) is archivable and shows archived.
	if _, changed, err := s.SetArchived(event.Event{ID: "a5", Session: "s2", Time: base, Archived: true}); err != nil || !changed {
		t.Fatalf("archive a session with no turn: changed %v %v", changed, err)
	}
	if x := find("s2"); x == nil || x.Archived == nil {
		t.Fatalf("archived session with no turn: %+v", x)
	}
}

// born records a session, opened by opener's turn, or by a key when opener is "".
func born(t *testing.T, s *Store, id, opener string) {
	t.Helper()
	e := event.Event{ID: "sc_" + id, Kind: event.SessionCreated, Session: id, Workspace: "ws_" + id, Time: time.Unix(1, 0)}
	if opener != "" {
		e.Origin = &event.Origin{Kind: event.OriginAsked, Session: opener, Turn: "t_" + opener}
	}
	mustAppend(t, s, e)
}

// archivesOf are the session.archived events, as "session<with", oldest first.
func archivesOf(t *testing.T, s *Store) string {
	t.Helper()
	recs, err := s.After(0, Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range recs {
		var e event.Event
		if r.Kind != event.SessionArchived {
			continue
		}
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		if e.Archived {
			out = append(out, e.Session+"<"+e.ArchivedWith)
		} else {
			out = append(out, e.Session+" back")
		}
	}
	return strings.Join(out, " ")
}

// An archive takes every open session below the one named, at any depth, below
// one archived before too, and no other: each by an event of its own that names
// the session it went with. Bringing one back brings back that one.
func TestArchiveTakesTheSessionsBelow(t *testing.T) {
	s := newStore(t)
	for _, b := range [][2]string{{"top", ""}, {"p", "top"}, {"k", "p"}, {"mid", "p"}, {"deep", "mid"}, {"beside", "top"}, {"other", ""}} {
		born(t, s, b[0], b[1])
	}
	set := func(id, session string, on bool) bool {
		t.Helper()
		out, changed, err := s.SetArchived(event.Event{ID: id, Session: session, Time: time.Unix(2, 0), Archived: on, ArchiveWhy: event.ArchivePerson})
		if err != nil || out.Session != session || changed && out.Seq == 0 {
			t.Fatalf("%s: %+v %v", id, out, err)
		}
		return changed
	}
	want := func(when, all string) {
		t.Helper()
		if got := archivesOf(t, s); got != all {
			t.Fatalf("%s: %q, want %q", when, got, all)
		}
	}
	// As archived alone before this release: with an open one below it.
	mustAppend(t, s, event.Event{ID: "old", Kind: event.SessionArchived, Session: "mid", Archived: true, Time: time.Unix(1, 0)})
	want("before", "mid<")
	if !set("a1", "p", true) {
		t.Error("the session named reads unchanged")
	}
	want("the parent archived", "mid< p< k<p deep<p")
	if m, err := s.ArchiveOf("deep"); err != nil || m.ID != "a1_deep" || m.Why != event.ArchivePerson {
		t.Errorf("the deepest one's archive: %+v %v", m, err)
	}
	set("b1", "p", false)
	want("the parent brought back", "mid< p< k<p deep<p p back")
	set("a2", "p", true)
	set("b2", "deep", false)
	want("one below brought back", "mid< p< k<p deep<p p back p< deep back")
	if set("a3", "p", true) {
		t.Error("an archived session reads changed")
	}
	want("an archived parent archived", "mid< p< k<p deep<p p back p< deep back deep<p")
	last := s.Last()
	set("a4", "p", true)
	if s.Last() != last {
		t.Error("an archive with nothing left to archive wrote an event")
	}
}

// A session's row names the one that opened it, which an archive follows, also
// when another session asked for its first turn.
func TestRowNamesWhoOpenedTheSession(t *testing.T) {
	s := newStore(t)
	born(t, s, "top", "")
	born(t, s, "mid", "top")
	born(t, s, "low", "mid")
	if _, _, err := s.Append(event.Event{ID: "evt_first", Time: time.Unix(9, 0), Kind: event.TurnStarted, Session: "low", Turn: "t1", Harness: "claude",
		Origin: &event.Origin{Kind: "asked", Session: "top", Turn: "t0"}}); err != nil {
		t.Fatal(err)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, x := range snap.Sessions {
		got[x.ID] = x.OpenedBy
		if x.ID == "low" && (x.Origin == nil || x.Origin.Session != "top") {
			t.Errorf("low's origin is %+v, want its first turn's asker", x.Origin)
		}
	}
	if len(got) != 3 || got["top"] != "" || got["mid"] != "top" || got["low"] != "mid" {
		t.Errorf("opened by: %v", got)
	}
}

// A session whose opener hears nothing of it is below none: its row names no opener,
// and an archive of that one leaves it and what is below it.
func TestAnArchiveLeavesARootSession(t *testing.T) {
	s := newStore(t)
	born(t, s, "top", "")
	mustAppend(t, s, event.Event{ID: "sc_root", Kind: event.SessionCreated, Session: "root", Workspace: "ws_root", Time: time.Unix(1, 0), Owners: []string{"key_a"},
		Origin: &event.Origin{Kind: event.OriginAsked, MadeIn: "top", Turn: "t_top"}})
	born(t, s, "low", "root")
	if _, _, err := s.SetArchived(event.Event{ID: "x", Session: "top", Time: time.Unix(2, 0), Archived: true}); err != nil {
		t.Fatal(err)
	}
	if got := archivesOf(t, s); got != "top<" {
		t.Errorf("%q", got)
	}
	snap, err := s.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range snap.Sessions {
		if x.ID == "root" && x.OpenedBy != "" {
			t.Errorf("its row says %q opened it", x.OpenedBy)
		}
	}
}

// A circle in the record, which none should hold, ends the walk.
func TestArchiveOfACircleEnds(t *testing.T) {
	s := newStore(t)
	born(t, s, "a", "b")
	born(t, s, "b", "a")
	if _, _, err := s.SetArchived(event.Event{ID: "x", Session: "a", Time: time.Unix(2, 0), Archived: true}); err != nil {
		t.Fatal(err)
	}
	if got := archivesOf(t, s); got != "a< b<a" {
		t.Errorf("%q", got)
	}
}

// The archive is one write: when one event of it cannot be stored, none is.
func TestNoHalfArchive(t *testing.T) {
	s := newStore(t)
	born(t, s, "p", "")
	born(t, s, "one", "p")
	born(t, s, "two", "p")
	if _, err := s.w.Exec(`CREATE TRIGGER no_two BEFORE INSERT ON events WHEN NEW.kind = 'session.archived' AND NEW.session = 'two'
		BEGIN SELECT RAISE(ABORT, 'no'); END`); err != nil {
		t.Fatal(err)
	}
	last := s.Last()
	arch := func(id string) error {
		_, _, err := s.SetArchived(event.Event{ID: id, Session: "p", Time: time.Unix(2, 0), Archived: true})
		return err
	}
	if err := arch("a1"); err == nil {
		t.Fatal("the archive that could not be stored answered no error")
	}
	if got := archivesOf(t, s); got != "" || s.Last() != last {
		t.Fatalf("a half archive: %q, last %d, was %d", got, s.Last(), last)
	}
	if _, err := s.w.Exec(`DROP TRIGGER no_two`); err != nil {
		t.Fatal(err)
	}
	if err := arch("a2"); err != nil {
		t.Fatal(err)
	}
	if got := archivesOf(t, s); got != "p< one<p two<p" {
		t.Errorf("the next archive: %q", got)
	}
}
