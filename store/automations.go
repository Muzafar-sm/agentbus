package store

// The events of automations and their runs. They are of no session and no turn
// (event.Automation), and each run's have ids fixed by the run and the step, so
// a run is read by its events' ids, a few point reads of events_id.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/staysup/agentbus/event"
)

// eventsByIDsSQL reads n events by their ids. It names its index: left to
// itself SQLite takes events_turn, and reads every event of no session.
func eventsByIDsSQL(n int) string {
	return `SELECT seq, data FROM events INDEXED BY events_id WHERE session = '' AND turn = ''
		AND json_extract(data, '$.id') IN (?` + strings.Repeat(",?", n-1) + `) ORDER BY seq`
}

// EventsByID are the events of no session and no turn with these ids, oldest
// first. An id the record does not hold is left out.
func (s *Store) EventsByID(ids ...string) ([]event.Event, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return s.wholeEvents(eventsByIDsSQL(len(ids)), args...)
}

// WholeEvents are up to limit events of kind, whole, with seq greater than
// after, oldest first.
func (s *Store) WholeEvents(kind event.Kind, after int64, limit int) ([]event.Event, error) {
	return s.wholeEvents(`SELECT seq, data FROM events WHERE kind = ? AND seq > ? ORDER BY seq LIMIT ?`, string(kind), after, limit)
}

func (s *Store) wholeEvents(query string, args ...any) ([]event.Event, error) {
	rows, err := s.r.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read events: %w", err)
	}
	defer rows.Close()
	var out []event.Event
	for rows.Next() {
		var seq int64
		var data []byte
		if err := rows.Scan(&seq, &data); err != nil {
			return nil, fmt.Errorf("store: read events: %w", err)
		}
		var e event.Event
		if err := json.Unmarshal(data, &e); err != nil {
			return nil, fmt.Errorf("store: read events: %w", err)
		}
		e.Seq = seq
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read events: %w", err)
	}
	return out, nil
}

// indexed says e changes what is left to do for a run (left_runs, runs_below).
func indexed(e event.Event) bool {
	return e.Automation != nil && (e.Kind == event.AutomationRunStarted || e.Kind == event.AutomationRunEnded || e.Kind == event.AutomationRunDelivered)
}

// hears says a session hears how the run of ends: that of the turn that called it,
// or that added the automation. A step that started one reads its end itself.
// hearsSQL is the same of an event's data.
func hears(of *event.Automation) bool { return of.Turn != "" && of.Trigger != "step" }

const hearsSQL = `(COALESCE(json_extract(data, '$.automation.turn'), '') != '' AND COALESCE(json_extract(data, '$.automation.trigger'), '') != 'step')`

// indexRun keeps left_runs and runs_below with e, in e's own write.
func indexRun(x execer, e event.Event) error {
	run := e.Automation.Run
	var err error
	switch e.Kind {
	case event.AutomationRunStarted:
		_, err = x.Exec(`INSERT INTO left_runs(seq, run, hears, ended) VALUES(?, ?, ?, 0) ON CONFLICT DO NOTHING`, e.Seq, run, hears(e.Automation))
		for _, above := range append([]string{e.Automation.ID}, e.Automation.Runs...) {
			if err == nil && above != "" {
				_, err = x.Exec(`INSERT INTO runs_below(above, seq) VALUES(?, ?) ON CONFLICT DO NOTHING`, above, e.Seq)
			}
		}
	case event.AutomationRunEnded:
		if _, err = x.Exec(endBelowSQL, run); err != nil {
			break
		}
		if _, err = x.Exec(`UPDATE left_runs SET ended = 1 WHERE run = ?`, run); err == nil {
			_, err = x.Exec(`DELETE FROM left_runs WHERE run = ? AND NOT hears`, run)
		}
	default:
		_, err = x.Exec(`DELETE FROM left_runs WHERE run = ?`, run)
	}
	if err != nil {
		return fmt.Errorf("store: index a run: %w", err)
	}
	return nil
}

