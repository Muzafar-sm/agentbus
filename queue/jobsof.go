package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/staysup/agentbus/ids"
)

// jobWorkspace is the workspace a job runs in, in SQL: its spec workspace, or its
// session (its own workspace). The turns of one workspace share its line, so its
// jobs are scoped by this key, not by session.
const jobWorkspace = `COALESCE(NULLIF(json_extract(spec, '$.workspace'), ''), session)`

// dropJobs removes team's ended jobs of kind that match where (on jobs,
// with one argument), and their attempts and attempt events.
func (q *Queue) dropJobs(team, kind, where string, arg any) error {
	return q.tx(func(tx *sql.Tx) error {
		return dropJobsTx(tx, team, kind, where, arg)
	})
}

func dropJobsTx(tx *sql.Tx, team, kind, where string, arg any) error {
	jobs := `SELECT id FROM jobs WHERE team = ? AND kind = '` + kind + `' AND ended IS NOT NULL AND ` + where
	for _, del := range []string{
		`DELETE FROM carries WHERE id IN (` + jobs + `)`,
		`DELETE FROM attempt_events WHERE attempt IN (SELECT id FROM attempts WHERE job IN (` + jobs + `))`,
		`DELETE FROM attempts WHERE job IN (` + jobs + `)`,
		`DELETE FROM jobs WHERE id IN (` + jobs + `)`,
	} {
		if _, err := tx.Exec(del, team, arg); err != nil {
			return fmt.Errorf("queue: drop %s jobs: %w", kind, err)
		}
	}
	return nil
}

// firstSpec is the spec of the session's first turn job: the folder it
// names.
func (q *Queue) firstSpec(team string, ws ids.WorkspaceID) (Spec, error) {
	var raw string
	err := q.db.QueryRow(`SELECT spec FROM jobs WHERE team = ? AND `+jobWorkspace+` = ? AND kind = 'turn' ORDER BY created, rowid LIMIT 1`,
		team, string(ws)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Spec{}, nil
	}
	if err != nil {
		return Spec{}, fmt.Errorf("queue: read session: %w", err)
	}
	var sp Spec
	_ = json.Unmarshal([]byte(raw), &sp)
	return sp, nil
}
