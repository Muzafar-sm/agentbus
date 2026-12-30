package queue

// The facts the queue owes the record: a turn appeared in the turn views
// (turn.asked), a runner started on it (turn.taken), an on was registered
// (on.registered) or ended (on.removed), a timer skipped a due time
// (on.skipped, timer.go). The queue and the record are two
// files, so each fact is marked due on its own row in the transaction that
// makes it true, as an outcome with no finish is (lost.go): control writes
// the event under an id fixed by the row, and then clears the mark
// (jobs/due.go). A stop before the event leaves the mark, and one between the
// two leaves both, and the event is appended again as a no-op.
//
// A turn appears with its job's insert, or, for a message offered to a
// running turn as a note, when what hides it ends (hidden, notes.go): a
// runner takes it, or its links no longer say it is offered. A message a turn
// took in, or that was withdrawn, never appears and marks nothing.
//
// A turn is taken when its job becomes running (Start), the moment the turn
// views read it working; its copy is made after that. A runner that only took
// the job has not started it: a job given back then (expire) was never
// running, and one that ran is never given back, so a turn is taken once.
//
// The marks are set by triggers, so no path that shows a turn, makes an on
// or ends one can leave one out: endNumbers (caps.go) gives a job its end
// number the same way. A request sent again writes no row, so it marks none.
// Rows from before the marks have none, and are never recorded late.
//
// A mark is a number, one more than the highest still due, so the facts
// still due are read in the order they came true, never by a clock. A fact
// the record can never hold is set aside: its mark is made negative, so it is
// due no more (isDue) and its row still says which it was.
//
// A put-away on a release before 0.7.7 made for itself is one GET /api/v0/ons
// does not list, so it marks nothing.
//
// The machines' facts are marked the same way (gone.go): a machine asked to
// join (runner.asked) and that request ended (join.ended: runner.enrolled
// when approved, else runner.declined), on its logins row, so a request is
// always in the record before its answer; a runner stopped asking for work
// (runner.gone), came back after (runner.back), or first named its machine
// in a report (runner.named: its runner.enrolled), on its runners row. A
// request from before the marks was never told as asked, so its end is told
// only when approved, as its runner's runner.enrolled (logins.asked).
//
// A change of a saved agent (settings.changed), the making of a
// key (key.created), a change of its policy (key.updated) and the end of any key
// (key.revoked) are marked by the write that makes them (agents.go, keys.go),
// with who did it, and so are the making and the end of a sign-in
// (signin.created, signin.ended; signins.go). The add and the removal of an integration (integration.added,
// integration.removed) are marked the same way (integrations.go).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/integrationrow"
)

// Why an on ended (ons.off_why).
const (
	OnFired     = "fired"
	OnWithdrawn = "withdrawn"
	// OnKeyEnded: a timer's key was revoked, or a key above it.
	OnKeyEnded = "key_ended"
	// OnRunStopped: a run of an automation it was below was stopped (StopRun).
	OnRunStopped = "run_stopped"
)

// What a due fact says.
const (
	DueTurnAsked    = "turn.asked"
	DueTurnTaken    = "turn.taken"
	DueOnRegistered = "on.registered"
	DueOnRemoved    = "on.removed"
	DueOnSkipped    = "on.skipped"

	DueRunnerAsked = "runner.asked"
	DueJoinEnded   = "join.ended"
	DueRunnerGone  = "runner.gone"
	DueRunnerBack  = "runner.back"
	DueRunnerNamed = "runner.named"

	DueAgentChanged = "agent.changed"
	DueKeyMade      = "key.made"
	DueKeyUpdated   = "key.updated"
	DueKeyRevoked   = "key.revoked"
	DueSignInMade   = "signin.made"
	DueSignInEnded  = "signin.ended"

	DueIntegrationChanged = "integration.changed"
)

