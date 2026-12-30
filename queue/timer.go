package queue

// A timer: an on that fires when a time comes (DESIGN_programs.md, section 5).
// It is a row of the ons table, event "timer", with its schedule, the key that
// asks and the saved turn request (timer), and its next due time in UTC (due).
// The control loop that fires the other ons fires the timers that are due
// (FireTimers). Nothing is held in memory, so a restart changes nothing.
//
// One write fires it: the write that makes the turn's job also records the
// firing in on_fires, under the on and the due time, and moves the due time,
// or ends a one-time timer (at) as fired (fireTx, called by createAt). So one
// on and one due time never start two turns, and a stop on either side of that
// write leaves it all or nothing.
//
// A due time of a repeating timer (every or cron) is skipped, never made up
// for:
//
//   - missed: it passed more than timerLate ago, as control was away;
//   - overlap: the turn the timer started before has not ended;
//   - refused: the turn could not be asked for, such as when its agent was
//     removed or the key may not start it.
//
// A one-time timer (at) is never missed: if control was away past its due
// time, it starts its turn once when control is back. If it is refused, the
// skip is recorded and the on ends.
//
// The timer then goes on from now. The record tells of a skip once
// (on.skipped); overlap and refused for the same cause again, with no turn
// started between, are only counted on the row, so a timer that is refused
// every hour writes one event.
//
// A timer ends when it is removed, or with its key (endKeyOnsTx).
//
// The timer of an automation's schedule starts a run in place of a turn
// (starts.go). All else here holds for it too.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// OnTimer is a timer's event: its due time came.
const OnTimer = "timer"

// Listed says an on of event is one GET /api/v0/ons lists and a caller may
// remove: one that delivers a result, or a timer. The rest are the put-aways of
// before 0.7.7, which nothing fires.
func Listed(event string) bool { return Delivers(event) || event == OnTimer }

// Timer is what a timer's row keeps beside the on's: its schedule, who asks and
// what for.
type Timer struct {
	Every    string `json:"every,omitempty"`
	Cron     string `json:"cron,omitempty"`
	Timezone string `json:"timezone,omitempty"`
	At       string `json:"at,omitempty"`
	// Key is the key that asks for each turn, and Turn the saved turn request,
	// the API's to read. An automation's schedule has neither (On.Action).
	Key  string          `json:"key,omitempty"`
	Turn json.RawMessage `json:"turn,omitempty"`
}

func (t Timer) next(from, after time.Time) (time.Time, error) {
	s, err := scheduleOf(t.Every, t.Cron, t.Timezone, t.At)
	if err != nil {
		return time.Time{}, err
	}
	return nextTime(s, from, after)
}

// FirstDue is when timer o was first due, whatever it has done since; zero for
// any other on.
func (o On) FirstDue() time.Time {
	if o.Timer == nil {
		return time.Time{}
	}
	made := time.Unix(0, o.Created)
	first, err := o.Timer.next(made, made)
	if err != nil {
		return time.Time{}
	}
	return first.UTC()
}

// Why a due time was skipped.
const (
	SkipMissed  = "missed"
	SkipOverlap = "overlap"
	SkipRefused = "refused"
	// SkipCircle: the automation is on the way to the turn whose end would have
	// started it (carries.go).
	SkipCircle = "circle"
)

// Skip is the latest firing a timer, or an on that starts an automation,
// skipped: when it was due, or the turn whose end it was, why, and how many were
// skipped for that cause in a row.
type Skip struct {
	Due    time.Time `json:"due,omitzero"`
	Turn   string    `json:"turn,omitempty"`
	Reason string    `json:"reason"`
	Error  string    `json:"error,omitempty"`
	Times  int       `json:"times"`
	At     time.Time `json:"at"` // when it was skipped
}

// Firing is one due time of a timer, as the write that makes its turn takes it
// (Asked.Fire), with next, the due time after it; or, of an on over an event that
// starts an automation, the turn that ended.
type Firing struct {
	On        string
	Due, next time.Time
	Turn      string
}

// of is what of the on fired: its key in on_fires.
func (f Firing) of() string {
	if f.Turn != "" {
		return f.Turn
	}
	return f.Due.UTC().Format(time.RFC3339Nano)
}

// Fired is Links.Fired: the timer that started a turn, and when it was due.
type Fired struct {
	On  string    `json:"on"`
	Due time.Time `json:"due"`
}

// Key is the idempotency key of the turn or the run f starts. It holds a "/",
// which no key a caller sends may hold.
func (f Firing) Key() string { return fireKey(f.On, f.of()) }

