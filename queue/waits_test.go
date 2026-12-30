package queue

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// countingReader counts the queries a check makes.
type countingReader struct {
	db reader
	n  int
}

func (c *countingReader) QueryRow(q string, args ...any) *sql.Row {
	c.n++
	return c.db.QueryRow(q, args...)
}

func (c *countingReader) Query(q string, args ...any) (*sql.Rows, error) {
	c.n++
	return c.db.Query(q, args...)
}

// settledAsks registers n ons into into, over sessions that each ran a turn
// the on has read: settled asked work, as a coordinator's finished asks
// leave it.
func settledAsks(t *testing.T, q *Queue, into, turn string, n int) {
	t.Helper()
	for i := range n {
		s := fmt.Sprintf("%s-child%04d", into, i)
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: ids.SessionID(s), Prompt: "work"}, Links{})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`UPDATE jobs SET state = ?, ended = 1 WHERE id = ?`, Finished, j.ID); err != nil {
			t.Fatal(err)
		}
		o, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: s}, into, OnReportDone, "",
			Maker{Session: into, Turn: turn}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := q.db.Exec(`INSERT OR IGNORE INTO on_fires(on_id, key, job, error, created) VALUES(?,?,'','',0)`, o.ID, j.Turn); err != nil {
			t.Fatal(err)
		}
	}
}

// 2026-12-08, the person's control at 99% CPU with 1,247 ons: a held result
// over a coordinator is checked again every tick, and the check walked every
// session the coordinator asked, one query per session, each reading every
// live on through ons_live: 0.8 s a tick at 1,240 asks. The check is two
// queries now (unread, waits), whatever the number of asks.
func TestWatchTickWalksOnlyTheAskedOns(t *testing.T) {
	for _, n := range []int{1, 200} {
		q, _ := open(t)
		settledAsks(t, q, "coord", "t_coord", n)
		c := &countingReader{db: q.db}
		busy, err := done(c, DefaultTeam, "on_none", "coord")
		if err != nil || busy {
			t.Fatalf("%d settled asks: busy %v, %v; want not busy", n, busy, err)
		}
		if c.n != 2 {
			t.Errorf("%d settled asks: the check made %d queries, want 2 (unread and waits)", n, c.n)
		}
		// The last ask runs again: the coordinator waits, found by the same
		// one query.
		if _, err := q.db.Exec(`UPDATE jobs SET ended = NULL, state = ? WHERE session = ?`, Running, fmt.Sprintf("coord-child%04d", n-1)); err != nil {
			t.Fatal(err)
		}
		c.n = 0
		if busy, err := done(c, DefaultTeam, "on_none", "coord"); err != nil || !busy || c.n != 2 {
			t.Fatalf("%d asks, one running: busy %v, %v, %d queries; want busy in 2", n, busy, err, c.n)
		}
	}
}

// waitsSQL walks the asked sessions from the session out: each of its three
// reads of ons searches ons_into by the session delivered into, and none
// reads every live on (ons_live) or every job.
func TestWaitsUsesItsIndexes(t *testing.T) {
	q, _ := open(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+waitsSQL, DefaultTeam, "s", OnTurnCompleted, OnCommandEnded, KindTurn)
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
	if strings.Count(all, "SEARCH o USING INDEX ons_into (team=? AND session=? AND event=?)") != 3 ||
		strings.Contains(all, "ons_live") || len(scansOf(all, waitsSQL, "ons")) > 0 || len(scansOf(all, waitsSQL, "jobs")) > 0 {
		t.Fatalf("plan %q: want each of the three reads of ons by ons_into, by session", all)
	}
}
