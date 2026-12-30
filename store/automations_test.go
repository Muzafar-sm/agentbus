package store

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// The open runs are what the events say: a run is open from its start to its
// end, each written twice or not, and the index made of the events again is the
// same.
func TestOpenRunsAreTheEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(kind event.Kind, run string) {
		t.Helper()
		if _, err := s.AppendOnce(event.Event{ID: string(kind) + run, Kind: kind, Time: time.Now(), Automation: &event.Automation{Run: run}}); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, runs ...string) {
		t.Helper()
		evs, err := s.OpenRuns()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range evs {
			if e.Kind != event.AutomationRunStarted || e.Seq == 0 {
				t.Errorf("%s: %+v is no start", when, e)
			}
			got = append(got, e.Automation.Run)
		}
		if !slices.Equal(got, runs) {
			t.Errorf("%s: open %v, want %v", when, got, runs)
		}
	}
	want("none")
	for _, run := range []string{"ar_1", "ar_2", "ar_3"} {
		put(event.AutomationRunStarted, run)
	}
	put(event.AutomationRunEnded, "ar_2")
	put(event.AutomationRunStarted, "ar_2")
	put(event.AutomationRunEnded, "ar_2")
	want("written", "ar_1", "ar_3")
	// A record with no index, and one with a wrong one.
	for _, spoil := range []string{`DROP TABLE left_runs`, `DELETE FROM left_runs; INSERT INTO left_runs(seq, run, hears, ended) VALUES(2, 'ar_2', 0, 0)`} {
		if _, err := s.w.Exec(spoil + `; DELETE FROM meta WHERE key = 'left_runs'`); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		if s, err = Open(path); err != nil {
			t.Fatal(err)
		}
		want("made again", "ar_1", "ar_3")
	}
	put(event.AutomationRunEnded, "ar_1")
	want("after", "ar_3")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// A run a turn started is left until its result is dealt with, and a key's until
// it ends; made of the events again, the index is the same.
func TestRunsToDeliverAreTheEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(kind event.Kind, run, turn string) {
		t.Helper()
		if _, err := s.AppendOnce(event.Event{ID: string(kind) + run, Kind: kind, Time: time.Now(), Automation: &event.Automation{Run: run, Turn: turn}}); err != nil {
			t.Fatal(err)
		}
	}
	for _, run := range []string{"ar_1", "ar_2", "ar_3", "ar_4"} {
		put(event.AutomationRunStarted, run, "t_1")
	}
	put(event.AutomationRunStarted, "ar_key", "")
	for _, run := range []string{"ar_1", "ar_2", "ar_3", "ar_key"} {
		put(event.AutomationRunEnded, run, "")
	}
	put(event.AutomationRunDelivered, "ar_2", "")
	for _, again := range []bool{false, true} {
		if again {
			if _, err := s.w.Exec(`DROP TABLE left_runs; DELETE FROM meta WHERE key = 'left_runs'`); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if s, err = Open(path); err != nil {
				t.Fatal(err)
			}
		}
		read := func(evs []event.Event, err error) (runs []string) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range evs {
				runs = append(runs, e.Automation.Run)
			}
			return runs
		}
		if got := read(s.RunsToDeliver(0, 10)); !slices.Equal(got, []string{"ar_1", "ar_3"}) {
			t.Errorf("again %v: %v wait", again, got)
		}
		if got := read(s.RunsToDeliver(1, 1)); !slices.Equal(got, []string{"ar_3"}) {
			t.Errorf("again %v: after the first, %v", again, got)
		}
		if got := read(s.OpenRuns()); !slices.Equal(got, []string{"ar_4"}) {
			t.Errorf("again %v: %v are open", again, got)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// The open runs below a run or an automation are what the events say, also of an
// index made again, and of a record whose index is of an older shape.
func TestOpenRunsBelowAreTheEvents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	put := func(kind event.Kind, run, of string, above ...string) {
		t.Helper()
		if _, err := s.AppendOnce(event.Event{ID: string(kind) + run, Kind: kind, Time: time.Now(), Automation: &event.Automation{ID: of, Run: run, Runs: above, Turn: "t_1"}}); err != nil {
			t.Fatal(err)
		}
	}
	put(event.AutomationRunStarted, "ar_1", "am_1")
	put(event.AutomationRunStarted, "ar_2", "am_2", "ar_1")
	put(event.AutomationRunStarted, "ar_3", "am_1", "ar_1", "ar_2")
	put(event.AutomationRunStarted, "ar_4", "am_2", "ar_1")
	put(event.AutomationRunStarted, "ar_5", "am_2")
	put(event.AutomationRunEnded, "ar_4", "am_2")
	for _, spoil := range []string{"", `DROP TABLE runs_below; DELETE FROM meta WHERE key = 'left_runs'`, `DELETE FROM runs_below; UPDATE meta SET value = '1' WHERE key = 'left_runs'`} {
		if spoil != "" {
			if _, err := s.w.Exec(spoil); err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if s, err = Open(path); err != nil {
				t.Fatal(err)
			}
		}
		for above, want := range map[string][]string{"ar_1": {"ar_2", "ar_3"}, "ar_2": {"ar_3"}, "ar_3": nil, "am_1": {"ar_1", "ar_3"}, "am_2": {"ar_2", "ar_5"}} {
			evs, err := s.OpenRunsBelow(above)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, e := range evs {
				got = append(got, e.Automation.Run)
			}
			if !slices.Equal(got, want) {
				t.Errorf("%q: below %s are %v, want %v", spoil, above, got, want)
			}
		}
		// Its result is still to be delivered.
		if evs, err := s.RunsToDeliver(0, 10); err != nil || len(evs) != 1 || evs[0].Automation.Run != "ar_4" {
			t.Errorf("%q: to deliver %+v %v", spoil, evs, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}
