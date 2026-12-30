package queue

import "database/sql"

// GiveBack hands back a claim control took for a runner but could not hand
// over (jobs.Server.take: what was due could not be recorded), so the next
// take runs the job now, not a lease later. Only an attempt still taken,
// never started, goes back: the runner never heard of it, so nothing was
// spent and nothing of it can run. It settles as its lease running out
// would (expire), so it keeps its attempt row and the job stays shown, and
// any fact the claim made due (a note's turn.asked, jobs_asked_taken) stays
// due for the next write. An attempt that is not current, or not this
// runner's, is left as it is.
func (q *Queue) GiveBack(runnerID, attemptID string, number int) error {
	given := false
	err := q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		a, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil || a.State != Taken {
			return err
		}
		given = true
		return expire(tx, now, a, j)
	})
	if given && err == nil {
		q.wake()
	}
	return err
}