// endBelowSQL takes an ended run out of runs_below.
const endBelowSQL = `DELETE FROM runs_below WHERE seq = (SELECT seq FROM left_runs WHERE run = ?)`

// indexRunsMark says left_runs and runs_below are made, and by which shape of
// the two: a record marked with another makes them again.
const indexRunsMark = "3"

// indexRunsSQL makes left_runs and runs_below of the events, and marks them made.
const indexRunsSQL = `DELETE FROM left_runs; DELETE FROM runs_below;
	INSERT INTO left_runs(seq, run, hears, ended)
		SELECT seq, run, hears, ended FROM (
			SELECT MIN(seq) AS seq, json_extract(data, '$.automation.run') AS run, ` + hearsSQL + ` AS hears,
				json_extract(data, '$.automation.run') IN (SELECT json_extract(data, '$.automation.run') FROM events WHERE kind = 'automation.run.ended') AS ended
			FROM events WHERE kind = 'automation.run.started' GROUP BY 2)
		WHERE (hears OR NOT ended) AND run NOT IN (SELECT json_extract(data, '$.automation.run') FROM events WHERE kind = 'automation.run.delivered');
	INSERT INTO runs_below(above, seq)
		SELECT json_extract(e.data, '$.automation.id'), l.seq FROM left_runs l JOIN events e ON e.seq = l.seq
			WHERE l.ended = 0 AND json_extract(e.data, '$.automation.id') IS NOT NULL
		UNION SELECT r.value, l.seq FROM left_runs l JOIN events e ON e.seq = l.seq, json_each(e.data, '$.automation.below_runs') r WHERE l.ended = 0;
	INSERT INTO meta(key, value) VALUES('left_runs', '` + indexRunsMark + `') ON CONFLICT(key) DO UPDATE SET value = excluded.value;`

const leftRunsSQL = `SELECT e.seq, e.data FROM left_runs l CROSS JOIN events e ON e.seq = l.seq WHERE l.ended = ? AND l.seq > ? ORDER BY l.seq LIMIT ?`

// OpenRuns are the automation.run.started events of the runs that have not
// ended, oldest first, however many have.
func (s *Store) OpenRuns() ([]event.Event, error) { return s.wholeEvents(leftRunsSQL, 0, 0, -1) }

const openRunsBelowSQL = `SELECT e.seq, e.data FROM runs_below b CROSS JOIN events e ON e.seq = b.seq WHERE b.above = ? ORDER BY b.seq`

// OpenRunsBelow are such events of the open runs below above, at any depth: a
// run, or an automation, which every run of it is below. It reads no other run.
func (s *Store) OpenRunsBelow(above string) ([]event.Event, error) {
	return s.wholeEvents(openRunsBelowSQL, above)
}

// RunsToDeliver are up to limit such events, with seq greater than after, of the
// runs that have ended and whose result has yet to be delivered.
func (s *Store) RunsToDeliver(after int64, limit int) ([]event.Event, error) {
	return s.wholeEvents(leftRunsSQL, 1, after, limit)
}

// Run is a run as the record holds it: its start, and its end once it has ended.
type Run struct {
	Start event.Event
	End   *event.Event
}

// runCols and runEnd read a run whose start is s, its end by its id, which the
// run's fixes (api: runEndedID).
const (
	runCols = `s.seq, s.data, e.seq, e.data`
	runEnd  = ` LEFT JOIN events e INDEXED BY events_id ON e.session = '' AND e.turn = '' AND json_extract(e.data, '$.id') = 'evt_az_' || json_extract(s.data, '$.automation.run')`
)

// lastRunsSQL reads the last run of each automation of a JSON list of names.
const lastRunsSQL = `SELECT ` + runCols + ` FROM json_each(?) names CROSS JOIN events s ON s.seq = (
		SELECT MAX(seq) FROM events INDEXED BY events_automation_run WHERE kind = 'automation.run.started' AND json_extract(data, '$.automation.name') = names.value)` + runEnd

