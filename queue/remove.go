package queue

// Removing what an archived session, or a removed agent, holds on a machine.
//
// The decision is an event in control's record: a session.archived with its
// why, or the key.revoked that ended the agent's key. Control queues one
// remove job for each machine that may hold something, named by that event
// (Removal), and the machine's runner removes it through its one removal
// function (runner/reclaim.go). Control knows the machines from its own rows:
// where the workspace's copy is, and where turns of the session or agent ran.
//
// For a session, the job stands in its workspace's lane as a barrier
// (barrierKinds), as a close does. So the turns made before the archive run
// first, and a turn made after it runs once the home and the copy are gone,
// and makes them fresh. That is the order of the record, whatever order the
// machine hears things in: a machine that was off does its removals when it
// is back, before any turn made since.
//
// The order holds on the runner too. A turn carries the record's place it was
// made at (Spec.RecordSeq), the runner keeps the latest one that ran in each
// home and copy, and a removal whose event is older than that removes
// nothing. So a late or repeated attempt never takes the home of a session
// that was brought back and ran again.
//
// A turn asked for in an archived session brings the session back first
// (createAt, Lifecycle.Wake): nothing runs in a session whose archive would
// then take the turn's work with it. Only a message does that. A result
// AgentBus would deliver there starts no turn (ErrSessionArchived).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/staysup/agentbus/ids"
)

// KindRemove removes an archived session's home and its workspace's copy, or
// a removed agent's home and cache, from one machine (Spec.Remove). It starts no turn. A
// runner of a build before it refuses it, as any kind it does not run.
const KindRemove = "remove"

// Removal is what a remove job removes, and by which event of the record.
type Removal struct {
	// Event and Seq are the event that decided it, and Why its reason
	// (event.ArchivePerson, RemovedAgentRemoved or RemovedKeyRevoked).
	Event string `json:"event"`
	Seq   int64  `json:"seq"`
	Why   string `json:"why"`
	// Session is the archived session, whose home goes, and Workspace the
	// workspace it ran in, which names the copy's lock. Copy: the copy goes
	// too; with it false, another open session still uses it, or the
	// workspace has none.
	Session   string          `json:"session,omitempty"`
	Workspace ids.WorkspaceID `json:"workspace,omitempty"`
	Copy      bool            `json:"copy,omitempty"`
	// Scratch, for a session with no working folder, is the session whose
	// scratch it ran in: its own or its asker's. The scratch goes too, unless
	// Shared, which is decided as the job is handed out (decideShared). Only
	// the job in the scratch's line names it.
	Scratch ids.SessionID `json:"scratch,omitempty"`
	// Shared: the copy stays because another session of the workspace is open,
	// or the scratch because one that works in it is.
	Shared bool `json:"shared,omitempty"`
	// Agent, in place of Session, is the removed agent, whose home goes. Key is
	// the key it acted with, which names its cache on a machine
	// (Spec.AgentKey): the cache goes too. QueueRemoval fills it.
	Agent ids.AgentID `json:"agent,omitempty"`
	Key   string      `json:"key,omitempty"`
}

// RemovedFiles is what a remove job's runner removed (Result.Removed).
type RemovedFiles struct {
	Home      bool  `json:"home,omitempty"`
	HomeBytes int64 `json:"home_bytes,omitempty"`
	Copy      bool  `json:"copy,omitempty"`
	CopyBytes int64 `json:"copy_bytes,omitempty"`
	// Scratch: the scratch folder Removal.Scratch names went.
	Scratch      bool   `json:"scratch,omitempty"`
	ScratchBytes int64  `json:"scratch_bytes,omitempty"`
	Kept         string `json:"kept,omitempty"`
	// HomeGone: the session's own home is not on the machine any more, removed
	// by this attempt or by one before it whose end never came.
	HomeGone bool `json:"home_gone,omitempty"`
}

// Lifecycle is what the queue asks of the record as it makes a turn.
type Lifecycle struct {
	// Archived says whether the session is archived.
	Archived func(session string) (bool, error)
	// Wake queues what the session's archive removes, if that is not queued
	// yet, and then brings the session back. It is called with the lifecycle
	// lock held (Lifecycled) and outside any transaction.
	Wake func(session string) error
	// At is the record's place now: the seq of its last event.
	At func() int64
	// InUse says whether a session that works in place is open: any, or, with
	// after set, one created after that place in the record.
	InUse func(place ids.WorkspaceID, after int64) (bool, error)
}

// LifecycleWith sets how the queue reads and brings back archived sessions.
// Set it before the queue is used.
func (q *Queue) LifecycleWith(l Lifecycle) { q.life = &l }

// Lifecycled runs f while no turn is being made. An archive decides from what
// is waiting and running and then writes its event, in another store; a turn
// made between the two would be older than an archive that never saw it.
func (q *Queue) Lifecycled(f func() error) error {
	q.lifeMu.Lock()
	defer q.lifeMu.Unlock()
	return f()
}

