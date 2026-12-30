package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

// A turn's state, as the record alone says it: A2A's TaskState names, as
// queue.Turn* (control adds submitted, which the queue knows).
const (
	TurnWorking   = "working"
	TurnCompleted = "completed"
	TurnFailed    = "failed"
	TurnCanceled  = "canceled"
)

// How a run ended, as run.ended's state says it: the record's own words,
// which runners of every version write, apart from the turn's state.
const (
	RunFinished = "finished"
	RunFailed   = "failed"
	RunStopped  = "stopped"
)

// TurnList is a page of turns as the stored events up to Seq describe them.
type TurnList struct {
	Store string `json:"store" doc:"The store id. Send it back as store."`
	Seq   int64  `json:"seq" doc:"The seq the list was computed at. Send it back as after to stream from here."`
	Turns []Turn `json:"turns" doc:"Newest first, by when each turn started."`
	// NextBefore is the before for the next, older page.
	NextBefore *int64 `json:"next_before" doc:"The before for the next, older page, or null when there are no older turns. A page stops at limit turns or at 4 MiB of rows, whichever comes first."`
}

// Turn is one turn: what its turn.started says, and what the events carrying
// its id add up to.
type Turn struct {
	ID      string      `json:"id"`
	Session string      `json:"session"`
	Number  int         `json:"number,omitempty" doc:"The turn's place in its session, counted from 1 in the order the turns started: turn 3 is the session's third. Absent until the turn starts."`
	Harness string      `json:"agent" doc:"From the turn's turn.started. Empty for a turn no run started."`
	AgentID ids.AgentID `json:"agent_id,omitempty" doc:"From the turn's turn.started: the saved agent that ran it, as GET /api/v0/agents names it. Since 0.6.14 every turn of a session on an agent names the session's agent; turns of an older session may name different agents. Absent for a turn started by harness name alone, or no run started."`
	Folder  string      `json:"folder" doc:"From the turn's turn.started. Empty for a turn no run started."`
	// Model and ModelCalls are facts a list carries about a turn's calls. The
	// last call is the turn's model.requested with the highest seq that is
	// not a side call (lastCall); its reply is the model.responded of the
	// same exchange. The whole prompt and reply
	// are not in the list: GET /api/v0/turns/{id} serves them, read from the
	// record at request time (api.Turn's prompt and reply).
	Model      string `json:"model" doc:"The model the turn's last model call asked for: its model.requested's model. A side call (side on its events) is never the last call. Empty when the turn has no calls of its own."`
	ModelCalls int    `json:"model_calls" doc:"How many model calls the turn made: its model.requested events, side calls included."`
	// StartedSeq orders turns and pages them.
	StartedSeq int64      `json:"started_seq" doc:"The seq of the turn's turn.started. Send it as before for older turns."`
	Started    time.Time  `json:"started,omitzero" doc:"When the turn started: the time of its turn.started. Absent until it starts; asked is when it was asked for."`
	Ended      *time.Time `json:"ended,omitempty" doc:"A run's turn: when its child exited. Another turn: its latest turn.completed. Absent while it works."`
	State      string     `json:"state" doc:"submitted, working, completed, failed or canceled (A2A's task states; 0.6.14 renamed queued, running, finished and stopped). AgentBus sets it; no agent does. submitted: asked for, and no runner has started it yet. A run's turn: working until its child exits, waiting-for-approval while a call of it is held for a person, then completed on exit code 0, canceled when someone stopped it, else failed. Every turn since 0.6.10 is a run's: a model call never starts one. A turn a record from before holds with no run (one a model call started): completed once it has a turn.completed, else working. A turn is never retried once it runs: a runner lost before the start puts it back in the queue with the same id, and one lost while it runs fails it. A turn the person sends starts once no job is ahead of it in its workspace's lane (POST /api/v0/turns says which jobs count) and a runner can take it. With no runner free it stays submitted. A delegated turn (one an agent started, or a reply delivered into a session an agent started) waits for a place: one machine runs at most its turns at once of them at once (capacity in GET /api/v0/runners; by default what its runner reports)."`
	Outcome    string     `json:"outcome,omitempty" doc:"The outcome of the turn's latest turn.completed, when it has one."`
	ExitCode   *int       `json:"exit_code,omitempty" doc:"A run's turn: its child's exit code, once it exited. Absent for a child the service closed on restart."`
	Stopped    bool       `json:"stopped,omitempty" doc:"A run's turn: someone stopped it with POST /api/v0/turns/{id}/stop. Its state is then canceled."`
	Unsettled  bool       `json:"unsettled,omitempty" doc:"A run's turn: its run.ended says the gateway could not confirm that every model call was stored, as for a turn the service closed on restart. Own replay does not continue from it."`
	// Discarded marks a turn whose file changes a discard dropped (POST
	// /api/v0/workspaces/{id}/discard), in a record from before 0.7.7: the conversation stays, but the turn's edits are gone from the
	// copy. A turn id is in a workspace.discarded's dropped_turns for its own
	// workspace.
	Discarded bool   `json:"discarded,omitempty" doc:"The turn's file changes were dropped by a discard of its workspace. Its conversation stays in the record; its edits are gone from the copy, as after a discard."`
	Error     string `json:"error,omitempty" doc:"A failed run's turn: why it failed, why its child could not start, from its run.ended; else the error of the last call its agent tried, when that one failed: the vendor or control's relay refused it with a status other than 200, or AgentBus's gateway refused it and did not send it; else its run.ended's error: the agent's own error line from its stderr (the first line that starts with error or fatal, else the first that is not a list item, at most 300 bytes), or its exit code. A failure its harness knows reads in plain words that say what to do, and the agent's line is then in error_tail. Its state is then failed. A turn from before 0.5.7 whose run.ended has no error takes the error line of error_tail."`
	// ErrorOf is who wrote Error, for a runner's finish.
	ErrorOf   *event.ErrorOf `json:"-"`
	ErrorTail string         `json:"error_tail,omitempty" doc:"A run's turn whose agent exited with an error: the last lines it wrote to stderr, from its run.ended (at most 20 lines and 2 KiB, anything shaped like a secret hidden)."`
	// OutputBytes: how much a turn with no model's command line wrote, from
	// its run.ended. The output itself is text, which the list never carries:
	// the single turn reads it (TurnOutput).
	OutputBytes int64 `json:"output_bytes,omitempty" doc:"A turn with no model (agent shell), once it ended: all the bytes its command line wrote to stdout and stderr, kept or not. GET /api/v0/turns/{id} gives the end of it in output. Absent for any other turn, and for one that wrote nothing."`
	// Resources, from its run.ended: what the turn's own processes used, as
	// its runner read it (run.ResourcesOf). Nil when no run.ended carries it.
	Resources *event.Resources `json:"resources,omitempty" doc:"A run's turn, once its agent exited: the CPU time and peak memory of its agent's own processes, from its run.ended (see that event's resources for exactly what is counted). It appears once the agent exits. Absent while it works, and when its runner never had the agent's process state, as for a turn whose runner was lost: unknown, never zero. Recorded only: nothing limits, schedules or places a turn by it."`
	// Origin, from the turn's turn.started: who started it when the person
	// did not.
	Origin *event.Origin `json:"origin,omitempty" doc:"From the turn's turn.started: who started this turn when the person did not. kind result marks a delivered result: AgentBus started the turn, and its prompt is the result of work this session asked for. kind asked marks a turn another agent's turn asked for. Absent for a turn the person started."`
	// IdempotencyKey is the key the turn was started with, so a client that
	// lost the reply to POST /api/v0/turns can still find its turn.
	IdempotencyKey string `json:"idempotency_key,omitempty" doc:"The idempotency_key POST /api/v0/turns was sent with, from the turn's turn.started."`
	// Message is the id of the message the turn carries (event.Event.Message).
	Message ids.MessageID `json:"message,omitempty" doc:"The id of the message this turn carries (m_ and 16 hex digits): the person's message, an agent's ask, or a delivered result. A retry keeps the id of the message it repeats. An answer delivered to the asker names it in origin.reply_to. Absent for a turn asked for before 0.6.14."`
	// Usage, CostUSD and CostComplete follow Session's rules, over the
	// turn's own model.responded events.
	Usage        *event.Usage `json:"usage" doc:"Sums the turn's replies that carried usage. Null when none did: unknown, never zero."`
	CostUSD      *float64     `json:"cost_usd" doc:"Sums cost_usd over the turn's model.responded events. Null when it is unknown: cost_complete is false and nothing in it has a known cost above $0. Never 0 for an unknown cost."`
	CostComplete bool         `json:"cost_complete" doc:"False when a reply lacks a complete cost, or a drop names the turn's session."`
}

