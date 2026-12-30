package queue

import (
	"database/sql"
	"errors"
	"fmt"
)

// Current says the attempt is the runner's and current: ErrNotFound,
// ErrStale and the like otherwise, as the other attempt calls answer. It
// answers the attempt's job.
func (q *Queue) Current(runnerID, attemptID string, number int) (Job, error) {
	j, _, err := q.CurrentAttempt(runnerID, attemptID, number)
	return j, err
}

// Ran is the job and the attempt runnerID ran as attemptID with number,
// current or ended: what the attempt's record belongs to. A runner sends
// its attempt's record from its own store, an outbox, until control has it
// all (runner/outbox.go), and a call can end after its attempt did, so the
// record outlives the attempt's lease. Only the runner that ran it.
func (q *Queue) Ran(runnerID, attemptID string, number int) (Job, Attempt, error) {
	var j Job
	var a Attempt
	err := q.tx(func(tx *sql.Tx) error {
		var err error
		a, err = scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ? AND runner = ?`, attemptID, runnerID))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err == nil && a.Number != number {
			return ErrStale
		}
		if err != nil {
			return fmt.Errorf("queue: read attempt: %w", err)
		}
		if j, err = scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, a.Job)); err != nil {
			return fmt.Errorf("queue: read job: %w", err)
		}
		return nil
	})
	return j, a, err
}

// CurrentAttempt is Current with the attempt itself.
//
// It reads through the readers (rd, as Open says why) and goes to the
// writer only when there is something to write: an attempt whose lease has
// run out by the clock, which current settles (expire) in a transaction.
// Every request with a turn token asks this at the door (jobs.attemptJob);
// on the writer each one waited in one line with every write (2026-12-21,
// the step after 3159c9b; TestTurnRouteDoesNotWaitForAWrite). A read sees
// the last commit, and a lease it finds alive the transaction would too:
// extendIfAway only lengthens leases. A lease that looks run out goes to the
// transaction, which extends it first if control was away.
func (q *Queue) CurrentAttempt(runnerID, attemptID string, number int) (Job, Attempt, error) {
	j, a, settled, err := q.currentRead(runnerID, attemptID, number)
	if settled {
		return j, a, err
	}
	err = q.tx(func(tx *sql.Tx) error {
		var err error
		a, j, err = current(tx, q.txNow(), runnerID, attemptID, number)
		return err
	})
	return j, a, err
}

// currentRead is current through the readers, in one read transaction so
// the attempt and its job are of one commit. settled says it has the answer;
// false leaves the attempt to the writer: its lease ran out by the clock and
// no accepted finish holds it, so current must settle it.
func (q *Queue) currentRead(runnerID, attemptID string, number int) (j Job, a Attempt, settled bool, err error) {
	tx, err := q.rd.Begin()
	if err != nil {
		return j, a, true, fmt.Errorf("queue: begin read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	a, err = scanAttempt(tx.QueryRow(`SELECT `+attemptCols+` FROM attempts WHERE id = ? AND runner = ?`, attemptID, runnerID))
	if errors.Is(err, sql.ErrNoRows) {
		return j, a, true, ErrNotFound
	}
	if err != nil {
		return j, a, true, fmt.Errorf("queue: read attempt: %w", err)
	}
	if j, err = scanJob(tx.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, a.Job)); err != nil {
		return j, a, true, fmt.Errorf("queue: read job: %w", err)
	}
	if a.Number != number || j.Attempt != a.ID || (a.State != Taken && a.State != Running) {
		return j, a, true, ErrStale
	}
	if q.now().Before(a.LeaseUntil) || accepted(tx, a.ID) {
		return j, a, true, nil
	}
	return j, a, false, nil
}
