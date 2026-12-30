package queue

import (
	"database/sql"
	"errors"
	"fmt"

	"github.com/staysup/agentbus/ids"
)

// errNoOwner: Open was given no owner. A queue makes jobs from the moment it
// opens, so it never opens without one (found in review 2026-12-08,
// t_f712813f68f84d63: a queue opened without its owner made jobs that
// named none).
var errNoOwner = errors.New("queue: the owner is empty")

// giveOwner gives the jobs made before 0.6.15, which name no owner, the
// queue's owner (Open): a job's owner is then always on its row, and nothing
// reads an empty one as anybody.
func giveOwner(db *sql.DB, owner ids.OwnerID) error {
	if _, err := db.Exec(`UPDATE jobs SET owner = ? WHERE owner = ''`, string(owner)); err != nil {
		return fmt.Errorf("queue: give older jobs their owner: %w", err)
	}
	return nil
}

// markCopyTurns writes isolate on every turn job of a copy workspace whose
// spec does not say it: a continuation queued by a build that named only its
// session. Its refusal, its wall and its token's grant are then all read from that
// one field (WorksInCopy), as for every other turn (found in review
// 2026-12-08, t_f712813f68f84d63: the grant read it as Direct while the
// runner walled it). A job whose workspace has no copy row is left as it is:
// nothing says it runs in a copy.
func markCopyTurns(db *sql.DB) error {
	if _, err := db.Exec(`UPDATE jobs SET spec = json_set(spec, '$.isolate', json('true'))
		WHERE kind = '` + KindTurn + `'
		AND COALESCE(json_extract(spec, '$.isolate'), 0) = 0
		AND COALESCE(json_extract(spec, '$.repo'), '') = '' AND COALESCE(json_extract(spec, '$.repo_ref'), '') = ''
		AND EXISTS (SELECT 1 FROM copies c WHERE c.team = jobs.team AND c.kind = '` + WorkspaceCopy + `'
			AND c.id = COALESCE(NULLIF(json_extract(jobs.spec, '$.workspace'), ''), jobs.session))`); err != nil {
		return fmt.Errorf("queue: mark older copy turns: %w", err)
	}
	return nil
}