func fireKey(on, of string) string { return "on/" + on + "/" + of }

// timerLate is how late a due time is still kept: past it, it was missed. The
// shortest schedule is a minute, so no due time comes while one is kept.
const timerLate = time.Minute

// RegisterTimer stores a timer that asks for its turn with key t.Key, and into
// session, "" for a new one each time. idem makes it once, as RegisterWatchOn's
// key does. A schedule it cannot keep is a *ScheduleError.
func (q *Queue) RegisterTimer(team string, t Timer, session, idem string, maker Maker) (On, error) {
	s, err := scheduleOf(t.Every, t.Cron, t.Timezone, t.At)
	if err != nil {
		return On{}, err
	}
	o := On{ID: NewID("on_"), Team: team, Event: OnTimer, Session: session, Maker: maker, Timer: &t}
	mk, err := json.Marshal(maker)
	if err != nil {
		return On{}, fmt.Errorf("queue: register on: %w", err)
	}
	tm, err := json.Marshal(t)
	if err != nil {
		return On{}, fmt.Errorf("queue: register on: %w", err)
	}
	err = q.tx(func(tx *sql.Tx) error {
		if err := live(tx, team, []string{maker.Key, maker.Turn, t.Key}); err != nil {
			return err
		}
		if idem != "" {
			was, err := onByKey(tx, team, idem)
			switch {
			case err == nil:
				had, err := json.Marshal(was.Timer)
				if err != nil {
					return fmt.Errorf("queue: register on: %w", err)
				}
				if string(had) != string(tm) {
					return ErrKeyConflict
				}
				o = was
				return nil
			case !errors.Is(err, ErrNotFound):
				return err
			}
		}
		now := q.now()
		o.Created = nanos(now)
		due, err := nextTime(s, time.Unix(0, o.Created), now)
		if err != nil {
			return err
		}
		o.Due = nanos(due)
		below, err := q.runsFor(tx, team, maker.cause().and(Cause{Turns: []string{t.Key}}))
		if err != nil {
			return err
		}
		if _, err := makeWork(tx, o.ID, below, `INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, timer, due) VALUES(?,?,?,'',?,?,?,?,?,?)`,
			o.ID, team, o.Event, session, string(mk), idem, o.Created, string(tm), o.Due); err != nil {
			return fmt.Errorf("queue: register on: %w", err)
		}
		return nil
	})
	if err != nil {
		return On{}, err
	}
	q.tell()
	return o, nil
}

// StartTimer asks for the turn of timer on, due as f says, with f in the job's
// write (Asked.Fire). refused says why it may not be asked for, "" once it was.
// An error is a fault, tried again on the next tick.
type StartTimer func(on On, f Firing) (refused string, err error)

// FireTimers is the control loop's check for timers that are due: each starts
// its turn (start) or is skipped. One write skips a due time: it moves the due
// time and marks the skip due for the record (due.go), so no due time told as
// skipped ever fires. Until the record holds it, the timer waits: its row keeps
// one skip. It says how many turns were started. A fault of one timer holds back
// no other; the first is returned.
func (q *Queue) FireTimers(team string, start StartTimer) (int, error) {
	now := q.now()
	rows, err := q.db.Query(`SELECT `+onCols+` FROM ons WHERE team = ? AND due IS NOT NULL AND off IS NULL AND due <= ? AND COALESCE(skip_due, 0) <= 0 ORDER BY due, id`, team, nanos(now))
	if err != nil {
		return 0, fmt.Errorf("queue: list timers: %w", err)
	}
	var ons []On
	for rows.Next() {
		o, err := scanOn(rows)
		if err != nil {
			rows.Close()
			return 0, fmt.Errorf("queue: list timers: %w", err)
		}
		ons = append(ons, o)
	}
	if err := closeRows(rows); err != nil {
		return 0, fmt.Errorf("queue: list timers: %w", err)
	}
	n := 0
	var fault error
	for _, o := range ons {
		started, err := q.fireTimer(team, o, now, start)
		if started {
			n++
		}
		if err != nil && fault == nil {
			fault = err
		}
	}
	return n, fault
}

