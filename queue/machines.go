package queue

// One id per machine (plans/DESIGN_machine_id.md in the notes). A machine's
// public id is the one it makes and keeps in its data folder (con_ and 16 hex
// digits). A runner row's own id (run_...) is control's key for one sign-in:
// it is never returned by the client API or written into a new event as a
// machine's name.
//
// The one rule: a sign-in's machine is fixed when it is let in, and only that
// step moves a machine to a new sign-in. agentbus join sends the machine's id
// with its request, and the person's approval of it is the decision
// (ApproveLoginBy); an enroll with control's enrollment token is control's
// own (RegisterRunner), and takes no machine whose runner was seen within
// RunnerFresh. Then the machine's attempts move to the new sign-in, it keeps
// the machine's turns at once, and the older sign-ins are retired, their
// tokens refused (adoptMachineTx). A runner's report never moves a machine: a
// report that names another machine than its sign-in's is refused, and one
// that names none keeps it (reportMachineTx). So a machine has one row, and
// the new sign-in can still send what its data folder holds of the old one's
// attempts.
//
// A session's copy belongs to its machine, never to a sign-in (his decision,
// 2026-12-20). The copies row keeps the sign-in that made it (runner), and
// that column is read only through copyMachine, for the machine that sign-in
// names: a machine id is fixed on a row once named, and a retired row keeps
// it. So every sign-in of the machine takes the session's turns, a new one
// with no step that moves anything, and the only run_ id that pins work is an
// attempt's own lease (attempts.runner). copyrunner_test.go holds every query
// to it. (2026-12-20: copies.runner = run_ stranded every session of a
// re-enrolled runner when adopt matched no older row.)

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// machineCol is a runner row's machine id in SQL, as MachineID reads it:
// empty before its first report.
const machineCol = `COALESCE(json_extract(caps, '$.machine'), '')`

// machineColOf is machineCol of the runners table named a.
func machineColOf(a string) string { return `COALESCE(json_extract(` + a + `.caps, '$.machine'), '')` }

// copyMachine is, in SQL, the machine the copies row named a belongs to: the
// machine its maker sign-in names, or "" when that sign-in named none. It is
// the ONE place a copy's runner column is read (copyrunner_test.go).
func copyMachine(a string) string {
	return `COALESCE((SELECT ` + machineColOf("cm") + ` FROM runners cm WHERE cm.id = ` + a + `.runner), '')`
}

// copyHeldBy is, in SQL, that the copies row named a is on the machine of the
// runners row named r. A copy or a runner with no machine matches nothing.
func copyHeldBy(a, r string) string {
	return `(` + machineColOf(r) + ` != '' AND ` + copyMachine(a) + ` = ` + machineColOf(r) + `)`
}

// copyMachineGone is, in SQL, that the copies row named a is on a machine no
// sign-in holds any more: every runner row of it was removed. A copy whose
// machine is "" is never gone; no runner takes its turns either.
func copyMachineGone(a string) string {
	return `(` + copyMachine(a) + ` != '' AND NOT EXISTS (SELECT 1 FROM runners cg WHERE cg.team = ` + a + `.team
		AND cg.removed IS NULL AND ` + roleColOf("cg") + ` = '' AND ` + machineColOf("cg") + ` = ` + copyMachine(a) + `))`
}

// copyMachineName is, in SQL, the name of the copy a's machine: of its live
// sign-in when it has one, else of its latest. "" for a copy with no machine.
func copyMachineName(a string) string {
	return `COALESCE((SELECT cn.name FROM runners cn WHERE cn.team = ` + a + `.team AND ` + copyMachine(a) + ` != ''
		AND ` + machineColOf("cn") + ` = ` + copyMachine(a) + ` ORDER BY cn.removed IS NOT NULL, cn.seen DESC, cn.id LIMIT 1), '')`
}

// roleCol is a runner row's role in SQL: empty for a runner, RoleConnector for a
// connector of a build before 0.5.
const roleCol = `COALESCE(json_extract(caps, '$.role'), '')`

// roleColOf is roleCol of the runners table named a.
func roleColOf(a string) string { return `COALESCE(json_extract(` + a + `.caps, '$.role'), '')` }

// MachineID is the runner row's machine id, or "" before its first report
// names one.
func (r Runner) MachineID() string {
	if r.Caps == nil {
		return ""
	}
	return r.Caps.Machine
}

// MachineRows is every machine of team, one row each, newest seen first: the
// row that stands for it (machineRows). A row whose runner has not yet named
// its machine is not a machine yet, and is not listed.
func (q *Queue) MachineRows(team string) ([]Runner, error) {
	all, err := q.Runners(team)
	if err != nil {
		return nil, err
	}
	return machineRows(all), nil
}