// Due is one fact the record does not hold yet: Job for a turn.asked and a
// turn.taken, with when it came true, and the machine that started it for a
// turn.taken; On for the other two, with its maker's saved agent or key name,
// and when it ended and why for an on.removed; Login for a runner.asked and a
// join.ended, with when it ended (At) and, approved, its runner's machine
// (Machine); Machine for a
// runner.gone and a runner.back, with when control found it gone (Off) and,
// for a runner.back, when it asked again (At). Unread says its row can never
// be read.
type Due struct {
	What  string
	ID    string // the row's: the job's, the on's, the sign-in's or the runner's
	Job   Job
	By    string // the machine whose runner started the job
	At    int64  // when the turn appeared, or that runner started it
	On    On
	Agent string // the saved agent of the turn that made the on
	Key   string // the name of the key that made it
	Off   int64
	Why   string
	Login Login
	// Machine is the machine id of a runner.gone's or runner.back's row (ID
	// is the row's own, run_...), or of an approved join.ended's runner.
	Machine string
	// APIKey is the key of a key.made, a key.updated or a key.revoked, with
	// when (At) and who (Actor, the record's by in JSON). Its Policy and
	// Version are what the fact set: as made, or as that one change left them. Change is an agent.changed's, with
	// when (At).
	APIKey Key
	// SignIn is a signin.made's or a signin.ended's, with when (At) and who
	// (Actor).
	SignIn SignIn
	Actor  json.RawMessage
	Change agentrow.Change
	// Integration is an integration.changed's: an add or a removal, with
	// when (At). It has no Data.
	Integration integrationrow.Change
	Unread      error

	mark int64
}

// ErrNeverRecorded: the record can never hold this event, whatever its store
// does. A SettleDue write says so to have the fact set aside.
var ErrNeverRecorded = errors.New("queue: the record can never hold this fact")

// dueKinds is where each fact's mark is.
var dueKinds = []struct{ what, table, column string }{
	{DueTurnAsked, "jobs", "asked_due"},
	{DueTurnTaken, "jobs", "taken_due"},
	{DueOnRegistered, "ons", "made_due"},
	{DueOnRemoved, "ons", "off_due"},
	{DueOnSkipped, "ons", "skip_due"},
	{DueRunnerAsked, "logins", "asked_due"},
	{DueJoinEnded, "logins", "over_due"},
	{DueRunnerGone, "runners", "gone_due"},
	{DueRunnerBack, "runners", "back_due"},
	{DueRunnerNamed, "runners", "named_due"},
	{DueAgentChanged, "agent_changes", "due"},
	{DueKeyMade, "api_keys", "made_due"},
	{DueKeyUpdated, "key_changes", "due"},
	{DueKeyRevoked, "api_keys", "revoked_due"},
	{DueSignInMade, "signins", "made_due"},
	{DueSignInEnded, "signins", "ended_due"},
	{DueIntegrationChanged, "integration_changes", "due"},
}

// isDue is the one test of a mark that is due, as SQL: above 0. No mark is
// NULL, and one set aside is below 0. What reads the marks, what numbers the
// next one and their indexes are all made with it.
func isDue(column string) string { return column + ` > 0` }

// nextDue is the next mark, as SQL: one more than the highest still due.
var nextDue = func() string {
	var highest []string
	for _, k := range dueKinds {
		highest = append(highest, `COALESCE((SELECT MAX(`+k.column+`) FROM `+k.table+` WHERE `+isDue(k.column)+`), 0)`)
	}
	return `(SELECT MAX(` + strings.Join(highest, ", ") + `) + 1)`
}()

// dueSQL reads the due marks in order, each through its own index.
var dueSQL = func() string {
	var each []string
	for _, k := range dueKinds {
		each = append(each, `SELECT `+k.column+` AS n, '`+k.what+`' AS what, id FROM `+k.table+` WHERE `+isDue(k.column))
	}
	return `SELECT n, what, id FROM (` + strings.Join(each, " UNION ALL ") + `) ORDER BY n LIMIT ?`
}()

