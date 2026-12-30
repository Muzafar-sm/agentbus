package queue

// A take that finds nothing holds no write connection.
//
// Every runner keeps a take open in each of its lanes (two for turns, four
// for folders), and control answers each one again every second and on every
// wake (jobs.Server.take). Each answer was a write transaction on the queue's
// one write connection: a sweep, the runner's seen, the choice of a job. An
// idle machine's takes kept that connection busy, and every call that had
// real work to do (a start, a heartbeat, a finish, a new job) waited behind
// them. On CI under -race, 2026-12-15, the wait grew past what a runner waits
// for an answer, so a turn never started (run 49503855349). Measured then on
// one runner with no job queued: making one job waited 0.5 to 0.9 s.
//
// So a take first asks the read connections, which never wait for the
// writer (WAL), whether its transaction would do anything; only then does it
// take the write connection. It would when a job may be chosen,
// the runner's seen is old or its protocol refusal is kept, or nothing
// swept the queue for a second. That last keeps the sweep a take did on every
// answer, once a second for the queue rather than for each take.

import (
	"database/sql"
	"time"
)

// seenEvery is how old a runner's seen may be before a take writes it again.
// Every reader of seen allows RunnerFresh, four times this.
const seenEvery = RunnerFresh / 4

// sweepEvery is how long a take may go without a sweep of the queue before it
// sweeps, as the take of every lane did each second before.
const sweepEvery = time.Second

// swept notes that a sweep of the queue committed at now.
func (q *Queue) swept(now time.Time) {
	q.mu.Lock()
	if now.After(q.sweptAt) {
		q.sweptAt = now
	}
	q.mu.Unlock()
}

// takeIdle says that a take of runnerID in lane would change nothing and
// claim nothing, read from the read connections. False when it cannot tell:
// the take's transaction then decides.
func (q *Queue) takeIdle(runnerID string, lane Lane) bool {
	now := q.now()
	q.mu.Lock()
	sweptAt := q.sweptAt
	q.mu.Unlock()
	if now.Sub(sweptAt) >= sweepEvery || now.Before(sweptAt) {
		return false
	}
	var team string
	var atOnce, protocolAt sql.NullInt64
	var caps sql.NullString
	var seen, protocol int64
	if err := q.readRow(`SELECT team, at_once, caps, seen, protocol, protocol_at FROM runners WHERE id = ? AND removed IS NULL`,
		runnerID).Scan(&team, &atOnce, &caps, &seen, &protocol, &protocolAt); err != nil {
		return false // a removed runner is refused by the transaction
	}
	if now.Sub(fromNanos(seen)) >= seenEvery || protocol != 0 || protocolAt.Valid {
		return false
	}
	kinds, places := laneFilter(lane, turnsAtOnce(atOnce, capsOf(caps)), capsOf(caps))
	if places >= 0 {
		var busy int
		if err := q.readRow(busySQL(kinds), runnerID).Scan(&busy); err != nil {
			return false
		}
		if busy >= places {
			return true
		}
	}
	var id string
	err := q.takeRow(nil, kinds, takeArgs(runnerID, team, now)...).Scan(&id)
	return err == sql.ErrNoRows
}
