package queue

// A note is a short text AgentBus attaches to a running turn, such as "your
// folder changed" for the one-writer Update (plans/DESIGN_one_writer.md,
// section 3), or a message sent to a busy session (a steer, below).
//
// Control keeps it here, the one record of it, until a turn of its session
// has been given it. The turn's runner hears of it on its attempt's start and
// heartbeat answers (jobs.AttemptStarted, jobs.AttemptBeat), as it hears a
// cancel. The runner's gateway adds it to the turn's next main-thread model
// call, and once the vendor accepts that call (a 2xx) records it as a
// context.added piece of kind note, with its place. Control marks the note
// delivered when that event reaches its record (jobs/record.go), or when the
// turn's end names it (End), whichever comes first. A note no call carried
// (the turn ended first, or its harness is one own replay does not serve, agy
// today) stays here, for the session's next turn.
//
// A steer (plans/DESIGN_steer.md). A message sent to a session that has a
// turn not yet ended is a turn job, queued as any message is, and also a
// note that names that job (addSteer), with who sent it and the message's
// id. A running turn is given that note only when it runs on the same agent
// as the message, and no removal in the workspace
// waits between the two (pendingNotes, givenSQL); the agent then decides what
// to do with it.
// One rule makes the message reach an agent once, never twice:
//
//   - the note waits only while its job is queued (pendingNote). A job a
//     runner took, or one that ended for any reason, has withdrawn it;
//   - a note given ends its job, if still queued, in the write that marks
//     the note delivered (deliverNotes): cancelled, reason delivered, its
//     result naming the turn that was given it.
//
// Whichever write comes first wins. They cannot both happen: the job waits in
// its workspace's lane behind the running turn that holds the note, and that
// turn's end names the notes it gave (Finish.Notes) in the write that ends it
// and so frees the lane (End).
//
// The runner claims a message's note before any call carries it (ClaimNotes).
// Control refuses the claim once the job is no longer queued (a cancel, a
// take), or while a barrier of its workspace stands before it and the turn
// holds no claim on it yet (givenSQL). The job waits in the lane behind the
// claiming turn, which ends only by its finish (End) or a lost lease (expire).
// Each settles the turn's claims in the write that frees the lane
// (settleClaims). A finish makes a claim delivered when it names the note (a
// call that carried it got a 2xx), else releases it, and the message runs as
// the next turn. A lost turn cannot say whether a call carried the note, so its
// claims count as delivered: the message reaches the agent at most once, never
// twice (Codex review t_fce357b6dda49306, P1: a lost runner's lane freed while
// the vendor had accepted the note).
//
// A message whose agent's key has ended (jobLive) is never
// offered or claimed (noteLive), even by the turn that claimed it before the
// revoke. Its note stays in the
// record, undelivered, and its job ends revoked when it would be taken.
//
// opencode does the same: a message to a busy session is a "steer" by
// default, taken at the running turn's next step
// (packages/core/src/session/prompt.ts:52, session/runner/llm.ts:94-120).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

const notesSchema = `
-- A note for a session's running turn (notes.go): turn is the turn it was
-- attached to; delivered, once set, the turn that was given it. A steer's
-- note also names its job, its message and who sent it (addColumns).
CREATE TABLE IF NOT EXISTS notes (
	id        INTEGER PRIMARY KEY AUTOINCREMENT,
	team      TEXT NOT NULL REFERENCES teams(id),
	session   TEXT NOT NULL,
	turn      TEXT NOT NULL,
	text      TEXT NOT NULL,
	created   INTEGER NOT NULL,
	delivered TEXT
);
CREATE INDEX IF NOT EXISTS notes_pending ON notes(session, delivered);
`

// MaxNote bounds a note's text, in bytes.
const MaxNote = 2 << 10

// MaxNotes bounds a session's notes not yet delivered.
const MaxNotes = 20

// Note is one note, as a runner gets it.
type Note struct {
	ID   int64  `json:"id"`
	Text string `json:"text"`
	// From and Message, for a steer: who sent the message (the person, an
	// agent's turn, or AgentBus delivering a result) and its id. The runner
	// says who sent it in the text the agent gets (runner/notes.go). A note
	// of AgentBus's own has neither.
	From    *By           `json:"from,omitempty"`
	Message ids.MessageID `json:"message,omitempty"`
	// job is the message's job, for a steer's note: control's, never sent.
	job string
}