// TurnPageBytes bounds one page of turns, as encoded JSON rows. A page always
// holds at least one turn, and next_before is set when the budget stops it.
// The list carries no prompt or reply text, so a row is its facts and the
// aggregate's fields (usage, cost, ended, outcome), covered by a fixed
// allowance.
const TurnPageBytes = 4 << 20

// rowAllowance covers the fields filled after a row is counted.
const rowAllowance = 512

// TurnQuery picks a page of turns.
type TurnQuery struct {
	Session string // only this session's turns; empty for all
	Turn    string // only turns with this id; empty for all
	Before  int64  // only turns whose turn.started seq is below it; 0 for none
	Limit   int
}

// FirstStartSince is the earliest start time of the turns whose turn.started
// seq is from or later, of session when it is set; ok is false when there
// are none. Pages of Turns go down by seq, so this only moves back in time
// from one page to the next, whatever order the turns' clocks are in.
func (s *Store) FirstStartSince(session string, from int64) (t time.Time, ok bool, err error) {
	q := `SELECT MIN(time) FROM events WHERE kind = 'turn.started' AND turn <> '' AND seq >= ?`
	args := []any{from}
	if session != "" {
		q += ` AND session = ?`
		args = append(args, session)
	}
	var tm sql.NullInt64
	if err := s.r.QueryRow(q, args...).Scan(&tm); err != nil {
		return time.Time{}, false, fmt.Errorf("store: read turns: %w", err)
	}
	if !tm.Valid {
		return time.Time{}, false, nil
	}
	return time.Unix(0, tm.Int64).UTC(), true, nil
}

