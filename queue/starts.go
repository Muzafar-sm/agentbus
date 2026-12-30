package queue

// What starts an automation by itself (its file's on.schedule and on.event): ons
// whose action is that automation (Action.Automation). A schedule is a timer
// (timer.go), with its cron, its zones, its missed rule and its record. An event
// is an on over the record's turn.ended (watchon.go), read once for every on
// there. Both fire here.
//
// They are made with the automation, in the write that records it
// (AddAutomation), and go with it (Stop). They ask with the key that
// added it, and end with that one (endKeyOnsTx).
//
// One write fires one: the queue's, which keeps the firing in on_fires and moves
// a due time, with the start of the run written to control's record last, inside
// it (FireRun). The start carries the key of the firing (Firing.Key), which is
// made of the on and the due time, or the turn. So when control stops between
// the record's write and the queue's, the firing is found by its key as it is
// read again, before anything decides that it was missed or overlaps, and is
// kept, and no second run starts.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// RunHooks is what the queue asks control for an on whose action is an
// automation: the runs are the record's.
type RunHooks struct {
	// Start starts the run of firing f of on (FireRun), or says why not:
	// SkipCircle or SkipRefused, with why in words. An error is a fault, tried
	// again.
	Start func(on On, f Firing) (reason, why string, err error)
	// Fired is the run a firing's key started, "" for none, and whether it has
	// ended.
	Fired func(key string) (run string, ended bool, err error)
	// Watches says the ended turn j is one on's filter names, and one the key it
	// asks with may watch.
	Watches func(on On, j Job) (bool, error)
}

// StartRunsWith sets them. Set it before the queue is used; without it an on
// whose action is an automation never fires.
func (q *Queue) StartRunsWith(h RunHooks) { q.runs = h }

// CheckSchedule says why a timer made at now cannot keep a schedule, a
// *ScheduleError, or nil.
func CheckSchedule(every, cron, zone string, now time.Time) error {
	_, err := Timer{Every: every, Cron: cron, Timezone: zone}.next(now, now)
	return err
}

// NewAutomation is an automation to add.
type NewAutomation struct {
	ID, Name string
	// Maker is who adds it, as its ons name them. Key is the key it belongs to,
	// which that one acts with.
	Maker Maker
	Key   string
	// Timer is its schedule and Event its event's filter; either may be nil.
	Timer *Timer
	Event *OnFilter
	// From is the record's seq its event is read after.
	From int64
}

// AddAutomation makes the ons of n, and has record write the automation last in
// the same write: all of it is there, or nothing.
func (q *Queue) AddAutomation(team string, n NewAutomation, record func() error) error {
	now := q.now()
	err := q.tx(func(tx *sql.Tx) error {
		below, err := q.runsFor(tx, team, n.Maker.cause().and(Cause{Turns: []string{n.Key}}))
		if err != nil {
			return err
		}
		columns := func(values ...any) (out []any, err error) {
			for _, v := range values {
				b, err := json.Marshal(v)
				if err != nil {
					return nil, fmt.Errorf("queue: register on: %w", err)
				}
				out = append(out, string(b))
			}
			return out, nil
		}
		act := Action{Automation: n.ID, Name: n.Name, Key: n.Key}
		if t := n.Timer; t != nil {
			due, err := t.next(now, now)
			if err != nil {
				return err
			}
			c, err := columns(n.Maker, act, t)
			if err != nil {
				return err
			}
			id := NewID("on_")
			if _, err := makeWork(tx, id, below, `INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, action, timer, due) VALUES(?,?,?,'','',?,'',?,?,?,?)`,
				id, team, OnTimer, c[0], nanos(now), c[1], c[2], nanos(due)); err != nil {
				return fmt.Errorf("queue: register on: %w", err)
			}
		}
		if n.Event != nil {
			c, err := columns(n.Maker, act, n.Event)
			if err != nil {
				return err
			}
			id := NewID("on_")
			if _, err := makeWork(tx, id, below, `INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, action, cursor, filter) VALUES(?,?,?,'','',?,'',?,?,?,?)`,
				id, team, OnTurnCompleted, c[0], nanos(now), c[1], n.From, c[2]); err != nil {
				return fmt.Errorf("queue: register on: %w", err)
			}
			if err := startReading(tx, team, OnTurnCompleted, id, n.From); err != nil {
				return err
			}
		}
		return record()
	})
	if err == nil {
		q.tell()
	}
	return err
}

// AutomationOn is an on that starts an automation, live or not: Off is when it
// ended, zero while it lives, and Why why, as the record's on.removed says.
type AutomationOn struct {
	On
	Off time.Time
	Why string
}

const automationOnsSQL = `SELECT ` + onCols + `, COALESCE(off, 0), COALESCE(off_why, '') FROM ons
	WHERE team = ? AND action IS NOT NULL AND json_extract(action, '$.automation') IN (SELECT value FROM json_each(?)) ORDER BY created, id`

