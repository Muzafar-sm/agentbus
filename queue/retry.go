package queue

// A turn that failed because its model's vendor could not be reached is
// continued, not ended for good (2026-12-03: a DNS outage from 16:19 to 16:45
// failed a builder's turn, then the turn that delivered that failure to its
// asker, and nothing woke anyone once the connection came back).
//
// The rule, one for every vendor and every kind of turn: a turn job that
// failed while the newest model call of its turn never reached the vendor (a
// failed dial, gateway.Unreached, so nothing of that call was sent) gets a
// next turn in the same session, made in the same write that ends it (End).
// That turn continues the session: own replay gives its model what the failed
// turn did, its prompt included, and a note that it did not finish
// (replay.endUnfinished), so work already done is neither lost nor done
// twice, and a delivered result the failed turn never acted on is read
// again. Its own prompt says why it runs (ContinuePrompt).
//
// The next turn waits (not_before) with a backoff: First, then twice as long
// each try, at most Most. It is the probe: no call waits inside a call for the
// connection, and a try that finds the vendor still away fails the same way
// and makes the next. After Tries continues the turn ends failed for good
// (ReasonUnreachable).
//
// A continue runs only while the turn it continues is its session's newest.
// A turn made later in the session (the person sends the work again, or
// something else) continues the session itself: own replay gives it what the
// failed turn did and the note that it did not finish. So a session that has
// a turn waiting when a turn fails gets no continue (continueTurn), and a turn
// made in a session ends every continue still queued there (createAt), which
// would otherwise run after it, tell its model that its last turn could not
// reach the vendor, and do the work again. A continue a runner held just then
// and gave back is ended by the sweep in each take, before a job is chosen
// (endContinuesTx). So a session has at most one continue at a time, for the
// work of the same runs: a turn that carries others (carries.go) goes on with
// its own work, and neither ends the continue nor stands in for it.
//
// A stop holds too: a turn asked to stop is never continued (End), and a stop
// of a turn that already failed stops the continue that goes on with it
// (goesOn). While a turn's job has not ended a stop is recorded on it, also
// once its agent has exited (api stopTurn), so no continue follows it.
//
// The asker hears once. A done on over the session (watchon.go) holds a
// result while the session has a turn that has not ended, and the next try is
// such a turn from the moment the failed one ends, so only the last turn's end
// is delivered: the work's result once the vendor is back, or the failure at
// the limit, which says so (ResultPrompt).
//
// Prior art (_references/). Temporal's activity RetryPolicy retries a failed
// activity from its start with InitialInterval, BackoffCoefficient,
// MaximumInterval and MaximumAttempts, skipping NonRetryableErrorTypes; ours
// continues instead of starting over, since a turn is not idempotent. The OTel
// collector's retry_on_failure backs off exponentially (initial 5 s, max 30 s)
// on retryable errors only and drops the data after max_elapsed_time; ours
// counts tries and says it stopped. Buildkite's automatic retry reruns a job
// whose exit status or signal reason matches a rule (agent lost is -1), up to
// a limit per rule; ours has one rule, a dial that failed, read from the
// record rather than from an exit code.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/policy"
)

// RetryPolicy is how a turn whose vendor could not be reached is continued.
type RetryPolicy struct {
	// First is the wait before the first continue; each next one waits
	// twice as long, at most Most.
	First, Most time.Duration
	// Tries is how many continues one turn gets before it ends failed.
	Tries int
}

// DefaultRetry continues a turn after 1, 2, 4 and 8 minutes, then every 8:
// eight tries, the last about 47 minutes after the first failure, plus each
// try's own time. The 2026-12-03 outage lasted 26 minutes.
var DefaultRetry = RetryPolicy{First: time.Minute, Most: 8 * time.Minute, Tries: 8}

// SetRetry sets the queue's RetryPolicy, such as shorter waits for a test.
// Call it before use.
func (q *Queue) SetRetry(p RetryPolicy) { q.retry = p }

// ReadRetryAgentWith sets how the queue reads the agent a continuing turn
// runs on: its session's agent as it is then, as every turn of a session
// runs on it. Without it, the continuing turn runs on the failed turn's
// agent as that turn was asked.
func (q *Queue) ReadRetryAgentWith(a AgentOf) { q.retryAgent = a }

// wait is how long try n (1 for the first) waits.
func (p RetryPolicy) wait(n int) time.Duration {
	d := p.First
	for i := 1; i < n && d < p.Most; i++ {
		d *= 2
	}
	return min(d, p.Most)
}

// Retry marks a turn job AgentBus made to continue a session after a turn
// that failed because its vendor could not be reached.
type Retry struct {
	// Of is the failed turn it continues; First the first failed turn of the
	// run of tries; Try which continue this is, 1 for the first.
	Of    string `json:"of"`
	First string `json:"first"`
	Try   int    `json:"try"`
}

