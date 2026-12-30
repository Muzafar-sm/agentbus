package queue

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/testwait"
)

// 2026-12-19: one POST /api/v0/turns took over 300 s to answer under a
// cockpit's polling storm. Every API request checked its key with reads on
// the queue's one write connection (key, Live, twice each), and the route
// read HasKey, SessionHasWork, TurnsAhead and Get there too. Each read
// waited in one line with every write and every other request's reads, so
// the line grew with the requests sent and the route stood in it about ten
// times. Those reads go through rd now: each answers while a transaction
// holds the writer, and sees what was committed before it. The route waits
// in the writer's line once, for its own write.
func TestTurnReadsDoNotWaitForAWrite(t *testing.T) {
	q, c := open(t)
	const hash = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
	k, err := q.CreateKey(DefaultTeam, "test", policy.Root(), nil, hash, c.now())
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := q.Create(DefaultTeam, KindTurn, "k-reads", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "reads", Workspace: "reads", Prompt: "hi"}, Links{})
	if err != nil {
		t.Fatal(err)
	}
	// A revoke of the key, held open on the writer.
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- q.tx(func(tx *sql.Tx) error {
			if _, err := tx.Exec(`UPDATE api_keys SET revoked = 1 WHERE id = ?`, k.ID); err != nil {
				return err
			}
			close(entered)
			<-release
			return nil
		})
	}()
	testwait.Recv(t, "the revoke's transaction is open", entered)

	read := make(chan error, 1)
	go func() {
		read <- func() error {
			if got, err := q.KeyByHash(hash); err != nil || got.ID != k.ID {
				return errors.New("KeyByHash: the key's revoke is not committed yet, so the key holds")
			}
			if err := q.Live(DefaultTeam, k.ID); err != nil {
				return err
			}
			if known, err := q.HasKey(DefaultTeam, "k-reads"); err != nil || !known {
				return errors.New("HasKey: want the key known")
			}
			if busy, err := q.SessionHasWork(DefaultTeam, "reads"); err != nil || !busy {
				return errors.New("SessionHasWork: want the session busy")
			}
			if _, err := q.TurnsAhead(DefaultTeam, j.ID); err != nil {
				return err
			}
			if got, err := q.Get(DefaultTeam, j.ID); err != nil || got.ID != j.ID {
				return errors.New("Get: want the job")
			}
			return nil
		}()
	}()
	// On today's writer these reads wait for the transaction, which waits
	// for them: the test binary's -timeout ends it.
	if err := testwait.Recv(t, "the turn route's reads, while a write is open", read); err != nil {
		t.Fatal(err)
	}

	close(release)
	if err := testwait.Recv(t, "the revoke commits", done); err != nil {
		t.Fatal(err)
	}
	// Committed: the next check sees the revoke.
	if _, err := q.KeyByHash(hash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("KeyByHash after the revoke: %v, want ErrNotFound", err)
	}
	if err := q.Live(DefaultTeam, k.ID); !errors.Is(err, ErrTreeRevoked) {
		t.Fatalf("Live after the revoke: %v, want ErrTreeRevoked", err)
	}
}

// 2026-12-21, the step after: every request with a turn token asks
// CurrentAttempt at the door (jobs.attemptJob), and it read in a write
// transaction, so a turn's request waited in the writer's line. A lease
// still alive answers through the readers while a transaction holds the
// writer. A lease that ran out still goes to the writer, which settles it
// (expire) and answers ErrStale, as before.
func TestCurrentAttemptReadsWithoutTheWriter(t *testing.T) {
	q, c := open(t)
	r := runner(t, q, 1)
	j := job(t, q, "k-current")
	_, a := take(t, q, r)

	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- q.tx(func(tx *sql.Tx) error {
			close(entered)
			<-release
			return nil
		})
	}()
	testwait.Recv(t, "a transaction holds the writer", entered)
	got := make(chan error, 1)
	go func() {
		gj, ga, err := q.CurrentAttempt(r.ID, a.ID, a.Number)
		if err == nil && (gj.ID != j.ID || ga.ID != a.ID) {
			err = errors.New("CurrentAttempt: another job or attempt")
		}
		got <- err
	}()
	// On today's writer this waits for the transaction, which waits for it:
	// the test binary's -timeout ends it.
	if err := testwait.Recv(t, "CurrentAttempt of a live lease, while a write is open", got); err != nil {
		t.Fatal(err)
	}
	// A number not the attempt's is stale from the readers too.
	if _, _, err := q.CurrentAttempt(r.ID, a.ID, a.Number+1); !errors.Is(err, ErrStale) {
		t.Fatalf("CurrentAttempt of another number: %v, want ErrStale", err)
	}
	close(release)
	if err := testwait.Recv(t, "the transaction ends", done); err != nil {
		t.Fatal(err)
	}

	// The lease runs out: the writer settles it, as Sweep would.
	c.add(lease + time.Second)
	if _, _, err := q.CurrentAttempt(r.ID, a.ID, a.Number); !errors.Is(err, ErrStale) {
		t.Fatalf("CurrentAttempt after the lease ran out: %v, want ErrStale", err)
	}
	after := state(t, q, j.ID)
	if after.State != Queued || after.Attempt != "" {
		t.Fatalf("after the lease ran out: state %s attempt %q, want queued with none", after.State, after.Attempt)
	}
	if _, _, err := q.CurrentAttempt(r.ID, a.ID, a.Number); !errors.Is(err, ErrStale) {
		t.Fatalf("CurrentAttempt of the settled attempt: %v, want ErrStale", err)
	}
}
