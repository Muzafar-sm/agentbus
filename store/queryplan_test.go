package store

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// planOf is SQLite's plan for q, one line per step.
func planOf(t *testing.T, s *Store, q string, args ...any) []string {
	t.Helper()
	rows, err := s.r.Query("EXPLAIN QUERY PLAN "+q, args...)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// tableScan matches a step that reads the events table, or one of its
// aliases in these queries, from end to end: by its rows, or by an index it
// cannot search.
var tableScan = regexp.MustCompile(`^SCAN (events|e|e2|c|ts|p|q|r|s|n|d)( |$)`)

// The reads the 2026-11-28 audit found slow each go through an index, so
// none of them reads every event, or every event of a session, again. Each
// case is the SQL the store runs. SQLite's plan does not depend on the data
// here (the store runs no ANALYZE), so an empty store shows the plan a large
// one gets.
func TestHotReadsUseTheirIndexes(t *testing.T) {
	s := newStore(t)
	session := `e.kind = 'turn.started' AND e.turn <> '' AND e.seq <= ? AND e.session = ?`
	for _, c := range []struct {
		name string
		q    string
		args []any
		want []string // each must appear in the plan
		scan string   // the one whole-index read allowed, if any
	}{
		// 74 ms for an event of no session, under the write lock, before.
		// A runner's call event or body, refused when another turn names
		// the call (0.6.11 slice 5).
		{"ExchangeElsewhere", exchangeElsewhereSQL, []any{"x", "s", "t"}, []string{"call_turns USING INDEX sqlite_autoindex_call_turns_1 (exchange=?)"}, ""},
		{"AppendOnce", countByIDSQL, []any{"", "", "x"}, []string{"COVERING INDEX events_id"}, ""},
		// restarts' one run.ended per hold, under the write lock.
		{"run.ended of a hold", runEndedOfHoldSQL, []any{"s", "h"}, []string{"INDEX events_session_kind (session=? AND kind=?)"}, ""},
		{"EventByID", eventByIDSQL, []any{"", "", "x"}, []string{"INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		// A run of an automation and each of its steps, read at every event of it.
		// What a start of control reads of all runs: the open ones.
		{"OpenRuns", leftRunsSQL, []any{0, 0, -1}, []string{"SEARCH l USING COVERING INDEX left_runs_ended (ended=? AND seq>?)", "SEARCH e USING INTEGER PRIMARY KEY (rowid=?)"}, ""},
		// What a stop of a run reads, and the end of each run writes, in the queue's one writer.
		{"OpenRunsBelow", openRunsBelowSQL, []any{"ar_x"}, []string{"SEARCH b USING PRIMARY KEY (above=?)", "SEARCH e USING INTEGER PRIMARY KEY (rowid=?)"}, ""},
		{"a run's end", endBelowSQL, []any{"ar_x"}, []string{"INDEX runs_below_seq (seq=?)", "SEARCH left_runs USING"}, ""},
		// A page of automations, of runs and of turns, one read each: by the name's
		// own runs, and each end and title by its id.
		{"LastRuns", lastRunsSQL, []any{`["a"]`}, []string{"SEARCH s USING INTEGER PRIMARY KEY (rowid=?)", "SEARCH events USING INDEX events_automation_run (<expr>=?)", "SEARCH e USING INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		{"RunPage", runPageSQL(false), []any{9}, []string{"SEARCH s USING INDEX events_kind (kind=? AND seq<?)", "SEARCH e USING INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		{"RunPage of one", runPageSQL(true), []any{9, "a"}, []string{"SEARCH s USING INDEX events_automation_run (<expr>=? AND seq<?)", "SEARCH e USING INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		{"RunTitles", runTitlesSQL, []any{`["ar_x"]`}, []string{"SEARCH s USING INDEX events_id (session=? AND turn=? AND <expr>=?)", "SEARCH a USING INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		{"EventsByID", eventsByIDsSQL(2), []any{"x", "y"}, []string{"INDEX events_id (session=? AND turn=? AND <expr>=?)"}, ""},
		// The page of a session's turns: its calls by events_turn_kind, its
		// number by events_turn_started, each covering, not row by row.
		{"Turns", turnsSQL(session), []any{9, 9, 9, 9, "s", 101, 9},
			[]string{"COVERING INDEX events_turn_started (session=?)", "COVERING INDEX events_turn_kind (session=? AND turn=? AND kind=? AND rowid<?)"}, ""},
		// A page's machines: each turn's turn.taken, one search a turn.
		{"Turns' machines", turnMachinesSQL, []any{`[["s","t"]]`}, []string{"INDEX events_turn_kind (session=? AND turn=? AND kind=?)"}, ""},
		// A page's totals: each turn's own events of four kinds, never its
		// session's (2026-12-08).
		{"Turns' totals", turnTotalsSQL(2), []any{"s", "t1", "s", "t2", 9, 9},
			[]string{"INDEX events_turn_kind (session=? AND turn=? AND kind=? AND rowid<?)"}, ""},
		// A fold from the start reads one index end to end, never the rows;
		// a fold of new events reads their seqs only.
		{"fold from the start", strings.Replace(activitySQL, inRange, wholeRange, 1), []any{0, 9},
			[]string{"COVERING INDEX events_activity"}, "SCAN events USING COVERING INDEX events_activity"},
		{"fold of a range", activitySQL, []any{5, 9}, []string{"INTEGER PRIMARY KEY (rowid>? AND rowid<?)"}, ""},
		// Every stored event's identity, under the write lock: the turn's
		// start and end rows only, never each event of the turn.
		{"LastIntegrationCall", lastIntegrationCallSQL, []any{"gh", "v"}, []string{"INDEX events_integration (<expr>=?)"}, ""},
		{"identitySeed", identitySeedSQL, []any{"s", "t", "s"}, []string{"INDEX events_turn_kind (session=? AND turn=? AND kind=?)"}, ""},
		// A time range's costs read that range's index entries, and no reply's
		// row.
		{"Costs", costsSQL, []any{1, 2, 9}, []string{"COVERING INDEX events_costs (kind=? AND time>? AND time<?)"}, ""},
		// An archive reads the sessions' creations once, never each event.
		{"the open sessions below", openBelowSQL, []any{"s"}, []string{"INDEX events_kind (kind=?)", "INDEX events_session_kind (session=? AND kind=?)"}, ""},
		// A turn read shows why its calls failed: its own replies only (#764).
		{"FailedCalls", failedCallsSQL, []any{"s", "t"}, []string{"INDEX events_turn_kind (session=? AND turn=? AND kind=?)"}, ""},
		{"when a session began", sessionBeganSQL, []any{"s", 9}, []string{"COVERING INDEX events_activity (session=?)"}, ""},
		{"a turn's agent", turnAgentSQL, []any{"s", "t"}, []string{"INDEX events_turn_started (session=? AND turn=?)"}, ""},
		{"usage of a range", usageSQL, []any{5, 9}, []string{"INDEX events_kind (kind=? AND seq>? AND seq<?)"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			plan := planOf(t, s, c.q, c.args...)
			all := strings.Join(plan, " | ")
			for _, w := range c.want {
				if !strings.Contains(all, w) {
					t.Errorf("plan lacks %q:\n%s", w, all)
				}
			}
			if strings.Contains(all, "TEMP B-TREE") && c.name == "RunPage of one" {
				t.Errorf("a page of runs is sorted: %s", all)
			}
			for _, step := range plan {
				if tableScan.MatchString(step) && step != c.scan {
					t.Errorf("plan reads the table end to end (%q):\n%s", step, all)
				}
			}
		})
	}
}

// A page's totals sort the few small fields each event adds, never the
// events' whole bodies: the fields are taken out first, materialized, and
// the grouping reads them (2026-12-08: grouping the events copied every
// reply's JSON into the sort, 0.54 s of a 0.65 s page of 200 turns).
func TestTurnTotalsSortNoBodies(t *testing.T) {
	s := newStore(t)
	plan := strings.Join(planOf(t, s, turnTotalsSQL(2), "s", "t1", "s", "t2", 9, 9), " | ")
	m, sc, g := strings.Index(plan, "MATERIALIZE fields"), strings.Index(plan, "SCAN fields"), strings.Index(plan, "USE TEMP B-TREE FOR GROUP BY")
	if m < 0 || sc < 0 || g < sc {
		t.Fatalf("plan %q: want the fields materialized, then grouped from them", plan)
	}
}

// The lost-runner sweep reads, every second, the turns that had a run
// started since its last look. It searches events_kind for those runs only,
// never every run.started stored.
func TestRunsStartedBetweenUsesItsIndex(t *testing.T) {
	s := newStore(t)
	all := strings.Join(planOf(t, s, runsStartedSQL, 5, 9), " | ")
	if !strings.HasPrefix(all, "SEARCH events USING INDEX events_kind (kind=? AND seq>? AND seq<?)") {
		t.Fatalf("plan %q, want a search of events_kind between the two seqs", all)
	}
}

// A turn's events of some kinds are read a page at a time, in order, and
// found by events_turn_kind alone: no event of another kind, turn or session
// is read.
func TestTurnKindsPage(t *testing.T) {
	s := newStore(t)
	for i := range 6 {
		for _, e := range []event.Event{
			{Kind: event.ToolRequested, Session: "s", Turn: "t"}, {Kind: event.ModelResponded, Session: "s", Turn: "t"},
			{Kind: event.ToolCompleted, Session: "s", Turn: "t"}, {Kind: event.ToolCompleted, Session: "s", Turn: "t2"},
			{Kind: event.ToolCompleted, Session: "s2", Turn: "t"}} {
			e.ID, e.Time = fmt.Sprintf("e%d%s%s%s", i, e.Kind, e.Session, e.Turn), time.Unix(int64(i), 0)
			if _, _, err := s.Append(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	f := Filter{Turn: "t", TurnSession: "s", Kinds: []string{string(event.ToolRequested), string(event.ToolCompleted)}}
	var got []int64
	for after, more, pages := int64(0), true, 0; more; pages++ {
		var recs []Record
		var err error
		if recs, more, err = s.Page(after, f, 5, PageBytes); err != nil {
			t.Fatal(err)
		}
		if len(recs) == 0 || pages > 3 {
			t.Fatalf("page %d holds %d events", pages, len(recs))
		}
		for _, r := range recs {
			got, after = append(got, r.Seq), r.Seq
		}
	}
	var want []int64
	for i := range int64(6) {
		want = append(want, 5*i+1, 5*i+3)
	}
	if !slices.Equal(got, want) {
		t.Errorf("read %v, want %v", got, want)
	}
	plan := strings.Join(planOf(t, s, turnKindsSQL(2), "s", "t", "a", "b", 0, 5), "\n")
	if !strings.Contains(plan, "COVERING INDEX events_turn_kind (session=? AND turn=? AND kind=?") || strings.Contains(plan, "SCAN events") {
		t.Errorf("the plan:\n%s", plan)
	}
}
