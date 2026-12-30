package queue

import (
	"database/sql"
	"fmt"
	"net/http"
	"time"
)

// copyJobKinds are the jobs that worked on a copy, or wrote its changes in the
// person's folder. Copy is retired (0.7.7), so nothing makes one any more.
const copyJobKinds = `('apply','preview','discard','update','close','put_away')`

// liveJobKinds are the kinds this build does, or refuses in words of their own
// (an old run_command job).
const liveJobKinds = `('` + KindTurn + `','` + KindFolder + `','` + KindHome + `','` + KindProcesses + `','` + KindRemove + `','` + KindExec + `')`

// CopyJobRetired is why a job of copyJobKinds ends undone.
const CopyJobRetired = "Copy is retired, so this job, which an earlier version queued for a copy, was not done. Nothing in your folder or in the copy was changed"

// endOldKindsTx ends every queued job of a kind this build does not do, failed
// and saying why. Control ends them itself, at its start (RenewLeases): one
// whose time has not come, or whose machine never comes back, waits for no
// runner. None comes later: nothing makes these kinds, and one that runs is
// never queued again (expire).
func endOldKindsTx(tx *sql.Tx, now time.Time) error {
	end := func(why, status, kinds string) error {
		if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = json_object('refused', `+why+`, 'status', `+status+`), updated = ?, ended = ?
			WHERE state = 'queued' AND kind `+kinds, Failed, ReasonSetup, nanos(now), nanos(now)); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
		return nil
	}
	if err := end(`'`+CopyJobRetired+`'`, fmt.Sprint(http.StatusGone), `IN `+copyJobKinds); err != nil {
		return err
	}
	return end(`'this version of AgentBus does not run jobs of kind "' || kind || '"'`, fmt.Sprint(http.StatusBadRequest), `NOT IN `+liveJobKinds)
}