// errArchived: the turn's session is archived and must be brought back first.
var errArchived = errors.New("queue: the session is archived")

// ErrSessionArchived: a result is not delivered into an archived session, so
// it does not bring back what a person put away.
var ErrSessionArchived = errors.New("queue: the session is archived, so it takes no result")

// removalKey names a removal's job on machine, so one decision queues one job
// there however often it is read. The '/' keeps it apart from every key a
// caller can send (checkIdempotencyKey).
// One key's end may end several agents, so an agent's removal names it.
func removalKey(r Removal, machine string) string {
	key := "remove/" + r.Event + "/" + machine
	if r.Agent != "" {
		key += "/" + string(r.Agent)
	}
	return key
}

// QueueRemoval queues r on every machine that may hold something of it, and
// says how many jobs it made. machine is the one the session's workspace names
// ("" when it names none). A machine that was removed can never be reached: it
// is answered in gone, by its id, for the record to say so.
func (q *Queue) QueueRemoval(team string, r Removal, machine string) (n int, gone []string, err error) {
	copyOn := ""
	if r.Session != "" {
		if copyOn, err = q.machineOfCopy(team, CopyKey(r.Workspace, r.Session)); err != nil {
			return 0, nil, err
		}
	}
	if r.Agent != "" {
		// The row stays once the agent is removed (agents.go).
		if r.Key, err = keyOfAgent(q.db, Spec{AgentID: r.Agent}); err != nil && !errors.Is(err, ErrNoAgentKey) {
			return 0, nil, err
		}
	}
	machines, err := q.ranOn(team, r)
	if err != nil {
		return 0, nil, err
	}
	// A session with no folder is on no machine until its first turn starts.
	// Its removal waits in the line behind that turn, and goes where it goes
	// (scratchMachine).
	placing := false
	if r.Scratch != "" && copyOn == "" {
		if _, _, _, placing, err = q.QueuedPlace(team, r.Session); err != nil {
			return 0, nil, err
		}
	}
	seen := map[string]bool{"": !placing}
	for _, m := range append([]string{copyOn, machine}, machines...) {
		if seen[m] {
			continue
		}
		seen[m] = true
		// The job in a scratch's line names no machine, wherever the scratch is.
		on := m
		if r.Scratch != "" && m == copyOn {
			on = ""
		}
		key := removalKey(r, on)
		if done, err := q.HasKey(team, key); err != nil {
			return n, gone, err
		} else if done {
			continue
		}
		if live, err := q.machineLive(team, m); err != nil {
			return n, gone, err
		} else if !live && m != "" {
			gone = append(gone, m)
			continue
		}
		here := r
		spec := Spec{Machine: on}
		if r.Scratch != "" {
			// Any other machine only refused a turn of it: at most a home is
			// there, and no line to stand in.
			if m == copyOn {
				spec.Workspace = r.Workspace
			} else {
				here.Scratch, here.Workspace = "", ""
			}
		} else if r.Session != "" {
			// The copy is on one machine, and its jobs go only there: the
			// job stands in the workspace's lane only on that one. With no
			// copy recorded yet, that is the machine the workspace names,
			// and with none named, any its turns ran on.
			if m == copyOn || copyOn == "" && (m == machine || machine == "") {
				spec.Workspace = CopyKey(r.Workspace, r.Session)
			} else {
				here.Copy, here.Shared = false, false
			}
		}
		spec.Remove = &here
		_, made, err := q.create(team, KindRemove, key, spec, Links{}, "", nil)
		var removed *RunnerRemovedError
		switch {
		case errors.As(err, &removed):
			gone = append(gone, m)
		case errors.Is(err, ErrSessionClosed):
			// Closed for good by an older build: its copy went then.
		case err != nil:
			return n, gone, err
		case made:
			n++
		}
	}
	return n, gone, nil
}

// QueuedPlace is where session's newest turn that has not ended will run: its
// workspace, its machine, and whether in a copy. The record does not hold the
// workspace yet while its folder is being checked (awaits.go). ok is false when
// the session has no such turn.
func (q *Queue) QueuedPlace(team, session string) (ws ids.WorkspaceID, machine string, isolate, ok bool, err error) {
	var raw string
	err = q.db.QueryRow(`SELECT spec FROM jobs WHERE team = ? AND kind = 'turn' AND ended IS NULL
		AND COALESCE(session, json_extract(spec, '$.session')) = ? ORDER BY rowid DESC LIMIT 1`, team, session).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, false, nil
	}
	if err != nil {
		return "", "", false, false, fmt.Errorf("queue: read session work: %w", err)
	}
	var s Spec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return "", "", false, false, fmt.Errorf("queue: read session work: %w", err)
	}
	return s.Workspace, s.Machine, s.Isolate, true, nil
}

// machineOfCopy is the machine the copy ws is on, or "".
func (q *Queue) machineOfCopy(team string, ws ids.WorkspaceID) (string, error) {
	var m string
	err := q.db.QueryRow(`SELECT `+copyMachine("s")+` FROM copies s WHERE s.id = ? AND s.team = ?`, string(ws), team).Scan(&m)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("queue: read copy machine: %w", err)
	}
	return m, nil
}