// Failure reasons of a turn whose vendor could not be reached.
const (
	// ReasonContinued: a later turn of its session continues it.
	ReasonContinued = "continued"
	// ReasonUnreachable: no turn continues it: the tries ran out, or its
	// session can take no turn.
	ReasonUnreachable = "unreachable"
	// ReasonSuperseded: a continue that never ran, because a turn made
	// later in its session continues the session instead.
	ReasonSuperseded = "superseded"
	// ReasonNotContinued: a continue that never ran, because the failed turn
	// it goes on with was stopped.
	ReasonNotContinued = "not_continued"
)

// supersedeContinues ends the continues of session still queued, other than
// turn by, that carry the runs by does (carries.go), in the transaction that
// makes by or finds it made: they never ran.
// Each one's result says it was not needed, and why.
func supersedeContinues(tx *sql.Tx, team, session, by, runs string, now int64) error {
	res, _ := json.Marshal(Result{Error: "superseded: not needed, as turn " + by + ", made later in its session, goes on with the work"})
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ?
		WHERE team = ? AND session = ? AND kind = ? AND state = ? AND turn != ? AND json_extract(links, '$.retry') IS NOT NULL AND `+carriesBut(carryKey, "jobs.id")+` = ?`,
		Cancelled, ReasonSuperseded, string(res), now, now, team, session, KindTurn, Queued, by, runs); err != nil {
		return fmt.Errorf("queue: end continues: %w", err)
	}
	return nil
}

// endContinuesTx ends every queued continue whose session has a later turn
// that waits, runs or ran. A turn made while a runner held the continue could
// not end it (createAt); when the runner gives it back unstarted (expire), it
// ends here, in the sweep of the take that would hand it out. A later turn
// that ended with no runner ever taking it (a message withdrawn, or given to
// a turn as a note) went on with nothing, so it does not count.
func endContinuesTx(tx *sql.Tx, now time.Time) error {
	rows, err := tx.Query(endContinuesSQL)
	if err != nil {
		return fmt.Errorf("queue: read continues: %w", err)
	}
	var over [][4]string
	for rows.Next() {
		var o [4]string
		if err := rows.Scan(&o[0], &o[1], &o[2], &o[3]); err != nil {
			rows.Close()
			return fmt.Errorf("queue: read continues: %w", err)
		}
		over = append(over, o)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("queue: read continues: %w", err)
	}
	for _, o := range over {
		if err := supersedeContinues(tx, o[0], o[1], o[2], o[3], nanos(now)); err != nil {
			return err
		}
	}
	return nil
}

// goesOn is the continue, not yet ended, that goes on with failed turn job
// id, or "" when id is no such turn or none is left.
func goesOn(tx *sql.Tx, team, id string) (string, error) {
	var c string
	err := tx.QueryRow(goesOnSQL, id, team, Failed, ReasonContinued).Scan(&c)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("queue: read continues: %w", err)
	}
	return c, nil
}

// stopContinue is cancelTx for continue id, as failed turn job of is stopped:
// one that never starts says it was not needed, and why. One a runner holds
// but has not started keeps that for its lease running out (expire); any
// finish of its own replaces it.
func stopContinue(tx *sql.Tx, team, id, of string, now int64) error {
	if err := cancelTx(tx, team, id, now); err != nil {
		return err
	}
	var turn string
	if err := tx.QueryRow(`SELECT turn FROM jobs WHERE id = ?`, of).Scan(&turn); err != nil {
		return fmt.Errorf("queue: read job: %w", err)
	}
	res, _ := json.Marshal(Result{Error: "not needed, as turn " + turn + ", whose work it would go on with, was stopped"})
	if _, err := tx.Exec(`UPDATE jobs SET reason = ?, result = ? WHERE id = ? AND state IN ('cancelled', 'taken')`, ReasonNotContinued, string(res), id); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return nil
}

// endContinuesSQL reads the queued continues whose session has a later turn,
// and the newest such turn. It goes from the teams through jobs_queue to the
// queued jobs only, as endClosedSQL does, and reads a session's turns only for
// a queued continue: it runs in every sweep and take, in the queue's one
// writer (TestContinueLookupsUseTheirIndexes). CROSS JOIN keeps that order.
var endContinuesSQL = `SELECT c.team, c.session, n.turn, ` + carriesBut(carryKey, "c.id") + `
	FROM teams t CROSS JOIN jobs c INDEXED BY jobs_queue ON c.team = t.id AND c.state = 'queued'
		AND c.kind = 'turn' AND json_extract(c.links, '$.retry') IS NOT NULL
	CROSS JOIN jobs n ON n.rowid = (SELECT MAX(m.rowid) FROM jobs m INDEXED BY jobs_session
		WHERE m.session = c.session AND m.team = c.team AND m.kind = 'turn' AND m.rowid > c.rowid
			AND (m.ended IS NULL OR EXISTS (SELECT 1 FROM attempts ma WHERE ma.job = m.id))
			AND ` + carriesBut(carryKey, "m.id") + ` = ` + carriesBut(carryKey, "c.id") + `)`

// goesOnSQL is goesOn's lookup: of the failed turn's session, only the jobs
// not ended are read, by jobs_session.
const goesOnSQL = `SELECT c.id FROM jobs f CROSS JOIN jobs c INDEXED BY jobs_session
		ON c.session = f.session AND c.state IN ('queued', 'taken', 'running') AND c.team = f.team AND c.kind = f.kind
			AND json_extract(c.links, '$.retry.first') = COALESCE(json_extract(f.links, '$.retry.first'), f.turn)
	WHERE f.id = ? AND f.team = ? AND f.state = ? AND f.reason = ?`

// ContinuePrompt is the prompt of a turn that continues one whose vendor
// could not be reached. Fixed wording: the history before it says what the
// failed turn was asked and did.
var ContinuePrompt = notice.Of(notice.Retry, "Your last turn stopped because the model's vendor could not be reached. AgentBus started this turn to go on with it. Go on with that work from where it stopped.")

// continueTurn, in End's transaction, makes the turn that continues j, a turn
// job that failed because its vendor could not be reached, and says the
// reason j ends with: ReasonContinued when it made one or a turn already
// waits in the session, else ReasonUnreachable.
func (q *Queue) continueTurn(tx *sql.Tx, j Job, now time.Time) (string, error) {
	p := q.retry
	try, first := 1, j.Turn
	if r := j.Links.Retry; r != nil {
		try, first = r.Try+1, r.First
	}
	session := j.Session
	if session == "" {
		session = string(j.Spec.Session)
	}
	if try > p.Tries || session == "" || j.Turn == "" {
		return ReasonUnreachable, nil
	}
	// A session whose copy was closed takes no turn (createAt).
	if copyID := CopyKey(j.Spec.Workspace, session); copyID != "" {
		var closed sql.NullInt64
		err := tx.QueryRow(`SELECT closed FROM copies WHERE id = ? AND team = ?`, string(copyID), j.Team).Scan(&closed)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("queue: read session: %w", err)
		}
		if closed.Valid {
			return ReasonUnreachable, nil
		}
	}
	// A turn already waiting in the session continues it. Another continue is
	// one too, so a session never has two (2026-12-07: an outage queued ten in
	// session 2bcc782f239aa890, one per turn that failed there, each starting
	// its own run of tries).
	var later int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM jobs WHERE team = ?1 AND session = ?2 AND kind = ?3 AND id != ?4 AND state IN ('queued','taken','running')
		AND `+carriesBut(carryKey, "jobs.id")+` = `+carriesBut(carryKey, "?4"), j.Team, session, KindTurn, j.ID).Scan(&later); err != nil {
		return "", fmt.Errorf("queue: read session: %w", err)
	}
	if later > 0 {
		return ReasonContinued, nil
	}
	// A session archived since the turn was asked is not gone on with: what
	// it holds goes once this turn ends (remove.go). The record is asked too: it
	// holds an archive before the archive's removals are queued.
	if q.life != nil {
		if archived, err := q.life.Archived(session); err != nil {
			return "", err
		} else if archived {
			return ReasonUnreachable, nil
		}
	}
	if archived, err := archivedSince(tx, j.Team, session, j.Spec.RecordSeq); err != nil {
		return "", err
	} else if archived {
		return ReasonUnreachable, nil
	}
	var open int
	if err := tx.QueryRow(openJobsSQL, j.Team).Scan(&open); err != nil {
		return "", fmt.Errorf("queue: count jobs: %w", err)
	}
	if open >= MaxQueued {
		return ReasonUnreachable, nil
	}
	spec := j.Spec
	// The session's agent as it is now: an agent edited since the failed
	// turn was asked continues on its new harness, access and model, and
	// one removed continues nothing. An agent that cannot be read gives no
	// try.
	if q.retryAgent != nil {
		as, why, err := q.retryAgent(ids.SessionID(session), j.Spec)
		if err != nil || why != "" {
			return ReasonUnreachable, nil
		}
		// A model named for that turn is a name of its harness and access.
		if as.Harness != spec.Harness || as.Access != spec.Access {
			spec.Model = ""
		}
		// An agent of box: asker keeps the box that ask gave it, and never
		// leaves one: no turn asks for a retry, so who asked is read off the
		// turn it continues.
		if as.AgentBox != policy.BoxAsker {
			spec.AgentBox = as.AgentBox
		} else if spec.AgentBox != "" {
			asked := j.Links
			asked.Retry = nil
			if spec.AgentBox, err = askedBox(tx, j.Team, as, asked); err != nil {
				return "", err
			}
		}
		spec.Harness, spec.AgentID, spec.Access, spec.KeyEnv, spec.AgentModel, spec.AgentMode, spec.AgentHome = as.Harness, as.AgentID, as.Access, as.KeyEnv, as.AgentModel, as.AgentMode, as.AgentHome
	}
	// A session whose agent is shell (a command session) runs prompts as
	// command lines: the go-on prompt is none, and a command line runs only
	// as POST /api/v0/turns checks it. No try, whatever the spec came from.
	if h, ok := harness.Get(spec.Harness); ok && h.Info().NoModel {
		return ReasonUnreachable, nil
	}
	// The go-on turn is held to what every turn is (turnRefusal), as it is now:
	// one in a copy, or on an agent narrowed since, gives no try.
	if no, err := turnRefusal(tx, j.Team, KindTurn, spec, ids.SessionID(session)); err != nil {
		return "", err
	} else if no != nil {
		return ReasonUnreachable, nil
	}
	spec.Session, spec.Prompt = ids.SessionID(session), ContinuePrompt
	// The same tree and the same asker as the turn it continues, so lanes and
	// caps read it as they read that turn; not the result it delivered, so it
	// is never counted as a second delivery of it.
	// It repeats the failed turn's message, so it keeps that message's id,
	// and answers what that turn answered.
	links := Links{Chain: j.Links.Chain, Retry: &Retry{Of: j.Turn, First: first, Try: try}, Message: j.Links.Message, Answers: j.Links.Answers, Step: j.Links.Step}
	specBytes, err := json.Marshal(spec.asked())
	if err != nil {
		return "", err
	}
	hash := hashOf(struct {
		Kind  string          `json:"kind"`
		Spec  json.RawMessage `json:"spec"`
		Links Links           `json:"links"`
	}{KindTurn, specBytes, hashLinks(links)})
	var tree any
	if j.Tree != "" {
		tree = j.Tree
	}
	// It carries the keys of the turn it continues and its agent's. With one of them
	// ended the turn is not continued: it ends as it would with no tries left (live.go).
	below, err := q.runsFor(tx, j.Team, links.cause())
	if errors.Is(err, ErrRunEnded) || errors.Is(err, ErrTreeRevoked) {
		return ReasonUnreachable, nil
	} else if err != nil {
		return "", err
	}
	// The key it names is filled in after the hash (keyof.go).
	if links.KeyID, links.KeyName, err = keyOf(tx, j.Team, links); err != nil {
		return "", err
	}
	if spec.AgentKey, err = keyOfAgent(tx, spec); errors.Is(err, ErrNoAgentKey) {
		return ReasonUnreachable, nil
	} else if err != nil {
		return "", err
	}
	if err := live(tx, j.Team, []string{spec.AgentKey}); errors.Is(err, ErrTreeRevoked) {
		return ReasonUnreachable, nil
	} else if err != nil {
		return "", err
	}
	sb, _ := json.Marshal(spec)
	lb, _ := json.Marshal(stored(links))
	at := nanos(now)
	id := NewID("job_")
	// The go-on turn acts for the owner the ended one did.
	if _, err := makeWork(tx, id, below.and(spec.AgentKey), `INSERT INTO jobs(id, team, kind, state, request_hash, spec, links, turn, session, created, updated, tree, not_before, owner)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, j.Team, KindTurn, Queued, hash, string(sb), string(lb), NewID("t_"),
		session, at, at, tree, nanos(now.Add(p.wait(try))), string(j.Owner)); err != nil {
		return "", fmt.Errorf("queue: write job: %w", err)
	}
	return ReasonContinued, nil
}

// unreachedLine is what a delivered result says of a turn whose vendor could
// not be reached (ResultPrompt), or "" for any other turn.
func unreachedLine(j Job) string {
	tries := 0
	if r := j.Links.Retry; r != nil {
		tries = r.Try
	}
	switch j.Reason {
	case ReasonContinued:
		return "Retry: the model's vendor could not be reached; a later turn of its session goes on with the work once it can be.\n"
	case ReasonUnreachable:
		var b strings.Builder
		b.WriteString("Retry: the model's vendor could not be reached")
		if tries > 0 {
			fmt.Fprintf(&b, "; AgentBus continued this work %d times after turn %s failed, and stopped trying", tries, j.Links.Retry.First)
		} else {
			b.WriteString("; AgentBus could not continue this work")
		}
		b.WriteString(". Ask again once the vendor can be reached.\n")
		return b.String()
	}
	return ""
}
