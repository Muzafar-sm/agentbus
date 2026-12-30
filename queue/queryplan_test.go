package queue

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The triggers that give each end its number read the highest one given, at
// every end. The read searches its partial index from the top, never every
// job (CodeRabbit on 0.6.14 part B: with no IS NOT NULL term SQLite could not
// use jobs_end_seq).
func TestEndNumbersUseTheirIndex(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN " + maxEndSQL)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, " | ")
	if want := "SEARCH jobs USING COVERING INDEX jobs_end_seq "; !strings.Contains(all, want) || strings.Contains(all, "SCAN") {
		t.Errorf("plan %q, want a search of jobs_end_seq", all)
	}
	for _, trigger := range []string{"jobs_end_n_on_update", "jobs_end_n_on_insert"} {
		var body string
		if err := q.db.QueryRow(`SELECT sql FROM sqlite_master WHERE type = 'trigger' AND name = ?`, trigger).Scan(&body); err != nil {
			t.Fatalf("trigger %s: %v", trigger, err)
		}
		if !strings.Contains(body, maxEndSQL) {
			t.Errorf("trigger %s does not read its number with %s:\n%s", trigger, maxEndSQL, body)
		}
	}
}

// The turn list's page reads the turns that ended before they started from
// its own time on, by jobs_ended_created, never every job the queue ever
// held, and needs no sort (2026-12-08: page 1 read all 3000 jobs of a test
// queue, each with its attempts, to keep the last hour's).
func TestNeverStartedUsesItsIndex(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+neverStartedSQL(neverStartedWhere+` AND created >= ?`), DefaultTeam, 5, MaxQueued)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	all := strings.Join(plan, " | ")
	if !strings.Contains(all, "SEARCH jobs USING INDEX jobs_ended_created (team=? AND created>?)") || strings.Contains(all, "TEMP B-TREE") ||
		len(scansOf(all, neverStartedSQL(neverStartedWhere+` AND created >= ?`), "jobs")) > 0 {
		t.Fatalf("plan %q: want a search of jobs_ended_created from the page's time, in order", all)
	}
}

// The sweep asks the queue for lost turns every second (LostTurns). It
// searches jobs_end_seq for the jobs ended from its mark on, never every job.
func TestLostTurnsUsesItsIndex(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+lostTurnsSQL, 5, 9)
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, " | ")
	if !strings.HasPrefix(all, "SEARCH j USING INDEX jobs_end_seq (end_seq>? AND end_seq<?)") ||
		!strings.Contains(all, "USING INDEX attempts_job (job=?)") || strings.Contains(all, "SCAN") || strings.Contains(all, "TEMP B-TREE") {
		t.Errorf("plan %q, want a search of jobs_end_seq from the mark, in order, then each job's attempts", all)
	}
}

// The turn list reads the jobs of its page by turn, and the jobs still
// waiting. Each names its index: with no statistics the planner took
// jobs_message, which reads every job of the team (2026-12-10 audit: 10 ms
// and 6 ms at 5,604 jobs, growing by 330 jobs a day).
func TestTurnListQueueReadsUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	// A page of the cockpit's: 200 turns. With 2 the planner took jobs_turn
	// by itself; with 200 it did not.
	page := []any{DefaultTeam}
	for i := range 200 {
		page = append(page, fmt.Sprintf("t_%d", i))
	}
	for _, c := range []struct {
		name, query, want string
		args              []any
	}{
		{"JobsByTurns", jobsByTurnsSQL(strings.Repeat(",?", 200)[1:]), "SEARCH jobs USING INDEX jobs_turn (turn=?)", page},
		{"Waiting", waitingSQL, "SEARCH jobs USING INDEX jobs_queue (team=? AND state=?)", []any{DefaultTeam, MaxQueued}},
	} {
		rows, err := q.db.Query("EXPLAIN QUERY PLAN "+c.query, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		all := strings.Join(plan, " | ")
		t.Logf("%s: %s", c.name, all)
		if !strings.HasPrefix(all, c.want) || strings.Contains(all, "jobs_message") || len(scansOf(all, c.query, "jobs")) > 0 {
			t.Errorf("%s: plan %q, want it to start with %q and read no other index of jobs", c.name, all, c.want)
		}
	}
}

// The turn list's waiting turns find the one machine that may take them by
// turn and by copy, never by reading every job or copy.
func TestFixedMachinesUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+fixedMachinesSQL, `["t_1"]`, DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, " | ")
	for _, want := range []string{"SEARCH j USING INDEX jobs_turn (turn=?)", "SEARCH s USING INDEX sqlite_autoindex_copies_1 (id=?)", "SEARCH f USING INDEX sqlite_autoindex_copies_1 (id=?)"} {
		if !strings.Contains(all, want) {
			t.Errorf("plan %q lacks %q", all, want)
		}
	}
}

// A close or put-away's end ends the turns it passed (endClosedTx) in End's
// writer. The update searches jobs_queue for the team's queued jobs, never
// every job the queue ever held (Agy review of the disk step: SCAN jobs on
// every close).
func TestEndClosedUsesItsIndex(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+endClosedSQL, Failed, ReasonSetup, "{}", 1, 1, DefaultTeam, "job_x")
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(plan, " | ")
	if !strings.Contains(all, "SEARCH jobs USING INDEX jobs_queue (team=? AND state=?)") || len(scansOf(all, endClosedSQL, "jobs")) > 0 {
		t.Errorf("plan %q, want a search of jobs_queue and no scan of jobs", all)
	}
}

