package queue

import (
	"database/sql"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/testwait"
)

// A take that finds nothing answers while another call holds the write
// connection: idle takes kept it busy, and a runner's start waited behind
// them past what the runner waits (CI run 49503855349, 2026-12-15). A take
// still waits for the writer when it has work there: a job to claim, a sweep
// a second old.
func TestIdleTakeHoldsNoWriteConnection(t *testing.T) {
	var clock atomic.Int64
	clock.Store(time.Unix(1_800_000_000, 0).UnixNano())
	q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return time.Unix(0, clock.Load()) }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	r, err := q.RegisterRunner(DefaultTeam, "r", nil, "h", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The first take sweeps and writes the runner's seen.
	if _, _, ok, err := q.Take(r.ID, lease, LaneInteractive); err != nil || ok {
		t.Fatalf("the first take: ok %v, %v", ok, err)
	}
	// hold holds the write connection until the returned func lets go.
	hold := func() func() {
		release, holding, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		go func() {
			held <- q.tx(func(*sql.Tx) error { close(holding); <-release; return nil })
		}()
		testwait.Recv(t, "the held write connection", holding)
		return func() {
			close(release)
			if err := testwait.Recv(t, "the held transaction's end", held); err != nil {
				t.Fatal(err)
			}
		}
	}
	type taken struct {
		ok  bool
		err error
	}
	// takeBehind takes in lane while the write connection is held, and says
	// whether the take answered before it waited for the writer.
	takeBehind := func(lane Lane) (answered bool, got taken) {
		waitsBefore := q.db.db.Stats().WaitCount
		release := hold()
		done := make(chan taken, 1)
		go func() {
			_, _, ok, err := q.Take(r.ID, lease, lane)
			done <- taken{ok, err}
		}()
		var early *taken
		testwait.Until(t, "the take answered or waited for the writer", func() bool {
			select {
			case g := <-done:
				early = &g
				return true
			default:
				return q.db.db.Stats().WaitCount > waitsBefore || q.db.gate.queued() > 0
			}
		})
		release()
		if early != nil {
			return true, *early
		}
		return false, testwait.Recv(t, "the take", done)
	}

	for _, lane := range []Lane{LaneInteractive, LaneDelegated, LaneFolders} {
		if answered, got := takeBehind(lane); !answered || got.ok || got.err != nil {
			t.Fatalf("an idle take in lane %s behind a held writer: answered %v, ok %v, %v; want answered with nothing", lane, answered, got.ok, got.err)
		}
	}
	// A job to claim: the take waits for the writer, then claims it.
	j := job(t, q, "")
	if answered, got := takeBehind(LaneInteractive); answered || !got.ok || got.err != nil {
		t.Fatalf("a take with a job to claim: answered early %v, ok %v, %v; want it to wait and claim", answered, got.ok, got.err)
	}
	if got := get(t, q, j.ID); got.State != Taken {
		t.Fatalf("the job is %s, want taken", got.State)
	}
	// A second with no sweep: the next take sweeps, through the writer.
	clock.Add(int64(sweepEvery))
	if answered, got := takeBehind(LaneInteractive); answered || got.err != nil {
		t.Fatalf("a take a second after the last sweep: answered early %v, %v; want it to sweep", answered, got.err)
	}
}