func (q *Queue) fireTimer(team string, o On, now time.Time, start StartTimer) (bool, error) {
	due := time.Unix(0, o.Due).UTC()
	oneTime := o.Timer.At != ""
	var next time.Time
	if !oneTime {
		var err error
		next, err = o.Timer.next(time.Unix(0, o.Created), now)
		if err != nil {
			return false, err
		}
	}
	s, f := Skip{Due: due}, Firing{On: o.ID, Due: due, next: next}
	missed := !oneTime && now.Sub(due) >= timerLate
	switch {
	case o.Action.Automation != "":
		if q.runs.Start == nil {
			return false, nil
		}
		var err error
		if s, err = q.fireAutomation(team, o, f, missed); err != nil || s.Reason == "" {
			return err == nil, err
		}
	case missed:
		s.Reason = SkipMissed
	default:
		if !oneTime {
			busy, err := q.timerBusy(team, o.ID)
			if err != nil {
				return false, err
			}
			if busy {
				s.Reason = SkipOverlap
				break
			}
		}
		var err error
		if s.Error, err = start(o, f); err != nil || s.Error == "" {
			return err == nil, err
		}
		s.Reason = SkipRefused
	}
	return false, q.skip(o, s, func(tx *sql.Tx) error {
		if oneTime {
			_, err := tx.Exec(`UPDATE ons SET off = ?, off_why = ? WHERE id = ? AND due = ? AND off IS NULL`,
				nanos(q.now()), OnFired, o.ID, o.Due)
			return err
		}
		_, err := tx.Exec(`UPDATE ons SET due = ? WHERE id = ? AND due = ?`, nanos(next), o.ID, o.Due)
		return err
	})
}

// skip keeps on o's row that it skipped s, and marks it due for the record. moved
// moves the on past it, in the same write.
func (q *Queue) skip(o On, s Skip, moved func(*sql.Tx) error) error {
	s.Times, s.At = 1, q.now()
	again := o.Skipped != nil && o.Skipped.Reason == s.Reason && o.Skipped.Error == s.Error
	if again {
		s.Times += o.Skipped.Times
	}
	// Each time control was away is told: that is once a return, not once a
	// due time.
	mark := `skip_due`
	if !again || s.Reason == SkipMissed {
		mark = nextDue
	}
	b, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("queue: skip a firing: %w", err)
	}
	err = q.tx(func(tx *sql.Tx) error {
		// Only the due time it read: one moved since was dealt with.
		res, err := tx.Exec(`UPDATE ons SET skipped = ?, skip_due = `+mark+` WHERE id = ? AND COALESCE(due, 0) = ? AND off IS NULL`, string(b), o.ID, o.Due)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return err
		}
		return moved(tx)
	})
	if err != nil {
		return fmt.Errorf("queue: skip a firing: %w", err)
	}
	q.tell()
	return nil
}

// timerBusy says the turn timer on started last has not ended, or a turn goes on
// with it as its vendor could not be reached (retry.go).
func (q *Queue) timerBusy(team, on string) (bool, error) {
	var id string
	var open bool
	err := q.db.QueryRow(`SELECT j.id, j.ended IS NULL FROM on_fires f JOIN jobs j ON j.id = f.job
		WHERE f.on_id = ? ORDER BY f.created DESC, f.rowid DESC LIMIT 1`, on).Scan(&id, &open)
	if err == nil && !open {
		err = q.db.QueryRow(goesOnSQL, id, team, Failed, ReasonContinued).Scan(&id)
		open = err == nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("queue: read a timer's turn: %w", err)
	}
	return open, nil
}

// errNotFired: the timer was removed, or that due time is over. No turn is made.
var errNotFired = errors.New("queue: the timer is not due")

// fireTx records that f started job, a job or a run, and moves its timer's due
// time, or ends a one-time timer, in the write that makes it.
func (q *Queue) fireTx(tx *sql.Tx, f Firing, job string) error {
	var move string
	var args []any
	switch {
	case f.Turn != "":
		move, args = `UPDATE ons SET skipped = NULL WHERE id = ? AND off IS NULL`, []any{f.On}
	case f.next.IsZero():
		move, args = `UPDATE ons SET off = ?, off_why = ?, skipped = NULL WHERE id = ? AND due = ? AND off IS NULL`,
			[]any{nanos(q.now()), OnFired, f.On, nanos(f.Due)}
	default:
		move, args = `UPDATE ons SET due = ?, skipped = NULL WHERE id = ? AND due = ? AND off IS NULL`,
			[]any{nanos(f.next), f.On, nanos(f.Due)}
	}
	res, err := tx.Exec(move, args...)
	if err != nil {
		return fmt.Errorf("queue: move an on: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errNotFired
	}
	if _, err := tx.Exec(`INSERT INTO on_fires(on_id, key, job, created) VALUES(?,?,?,?)`, f.On, f.of(), job, nanos(q.now())); err != nil {
		return fmt.Errorf("queue: write on fire: %w", err)
	}
	return nil
}
