//go:build integration

package runner

import (
	"database/sql"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// A heartbeat held up by a slow queue does not lose a healthy attempt. The
// queue has one connection, so a heartbeat waits for every write before it;
// here another connection holds the write lock while a turn runs, as a slow
// commit did under the gate's parallel load, and the queue's clock moves
// 2.5 s on while it is held. With the test world's old 2 s lease the job
// failed runner_lost and its finish was refused with 409
// (TestFoldersTypedAtOnceAllListed, 2026-11-26).
func TestHeartbeatWaitsOutASlowQueue(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	// _txlock=immediate: the transaction takes the write lock when it
	// begins, so it never meets a busy queue half way.
	db, err := sql.Open("sqlite", "file:"+w.jobsDB+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// The runner's own writes may hold the lock now: a busy queue is
	// contention to wait out, never a failure, so the test tries again until
	// it has the lock.
	var tx *sql.Tx
	testwait.Until(t, "the queue's write lock", func() bool {
		tx, err = db.Begin()
		return err == nil
	})
	// A write takes the lock: every queue call waits behind it.
	if _, err := tx.Exec(`UPDATE jobs SET updated = updated WHERE id = ?`, j.ID); err != nil {
		t.Fatal(err)
	}
	w.skew.Add(int64(2500 * time.Millisecond))
	// A heartbeat that reaches control after the lock was taken waits
	// behind it.
	held := w.beats.Load()
	waitFor(t, "a heartbeat behind the held lock", func() bool { return w.beats.Load() > held })
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	// A heartbeat after the lock let go, read with the moved clock.
	after := w.beats.Load()
	waitFor(t, "a heartbeat after the lock let go", func() bool { return w.beats.Load() > after })
	w.release()
	waitFor(t, "the job ended", func() bool { return w.job(t, j.ID).Ended != nil })
	if got := w.job(t, j.ID); got.State != queue.Finished {
		t.Fatalf("the job ended %s %s after a slow queue, want finished", got.State, got.Reason)
	}
}