// lastCall is the subquery of a turn's last call, for a turn.started row
// named e: its newest model.requested that is not a side call (event.Event
// Side), whose reply is the turn's reply. A side call, such as Claude Code's
// check of a command, can come after the agent's last answer, and its text
// is never the turn's reply. It reads the turn's requests newest first
// through events_turn_kind and stops at the first one of the agent's own
// line, so only side calls after it have their data read. bound narrows the
// requests further (the list's seq limit), or is empty.
func lastCall(bound string) string {
	return `(SELECT c.seq FROM events c WHERE c.session = e.session AND c.turn = e.turn
					AND c.kind = 'model.requested' ` + bound + `
					AND COALESCE(json_extract(c.data, '$.side'), 0) = 0 ORDER BY c.seq DESC LIMIT 1)`
}

// turnsSQL is the turn list's page of turns, newest first, for a where on
// the turn.started rows (e). Each turn's call count and last call are read
// through events_turn_kind, never a row per event: counting a turn's earlier
// turns row by row read every turn.started for each turn listed
// (2026-11-28), and counting them through events_session_kind read each
// one's row for its turn id (2026-12-08). A call's reply is found through
// events_replies, by its exchange, never by reading the turn's replies' rows
// one by one.
//
// A turn's number is its session's turns started before the page's first
// turn of that session (base, counted once a session through
// events_turn_started), plus its place among that session's turns on the
// page. A page holds every turn its where picks in its seq range, so the
// session's turns on it follow each other, and with a where on one turn id
// it holds one turn a session. Counting for each turn listed read every
// turn.started of its session again (0.7.0: 30 ms of a 50 ms page of a
// session of 3,000 turns; TestTurnNumbersCountOncePerSession).
func turnsSQL(where string) string {
	return `WITH t AS MATERIALIZED (
			SELECT e.seq, e.session, e.turn,
				(SELECT COUNT(*) FROM events c WHERE c.session = e.session AND c.turn = e.turn
					AND c.kind = 'model.requested' AND c.seq <= ?) AS calls,
				` + lastCall("AND c.seq <= ?") + ` AS last_call,
				(SELECT MAX(c.seq) FROM events c WHERE c.session = e.session AND c.turn = e.turn
					AND c.kind IN ('model.requested', 'replay.failed', 'call.refused', 'vendor.called') AND c.seq <= ?) AS last_try
			FROM events e WHERE ` + where + ` ORDER BY e.seq DESC LIMIT ?
		), u AS (
			SELECT t.seq, t.calls, t.last_call,
				CASE WHEN a.kind <> 'model.requested' THEN a.seq ELSE (SELECT p.seq FROM events p INDEXED BY events_replies
					WHERE p.kind = 'model.responded' AND p.session = t.session AND p.turn = t.turn
					AND COALESCE(json_extract(p.data, '$.exchange'), '') = COALESCE(json_extract(a.data, '$.exchange'), '')
					AND p.seq <= ? AND (COALESCE(json_extract(a.data, '$.exchange'), '') <> '' OR p.seq > a.seq)
					ORDER BY p.seq LIMIT 1) END AS outcome
			FROM t LEFT JOIN events a ON a.seq = t.last_try
		), nb AS MATERIALIZED (
			SELECT x.session,
				(SELECT COUNT(*) FROM events n INDEXED BY events_turn_started
					WHERE n.session = x.session AND n.kind = 'turn.started' AND n.turn <> '' AND n.seq < x.lo) AS base
			FROM (SELECT t.session, MIN(t.seq) AS lo FROM t GROUP BY t.session) x
		)
		SELECT s.seq, s.session, s.turn, s.time,
			COALESCE(json_extract(s.data, '$.agent'), ''), COALESCE(json_extract(s.data, '$.agent_id'), ''),
			COALESCE(json_extract(s.data, '$.folder'), ''), COALESCE(json_extract(s.data, '$.idempotency_key'), ''), COALESCE(json_extract(s.data, '$.message'), ''),
			COALESCE(json_extract(s.data, '$.origin'), ''),
			u.calls, COALESCE(json_extract(q.data, '$.model'), ''),
			CASE WHEN r.kind = 'replay.failed' OR COALESCE(json_extract(r.data, '$.status'), 0) NOT IN (0, 200) THEN ` + errorSQL("r") + ` END,
			nb.base + ROW_NUMBER() OVER (PARTITION BY s.session ORDER BY s.seq)
		FROM u JOIN events s ON s.seq = u.seq
			JOIN nb ON nb.session = s.session
			LEFT JOIN events q ON q.seq = u.last_call
			LEFT JOIN events r ON r.seq = u.outcome
		ORDER BY s.seq DESC`
}