// ranOn are the machines a turn of r's session was taken on, or one that may
// hold something of r's agent: a turn in its own home, or a turn in the box
// that acted with its key, a command it handed over too, which used its cache.
func (q *Queue) ranOn(team string, r Removal) ([]string, error) {
	where, args := `j.session = ?`, []any{team, r.Session}
	if r.Agent != "" {
		where, args = `(json_extract(j.spec, '$.agent_id') = ? AND json_extract(j.spec, '$.agent_home') = '`+HomeAgent+`'
			OR json_extract(j.spec, '$.agent_key') = ? AND COALESCE(json_extract(j.spec, '$.wall'), '') <> '')`, []any{team, string(r.Agent), r.Key}
	}
	rows, err := q.db.Query(`SELECT DISTINCT `+machineColOf("r")+` FROM jobs j JOIN attempts a ON a.job = j.id JOIN runners r ON r.id = a.runner
		WHERE j.team = ? AND j.kind = 'turn' AND `+where+` ORDER BY 1`, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: read machines: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, fmt.Errorf("queue: read machines: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// machineLive says whether a sign-in holds machine: seen or not, it may come
// back.
func (q *Queue) machineLive(team, machine string) (bool, error) {
	var live bool
	err := q.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM runners r WHERE r.team = ? AND r.removed IS NULL AND `+roleColOf("r")+` = '' AND `+machineColOf("r")+` = ?)`,
		team, machine).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("queue: read machine: %w", err)
	}
	return live, nil
}

// Why a turn ends that a full disk held while the removal of what it would run
// in went first (heldForDisk, endClosedTx): it is older than the decision, so
// it never makes that again.
const (
	ArchivedBeforeStart     = "its session was archived before this turn started; send the turn again to bring the session back"
	AgentRemovedBeforeStart = "its agent was removed before this turn started; send it to another agent"
)

// removeTake is, in SQL, what a remove job j waits for besides its lane:
//
//   - an agent's home: every turn of the agent that has not ended, in any
//     workspace, unless a full disk holds it. A removed agent gets no new
//     ones, and a held one ends with the removal (endClosedTx).
//
// And a turn waits while its agent's home is being removed: only one that was
// held can be left then, and it ends with the removal.
var removeTake = `(j.kind = 'turn' AND NOT EXISTS (SELECT 1 FROM jobs rr WHERE rr.team = j.team AND rr.kind = '` + KindRemove + `' AND rr.state IN ('taken','running')
		AND json_extract(rr.spec, '$.remove.agent') = json_extract(j.spec, '$.agent_id'))) OR j.kind NOT IN ('turn', '` + KindRemove + `') OR (j.kind = '` + KindRemove + `' AND
	NOT EXISTS (SELECT 1 FROM jobs ra WHERE ra.team = j.team AND ra.kind = 'turn' AND ra.ended IS NULL
		AND json_extract(ra.spec, '$.agent_id') = json_extract(j.spec, '$.remove.agent') AND NOT ` + heldForDisk("ra") + `))`

// endRemovalsTx ends every queued remove job of a machine that was removed: no
// runner will take it. Its outcome is due, so the record says so.
func endRemovalsTx(tx *sql.Tx, now time.Time) error {
	res, _ := json.Marshal(Result{Refused: MachineRemovedWhy, Status: 409, OutcomeDue: true})
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ?
		WHERE state = 'queued' AND kind = '`+KindRemove+`' AND (CASE WHEN json_extract(spec, '$.remove.scratch') IS NOT NULL
			THEN EXISTS (SELECT 1 FROM copies s WHERE s.id = `+jobCopyKey("jobs")+` AND s.team = jobs.team AND `+copyMachineGone("s")+`)
			ELSE NOT EXISTS (SELECT 1 FROM runners r WHERE r.team = jobs.team
				AND r.removed IS NULL AND `+roleColOf("r")+` = '' AND `+machineColOf("r")+` = json_extract(jobs.spec, '$.machine')) END)`,
		Failed, ReasonSetup, string(res), nanos(now), nanos(now)); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return nil
}

// MachineRemovedWhy is why nothing could be removed on a machine the person
// took off control.
const MachineRemovedWhy = "the machine was removed from AgentBus, so nothing on it could be removed; what is there stays until somebody removes it by hand"

// archivedSince says whether an archive of session was decided after the
// record's place seq: a turn made then is not continued by a go-on turn, which
// would run after the removal in a session that is archived.
func archivedSince(tx *sql.Tx, team, session string, seq int64) (bool, error) {
	var yes bool
	err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs WHERE team = ? AND kind = '`+KindRemove+`'
		AND json_extract(spec, '$.remove.session') = ? AND json_extract(spec, '$.remove.seq') > ?)`, team, session, seq).Scan(&yes)
	if err != nil {
		return false, fmt.Errorf("queue: read session archive: %w", err)
	}
	return yes, nil
}