// AutomationOns are the ons made with the automations of ids, by automation, in one
// read: its schedule's and its event's, those that ended too.
func (q *Queue) AutomationOns(team string, ids []string) (map[string][]AutomationOn, error) {
	out := map[string][]AutomationOn{}
	if len(ids) == 0 {
		return out, nil
	}
	list, _ := json.Marshal(ids)
	rows, err := q.rd.Query(automationOnsSQL, team, string(list))
	if err != nil {
		return nil, fmt.Errorf("queue: read an automation's ons: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var x AutomationOn
		var off int64
		if x.On, err = scanOn(rows, &off, &x.Why); err != nil {
			return nil, fmt.Errorf("queue: read an automation's ons: %w", err)
		}
		if off != 0 {
			x.Off = time.Unix(0, off).UTC()
		}
		out[x.Action.Automation] = append(out[x.Action.Automation], x)
	}
	return out, rows.Err()
}

// OnKey is the id of the key that on id asks with, a timer's or an automation's,
// one that ended too; "" for none.
func (q *Queue) OnKey(team, id string) (key string, err error) {
	err = q.rd.QueryRow(`SELECT COALESCE(json_extract(action, '$.key'), json_extract(timer, '$.key'), '') FROM ons WHERE id = ? AND team = ?`, id, team).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return key, err
}

// FireRun keeps that firing f started run, and has record write the run's start
// last in the same write. Whether it may still start is record's to ask, of all the
// keys the run belongs to (RunsFor): its error keeps nothing.
func (q *Queue) FireRun(f Firing, run string, record func() error) error {
	return q.tx(func(tx *sql.Tx) error {
		if err := q.fireTx(tx, f, run); err != nil {
			return err
		}
		return record()
	})
}

// fireAutomation is what firing f of on o comes to: a run started, or, with a
// reason, a skip. Of a due time missed says it is over.
func (q *Queue) fireAutomation(team string, o On, f Firing, missed bool) (s Skip, err error) {
	s = Skip{Due: f.Due, Turn: f.Turn}
	run, _, err := q.runs.Fired(f.Key())
	if err != nil {
		return s, err
	}
	if run != "" { // control stopped before the queue kept it
		return s, q.tx(func(tx *sql.Tx) error { return q.fireTx(tx, f, run) })
	}
	if missed {
		s.Reason = SkipMissed
		return s, nil
	}
	var last string
	err = q.db.QueryRow(`SELECT key FROM on_fires WHERE on_id = ? AND job != '' ORDER BY created DESC, rowid DESC LIMIT 1`, o.ID).Scan(&last)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s, fmt.Errorf("queue: read on fires: %w", err)
	}
	if last != "" {
		run, ended, err := q.runs.Fired(fireKey(o.ID, last))
		if err != nil {
			return s, err
		}
		if run != "" && !ended {
			s.Reason = SkipOverlap
			return s, nil
		}
	}
	s.Reason, s.Error, err = q.runs.Start(o, f)
	return s, err
}

// fireEvent fires on o for turn j, which has ended, once. started says a run
// started; wait that the record has yet to hold o's last skip, so the turn is
// read again.
func (q *Queue) fireEvent(team, id string, j Job) (started, wait bool, err error) {
	o, err := q.GetOn(team, id)
	if err != nil || q.runs.Start == nil {
		return false, false, err
	}
	// A turn that another goes on with has not ended for it: that one's end is
	// (retry.go). One that had ended when the on was made is not its own.
	if j.Reason == ReasonContinued {
		return false, false, nil
	}
	if j.Ended == nil || nanos(*j.Ended) < o.Created {
		return false, false, nil
	}
	if ok, err := q.runs.Watches(o, j); err != nil || !ok {
		return false, false, err
	}
	if err := q.db.QueryRow(`SELECT COALESCE(skip_due, 0) > 0 FROM ons WHERE id = ?`, id).Scan(&wait); err != nil || wait {
		return false, wait, err
	}
	s, err := q.fireAutomation(team, o, Firing{On: id, Turn: j.Turn}, false)
	if err != nil || s.Reason == "" {
		return err == nil, false, err
	}
	return false, false, q.skip(o, s, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO on_fires(on_id, key, job, error, created) VALUES(?,?,'',?,?) ON CONFLICT DO NOTHING`, id, j.Turn, s.Reason, nanos(q.now()))
		return err
	})
}

// belowSQL is key ?1 of team ?2 and every key made below it.
const belowSQL = `WITH RECURSIVE below(id) AS (
		SELECT ?1 UNION SELECT k.id FROM below b CROSS JOIN api_keys k ON k.team = ?2 AND k.made_by = b.id) `

// endKeyOnsTx ends the ons that belong to key, or to a key made below it, in the write
// that revokes key: those that ask with it, timers and those whose action is an
// automation, and those below a run of it (carries.go). It reads the live ons and what
// each carries, so a key with a long history ends as fast as a new one.
func endKeyOnsTx(tx *sql.Tx, team, key string, now time.Time) error {
	if _, err := tx.Exec(endKeyOnsSQL, key, team, nanos(now), OnKeyEnded); err != nil {
		return fmt.Errorf("queue: end a key's ons: %w", err)
	}
	return nil
}

const endKeyOnsSQL = belowSQL + `UPDATE ons INDEXED BY ons_into SET off = ?3, off_why = ?4 WHERE team = ?2 AND off IS NULL
			AND ((due IS NOT NULL OR action IS NOT NULL) AND COALESCE(json_extract(action, '$.key'), json_extract(timer, '$.key')) IN (SELECT id FROM below)
				OR EXISTS (SELECT 1 FROM carries c WHERE c.id = ons.id AND c.kind = 'key' AND +c.name IN (SELECT id FROM below)))`