// runPageSQL reads runs newest first, before a seq (0: from the newest): every
// automation's, or with one's name, its own.
func runPageSQL(one bool) string {
	from := `events s INDEXED BY events_kind`
	if one {
		from = `events s INDEXED BY events_automation_run`
	}
	q := `SELECT ` + runCols + ` FROM ` + from + runEnd + ` WHERE s.kind = 'automation.run.started' AND s.seq < ?`
	if one {
		q += ` AND json_extract(s.data, '$.automation.name') = ?`
	}
	return q + ` ORDER BY s.seq DESC`
}

// LastRuns are the last runs of the automations of these names, by name, in one
// read. One that never ran is left out.
func (s *Store) LastRuns(names []string) (map[string]Run, error) {
	out := map[string]Run{}
	if len(names) == 0 {
		return out, nil
	}
	list, err := json.Marshal(names)
	if err != nil {
		return nil, fmt.Errorf("store: read runs: %w", err)
	}
	err = s.eachRun(lastRunsSQL, []any{string(list)}, func(r Run) bool {
		out[r.Start.Automation.Name] = r
		return true
	})
	return out, err
}

// RunPage is up to limit runs newest first, before a seq (0: from the newest), of
// the automation of this name, or, for "", of each whose name keep holds; more says
// there are older ones. It is one read, which goes on past those not kept.
func (s *Store) RunPage(name string, before int64, limit int, keep func(name string) bool) (runs []Run, more bool, err error) {
	if before == 0 {
		before = 1<<63 - 1
	}
	args := []any{before}
	if name != "" {
		args = append(args, name)
	}
	err = s.eachRun(runPageSQL(name != ""), args, func(r Run) bool {
		if !keep(r.Start.Automation.Name) {
			return true
		}
		if more = len(runs) == limit; !more {
			runs = append(runs, r)
		}
		return !more
	})
	return runs, more, err
}

// eachRun calls do with each run query reads, until it says no.
func (s *Store) eachRun(query string, args []any, do func(Run) bool) error {
	rows, err := s.r.Query(query, args...)
	if err != nil {
		return fmt.Errorf("store: read runs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var r Run
		var at sql.NullInt64
		var start, end []byte
		if err := rows.Scan(&r.Start.Seq, &start, &at, &end); err != nil {
			return fmt.Errorf("store: read runs: %w", err)
		}
		if at.Valid {
			r.End = &event.Event{}
			err = json.Unmarshal(end, r.End)
			r.End.Seq = at.Int64
		}
		seq := r.Start.Seq
		if err == nil {
			err = json.Unmarshal(start, &r.Start)
		}
		if err != nil {
			return fmt.Errorf("store: read runs: %w", err)
		}
		if r.Start.Seq = seq; !do(r) {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: read runs: %w", err)
	}
	return nil
}

// runTitlesSQL reads, for a JSON list of runs, the title in the file each started
// with: its start and its automation's add, by their ids (api: runStartedID,
// automationAddedID).
const runTitlesSQL = `SELECT runs.value, COALESCE(json_extract(a.data, '$.automation.package_file.title'), '') FROM json_each(?) runs
	CROSS JOIN events s INDEXED BY events_id ON s.session = '' AND s.turn = '' AND json_extract(s.data, '$.id') = 'evt_ar_' || runs.value
	CROSS JOIN events a INDEXED BY events_id ON a.session = '' AND a.turn = '' AND json_extract(a.data, '$.id') = 'evt_aa_' || json_extract(s.data, '$.automation.id')`

// RunTitles are the titles of the automations of runs, by run, in one read.
func (s *Store) RunTitles(runs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(runs) == 0 {
		return out, nil
	}
	list, err := json.Marshal(runs)
	if err != nil {
		return nil, fmt.Errorf("store: read titles: %w", err)
	}
	rows, err := s.r.Query(runTitlesSQL, string(list))
	if err != nil {
		return nil, fmt.Errorf("store: read titles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var run, title string
		if err := rows.Scan(&run, &title); err != nil {
			return nil, fmt.Errorf("store: read titles: %w", err)
		}
		out[run] = title
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read titles: %w", err)
	}
	return out, nil
}