// errorSQL is the error of event row e with who wrote it, as one JSON value, so
// that one is never read of another event than the other. NULL for no error.
func errorSQL(e string) string {
	return `CASE WHEN json_extract(` + e + `.data, '$.error') <> '' THEN json_object('error', json_extract(` + e + `.data, '$.error'), 'error_of', json_extract(` + e + `.data, '$.error_of')) END`
}

// errorIn gives t the error that errorSQL read; none changes nothing.
func (t *Turn) errorIn(raw sql.NullString) {
	var e event.Event
	if raw.Valid && json.Unmarshal([]byte(raw.String), &e) == nil {
		t.Error, t.ErrorOf = e.Error, e.ErrorOf
	}
}

// turnTotalsSQL adds up the events of n turns. Its arguments are each turn's
// session and id, then the seq bound twice. It reads each turn's own events
// only, of the four kinds it adds up, never a turn's tool calls, the bulk of
// its events, nor the events of another turn of its session.
//
// A turn's replies are read from events_replies, which holds every field
// added up here, so no reply's row is read (0.7.0: a turn's replies' rows
// were most of a page's time, one row per model call). Its run.started,
// run.ended and turn.completed, a few rows a turn, are read through
// events_turn_kind (session, turn and kind, then the seq). Each reads pick
// first (CROSS JOIN keeps that order): with no statistics SQLite took the
// replies first for a page of 100 turns, and read every reply's index entry
// (0.7.0: 390 ms; TestTurnTotalsReadOnlyThePagesReplies).
//
// fields takes the few small fields each event adds out of its data first, and is
// materialized, so the grouping sorts those values and never the events'
// whole bodies. Grouping the events themselves copied each reply's whole
// JSON into the sort (2026-12-08: 0.54 s for a page of 200 turns of 40 calls,
// 0.08 s so; TestTurnTotalsSortNoBodies). Matching the pairs through
// events_session_kind read every reply of a turn's whole session once for
// each of its turns on the page.
func turnTotalsSQL(n int) string {
	pairs := strings.TrimSuffix(strings.Repeat("(?,?),", n), ",")
	return `WITH pick(session, turn) AS (VALUES ` + pairs + `),
		bound(hi) AS MATERIALIZED (SELECT ?),
		fields AS MATERIALIZED (SELECT pick.session, pick.turn, e.kind, NULL AS time,
			COALESCE(json_type(e.data, '$.usage'), 'null') AS usage_type,
			json_extract(e.data, '$.usage.input_tokens') AS input_tokens,
			json_extract(e.data, '$.usage.output_tokens') AS output_tokens,
			json_extract(e.data, '$.usage.cache_read_tokens') AS cache_read,
			json_extract(e.data, '$.usage.cache_write_tokens') AS cache_write,
			json_extract(e.data, '$.usage.cache_write_5m_tokens') AS cache_write_5m,
			json_extract(e.data, '$.usage.cache_write_1h_tokens') AS cache_write_1h,
			json_extract(e.data, '$.usage.cache_write_30m_tokens') AS cache_write_30m,
			json_extract(e.data, '$.usage.cache_write_12h_tokens') AS cache_write_12h,
			json_extract(e.data, '$.usage.output_incomplete') AS output_incomplete,
			json_extract(e.data, '$.cost_usd') AS cost_usd,
			COALESCE(json_extract(e.data, '$.cost_complete'), 0) AS cost_complete,
			NULL AS exit_code, NULL AS error, NULL AS error_tail, NULL AS output_bytes, NULL AS stopped, NULL AS unsettled, NULL AS resources
			FROM pick CROSS JOIN events e INDEXED BY events_replies ON e.kind = 'model.responded'
				AND e.session = pick.session AND e.turn = pick.turn AND e.seq <= (SELECT hi FROM bound)
		UNION ALL
		SELECT pick.session, pick.turn, e.kind, e.time,
			NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL,
			CASE WHEN e.kind = 'run.ended' THEN json_extract(e.data, '$.exit_code') END AS exit_code,
			CASE WHEN e.kind = 'run.ended' THEN ` + errorSQL("e") + ` END AS error,
			CASE WHEN e.kind = 'run.ended' THEN COALESCE(json_extract(e.data, '$.error_tail'), '') END AS error_tail,
			CASE WHEN e.kind = 'run.ended' THEN json_extract(e.data, '$.output_bytes') END AS output_bytes,
			CASE WHEN e.kind = 'run.ended' THEN json_extract(e.data, '$.stopped') END AS stopped,
			CASE WHEN e.kind = 'run.ended' THEN json_extract(e.data, '$.unsettled') END AS unsettled,
			CASE WHEN e.kind = 'run.ended' THEN json_extract(e.data, '$.resources') END AS resources
			FROM pick CROSS JOIN events e INDEXED BY events_turn_kind ON e.session = pick.session AND e.turn = pick.turn
				AND e.kind IN ('run.started', 'run.ended', 'turn.completed') AND e.seq <= (SELECT hi FROM bound))
		SELECT session, turn,
			SUM(kind = 'model.responded' AND usage_type = 'object'),
			SUM(kind = 'model.responded' AND usage_type <> 'object'),
			COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
			COALESCE(SUM(cache_read), 0), COALESCE(SUM(cache_write), 0),
			COALESCE(SUM(cache_write_5m), 0), COALESCE(SUM(cache_write_1h), 0),
			COALESCE(SUM(cache_write_30m), 0), COALESCE(SUM(cache_write_12h), 0),
			COALESCE(MAX(kind = 'model.responded' AND output_incomplete = 1), 0),
			COALESCE(SUM(cost_usd), 0),
			SUM(kind = 'model.responded' AND cost_complete <> 1),
			SUM(kind = 'run.started'),
			SUM(kind = 'run.ended'),
			MAX(CASE WHEN kind = 'run.ended' THEN time END),
			MAX(exit_code), MAX(error), MAX(error_tail), MAX(output_bytes),
			COALESCE(MAX(stopped), 0), COALESCE(MAX(unsettled), 0), MAX(resources),
			MAX(CASE WHEN kind = 'turn.completed' THEN time END),
			(SELECT json_extract(e2.data, '$.outcome') FROM events e2 INDEXED BY events_turn_kind
				WHERE e2.session = fields.session AND e2.turn = fields.turn AND e2.kind = 'turn.completed' AND e2.seq <= ?
				ORDER BY e2.seq DESC LIMIT 1)
		FROM fields GROUP BY session, turn`
}