// What became of a message's note (Links.Steer), set by control when the
// message is made in a session with a turn not yet ended. A message made in
// an idle session has none: it starts at once.
const (
	// SteerOffered: the note waits for the session's running turn on the
	// same agent, at its next main-thread model call, unless a barrier of
	// the workspace stands before the message (givenSQL): then it runs
	// after the barrier, as a turn of its own.
	SteerOffered = "offered"
	// SteerTooLong: no note, as the message is over MaxNote bytes.
	SteerTooLong = "too_long"
	// SteerNotSupported: no note, as the agent's harness takes none: own
	// replay does not continue it (agy today), or it has no model (shell).
	SteerNotSupported = "not_supported"
	// SteerFull: no note, as the session has MaxNotes notes waiting.
	SteerFull = "notes_full"
)

// Who sent a note's message (Note.From's Kind), as the record's event.By
// words them (a test holds them equal): the queue does not use the record's
// package, so the folder side, which uses the queue's types, never does.
const (
	SenderPerson   = "person"
	SenderAgent    = "agent"
	SenderAgentBus = "agentbus"
)

// ReasonDelivered: a message's job ended without running, because a running
// turn of its session was given it as a note (Result.DeliveredTo). Internal:
// such a job is hidden (Job.Hidden), so its end state is never shown.
const ReasonDelivered = "delivered"

// A message's job is internal while its note is offered (his decision,
// 2026-12-08 12:35, after A2A: a message that refines a running task never
// makes a second task). It becomes a turn only when a runner takes it, as
// the working turn ended before it took the note. Until then, and for good
// if it never is (a turn was given the note, or it was withdrawn: a stop, its
// session's end), no turn view shows it: not the turn list, not GET
// /api/v0/turns/{id}, not the record (no turn.ended), and it is never a
// session's latest turn (LatestTurns), whose state the session shows. GET
// /api/v0/sessions/{id}/messages/{message} says where the message is.
//
// hidden is that test for the jobs row named by alias, true for a hidden job.
func hidden(alias string) string {
	return `(` + alias + `.kind = '` + KindTurn + `' AND COALESCE(json_extract(` + alias + `.links, '$.steer'), '') = '` + SteerOffered +
		`' AND NOT EXISTS (SELECT 1 FROM attempts ha WHERE ha.job = ` + alias + `.id))`
}

// hiddenSQL is hidden for the jobs table read by its own name.
var hiddenSQL = hidden("jobs")

// Hidden says no turn view shows j (hidden).
func (j Job) Hidden() bool {
	return j.Kind == KindTurn && j.Links.Steer == SteerOffered && !j.Taken
}

// Message states (GET /api/v0/sessions/{id}/messages/{message}).
const (
	// MessagePending: offered as a note, and neither given nor run yet.
	MessagePending = "pending"
	// MessageDelivered: a running turn was given it as a note.
	MessageDelivered = "delivered"
	// MessageTurn: it is, or was, a turn of its own.
	MessageTurn = "turn"
	// MessageWithdrawn: it ended neither given nor run: the person withdrew
	// it (DELETE on the message, or a stop of its turn id), or its session
	// ended first.
	MessageWithdrawn = "withdrawn"
)

// MessageState is where the message j carries is: a turn of its own, given
// to a running turn as a note (and to which), or offered and waiting.
func MessageState(j Job) (state, deliveredTo string) {
	switch {
	case j.Kind == KindTurn && j.Reason == ReasonDelivered:
		res, _ := ReadResult(j.Result)
		return MessageDelivered, res.DeliveredTo
	case j.Hidden() && j.Ended != nil:
		return MessageWithdrawn, ""
	case j.Hidden():
		return MessagePending, ""
	}
	return MessageTurn, ""
}