// machineRows keeps, of rows read newest seen first, the one row that stands
// for each machine: its newest seen runner, or, when no runner reports the
// machine, its newest seen connector of a build before 0.5. Rows with no
// machine id are left out.
func machineRows(all []Runner) []Runner {
	held := map[string]bool{}
	for _, r := range all {
		if m := r.MachineID(); m != "" && r.Caps.Role == "" {
			held[m] = true
		}
	}
	seen := map[string]bool{}
	out := []Runner{}
	for _, r := range all {
		m := r.MachineID()
		if m == "" || seen[m] || (r.Caps.Role != "" && held[m]) {
			continue
		}
		seen[m] = true
		out = append(out, r)
	}
	return out
}

// Machine is the row that stands for machine in team (MachineRows), or
// ErrNotFound. Any other shape of id, a runner row's own id among them, is
// ErrNotFound.
func (q *Queue) Machine(team, machine string) (Runner, error) {
	list, err := q.MachineRows(team)
	if err != nil {
		return Runner{}, err
	}
	for _, r := range list {
		if r.MachineID() == machine {
			return r, nil
		}
	}
	return Runner{}, ErrNotFound
}

// machineRowTx is the id of the row that stands for machine in team, read in
// tx as Machine reads it, or ErrNotFound.
func machineRowTx(tx *sql.Tx, team, machine string) (string, error) {
	var id string
	err := tx.QueryRow(`SELECT id FROM runners WHERE team = ? AND removed IS NULL AND `+machineCol+` = ? AND ? != ''
		ORDER BY CASE WHEN `+roleCol+` = '' THEN 0 ELSE 1 END, seen DESC, id LIMIT 1`, team, machine, machine).Scan(&id)
	if err == sql.ErrNoRows {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("queue: read runner: %w", err)
	}
	return id, nil
}

// ErrMachineHeld: a report names another machine than its sign-in's, or a
// sign-in that named no machine names one another sign-in holds. Only a new
// sign-in the person approves moves a machine (adoptMachineTx).
var ErrMachineHeld = errors.New("queue: the machine belongs to another sign-in")

// reportMachineTx checks the machine a report of runner row id names against
// the one its sign-in holds (was; empty when it named none), and fills it in
// on a report that names none. It says whether the report names the row's
// machine for the first time.
func reportMachineTx(tx *sql.Tx, team, id, was string, rep *Capabilities) (bool, error) {
	got := rep.Machine
	switch {
	case got == "" && was != "":
		rep.Machine = was
		return false, nil
	case got == "" || got == was:
		return false, nil
	case was != "":
		return false, ErrMachineHeld
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runners WHERE team = ? AND id != ? AND removed IS NULL AND `+roleCol+` = '' AND `+machineCol+` = ?`,
		team, id, got).Scan(&n); err != nil {
		return false, fmt.Errorf("queue: read runners: %w", err)
	}
	if n > 0 {
		return false, ErrMachineHeld
	}
	return true, nil
}

// liveMachineTx is ErrMachineHeld when a runner row of machine in team other
// than id is not removed and was seen within RunnerFresh of now: an enroll
// does not take a machine whose runner is still there.
func liveMachineTx(tx *sql.Tx, team, id, machine string, now time.Time) error {
	if machine == "" {
		return nil
	}
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM runners WHERE team = ? AND id != ? AND removed IS NULL
		AND `+roleCol+` = '' AND `+machineCol+` = ? AND seen >= ?`, team, id, machine, nanos(now.Add(-RunnerFresh))).Scan(&n); err != nil {
		return fmt.Errorf("queue: read runners: %w", err)
	}
	if n > 0 {
		return ErrMachineHeld
	}
	return nil
}

// adoptMachineTx makes runner row id, a sign-in just let in, the one row of
// machine: every other live runner row of the machine in its team is an older
// sign-in of the same data folder. Their attempts move to id, an attempt's
// lease being the one thing a sign-in holds, so the runner can still send what
// its data folder holds of them (its record, its finishes). id keeps the
// machine's turns at once, and the older rows are retired (removed): their
// tokens work no more. The machine's copies move nowhere: they are the
// machine's (copyMachine), so id takes their sessions' turns as it is. It is
// called only where a sign-in is let in (ApproveLoginBy, RegisterRunner),
// never on a report.
//
// It answers how many open copies of the machine's sessions are on no machine
// a sign-in holds once it is done (strandedTx): a turn of such a session is
// never taken, so the caller says so in the log (jobs.Server.enrolled).
func adoptMachineTx(tx *sql.Tx, team, id, machine string, now int64) (int, error) {
	if machine == "" {
		return 0, nil
	}
	if err := takeOverTx(tx, team, id, machine, now); err != nil {
		return 0, err
	}
	return strandedTx(tx, team, machine)
}

