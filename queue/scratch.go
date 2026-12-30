package queue

// The turns of a session with no working folder. Such a turn names no folder,
// and no machine unless its scratch was put on one as its session was made
// (scratch own, api/scratch.go): then only that machine takes it (machineTake).
// It runs in its session's scratch, a folder the runner makes under its own
// work folder (runner/scratch.go), and with no machine named any runner that
// can run its agent may take the first one.
//
// A scratch asked for with scratch own whose first agent runs in the box is
// boxed (scratchBoxed): its row says so from its first start, and never
// changes. Everything that runs in it runs in the box, and git works in it
// as in any folder (#849), whatever builds the box.
//
// From then on the session belongs to that runner's machine. The fact is the
// copies row of the scratch's id, as a copy's place is: the row that already
// sends each later job of a workspace to the machine that holds its copy,
// refuses one whose machine was removed, and tells a removal where to go. It is
// written as the first turn starts, not as it ends, so a turn whose runner was
// lost half way leaves its session where its files are.

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// scratchTake: a turn in scratch goes only to a runner that says it makes one
// (Capabilities.Scratch). With none, it waits, as a turn in the box waits for a
// runner that builds one.
// So does the removal of one. The runner names its machine: the session stays
// on it (copyHeldBy).
var scratchTake = `COALESCE(json_extract(j.spec, '$.scratch'), json_extract(j.spec, '$.remove.scratch'), '') = ''
	OR (COALESCE(json_extract(r.caps, '$.scratch'), 0) != 0 AND ` + machineColOf("r") + ` != '')`

// scratchMachine is, in SQL, the machine of the scratch's removal in the row of
// jobs, "" for any other job. The job never stores one: the scratch's copies row
// says where it goes (takeSQL), and may change while the job waits, as when the
// first turn starts or is refused. With no row nothing is anywhere, so any runner
// takes it, and the machine is the one that did.
var scratchMachine = `CASE WHEN jobs.kind = '` + KindRemove + `' AND json_extract(jobs.spec, '$.remove.scratch') IS NOT NULL THEN COALESCE(
	(SELECT ` + copyMachine("sm") + ` FROM copies sm WHERE sm.id = ` + jobCopyKey("jobs") + ` AND sm.team = jobs.team),
	(SELECT ` + machineColOf("sr") + ` FROM attempts sa JOIN runners sr ON sr.id = sa.runner WHERE sa.id = jobs.attempt), '') ELSE '' END`

// scratchBoxed is, in SQL, whether job a (the alias of a jobs row) works in a
// boxed scratch: the one rule of the mark, read for every job (jobCols, then
// Spec.ScratchBoxed), routed by (boxInPlace) and written once
// (pinScratch).
//
// The scratch's row decides once it is made. Before that, the job that makes
// it decides: a turn in a scratch asked for with scratch own whose agent
// does not ask for no box. Every other scratch is unmarked, as before: a
// scratch shared with its asker, an API key's own scratch with no scratch
// own, and one whose first agent runs with no box. A job of no scratch is
// never in one.
func scratchBoxed(a string) string {
	return `(COALESCE((SELECT sb.boxed FROM copies sb WHERE sb.id = ` + jobCopyKey(a) + ` AND sb.team = ` + a + `.team AND sb.kind = '` + WorkspaceScratch + `'),
		` + a + `.kind = '` + KindTurn + `' AND COALESCE(json_extract(` + a + `.spec, '$.scratch'), '') != ''
		AND COALESCE(json_extract(` + a + `.spec, '$.scratch_own'), 0) != 0
		AND COALESCE(json_extract(` + a + `.spec, '$.agent_box'), '') != '` + policy.BoxNone + `') != 0)`
}

// pinScratch records, as turn job j starts on runnerID, that its scratch is on
// that runner's machine, and whether it is boxed (scratchBoxed). The first
// start says both; a later one changes nothing.
func pinScratch(tx *sql.Tx, j Job, runnerID string, now time.Time) error {
	if j.Kind != KindTurn || j.Spec.Scratch == "" {
		return nil
	}
	if _, err := tx.Exec(`INSERT INTO copies(id, team, runner, kind, folder, created, boxed)
		SELECT ?, ?, ?, ?, '', ?, `+scratchBoxed("jobs")+` FROM jobs WHERE jobs.id = ? ON CONFLICT DO NOTHING`,
		string(CopyKey(j.Spec.Workspace, j.Session)), j.Team, runnerID, WorkspaceScratch, nanos(now), j.ID); err != nil {
		return fmt.Errorf("queue: write scratch: %w", err)
	}
	return nil
}

// unpinScratch lets a scratch go to another machine again when turn job j, which
// was refused at its setup, is the only one that ever started there: nothing
// ran, so the scratch is empty, and the next turn may find a runner that can
// run it. Once another turn of its line has started, the machine stays. A
// scratch whose machine was named as its session was made stays there all the
// same: each of its jobs names that machine (machineTake).
func unpinScratch(tx *sql.Tx, j Job) error {
	if j.Kind != KindTurn || j.Spec.Scratch == "" {
		return nil
	}
	id := string(CopyKey(j.Spec.Workspace, j.Session))
	if _, err := tx.Exec(`DELETE FROM copies WHERE id = ? AND team = ? AND kind = ? AND NOT EXISTS (
			SELECT 1 FROM jobs o JOIN attempts a ON a.job = o.id
			WHERE o.team = ? AND `+jobCopyKey("o")+` = ? AND o.kind = 'turn' AND a.started IS NOT NULL
				AND NOT (a.state = 'failed' AND a.reason = ?))`,
		id, j.Team, WorkspaceScratch, j.Team, id, ReasonSetup); err != nil {
		return fmt.Errorf("queue: write scratch: %w", err)
	}
	return nil
}