// JobByMessage reads the turn job of team that carries the message with
// this id, or ErrNotFound. A retry keeps its message's id: the newest job
// is the one that answers for it.
func (q *Queue) JobByMessage(team string, id ids.MessageID) (Job, error) {
	j, err := scanJob(q.db.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE team = ? AND kind = ? AND json_extract(links, '$.message') = ?
		ORDER BY rowid DESC LIMIT 1`, team, KindTurn, string(id)))
	if errors.Is(err, sql.ErrNoRows) {
		return j, ErrNotFound
	}
	if err != nil {
		return j, fmt.Errorf("queue: read job: %w", err)
	}
	return j, nil
}

// pendingNote is the one rule of a waiting note, in SQL, for a note of alias
// n: no turn was given it, and it names no job, or its job is still queued.
// sameAgent, when not empty, is a further test on that job (nj).
func pendingNote(n, sameAgent string) string {
	if sameAgent != "" {
		sameAgent = ` AND ` + sameAgent
	}
	return `(` + n + `.delivered IS NULL AND (` + n + `.job IS NULL OR EXISTS (SELECT 1 FROM jobs nj
		WHERE nj.id = ` + n + `.job AND nj.team = ` + n + `.team AND nj.state = '` + Queued + `'` + sameAgent + `)))`
}

// sameAgentSQL is the first test a message's job nj passes to be given to a
// running turn: the same saved agent and harness. Its two arguments are the
// running job's.
const sameAgentSQL = `COALESCE(json_extract(nj.spec, '$.agent_id'), '') = ? AND COALESCE(json_extract(nj.spec, '$.agent'), '') = ?`

// givenSQL is the whole test a message's job nj passes to be given to a
// running turn: sameAgentSQL, and no barrier of its workspace's lane before
// it (barriersBefore). A barrier still queued waits behind the running turn,
// so a message made after it would pass it as a note: the turn before an
// archive's removal would act on a message sent after it. Such a message waits for the barrier, as its turn does, and
// runs after it.
//
// A note of alias n that the turn already holds a claim on stays its to
// give, whatever has come due since (a removal made before the message):
// the claim was made while no barrier stood before the message, and a call
// the vendor refused may carry the note again. Refusing the turn its own
// claim would have its runner drop a note control still counts as claimed.
// Its three arguments are the running job's agent, harness and turn.
func givenSQL() string {
	return sameAgentSQL + ` AND (n.claimed = ? OR ` + barriersBefore("nj") + ` = 0)`
}

// noteText is text as a note keeps it, and whether it can be one.
func noteText(text string) (string, bool) {
	text = strings.TrimSpace(text)
	return text, text != "" && len(text) <= MaxNote && utf8.ValidString(text) && !strings.ContainsRune(text, 0)
}

// waitingNotes counts the session's waiting notes (pendingNote).
func waitingNotes(tx *sql.Tx, team, session string) (int, error) {
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM notes n WHERE n.team = ? AND n.session = ? AND `+pendingNote("n", ""),
		team, session).Scan(&n); err != nil {
		return 0, fmt.Errorf("queue: read notes: %w", err)
	}
	return n, nil
}