// Turns lists the turns that have a turn.started, newest first. A turn is
// named by the turn id on its events; every turn.started with one is a turn.
// Events whose turn id has no turn.started, such as a codex conversation the
// hash renamed after a compaction, are not listed.
func (s *Store) Turns(q TurnQuery) (TurnList, error) {
	hi := s.Last()
	list := TurnList{Store: s.id, Seq: hi, Turns: []Turn{}}

	args := []any{hi, hi, hi, hi}
	where := `e.kind = 'turn.started' AND e.turn <> '' AND e.seq <= ?`
	if q.Session != "" {
		where += ` AND e.session = ?`
		args = append(args, q.Session)
	}
	if q.Turn != "" {
		where += ` AND e.turn = ?`
		args = append(args, q.Turn)
	}
	if q.Before > 0 {
		where += ` AND e.seq < ?`
		args = append(args, q.Before)
	}
	args = append(args, q.Limit+1, hi)
	// The list carries no prompt or reply text; the single turn serves them
	// (api.Turn, store.TurnText).
	//
	// The turn's model is its last call's: its model.requested with the
	// highest seq that is not a side call (lastCall). Its refusal is that of
	// its last try alone, if that failed: a call of any kind, a side call's too
	// (a harness that stops when the vendor refuses its check of a command
	// stopped for that reason), or a request the gateway refused.
	// A call's reply is the model.responded with the same exchange, the first
	// if there are several; a request with no exchange takes the first reply
	// after it that has none either. That is how the cockpit pairs a turn's
	// calls.
	// t and u carry seqs and short fields only, never a whole event's data.
	rows, err := s.r.Query(turnsSQL(where), args...)
	if err != nil {
		return list, fmt.Errorf("store: read turns: %w", err)
	}
	type key struct{ session, turn string }
	at := map[key]int{}
	// refused: the error of a turn's last try, when that failed: a call the
	// vendor, or the relay on its way, refused with a status other than 200, or
	// what a gateway refused and sent nowhere, such as a request whose history
	// could not be put in front, or was too large, or a call that gets no
	// credential. The agent may repeat any of them as a line of its own.
	refused := map[key]sql.NullString{}
	size := 0
	stop := func() {
		last := list.Turns[len(list.Turns)-1].StartedSeq
		list.NextBefore = &last
	}
	for rows.Next() {
		if len(list.Turns) == q.Limit {
			stop()
			break
		}
		var t Turn
		var tm int64
		var origin string
		var refusal sql.NullString
		if err := rows.Scan(&t.StartedSeq, &t.Session, &t.ID, &tm, &t.Harness, &t.AgentID, &t.Folder, &t.IdempotencyKey, &t.Message, &origin,
			&t.ModelCalls, &t.Model, &refusal, &t.Number); err != nil {
			rows.Close()
			return list, fmt.Errorf("store: read turns: %w", err)
		}
		if origin != "" {
			var o event.Origin
			if json.Unmarshal([]byte(origin), &o) == nil {
				t.Origin = &o
			}
		}
		t.Started = time.Unix(0, tm).UTC()
		t.State = TurnWorking
		refused[key{t.Session, t.ID}] = refusal
		b, err := json.Marshal(t)
		if err != nil {
			rows.Close()
			return list, fmt.Errorf("store: read turns: %w", err)
		}
		if n := len(b) + rowAllowance; len(list.Turns) > 0 && size+n > TurnPageBytes {
			stop()
			break
		} else {
			size += n
		}
		at[key{t.Session, t.ID}] = len(list.Turns)
		list.Turns = append(list.Turns, t)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return list, fmt.Errorf("store: read turns: %w", err)
	}
	rows.Close()
	if len(list.Turns) == 0 {
		return list, nil
	}

	all, named, err := s.drops(hi)
	if err != nil {
		return list, err
	}
	// The page's turns as (session, turn) pairs, then the seq bound twice
	// (turnTotalsSQL).
	ids := make([]any, 0, 2*len(list.Turns)+2)
	for _, t := range list.Turns {
		ids = append(ids, t.Session, t.ID)
	}
	ids = append(ids, hi, hi)
	marks := strings.TrimSuffix(strings.Repeat("?,", len(list.Turns)), ",")
	rows, err = s.r.Query(turnTotalsSQL(len(list.Turns)), ids...)
	if err != nil {
		return list, fmt.Errorf("store: read turns: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var session, turn string
		var withUsage, usageMissing, costMissing, opened, closed int
		var outputIncomplete, stopped, unsettled bool
		var u event.Usage
		var cost float64
		var closedAt, exitCode, completedAt sql.NullInt64
		var closeErr, errTail, outcome sql.NullString
		var outputBytes sql.NullInt64
		var resources sql.NullString
		if err := rows.Scan(&session, &turn, &withUsage, &usageMissing,
			&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens,
			&u.CacheWrite5mTokens, &u.CacheWrite1hTokens, &u.CacheWrite30mTokens, &u.CacheWrite12hTokens,
			&outputIncomplete, &cost, &costMissing,
			&opened, &closed, &closedAt, &exitCode, &closeErr, &errTail, &outputBytes, &stopped, &unsettled, &resources, &completedAt, &outcome); err != nil {
			return list, fmt.Errorf("store: read turns: %w", err)
		}
		i, ok := at[key{session, turn}]
		if !ok {
			continue // the same turn id in another session: not this page's turn
		}
		t := &list.Turns[i]
		if withUsage > 0 {
			u.OutputIncomplete = outputIncomplete
			t.Usage = &u
		}
		t.CostComplete = costMissing == 0 && usageMissing == 0 && !outputIncomplete && !all && !named[session]
		t.CostUSD = event.KnownCost(cost, t.CostComplete)
		t.Outcome = outcome.String
		switch {
		case opened > 0 && closed > 0:
			ended := time.Unix(0, closedAt.Int64).UTC()
			t.Ended = &ended
			if exitCode.Valid {
				c := int(exitCode.Int64)
				t.ExitCode = &c
			}
			t.Stopped = stopped
			t.Unsettled = unsettled
			t.errorIn(closeErr)
			t.ErrorTail = errTail.String
			t.OutputBytes = outputBytes.Int64
			if resources.Valid {
				var r event.Resources
				if json.Unmarshal([]byte(resources.String), &r) == nil {
					t.Resources = &r
				}
			}
			switch {
			case stopped:
				t.State = TurnCanceled
			case exitCode.Valid && exitCode.Int64 == 0 && t.Error == "":
				t.State = TurnCompleted
			default:
				t.State = TurnFailed
				// A child that exited and whose last call the vendor or the
				// relay refused: that refusal is the reason, in the vendor's
				// own words (a model the vendor does not serve, no codex
				// sign-in connected), over the agent's own error line. A
				// child that could not start (no exit code) keeps why.
				if t.Error == "" || exitCode.Valid {
					t.errorIn(refused[key{session, turn}])
				}
				// A record from before 0.5.7 has no error on an exited
				// child's run.ended: the error line of its tail.
				if t.Error == "" {
					t.Error, t.ErrorOf = event.ErrorLine(t.ErrorTail), &event.ErrorOf{Author: event.ErrorTurn}
				}
			}
		case opened == 0 && completedAt.Valid:
			ended := time.Unix(0, completedAt.Int64).UTC()
			t.Ended = &ended
			t.State = TurnCompleted
		}
	}
	if err := rows.Err(); err != nil {
		return list, fmt.Errorf("store: read turns: %w", err)
	}

	// Mark the turns a discard dropped. A turn is discarded when its id is in a
	// workspace.discarded's dropped_turns for the turn's OWN workspace (its
	// turn.started's workspace, or its session when it carries none): a turn id
	// may recur across sessions, so the discard is matched to the turn's
	// workspace, never by id alone.
	dids := make([]any, 0, len(list.Turns)+1)
	dids = append(dids, hi)
	for _, t := range list.Turns {
		dids = append(dids, t.ID)
	}
	drows, err := s.r.Query(`SELECT DISTINCT ts.session, ts.turn
		FROM events ts
		JOIN events d ON d.kind = 'workspace.discarded' AND d.seq <= ?
			AND json_extract(d.data, '$.workspace') = `+resolvedWorkspace+`
		JOIN json_each(COALESCE(json_extract(d.data, '$.discarded.dropped_turns'), '[]')) je ON je.value = ts.turn
		WHERE ts.kind = 'turn.started' AND ts.turn IN (`+marks+`)`, dids...)
	if err != nil {
		return list, fmt.Errorf("store: read turns: %w", err)
	}
	defer drows.Close()
	for drows.Next() {
		var session, turn string
		if err := drows.Scan(&session, &turn); err != nil {
			return list, fmt.Errorf("store: read turns: %w", err)
		}
		if i, ok := at[key{session, turn}]; ok {
			list.Turns[i].Discarded = true
		}
	}
	return list, drows.Err()
}
