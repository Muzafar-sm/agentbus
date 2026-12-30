package queue

import (
	"database/sql"
	"testing"
	"time"

	"github.com/staysup/agentbus/testwait"
)

// 2026-12-08: the queue has one connection for writes, and a periodic job's
// transaction (the tick's settle, a sweep) holds it while it runs. The
// session and turn lists read through that same connection and waited for
// every such transaction. They read through rd now, which a write never
// holds: each list read answers while a transaction is open, and sees what
// was committed before it, not what the open one wrote.
func TestListReadsDoNotWaitForAWrite(t *testing.T) {
	q, _ := open(t)
	j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "lists", Prompt: "hi"}, Links{})
	if err != nil {
		t.Fatal(err)
	}
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- q.tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(`UPDATE jobs SET state = ? WHERE id = ?`, Cancelled, j.ID); err != nil {
				return err
			}
			close(entered)
			<-release
			return nil
		})
	}()
	testwait.Recv(t, "the periodic job's transaction is open", entered)

	if _, err := q.Closed(DefaultTeam); err != nil {
		t.Fatal(err)
	}
	latest, err := q.LatestTurns(DefaultTeam, []string{string(j.Session)})
	if err != nil {
		t.Fatal(err)
	}
	if got := latest[string(j.Session)]; got.ID != j.ID || got.State != Queued {
		t.Fatalf("latest turn %s %s, want %s queued: a list sees only what was committed", got.ID, got.State, j.ID)
	}
	waiting, err := q.Waiting(DefaultTeam)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("waiting %d, %v; want the one queued job", len(waiting), err)
	}
	if _, err := q.NeverStarted(DefaultTeam, "", time.Time{}, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.JobsByTurns(DefaultTeam, []string{j.Turn}); err != nil {
		t.Fatal(err)
	}

	close(release)
	if err := testwait.Recv(t, "the transaction commits", done); err != nil {
		t.Fatal(err)
	}
	// Committed: the next list read sees it.
	latest, err = q.LatestTurns(DefaultTeam, []string{string(j.Session)})
	if err != nil || latest[string(j.Session)].State != Cancelled {
		t.Fatalf("after the commit: %+v, %v; want cancelled", latest[string(j.Session)], err)
	}
}