// addSteer, in the write that makes turn job id of session, writes its note
// when the session has a turn job not yet ended that carries the same runs and
// belongs to every key the message does (joins), and says what became of it
// (the Steer* words), or "" for a session with none.
func addSteer(tx *sql.Tx, team, session, turn, id string, below carried, spec Spec, links Links, now int64) (string, error) {
	busy := false
	open, err := column(tx, `SELECT id FROM jobs WHERE team = ? AND session = ? AND kind = ? AND ended IS NULL AND id != ? AND `+carriesBut(carryKey, "jobs.id")+` = ?`,
		team, session, KindTurn, id, below.but(carryKey))
	if err != nil {
		return "", err
	}
	asked, err := keysOf(tx, team, links.KeyID)
	if err != nil {
		return "", err
	}
	for _, to := range open {
		if busy, err = joins(tx, team, append(below.of(carryKey), asked...), to); err != nil {
			return "", err
		}
		if busy {
			break
		}
	}
	if !busy {
		return "", nil
	}
	h, ok := harness.Get(spec.Harness)
	if !ok || h.Info().Replay == "" || h.Info().NoModel {
		return SteerNotSupported, nil
	}
	text, ok := noteText(spec.Prompt)
	if !ok {
		return SteerTooLong, nil
	}
	waiting, err := waitingNotes(tx, team, session)
	if err != nil {
		return "", err
	}
	if waiting >= MaxNotes {
		return SteerFull, nil
	}
	from, err := senderOf(tx, team, links)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(from)
	if err != nil {
		return "", fmt.Errorf("queue: write note: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO notes(team, session, turn, text, created, job, message, sender) VALUES(?,?,?,?,?,?,?,?)`,
		team, session, turn, text, now, id, string(links.Message), string(b)); err != nil {
		return "", fmt.Errorf("queue: write note: %w", err)
	}
	return SteerOffered, nil
}

// senderOf is who sent a message with links, as its note names it: AgentBus
// for a delivered result and for a timer's turn, the asking turn and its agent for an agent's
// message, else the person. Read from what control set, never from a body.
func senderOf(tx *sql.Tx, team string, links Links) (By, error) {
	switch {
	case links.ResultOf != nil, links.Fired != nil:
		return By{Kind: SenderAgentBus}, nil
	case links.Chain != nil && links.Chain.By != "":
		b := By{Kind: SenderAgent, Session: links.Chain.BySession, Turn: links.Chain.By}
		var session, agent string
		err := tx.QueryRow(`SELECT COALESCE(session, ''), COALESCE(json_extract(spec, '$.agent_id'), '') FROM jobs
			WHERE team = ? AND turn = ? AND kind = ? LIMIT 1`, team, links.Chain.By, KindTurn).Scan(&session, &agent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return By{}, fmt.Errorf("queue: read the asking turn: %w", err)
		}
		if b.Session == "" {
			b.Session = session
		}
		b.Agent = ids.AgentID(agent)
		return b, nil
	}
	return By{Kind: SenderPerson}, nil
}

// pendingNotes are the waiting notes (pendingNote) of a turn job's session,
// oldest first, that the job's turn may be given now: AgentBus's own, and
// the messages for its own agent that no barrier stands before (givenSQL).
// Any other job has none.
func pendingNotes(tx *sql.Tx, j Job, now int64) ([]Note, error) {
	if j.Kind != KindTurn || j.Session == "" {
		return nil, nil
	}
	all, err := readNotes(tx, `n.team = ? AND n.session = ? AND `+pendingNote("n", givenSQL()),
		j.Team, j.Session, string(j.Spec.AgentID), j.Spec.Harness, j.Turn, now)
	if err != nil {
		return nil, err
	}
	var out []Note
	for _, n := range all {
		ok, err := noteLive(tx, j, n.job)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, n)
		}
	}
	return out, nil
}

// noteLive says whether a note whose message is job (empty for a note of
// AgentBus's own) may be offered to turn job to, or claimed: the job's agent's
// key is live (jobLive), the one rule every turn is held to at its use, and the
// two carry the same runs (carries.go), and to belongs to the message's keys (joins).
// Offering a note and claiming it are its uses (private report, 2026-12-14:
// a message a revoke could not withdraw, as a working turn held its note,
// was released at that turn's end and given to the session's next turn).
// A note that fails it is refused and left as it is in the record, neither
// delivered nor claimed; its job stays queued, behind the running turn in
// its lane, and ends cancelled, reason revoked, when a runner would take it
// (revokedJob), which withdraws the note for good (pendingNote).
func noteLive(tx *sql.Tx, to Job, job string) (bool, error) {
	if job == "" {
		return true, nil
	}
	switch err := jobLive(tx, to.Team, job); {
	case errors.Is(err, ErrTreeRevoked):
		return false, nil
	case err != nil:
		return false, err
	}
	var same bool
	if err := tx.QueryRow(`SELECT `+carriesBut(carryKey, "?1")+` = `+carriesBut(carryKey, "?2"), job, to.ID).Scan(&same); err != nil {
		return false, fmt.Errorf("queue: read runs: %w", err)
	}
	if !same {
		return false, nil
	}
	keys, _, err := jobKeys(tx, to.Team, "id", job)
	if err != nil {
		return false, err
	}
	return joins(tx, to.Team, keys, to.ID)
}