// decideShared decides, as remove job id is handed out, whether the scratch or
// the copy it names goes. The archive was decided earlier, and since then a
// session may have been brought back, or opened by a turn that still ran. The
// job says what was decided.
//
//   - A scratch goes only when no session that works in it is open now, and no
//     turn waits to work in it (turnWaitsSQL).
//   - A copy the archive was to take stays when a session was opened in it after
//     the archive and is open now: its asker's work is there. So does one opened
//     just before the archive whose first turn was asked for after it (an ask
//     opens the session, then sends the turn), though the session was archived
//     since. A session brought back does not keep it: its next turn gets a fresh
//     copy, as the archive said. An attempt that started may have removed the
//     copy already, so only the first one decides.
//
// Where a waiting turn of an archived session keeps the folder, that session's
// own removal stands behind the turn and takes it.
func (q *Queue) decideShared(tx *sql.Tx, id string) error {
	var team, scratch, copied, session string
	var seq, place int64
	err := tx.QueryRow(`SELECT team, COALESCE(json_extract(spec, '$.remove.scratch'), ''),
			CASE WHEN json_extract(spec, '$.remove.copy') = 1 AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.job = jobs.id AND a.started IS NOT NULL)
				THEN COALESCE(json_extract(spec, '$.remove.workspace'), '') ELSE '' END,
			COALESCE(json_extract(spec, '$.remove.seq'), 0), COALESCE(json_extract(spec, '$.remove.session'), ''), rowid
		FROM jobs WHERE id = ? AND kind = '`+KindRemove+`'`, id).Scan(&team, &scratch, &copied, &seq, &session, &place)
	if errors.Is(err, sql.ErrNoRows) || err == nil && scratch == "" && copied == "" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("queue: read removal: %w", err)
	}
	set := ""
	if scratch != "" {
		used := true // with no record to ask, it stays
		if q.life != nil {
			if used, err = q.life.InUse(ids.WorkspaceID(scratch), 0); err != nil {
				return err
			}
			if !used {
				if used, err = anyWaits(tx, turnWaitsSQL, team, scratch, place, session); err != nil {
					return err
				}
			}
		}
		set = `'$.remove.shared', json('false')`
		if used {
			set = `'$.remove.shared', json('true')`
		}
	} else if q.life != nil {
		used, err := q.life.InUse(ids.WorkspaceID(copied), seq)
		if err != nil {
			return err
		}
		if !used {
			if used, err = anyWaits(tx, firstAskedSQL, team, copied, seq); err != nil {
				return err
			}
		}
		if used {
			set = `'$.remove.shared', json('true'), '$.remove.copy', json('false')`
		}
	}
	if set == "" {
		return nil
	}
	if _, err := tx.Exec(`UPDATE jobs SET spec = json_set(spec, `+set+`) WHERE id = ?`, id); err != nil {
		return fmt.Errorf("queue: write removal: %w", err)
	}
	return nil
}

// turnWaitsSQL is every session of team ?1 with a turn that waits in workspace
// ?2 and will still wait once the removal of session ?4, the job at rowid ?3,
// has ended. A removal passes a turn made before it that is not due or that a
// full disk holds, and ends it if it is its own session's (endClosedSQL).
const turnWaitsSQL = `SELECT j.session FROM jobs j WHERE j.team = ?1 AND j.state = '` + Queued + `' AND j.kind = '` + KindTurn + `'
	AND ` + jobWorkspace + ` = ?2 AND (j.rowid > ?3 OR COALESCE(j.session, json_extract(j.spec, '$.session')) != ?4)`

// firstAskedSQL is every session of team ?1 that waits in workspace ?2 for its
// first turn, asked for after the record's place ?3. It reads the jobs of
// that workspace (jobs_workspace), never every job there was.
const firstAskedSQL = `SELECT j.session FROM jobs j WHERE j.team = ?1 AND j.state = '` + Queued + `' AND j.kind = '` + KindTurn + `'
	AND ` + jobWorkspace + ` = ?2 AND json_extract(j.spec, '$.record_seq') > ?3
	AND NOT EXISTS (SELECT 1 FROM jobs b WHERE b.session = j.session AND b.team = ?1 AND b.kind = '` + KindTurn + `'
		AND COALESCE(json_extract(b.spec, '$.record_seq'), 0) <= ?3)`

// anyWaits says whether query, one of the two above, finds any session.
func anyWaits(tx *sql.Tx, query string, args ...any) (found bool, err error) {
	if err := tx.QueryRow(`SELECT EXISTS (`+query+`)`, args...).Scan(&found); err != nil {
		return false, fmt.Errorf("queue: read waiting turns: %w", err)
	}
	return found, nil
}

// ScratchMachines is the machine of each scratch of team whose first turn
// started, by the session whose scratch it is.
func (q *Queue) ScratchMachines(team string) (map[ids.SessionID]string, error) {
	rows, err := q.rd.Query(`SELECT s.id, `+copyMachine("s")+` FROM copies s WHERE s.team = ? AND s.kind = ?`, team, WorkspaceScratch)
	if err != nil {
		return nil, fmt.Errorf("queue: read scratch machines: %w", err)
	}
	defer rows.Close()
	out := map[ids.SessionID]string{}
	for rows.Next() {
		var id, m string
		if err := rows.Scan(&id, &m); err != nil {
			return nil, fmt.Errorf("queue: read scratch machines: %w", err)
		}
		out[ids.SessionID(id)] = m
	}
	return out, rows.Err()
}
