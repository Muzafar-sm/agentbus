package queue

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// boundNow numbers the plain parameters in order and gives every nowParam
// the next number; quoted text is left as it is, and a query with no
// nowParam is returned unchanged.
func TestBoundNow(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{`SELECT 1 WHERE a = ?`, `SELECT 1 WHERE a = ?`},
		{`a = ? AND b <= :now AND c = ? OR d <= :now`, `a = ?1 AND b <= ?3 AND c = ?2 OR d <= ?3`},
		{`json_extract(x, '$.a?:now') = ? AND y <= :now`, `json_extract(x, '$.a?:now') = ?1 AND y <= ?2`},
		{`"q?" = ? AND :now > 0`, `"q?" = ?1 AND ?2 > 0`},
	} {
		if got := boundNow(c.in); got != c.want {
			t.Errorf("boundNow(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	for _, in := range []string{`a = ?1 AND b <= :now`, `a = :team AND b <= :now`, `a <= :nowx AND b <= :now`, `'open AND b <= :now`} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("boundNow(%q) did not panic", in)
				}
			}()
			boundNow(in)
		}()
	}
}

// planOf is the query's plan, one line per step.
func planOf(t *testing.T, q *Queue, query string, args ...any) string {
	t.Helper()
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+query, args...)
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
	return strings.Join(plan, "\n")
}

// A query that binds the time plans as the same query with the time written
// in, as every one did before (2026-12-22): no index or range of jobs stops
// matching. Each searches jobs by an index, never scans it: SQLite names a
// table by its alias in a plan, so the check names every alias of jobs. The
// lane's o is jobs in laneTake but runners in harnessTake and wallTake (a
// scan of the runners, as before), so laneTake's o is checked by its search.
func TestTimeBoundQueriesPlanAsTheirLiteral(t *testing.T) {
	q, c := open(t)
	now := nanos(c.now())
	queries := []struct {
		name, query string
		args        []any // the time last
	}{
		{"turns ahead", turnsAheadSQL(), []any{"job_x", DefaultTeam, now}},
		{"pending notes", readNotesSQL(`n.team = ? AND n.session = ? AND ` + pendingNote("n", givenSQL())), []any{DefaultTeam, "s", "agt_x", "claude", "t_x", now}},
	}
	var kinds []string
	for _, lane := range []Lane{LaneInteractive, LaneDelegated, LaneFolders} {
		kinds = append(kinds, takeKinds(lane)...)
	}
	if slices.Sort(kinds); len(slices.Compact(kinds)) != 5 {
		t.Fatalf("%d kinds of take, want the 5 laneFilter gives", len(kinds))
	}
	for _, k := range kinds {
		queries = append(queries, struct {
			name, query string
			args        []any
		}{"take " + k, boundNow(takeSQL(k)), takeArgs("run_x", DefaultTeam, c.now())})
	}
	for _, c := range queries {
		n := len(c.args)
		literal := regexp.MustCompile(`\?`+strconv.Itoa(n)+`\b`).ReplaceAllString(c.query, strconv.FormatInt(now, 10))
		if literal == c.query {
			t.Fatalf("%s: the time is not its parameter ?%d:\n%s", c.name, n, c.query)
		}
		bound, written := planOf(t, q, c.query, c.args...), planOf(t, q, literal, c.args[:n-1]...)
		if bound != written {
			t.Errorf("%s: the plan with the time bound:\n%s\nwant the plan with it written in:\n%s", c.name, bound, written)
		}
		if len(scansOf(bound, c.query, "jobs")) > 0 || !strings.Contains(bound, "SEARCH") {
			t.Errorf("%s: plan scans jobs:\n%s", c.name, bound)
		}
		if strings.Contains(c.query, "o.id != j.id") && !strings.Contains(bound, "SEARCH o USING INDEX jobs_workspace (team=? AND <expr>=?)") {
			t.Errorf("%s: the lane's jobs o are not searched by jobs_workspace:\n%s", c.name, bound)
		}
	}
}

// tracedConn is a sqlite connection that tells traceQuery each query it
// runs or prepares, and each run of a statement it prepared.
type tracedConn struct{ inner sqliteConn }

type sqliteConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
	driver.Pinger
}

type tracedStmt struct {
	driver.Stmt
	query string
}

var (
	traceMu    sync.Mutex
	traceQuery func(string)
	traceOnce  sync.Once
)

func traced(query string) {
	traceMu.Lock()
	f := traceQuery
	traceMu.Unlock()
	if f != nil {
		f(query)
	}
}

type tracedDriver struct{ inner driver.Driver }

func (d tracedDriver) Open(name string) (driver.Conn, error) {
	c, err := d.inner.Open(name)
	if err != nil {
		return nil, err
	}
	return &tracedConn{inner: c.(sqliteConn)}, nil
}