// joins says a message that belongs to keys may be a note for turn job to: the end of
// each of them reaches that turn, which belongs to it or to a key below it. Told to a
// turn of others, what it asks for would go on after its own key had ended, so it is a
// turn of its own instead.
func joins(db rowReader, team string, keys []string, to string) (bool, error) {
	of, _, err := jobKeys(db, team, "id", to)
	if err != nil {
		return false, err
	}
	for _, key := range keys {
		reached := false
		for _, k := range of {
			if reached, err = covers(db, team, key, k); err != nil {
				return false, err
			}
			if reached {
				break
			}
		}
		if !reached {
			return false, nil
		}
	}
	return true, nil
}

// readNotesSQL is readNotes's query, through boundNow: a where that reads
// the time (givenSQL) takes it as its last argument.
func readNotesSQL(where string) string {
	return boundNow(`SELECT n.id, n.text, COALESCE(n.sender, ''), COALESCE(n.message, ''), COALESCE(n.job, '')
		FROM notes n WHERE ` + where + ` ORDER BY n.id`)
}

// readNotes reads the notes where says, oldest first.
func readNotes(tx *sql.Tx, where string, args ...any) ([]Note, error) {
	rows, err := tx.Query(readNotesSQL(where), args...)
	if err != nil {
		return nil, fmt.Errorf("queue: read notes: %w", err)
	}
	defer rows.Close()
	var out []Note
	for rows.Next() {
		var n Note
		var from, msg string
		if err := rows.Scan(&n.ID, &n.Text, &from, &msg, &n.job); err != nil {
			return nil, fmt.Errorf("queue: read notes: %w", err)
		}
		if from != "" {
			n.From = &By{}
			if err := json.Unmarshal([]byte(from), n.From); err != nil {
				return nil, fmt.Errorf("queue: read notes: %w", err)
			}
		}
		n.Message = ids.MessageID(msg)
		out = append(out, n)
	}
	return out, rows.Err()
}

// NotesDelivered marks the notes named delivered to turn, a turn of session:
// its record holds them as given (context.added). A note of another session,
// or one already marked, is left as it is. The job of a message among them
// that is still queued ends (deliverNotes).
func (q *Queue) NotesDelivered(team, session, turn string, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	return q.tx(func(tx *sql.Tx) error { return deliverNotes(tx, team, session, turn, ids, nanos(q.now())) })
}

