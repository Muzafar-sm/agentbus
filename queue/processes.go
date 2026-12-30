package queue

// A turn's processes: GET /api/v0/turns/{id}/processes asks the runner of
// the machine that ran the turn which processes still carry the turn's tag
// (proctag), as a processes job (KindProcesses). It follows the home job:
// the API waits for it up to FolderWait, reads it once, and drops it. What
// the runner answers names command lines, so it is held in control's
// memory only (splitShown), never in the job's stored result.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ProcessList is what a processes job answers: each process that carried
// the turn's tag when the runner read its machine, oldest first. More: there
// were more than MaxProcesses, or their command lines passed
// MaxProcessBytes, and the rest are left out.
type ProcessList struct {
	Processes []TurnProcess `json:"processes"`
	More      bool          `json:"more,omitempty"`
}

// TurnProcess is one process of a turn, as its machine's runner read it.
type TurnProcess struct {
	PID int `json:"pid" doc:"Its process id on its machine."`
	// Command is its command line, its arguments joined by spaces, cut at
	// MaxCommandBytes.
	Command    string    `json:"command" doc:"Its command line: its arguments joined by spaces, as the process holds them. Cut at 2048 bytes (command_cut). A credential the runner handled is hidden in it."`
	CommandCut bool      `json:"command_cut,omitempty" doc:"command was longer than 2048 bytes and is cut there."`
	Started    time.Time `json:"started" doc:"When it started, by its machine's clock."`
	Seconds    int64     `json:"seconds" doc:"How long it had run, in whole seconds, when its machine's runner read it."`
}

// The bounds of one answer, so a finish fits the runner protocol's body
// (2 MiB) whatever the command lines hold: MaxProcessBytes counts them as
// JSON strings, escapes and quotes included.
const (
	MaxProcesses    = 1000
	MaxCommandBytes = 2048
	MaxProcessBytes = 1 << 20
)

// TurnMachine is the machine whose runner ran turn's job: the machine of
// the runner of its latest attempt. ok is false when no runner has taken
// the turn yet, or that runner reports no machine.
func (q *Queue) TurnMachine(team, turn string) (machine string, ok bool, err error) {
	var m sql.NullString
	err = q.db.QueryRow(`SELECT json_extract(r.caps, '$.machine')
		FROM jobs j JOIN attempts a ON a.job = j.id JOIN runners r ON r.id = a.runner
		WHERE j.team = ? AND j.turn = ? AND j.kind != ? ORDER BY a.number DESC LIMIT 1`, team, turn, KindExec).Scan(&m)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("queue: read turn machine: %w", err)
	}
	return m.String, m.String != "", nil
}

// fixedMachinesSQL reads the machine that alone may take each turn of a JSON
// list of turn ids, as Take holds it: its workspace's copy's once there is a
// copy row (copyHeldBy), else its fork source's open copy's (forkTake), else
// the one its job names (machineTake).
var fixedMachinesSQL = `SELECT j.turn, CASE WHEN s.id IS NOT NULL THEN ` + copyMachine("s") + ` WHEN f.id IS NOT NULL THEN ` + copyMachine("f") + `
		ELSE COALESCE(json_extract(j.spec, '$.machine'), '') END
	FROM json_each(?) t CROSS JOIN jobs j INDEXED BY jobs_turn ON j.turn = t.value AND j.team = ?
	LEFT JOIN copies s ON s.id = ` + jobCopyKey("j") + ` AND s.team = j.team
	LEFT JOIN copies f ON f.id = json_extract(j.spec, '$.fork.workspace') AND f.team = j.team AND f.closed IS NULL`

// FixedMachines is the machine that will run each of turns, by turn id, for
// those only one machine may take. A turn any machine may take is not in it.
// It is one read, however many turns it names.
func (q *Queue) FixedMachines(team string, turns []string) (map[string]string, error) {
	list, err := json.Marshal(turns)
	if err != nil {
		return nil, fmt.Errorf("queue: read turn machines: %w", err)
	}
	rows, err := q.rd.Query(fixedMachinesSQL, string(list), team)
	if err != nil {
		return nil, fmt.Errorf("queue: read turn machines: %w", err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var turn, machine string
		if err := rows.Scan(&turn, &machine); err != nil {
			return nil, fmt.Errorf("queue: read turn machines: %w", err)
		}
		if machine != "" {
			out[turn] = machine
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: read turn machines: %w", err)
	}
	return out, nil
}

// TurnAttempt is the attempt that runs turn now, or its command, and the name of
// the runner that holds it. ok is false when none does: no runner has taken it,
// it ended, or its lease ran out and a sweep said so.
func (q *Queue) TurnAttempt(team, turn string) (attempt, runner string, ok bool, err error) {
	err = q.readRow(`SELECT a.id, r.name FROM jobs j JOIN attempts a ON a.id = j.attempt JOIN runners r ON r.id = a.runner
		WHERE j.team = ? AND j.turn = ? AND a.state IN ('taken','running') ORDER BY a.taken DESC LIMIT 1`, team, turn).Scan(&attempt, &runner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("queue: read turn attempt: %w", err)
	}
	return attempt, runner, true, nil
}

// AskProcesses makes a processes job (KindProcesses): the runner of machine
// lists the processes that carry turn's tag. The API waits for it up to
// FolderWait, reads it (ProcessesShown), and drops it (DropProcesses).
func (q *Queue) AskProcesses(team, machine, turn string) (Job, error) {
	return q.AskProcessesBy(team, machine, turn, nil)
}

// AskProcessesBy is AskProcesses asked by by: checked in the same transaction
// as the processes job cleanup and insert, so a revoked caller gets
// ErrTreeRevoked and changes nothing.
func (q *Queue) AskProcessesBy(team, machine, turn string, by *By) (Job, error) {
	// What an earlier ask left: a job its caller gave up on (cancelled) that
	// ended since. A job another caller is about to read was never
	// cancelled, and stays until that caller drops it.
	links := Links{ApplyBy: by}
	job, _, err := q.createAt(team, KindProcesses, "", Spec{Machine: machine, ProcessesOf: turn}, links, "", nil, nil, func(tx *sql.Tx) error {
		return dropJobsTx(tx, team, KindProcesses, `cancel = ?`, 1)
	}, nil)
	return job, err
}

// ProcessesShown is what processes job id answered. ok is false once
// control no longer holds it (FolderKeep passed, or control restarted), or
// the job answered no list.
func (q *Queue) ProcessesShown(id string) (*ProcessList, bool) {
	q.shownMu.Lock()
	defer q.shownMu.Unlock()
	s, ok := q.shown[id]
	return s.processes, ok && s.processes != nil
}

// DropProcesses removes the processes job id once ended, with its attempts,
// and what control holds of its answer: it is read once, and kept nowhere.
func (q *Queue) DropProcesses(team, id string) error {
	q.shownMu.Lock()
	delete(q.shown, id)
	q.shownMu.Unlock()
	return q.dropJobs(team, KindProcesses, `id = ?`, id)
}