func (c *tracedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}
func (c *tracedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	s, err := c.inner.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	return &tracedStmt{Stmt: s, query: query}, nil
}
func (c *tracedConn) Close() error { return c.inner.Close() }
func (c *tracedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}
func (c *tracedConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	return c.inner.BeginTx(ctx, o)
}
func (c *tracedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	traced(query)
	return c.inner.ExecContext(ctx, query, args)
}
func (c *tracedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	traced(query)
	return c.inner.QueryContext(ctx, query, args)
}
func (c *tracedConn) ResetSession(ctx context.Context) error { return c.inner.ResetSession(ctx) }
func (c *tracedConn) IsValid() bool                          { return c.inner.IsValid() }
func (c *tracedConn) Ping(ctx context.Context) error         { return c.inner.Ping(ctx) }

func (s *tracedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	traced(s.query)
	return s.Stmt.(driver.StmtExecContext).ExecContext(ctx, args)
}
func (s *tracedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	traced(s.query)
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}

// A runner's take runs the same query texts at any time: the time is bound,
// never written into a text, so SQLite parses no new statement per take and
// a prepared one serves them all. Two takes a minute apart, each in every
// lane, run the same texts, and none holds a number as long as a time.
func TestTakeRunsTheSameTextsAtAnyTime(t *testing.T) {
	traceOnce.Do(func() {
		db, _ := sql.Open("sqlite", "")
		sql.Register("sqlite-traced", tracedDriver{inner: db.Driver()})
		db.Close()
	})
	var clock atomic.Int64
	clock.Store(time.Unix(1_800_000_000, 0).UnixNano())
	q, err := openOn("sqlite-traced", filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return time.Unix(0, clock.Load()) }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	r, err := q.RegisterRunner(DefaultTeam, "r", nil, "h", nil)
	if err != nil {
		t.Fatal(err)
	}
	// takes takes once in every lane and returns the texts it ran.
	takes := func() map[string]bool {
		t.Helper()
		seen := map[string]bool{}
		var mu sync.Mutex
		traceMu.Lock()
		traceQuery = func(s string) { mu.Lock(); seen[s] = true; mu.Unlock() }
		traceMu.Unlock()
		defer func() { traceMu.Lock(); traceQuery = nil; traceMu.Unlock() }()
		for _, lane := range []Lane{LaneInteractive, LaneDelegated, LaneFolders} {
			if _, _, ok, err := q.Take(r.ID, lease, lane); err != nil || ok {
				t.Fatalf("take in %s: ok %v, %v", lane, ok, err)
			}
		}
		return seen
	}
	// The first take of each pair sweeps in a transaction; the second, soon
	// after, finds nothing without one (takeidle.go).
	first := takes()
	clock.Add(int64(100 * time.Millisecond))
	soon := takes()
	clock.Add(int64(RunnerFresh + time.Second))
	later := takes()
	clock.Add(int64(100 * time.Millisecond))
	laterSoon := takes()

	timeLike := regexp.MustCompile(`[0-9]{13,}`)
	for _, c := range []struct {
		name     string
		at, then map[string]bool
	}{{"a take that sweeps", first, later}, {"a take soon after", soon, laterSoon}} {
		took := 0
		for s := range c.at {
			if strings.Contains(s, "FROM jobs j, runners r WHERE r.id = ?1") {
				took++
			}
			if timeLike.MatchString(s) {
				t.Errorf("%s ran a text with a time in it:\n%s", c.name, s)
			}
		}
		if took == 0 {
			t.Errorf("%s did not run the take's query: %d texts", c.name, len(c.at))
		}
		for s := range c.then {
			if !c.at[s] {
				t.Errorf("%s a minute later ran a text the first did not:\n%s", c.name, s)
			}
		}
		for s := range c.at {
			if !c.then[s] {
				t.Errorf("%s a minute later did not run a text the first did:\n%s", c.name, s)
			}
		}
	}
}

// A prepare that fails is not kept: the next call tries again and keeps the
// statement it prepares. Here the first fails because the table it reads is
// not there yet.
func TestStmtCacheTriesAFailedPrepareAgain(t *testing.T) {
	q, _ := open(t)
	c := newStmtCache(q.db.Prepare)
	t.Cleanup(c.close)
	const text = `SELECT COUNT(*) FROM later WHERE id = ?`
	if s := c.prepare(text); s != nil || c.has(text) != nil {
		t.Fatalf("a prepare of a missing table: %v, kept %v", s, c.has(text))
	}
	if _, err := q.db.Exec(`CREATE TABLE later (id TEXT)`); err != nil {
		t.Fatal(err)
	}
	s := c.prepare(text)
	if s == nil || c.has(text) != s || c.prepare(text) != s {
		t.Fatalf("the prepare after: %v, kept %v", s, c.has(text))
	}
	var n int
	if err := s.QueryRow("x").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the prepared statement: %d, %v", n, err)
	}
}