// deliverNotes marks the notes named delivered to turn, a turn of session,
// and ends the job of each message among them that is still queued:
// cancelled, reason delivered, its result naming turn. A note is marked even
// when its job is no longer queued, since the turn was given it. Its job then
// ran as well, which only a turn whose end did not name the note allows: a
// runner lost mid-turn, whose job control ended without a finish.
func deliverNotes(tx *sql.Tx, team, session, turn string, ids []int64, now int64) error {
	result, err := json.Marshal(Result{Session: session, DeliveredTo: turn})
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id <= 0 {
			continue // a note the runner gave itself: never control's
		}
		var job sql.NullString
		err := tx.QueryRow(`UPDATE notes SET delivered = ? WHERE id = ? AND team = ? AND session = ? AND delivered IS NULL RETURNING job`,
			turn, id, team, session).Scan(&job)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return fmt.Errorf("queue: write note: %w", err)
		}
		if !job.Valid {
			continue
		}
		if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ? WHERE id = ? AND team = ? AND state = ?`,
			Cancelled, ReasonDelivered, string(result), now, now, job.String, team, Queued); err != nil {
			return fmt.Errorf("queue: write job: %w", err)
		}
	}
	return nil
}

// AttemptNotes are the notes the current attempt's turn may be given and has
// not been (pendingNotes), for its start and heartbeat answers.
func (q *Queue) AttemptNotes(runnerID, attemptID string, number int) ([]Note, error) {
	var out []Note
	err := q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		_, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		out, err = pendingNotes(tx, j, nanos(now))
		return err
	})
	return out, err
}

// ErrClaimed: the message's note is with a working turn (claimed), which may
// have given it to its model; it cannot be withdrawn. Its turn's end settles
// it: delivered, or released to run as a turn.
var ErrClaimed = errors.New("queue: the message's note is being given to the working turn")

// ClaimNotes claims, for the current attempt's turn, the notes named that
// carry a message, before any call carries them, and says which it holds: a
// note its turn may be given (pendingNotes), or one it claimed before. A
// note of AgentBus's own needs no claim. The runner gives only the notes
// claimed, and drops the rest: their message was cancelled, runs as a turn
// of its own, waits behind a barrier of its workspace, or
// traces back to a revoked key (noteLive). That last one is refused even to
// the turn that claimed it before the revoke: its claim stays, to be settled
// at the turn's end as any claim is, but no call carries the note again.
func (q *Queue) ClaimNotes(runnerID, attemptID string, number int, ids []int64) ([]int64, error) {
	var out []int64
	err := q.tx(func(tx *sql.Tx) error {
		now := q.txNow()
		_, j, err := current(tx, now, runnerID, attemptID, number)
		if err != nil {
			return err
		}
		if j.Kind != KindTurn || j.Session == "" || j.Turn == "" {
			return nil
		}
		for _, id := range ids {
			var job sql.NullString
			err := tx.QueryRow(`SELECT job FROM notes WHERE id = ? AND team = ? AND session = ?`, id, j.Team, j.Session).Scan(&job)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("queue: read note: %w", err)
			}
			if !job.Valid {
				continue
			}
			ok, err := noteLive(tx, j, job.String)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
			var got int64
			err = tx.QueryRow(boundNow(`UPDATE notes AS n SET claimed = ? WHERE n.id = ? AND n.team = ? AND n.session = ? AND n.job IS NOT NULL
				AND (n.claimed IS NULL OR n.claimed = ?) AND `+pendingNote("n", givenSQL())+` RETURNING id`),
				j.Turn, id, j.Team, j.Session, j.Turn, string(j.Spec.AgentID), j.Spec.Harness, j.Turn, nanos(now)).Scan(&got)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return fmt.Errorf("queue: claim note: %w", err)
			}
			out = append(out, got)
		}
		return nil
	})
	return out, err
}

// settleClaims, as turn j ends, settles the claims its finish did not name
// delivered: released when it finished (no call carrying the note was
// accepted; the message runs next), delivered when it ended with no finish
// (lost), which cannot say.
func settleClaims(tx *sql.Tx, j Job, finished bool, now int64) error {
	if j.Kind != KindTurn || j.Session == "" || j.Turn == "" {
		return nil
	}
	if finished {
		// A message whose run was stopped while j read it ends here (StopRun).
		stopped, err := column(tx, `SELECT m.id FROM notes n CROSS JOIN jobs m ON m.id = n.job WHERE n.team = ? AND n.session = ? AND n.claimed = ?
			AND n.delivered IS NULL AND m.state = 'queued' AND m.cancel = 1`, j.Team, j.Session, j.Turn)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE notes SET claimed = NULL WHERE team = ? AND session = ? AND claimed = ? AND delivered IS NULL`,
			j.Team, j.Session, j.Turn); err != nil {
			return fmt.Errorf("queue: release notes: %w", err)
		}
		for _, id := range stopped {
			if err := cancelTx(tx, j.Team, id, now); err != nil {
				return err
			}
		}
		return nil
	}
	rows, err := tx.Query(`SELECT id FROM notes WHERE team = ? AND session = ? AND claimed = ? AND delivered IS NULL`, j.Team, j.Session, j.Turn)
	if err != nil {
		return fmt.Errorf("queue: read notes: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("queue: read notes: %w", err)
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	return deliverNotes(tx, j.Team, j.Session, j.Turn, ids, now)
}

// PendingNotes are every waiting note of session (pendingNote), for any
// agent, oldest first.
func (q *Queue) PendingNotes(team, session string) ([]Note, error) {
	var out []Note
	err := q.tx(func(tx *sql.Tx) error {
		var err error
		out, err = readNotes(tx, `n.team = ? AND n.session = ? AND `+pendingNote("n", ""), team, session)
		return err
	})
	return out, err
}