// notAliases are words that may follow a table's name in a query and are no
// alias of it.
var notAliases = map[string]bool{"where": true, "from": true, "on": true, "join": true, "left": true, "inner": true, "cross": true,
	"natural": true, "using": true, "set": true, "order": true, "group": true, "limit": true, "union": true,
	"indexed": true, "not": true, "as": true, "values": true, "returning": true, "default": true}

var tableAlias = regexp.MustCompile(`(?i)\b(?:from|join|update|into)\s+([a-z_][a-z0-9_]*)(?:\s+(?:as\s+)?([a-z_][a-z0-9_]*))?|,\s*([a-z_][a-z0-9_]*)\s+([a-z_][a-z0-9_]*)\b`)

// aliasesOf are the names table goes by in query: its own and each alias.
// SQLite prints a table by its alias in a plan (SCAN j, not SCAN jobs), so a
// check for a scan of jobs must name every alias. shared are the aliases
// another table of the query also goes by (runners o beside jobs o): a plan
// does not say which table such a line reads, so a caller checks them its
// own way.
func aliasesOf(query, table string) (own, shared []string) {
	names := map[string]map[string]bool{} // alias -> the tables it names
	for _, m := range tableAlias.FindAllStringSubmatch(query, -1) {
		t, a := strings.ToLower(m[1]), strings.ToLower(m[2])
		if t == "" {
			t, a = strings.ToLower(m[3]), strings.ToLower(m[4])
		}
		if notAliases[a] || a == "" {
			a = t
		}
		if names[a] == nil {
			names[a] = map[string]bool{}
		}
		names[a][t] = true
	}
	for a, ts := range names {
		if !ts[table] {
			continue
		}
		if len(ts) > 1 {
			shared = append(shared, a)
		} else {
			own = append(own, a)
		}
	}
	slices.Sort(own)
	slices.Sort(shared)
	if !slices.Contains(own, table) && !slices.Contains(shared, table) {
		own = append(own, table)
	}
	return own, shared
}

// scansOf are the steps of plan (lines, or joined with " | ") that scan
// table, by any of its own names in query (aliasesOf): a full scan, through
// an index or not.
func scansOf(plan, query, table string) []string {
	own, _ := aliasesOf(query, table)
	var out []string
	for _, step := range strings.FieldsFunc(strings.ReplaceAll(plan, " | ", "\n"), func(r rune) bool { return r == '\n' }) {
		step = strings.TrimSpace(step)
		for _, a := range own {
			if step == "SCAN "+a || strings.HasPrefix(step, "SCAN "+a+" ") {
				out = append(out, step)
			}
		}
	}
	return out
}

// The alias check finds what a check for SCAN jobs missed, and leaves an
// alias two tables share to its caller.
func TestScansOfNamesEveryAlias(t *testing.T) {
	q := `SELECT 1 FROM jobs j JOIN attempts a ON a.job = j.id WHERE EXISTS (SELECT 1 FROM jobs AS lb, runners o WHERE lb.x = 1)
		AND NOT EXISTS (SELECT 1 FROM jobs o WHERE o.id = j.id) AND EXISTS (SELECT 1 FROM jobs WHERE id = 1)`
	own, shared := aliasesOf(q, "jobs")
	if !slices.Equal(own, []string{"j", "jobs", "lb"}) || !slices.Equal(shared, []string{"o"}) {
		t.Fatalf("aliases of jobs: own %v shared %v", own, shared)
	}
	plan := "SCAN j | SEARCH a USING INDEX attempts_job (job=?) | SCAN lb USING COVERING INDEX jobs_queue | SCAN o | SCAN jobs | SCAN json_each VIRTUAL TABLE INDEX 1:"
	if got := scansOf(plan, q, "jobs"); !slices.Equal(got, []string{"SCAN j", "SCAN lb USING COVERING INDEX jobs_queue", "SCAN jobs"}) {
		t.Fatalf("scans of jobs: %q", got)
	}
}

// A removal's look for first turns runs in the write transaction that hands the
// removal out: it reads the workspace's jobs, never every job there was.
func TestFirstAskedReadsOnlyItsWorkspace(t *testing.T) {
	q, _ := open(t)
	plan := planOf(t, q, firstAskedSQL, DefaultTeam, "ws", 5)
	if !strings.Contains(plan, "SEARCH j USING INDEX jobs_workspace (team=? AND <expr>=? AND kind=?)") || !strings.Contains(plan, "(team=? AND session=? AND kind=?)") || strings.Contains(plan, "SCAN") {
		t.Errorf("the plan:\n%s", plan)
	}
	plan = planOf(t, q, turnWaitsSQL, DefaultTeam, "ws", 5, "s")
	if !strings.Contains(plan, "SEARCH j USING INDEX jobs_workspace (team=? AND <expr>=? AND kind=?)") || strings.Contains(plan, "SCAN") {
		t.Errorf("the plan of the turns that wait:\n%s", plan)
	}
}