// strandedTx counts the open copies of machine's sessions (a job of theirs
// names machine) whose own machine no live sign-in holds: one whose maker
// named no machine (a row AgentBus 0.7.0 stored names it under a key nothing
// reads now), or a removed machine. Take gives a session's turn only to a
// runner of its copy's machine, so no runner takes a turn of such a session.
// The count never stops the sign-in; it is said, so such a copy is never left
// to be found (2026-12-20: after an upgrade from 0.7.0, every turn waited for
// a runner with no word).
func strandedTx(tx *sql.Tx, team, machine string) (int, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM copies s WHERE s.team = ? AND s.closed IS NULL
		AND NOT EXISTS (SELECT 1 FROM runners r WHERE r.team = s.team AND r.removed IS NULL AND `+roleColOf("r")+` = ''
			AND `+copyHeldBy("s", "r")+`)
		AND EXISTS (SELECT 1 FROM jobs j WHERE j.team = s.team AND j.kind NOT IN `+folderKinds+`
			AND `+jobCopyKey("j")+` = s.id AND json_extract(j.spec, '$.machine') = ?)`, team, machine).Scan(&n); err != nil {
		return 0, fmt.Errorf("queue: read copies: %w", err)
	}
	return n, nil
}

// takeOverTx is adoptMachineTx's move: the older rows' attempts and turns at
// once go to id, and the older rows are retired.
//
// So does the machine's absence (gone.go): the record names the machine, not
// the row, so a machine told gone that signs in again is back when its new
// row first asks for work (runners_back), never gone twice in a row. The
// latest older row's absence goes to id, with went, so it marks nothing
// again (runners_gone). Marks of the older rows not yet told stay on them
// and are told from there, before id's, as their numbers are lower: the
// machine's gone and back still take turns, its last one its state. The
// only paths that take over a machine come here: an approved sign-in and an
// enroll (adoptMachineTx). A report never takes one over (reportMachineTx).
func takeOverTx(tx *sql.Tx, team, id, machine string, now int64) error {
	rows, err := tx.Query(`SELECT id, at_once, gone FROM runners WHERE team = ? AND id != ? AND removed IS NULL
		AND `+roleCol+` = '' AND `+machineCol+` = ? ORDER BY seen DESC, id`, team, id, machine)
	if err != nil {
		return fmt.Errorf("queue: read runners: %w", err)
	}
	var older []any
	var carried, absent sql.NullInt64
	for rows.Next() {
		var o string
		var n, g sql.NullInt64
		if err := rows.Scan(&o, &n, &g); err != nil {
			rows.Close()
			return fmt.Errorf("queue: read runners: %w", err)
		}
		if len(older) == 0 {
			absent = g
		}
		older = append(older, o)
		if !carried.Valid && n.Valid {
			carried = n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("queue: read runners: %w", err)
	}
	if len(older) == 0 {
		return nil
	}
	in := "(" + strings.TrimSuffix(strings.Repeat("?,", len(older)), ",") + ")"
	if carried.Valid {
		if _, err := tx.Exec(`UPDATE runners SET at_once = ? WHERE id = ?`, carried.Int64, id); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
	}
	if absent.Valid {
		if _, err := tx.Exec(`UPDATE runners SET gone = ?, went = ? WHERE id = ?`, absent.Int64, absent.Int64, id); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
	}
	if _, err := tx.Exec(`UPDATE attempts SET runner = ? WHERE runner IN `+in, append([]any{id}, older...)...); err != nil {
		return fmt.Errorf("queue: write attempts: %w", err)
	}
	if _, err := tx.Exec(`UPDATE runners SET removed = ? WHERE id IN `+in, append([]any{now}, older...)...); err != nil {
		return fmt.Errorf("queue: retire runner: %w", err)
	}
	return nil
}

// NameMachine claims machine for runner row runnerID, a sign-in that named
// none, before its report is stored: the heartbeat records the report's plan
// readings between the two, so a client that reads the report reads them too.
// It writes only the machine's id onto the row; the report stays unread
// (reported_at) until RunnerBeat stores it. It says whether the row named the
// machine now; it is refused as RunnerBeat would refuse that report
// (ErrMachineHeld, ErrNotFound for a retired row).
func (q *Queue) NameMachine(runnerID, machine string) (bool, error) {
	var named bool
	err := q.tx(func(tx *sql.Tx) error {
		var team string
		var caps sql.NullString
		err := tx.QueryRow(`SELECT team, caps FROM runners WHERE id = ? AND removed IS NULL`, runnerID).Scan(&team, &caps)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read runner: %w", err)
		}
		var old Capabilities
		if caps.Valid {
			_ = json.Unmarshal([]byte(caps.String), &old)
		}
		named, err = reportMachineTx(tx, team, runnerID, old.Machine, &Capabilities{Machine: machine})
		if err != nil || !named {
			return err
		}
		if _, err := tx.Exec(`UPDATE runners SET caps = json_set(COALESCE(caps, '{}'), '$.machine', ?) WHERE id = ?`, machine, runnerID); err != nil {
			return fmt.Errorf("queue: write runner: %w", err)
		}
		return nil
	})
	return named, err
}