// dueMarks makes the marks' indexes and triggers. The columns are there
// (addColumns). The triggers are made in one transaction, as endNumbers' are.
func dueMarks(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("queue: make the due marks: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	listed := ` NEW.event IN ('` + OnTurnCompleted + `', '` + OnCommandEnded + `', '` + OnTimer + `') ` // Listed
	var stmts []string
	for _, k := range dueKinds {
		stmts = append(stmts, `CREATE INDEX IF NOT EXISTS `+k.table+`_`+k.column+` ON `+k.table+`(`+k.column+`) WHERE `+isDue(k.column))
	}
	for _, stmt := range append(stmts,
		`DROP TRIGGER IF EXISTS jobs_asked`,
		`DROP TRIGGER IF EXISTS jobs_asked_taken`,
		`DROP TRIGGER IF EXISTS jobs_asked_shown`,
		`DROP TRIGGER IF EXISTS jobs_running`,
		`DROP TRIGGER IF EXISTS ons_made`,
		`DROP TRIGGER IF EXISTS ons_ended`,
		`DROP TRIGGER IF EXISTS logins_asked`,
		`DROP TRIGGER IF EXISTS logins_over`,
		`DROP TRIGGER IF EXISTS runners_gone`,
		`DROP TRIGGER IF EXISTS runners_back`,
		`DROP TRIGGER IF EXISTS runners_named`,
		`CREATE TRIGGER jobs_asked AFTER INSERT ON jobs WHEN NEW.kind = '`+KindTurn+`' AND NOT `+hidden("NEW")+`
			BEGIN UPDATE jobs SET asked_due = `+nextDue+` WHERE id = NEW.id; END`,
		// Before the attempt is there: the job is hidden until it is.
		`CREATE TRIGGER jobs_asked_taken BEFORE INSERT ON attempts WHEN EXISTS (SELECT 1 FROM jobs WHERE id = NEW.job AND `+hiddenSQL+`)
			BEGIN UPDATE jobs SET asked_due = `+nextDue+` WHERE id = NEW.job; END`,
		`CREATE TRIGGER jobs_asked_shown AFTER UPDATE OF links ON jobs WHEN `+hidden("OLD")+` AND NOT `+hidden("NEW")+`
			BEGIN UPDATE jobs SET asked_due = `+nextDue+` WHERE id = NEW.id; END`,
		`CREATE TRIGGER jobs_running AFTER UPDATE OF state ON jobs WHEN NEW.kind = '`+KindTurn+`' AND NEW.state = '`+Running+`' AND OLD.state != '`+Running+`'
			BEGIN UPDATE jobs SET taken_due = `+nextDue+` WHERE id = NEW.id; END`,
		`CREATE TRIGGER ons_made AFTER INSERT ON ons WHEN`+listed+`
			BEGIN UPDATE ons SET made_due = `+nextDue+` WHERE id = NEW.id; END`,
		`CREATE TRIGGER ons_ended AFTER UPDATE OF off ON ons WHEN OLD.off IS NULL AND NEW.off IS NOT NULL AND`+listed+`
			BEGIN UPDATE ons SET off_due = `+nextDue+` WHERE id = NEW.id; END`,
		`CREATE TRIGGER logins_asked AFTER INSERT ON logins WHEN NEW.state = '`+LoginPending+`'
			BEGIN UPDATE logins SET asked_due = `+nextDue+`, asked = 1 WHERE id = NEW.id; END`,
		// Approved too: its runner.enrolled is told from here, after the
		// request's runner.asked, never before it. Not approved, only a
		// request told as asked: rows from before the marks are never
		// recorded late.
		`CREATE TRIGGER logins_over AFTER UPDATE OF state ON logins WHEN OLD.state = '`+LoginPending+`'
			AND (NEW.state = '`+LoginApproved+`' OR (NEW.asked = 1 AND NEW.state IN ('`+LoginRefused+`', '`+LoginWithdrawn+`', '`+LoginExpired+`')))
			BEGIN UPDATE logins SET over_due = `+nextDue+` WHERE id = NEW.id; END`,
		// gone is when control found the runner gone (MarkGone), or the
		// absence of an older row of its machine the row took over
		// (takeOverTx), which sets went with it and so marks nothing here.
		// A row holds one mark of each kind, so facts that come true twice
		// before a pass are merged, always into a record where a gone and a
		// back take turns, the latest state last (gone.go): an absence found
		// while the one before is still untold replaces it, and the return
		// that ended that one goes untold with it.
		`CREATE TRIGGER runners_gone AFTER UPDATE OF gone ON runners WHEN OLD.gone IS NULL AND NEW.gone IS NOT NULL AND NEW.went IS NOT NEW.gone
			BEGIN UPDATE runners SET went = NEW.gone, gone_due = `+nextDue+`,
				back_due = CASE WHEN COALESCE(OLD.gone_due, 0) > 0 AND back_due > 0 THEN NULL ELSE back_due END
			WHERE id = NEW.id; END`,
		// Whatever path writes seen is the runner asking again. A return
		// while the one before is still untold (its row went gone and came
		// back between two passes, the gone before it told) is that same
		// return: the absence between goes untold.
		`CREATE TRIGGER runners_back AFTER UPDATE OF seen ON runners WHEN OLD.gone IS NOT NULL AND NEW.removed IS NULL
			BEGIN UPDATE runners SET gone = NULL,
				back = CASE WHEN COALESCE(OLD.back_due, 0) <= 0 THEN NEW.seen ELSE back END,
				back_due = CASE WHEN COALESCE(OLD.back_due, 0) <= 0 THEN `+nextDue+` ELSE back_due END,
				gone_due = CASE WHEN COALESCE(OLD.back_due, 0) > 0 AND gone_due > 0 THEN NULL ELSE gone_due END
			WHERE id = NEW.id; END`,
		// A sign-in that named no machine is a machine from the first
		// report, or claim, that names one (reportMachineTx): its
		// runner.enrolled, told after its request's runner.asked. When:
		// the row's seen, its last ask, which is that report's.
		`CREATE TRIGGER runners_named AFTER UPDATE OF caps ON runners
			WHEN COALESCE(json_extract(OLD.caps, '$.machine'), '') = '' AND COALESCE(json_extract(NEW.caps, '$.machine'), '') != ''
			BEGIN UPDATE runners SET named = NEW.seen, named_due = `+nextDue+` WHERE id = NEW.id; END`,
	) {
		if _, err := tx.Exec(stmt); err != nil {
			return fmt.Errorf("queue: make the due marks: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("queue: make the due marks: %w", err)
	}
	return nil
}

// DueFacts reads the facts due, in the order they came true, at most limit.
// With none due, which is nearly always, it is one read of empty indexes,
// off the writer.
func (q *Queue) DueFacts(limit int) ([]Due, error) {
	rows, err := q.rd.Query(dueSQL, limit)
	if err != nil {
		return nil, fmt.Errorf("queue: read what is due: %w", err)
	}
	var out []Due
	for rows.Next() {
		var d Due
		if err := rows.Scan(&d.mark, &d.What, &d.ID); err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: read what is due: %w", err)
		}
		out = append(out, d)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("queue: read what is due: %w", err)
	}
	for i := range out {
		d := &out[i]
		switch d.What {
		case DueTurnAsked, DueTurnTaken:
			err = q.dueTurn(d)
		case DueRunnerAsked, DueJoinEnded:
			err = q.dueLogin(d)
		case DueRunnerGone, DueRunnerBack, DueRunnerNamed:
			err = q.dueRunner(d)
		case DueAgentChanged:
			err = q.dueAgent(d)
		case DueKeyMade, DueKeyUpdated, DueKeyRevoked:
			err = q.dueKey(d)
		case DueSignInMade, DueSignInEnded:
			err = q.dueSignIn(d)
		case DueIntegrationChanged:
			err = q.dueIntegration(d)
		default:
			err = q.dueOn(d)
		}
		switch {
		case err != nil && unreadable(err):
			d.Unread = err
		case err != nil:
			return nil, fmt.Errorf("queue: read what is due: %w", err)
		}
	}
	return out, nil
}

// unreadable says err is of the fact's own rows, so reading them again can
// only fail again: one is gone, or holds JSON or a column of another shape. A
// fact and the rows it is read from are written in one transaction, so a row
// that is not there is never one still to come. Any other error is the
// database's. database/sql gives a column's error no type, and SQLite's own
// for bad JSON is its general one, so both are known by their fixed words.
func unreadable(err error) bool {
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	return errors.Is(err, sql.ErrNoRows) || errors.As(err, &syntax) || errors.As(err, &shape) || strings.HasPrefix(err.Error(), "sql: Scan error") ||
		strings.Contains(err.Error(), "malformed JSON")
}

// dueTurn fills d's job, with when the turn appeared, or when a runner
// started it and on which machine.
func (q *Queue) dueTurn(d *Due) error {
	var err error
	if d.Job, err = scanJob(q.rd.QueryRow(`SELECT `+jobCols+` FROM jobs WHERE id = ?`, d.ID)); err != nil {
		return err
	}
	switch {
	case d.What == DueTurnTaken:
		// By its attempt that started, not the job's own link to it, which a
		// lost runner clears (expire).
		return q.rd.QueryRow(`SELECT COALESCE((SELECT `+machineCol+` FROM runners WHERE id = a.runner), ''), a.started
			FROM attempts a WHERE a.job = ? AND a.started IS NOT NULL ORDER BY a.number DESC LIMIT 1`, d.ID).Scan(&d.By, &d.At)
	case d.Job.Links.Steer == SteerOffered:
		// A message that became a turn: when a runner first took it, which is
		// what ended its hiding (hidden).
		return q.rd.QueryRow(`SELECT taken FROM attempts WHERE job = ? ORDER BY number LIMIT 1`, d.ID).Scan(&d.At)
	}
	d.At = nanos(d.Job.Created)
	return nil
}

// dueOn fills d's on, with who made it, when it ended and why.
func (q *Queue) dueOn(d *Due) error {
	var err error
	if d.On, err = scanOn(q.rd.QueryRow(`SELECT `+onCols+`, COALESCE(off, 0), COALESCE(off_why, '') FROM ons WHERE id = ?`, d.ID), &d.Off, &d.Why); err != nil {
		return err
	}
	return q.rd.QueryRow(`SELECT COALESCE((SELECT json_extract(spec, '$.agent_id') FROM jobs WHERE turn = ? AND team = ?), ''),
		COALESCE((SELECT name FROM api_keys WHERE id = ? AND team = ?), '')`,
		d.On.Maker.Turn, d.On.Team, d.On.Maker.Key, d.On.Team).Scan(&d.Agent, &d.Key)
}

// dueLogin fills d's sign-in, with when it ended and, approved, its
// runner's machine: the one the request named, which the approval gave the
// runner's row. One that named none is a machine from its runner's first
// report on, which tells its runner.enrolled (jobs' runnerBeat).
func (q *Queue) dueLogin(d *Due) error {
	var err error
	if d.Login, err = q.scanLogin(q.rd.QueryRow(`SELECT `+loginCols+` FROM logins WHERE id = ?`, d.ID)); err != nil {
		return err
	}
	if d.Login.State == LoginApproved && d.Login.Caps != nil {
		d.Machine = d.Login.Caps.Machine
	}
	return q.rd.QueryRow(`SELECT COALESCE(decided, 0) FROM logins WHERE id = ?`, d.ID).Scan(&d.At)
}

// dueRunner fills d's machine, when control found it gone, and when it
// asked again, or, for a runner.named, when it named its machine.
func (q *Queue) dueRunner(d *Due) error {
	return q.rd.QueryRow(`SELECT `+machineCol+`, COALESCE(went, 0), CASE WHEN ? THEN COALESCE(named, 0) ELSE COALESCE(back, 0) END
		FROM runners WHERE id = ?`, d.What == DueRunnerNamed, d.ID).Scan(&d.Machine, &d.Off, &d.At)
}

// dueAgent fills d's change of a saved agent.
func (q *Queue) dueAgent(d *Due) error {
	var keys, by, from string
	if err := q.rd.QueryRow(`SELECT time, keys, actor, package FROM agent_changes WHERE id = ?`, d.ID).Scan(&d.At, &keys, &by, &from); err != nil {
		return err
	}
	d.Change.By, d.Change.Package = json.RawMessage(by), json.RawMessage(from)
	return json.Unmarshal([]byte(keys), &d.Change.Keys)
}

// dueKey fills d's key, when it was made or ended, and who did it.
func (q *Queue) dueKey(d *Due) error {
	id, col := d.ID, ""
	if d.What == DueKeyUpdated {
		var version int
		var by string
		if err := q.rd.QueryRow(`SELECT key, time, version, policy, actor FROM key_changes WHERE id = ?`, d.ID).Scan(&id, &d.At, &version, &col, &by); err != nil {
			return err
		}
		d.Actor = json.RawMessage(by)
		defer func() { d.APIKey.Policy, d.APIKey.Version = specOfColumn(col), version }()
	}
	var err error
	if d.APIKey, err = scanKey(q.rd.QueryRow(`SELECT `+keyCols+` FROM api_keys WHERE id = ?`, id)); err != nil || d.What == DueKeyUpdated {
		return err
	}
	if d.What == DueKeyMade && d.APIKey.Version > 1 {
		// Changed before this was told: the first change kept the lines it
		// was made with.
		if err := q.rd.QueryRow(`SELECT was FROM key_changes WHERE key = ? ORDER BY seq LIMIT 1`, id).Scan(&col); err != nil {
			return err
		}
		d.APIKey.Policy, d.APIKey.Version = specOfColumn(col), 1
	}
	at, actor := "created", "made_actor"
	if d.What == DueKeyRevoked {
		at, actor = "revoked", "revoked_actor"
	}
	var by string
	if err := q.rd.QueryRow(`SELECT `+at+`, `+actor+` FROM api_keys WHERE id = ?`, d.ID).Scan(&d.At, &by); err != nil {
		return err
	}
	d.Actor = json.RawMessage(by)
	return nil
}

// setDue writes d's mark, only where it still stands as it was read.
func (q *Queue) setDue(d Due, mark any) error {
	for _, k := range dueKinds {
		if k.what != d.What {
			continue
		}
		if _, err := q.db.Exec(`UPDATE `+k.table+` SET `+k.column+` = ? WHERE id = ? AND `+k.column+` = ?`, mark, d.ID, d.mark); err != nil {
			return fmt.Errorf("queue: write a due mark: %w", err)
		}
	}
	return nil
}

// KeepDue clears d's mark: the record holds its event.
func (q *Queue) KeepDue(d Due) error { return q.setDue(d, nil) }

// SettleDue gives each fact due to write, in order, a page at a time, and
// clears its mark once written. It says how many were written. One call runs
// at a time, whoever makes it, so a fact is written by one of them, and a call
// that returns with no error leaves nothing that was due when it began.
//
// An error of write stops the pass, so no fact is written before one that
// came first; the next pass goes on from there. But a fact that can never be
// written (ErrNeverRecorded, or rows that cannot be read) is set aside, told
// to aside once, when it is not nil, and holds back no other.
func (q *Queue) SettleDue(page int, write func(Due) error, aside func(Due)) (int, error) {
	q.dueMu.Lock()
	defer q.dueMu.Unlock()
	n := 0
	for {
		due, err := q.DueFacts(page)
		if err != nil {
			return n, err
		}
		for _, d := range due {
			err := d.Unread
			if err == nil {
				err = write(d)
			}
			switch {
			case err == nil:
				if err := q.KeepDue(d); err != nil {
					return n, err
				}
				n++
			case d.Unread != nil || errors.Is(err, ErrNeverRecorded):
				if err := q.setDue(d, -d.mark); err != nil {
					return n, err
				}
				if aside != nil {
					aside(d)
				}
			default:
				return n, err
			}
		}
		if len(due) < page {
			return n, nil
		}
	}
}

// Told is signalled when a fact may have come due. It only makes the write
// prompt: control's tick reads what is due without it.
func (q *Queue) Told() <-chan struct{} { return q.told }

func (q *Queue) tell() {
	select {
	case q.told <- struct{}{}:
	default:
	}
}
