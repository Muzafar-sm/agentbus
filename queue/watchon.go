package queue

// An on over a session: "when a turn of session S completes, deliver its reply
// to session T". It is the public on (POST /api/v0/ons, 0.6.8): an event kind
// on the record and a filter, never one turn. Opening a session with a turn's
// token registers one for the opener (api/on.go, reportBackOn), which is how
// ask_agent and run_command hear back.
//
// When it delivers is its report (his call, 0.6.11: asked work reports back
// once, when done). OnReportDone, the default: a turn of S that ends is held, not
// delivered, while S still has work of its own in flight (waits); the held
// turn, always S's latest, is delivered once nothing is. So a builder that asks
// a review, reads it, runs a command, reads that, and finishes wakes its asker
// once, with its last turn's result, and a turn that fails or is stopped with
// nothing in flight still reports. OnReportEvery delivers each turn as it ends,
// as every on did before 0.6.11. An asker that wants neither opens the session
// with report none (no on) and reads the record, or registers its own.
//
// The check is level-triggered: each tick re-reads, for every done on holding
// a turn, whether its session waits on anything, from control's tables only.
// Whatever ends that work (a result delivered and read, a delivery refused, a
// command lost), the next tick sees nothing in flight and delivers, so no
// edge can be missed. In flight for a session S is:
//
//   - a turn of S that has not ended, or has ended and an on over S has not
//     read it yet (a delivered result not yet handled is one such turn);
//   - an on over one turn or command that delivers into S and has not fired;
//   - an on over another session X that delivers into S (S's ask, review or
//     command) and holds a result, has not read a turn of X, or whose X is
//     itself in flight, recursively.
//
// A turn is read when the on has an on_fires row for it: delivered, refused,
// held, or no result (noResult). The turns that had ended when the on was made get a row marked
// beforeOn as it is made (RegisterWatchOn, markBefore), in the same write, so
// no time comparison decides which turns are the on's. Their turn.ended may
// sit before the on's cursor or after it (control writes turn.ended after the
// job ends, jobs/ended.go); either way the on never sends them. A turn that
// ends later has its turn.ended after the cursor, so the on will read it.
//
// An on made before 0.6.11 has no report (NULL; this build always writes one)
// and none of those marks. It keeps the behaviour it was made with: it
// reports every turn (storedReport). Such ons are the open asks of sessions
// that ran across the upgrade, so the cost is a few extra wake-ups, once, and
// no wake-up can be lost. (A migration that marked them was tried and, in two
// review rounds, could not tell their turns apart without times.)
//
// What a done on sends is the session's turn that ended last among those it
// read itself (lastRead), and it sends it only from the write that makes the
// delivery, which re-checks the whole condition above (releaseHeld).
//
// Prior art (_references/). Temporal's child workflow reports to its parent
// once, when it closes (RecordChildExecutionCompleted); its activities, timers
// and signals in between never wake the parent. Kubernetes' Job controller is
// level-based: each sync recounts the Job's pods from the current state and
// sets Complete once none is active (pkg/controller/job, syncJob), so a missed
// pod event delays the condition rather than losing it. This takes Temporal's
// once-on-close and Kubernetes' recount-each-sync.
//
// The record is read once a tick for all ons over a session, from the team's
// shared position (watch_cursors), and each turn.ended goes to the ons that
// watch its turn's session, found by index (#219). An on's own cursor is the
// record seq it starts reading after, moved past each turn.ended it reads. A
// fire is kept in on_fires keyed by the turn, and the delivered turn's key is
// the on and the turn (ResultKey), so a second tick or a restart delivers
// nothing twice. It starts reading at the record's end when it is made, so it
// fires only on turns that end after it: an on never starts work by itself.
//
// It repeats, so it must not deliver in a circle: an on whose delivery would
// reach its own watched session again through live ons over sessions is
// refused (ErrCycle). Registering an on costs nothing; each turn it delivers
// is a turn its maker asked for, at the maker's depth
// (deliverResult), and has the time limit an ask has.
//
// Prior art (_references/). Temporal pushes: a signal names the workflow it
// goes to, and a caller hears a run end through completion callbacks set when
// the run starts (frontend/workflow_handler.go, CompletionCallbacks), a
// per-run shape that the "no shortcuts" rule leaves to apps here. Buildkite's
// agent hooks (pre-command, post-command, pre-exit; internal/job/executor.go)
// are standing scripts per phase of every job, configured once, never per job.
// NATS JetStream's consumer is this on's shape: filter subjects plus a durable
// position in the stream (server/consumer.go, FilterSubjects).

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// When an on over a session delivers (On.Report).
const (
	// OnReportDone delivers the session's latest ended turn once the session
	// has nothing in flight: one result per piece of asked work. The default.
	OnReportDone = "done"
	// OnReportEvery delivers each of the session's turns as it ends.
	OnReportEvery = "every"
)

// reportOf is the report a caller sends: OnReportDone unless it is
// OnReportEvery.
func reportOf(r string) string {
	if r == OnReportEvery {
		return OnReportEvery
	}
	return OnReportDone
}

// storedReport is the report of an on as stored: "" for an on made before
// 0.6.11, which reports every turn, as all ons did then.
func storedReport(r string) string {
	if r == "" {
		return OnReportEvery
	}
	return reportOf(r)
}

// ErrOtherReport: a live on over the session to the same target already
// delivers with another report.
var ErrOtherReport = errors.New("queue: a live on over the session reports otherwise")

// OnFilter is what an on over a session matches: the session whose turns it
// watches.
//
// Agent and Automation are those of an on that starts an automation (starts.go):
// the name of the agent whose turns it watches, and the automation whose steps'
// turns. Session is then "" when neither names one.
type OnFilter struct {
	Session    string `json:"session,omitempty"`
	Agent      string `json:"agent,omitempty"`
	Automation string `json:"automation,omitempty"`
}

// WatchEvents are the events an on over a session may name. turn.completed
// reads the record's turn.ended, which control writes once for every ended
// turn job, however it ended.
var WatchEvents = []string{OnTurnCompleted}

// recordKindOf is the record kind an on's event reads.
func recordKindOf(event string) string {
	if event == OnTurnCompleted {
		return "turn.ended"
	}
	return ""
}

// ErrCycle: an on over a session would deliver in a circle, back into the
// session it watches.
var ErrCycle = errors.New("queue: an on would deliver in a circle")

// RegisterWatchOn stores an on over session filter.Session that delivers the
// replies of its turns that end from now on to session to, as report says
// (OnReportDone or OnReportEvery; "" is OnReportDone), run on maker's agent. from is the record
// seq it starts reading after: the record's end now.
//
// key makes it once, as POST /api/v0/turns: a key already used returns its on
// (removed or not) when the fields match, else ErrKeyConflict. A live on of
// the same event, filter and target is returned rather than a second one, so
// a session's results are delivered once, and a key sent then is bound to it;
// one that reports otherwise is ErrOtherReport. An on whose delivery would come back
// round to the watched session, itself included, is ErrCycle.
func (q *Queue) RegisterWatchOn(team, event string, filter OnFilter, to, report, key string, maker Maker, from int64) (On, error) {
	q.watchMu.Lock()
	defer q.watchMu.Unlock()
	w := WatchOnRequest{Event: event, Filter: filter, To: to, Report: report, Key: key, Maker: maker, From: from}
	var o On
	err := q.tx(func(tx *sql.Tx) error {
		var err error
		o, err = q.registerWatchOnTx(tx, team, w)
		return err
	})
	if errors.Is(err, errFound) {
		return q.GetOn(team, o.ID)
	}
	if err != nil {
		return On{}, err
	}
	q.tell()
	return o, nil
}

// WatchOnRequest is one on over a session, as RegisterWatchOn takes it.
type WatchOnRequest struct {
	Event  string
	Filter OnFilter
	To     string
	Report string
	Key    string
	Maker  Maker
	From   int64
}

// registerWatchOnTx is RegisterWatchOn's write, in tx; the caller holds
// watchMu. A live on it binds the key to answers committed{errFound}: the
// write is kept, and the on is o.ID.
func (q *Queue) registerWatchOnTx(tx *sql.Tx, team string, w WatchOnRequest) (On, error) {
	event, filter, to, report, key, maker, from := w.Event, w.Filter, w.To, w.Report, w.Key, w.Maker, w.From
	if recordKindOf(event) == "" {
		return On{}, fmt.Errorf("%w: %q", ErrUnknownEvent, event)
	}
	if filter.Session == "" || to == "" || (report != "" && report != OnReportDone && report != OnReportEvery) {
		return On{}, ErrBadState
	}
	report = reportOf(report)
	mk, err := json.Marshal(maker)
	if err != nil {
		return On{}, fmt.Errorf("queue: register on: %w", err)
	}
	fl, err := json.Marshal(filter)
	if err != nil {
		return On{}, fmt.Errorf("queue: register on: %w", err)
	}
	o := On{ID: NewID("on_"), Team: team, Event: event, Session: to, Maker: maker, Created: nanos(q.now()), Filter: filter, Report: report}
	same := func(e On) bool {
		return e.Event == event && e.Subject == "" && e.Filter == filter && e.Session == to && e.Report == report
	}
	err = func() error {
		if err := live(tx, team, []string{maker.Key, maker.Turn}); err != nil {
			return err
		}
		if key != "" {
			existing, err := onByKey(tx, team, key)
			switch {
			case err == nil:
				if !same(existing) {
					return ErrKeyConflict
				}
				o = existing
				return nil
			case !errors.Is(err, ErrNotFound):
				return err
			}
		}
		below, err := q.runsFor(tx, team, maker.cause())
		if err != nil {
			return err
		}
		var id, rep string
		switch err := tx.QueryRow(`SELECT id, COALESCE(report, '') FROM ons WHERE team = ? AND event = ? AND subject = '' AND session = ? AND filter = ? AND off IS NULL
			AND `+carriesBut(carryVia, "ons.id")+` = ? ORDER BY created, id LIMIT 1`, team, event, to, string(fl), below.but(carryVia)).Scan(&id, &rep); {
		case err == nil && storedReport(rep) != report:
			return ErrOtherReport
		case err == nil:
			// One live on per watched session, target, runs and keys: a second would
			// deliver every result twice. One of a run or a key is not handed to who
			// does not belong to it: it would end with that. A key sent with it is bound to the
			// on it returns (Codex review t_58b5f94f2ace24d3, P2), so a reuse
			// with other fields is a conflict and a retry after a removal
			// returns this on rather than make another.
			if key != "" {
				if _, err := tx.Exec(`INSERT INTO on_keys(team, key, on_id) VALUES(?,?,?)`, team, key, id); err != nil {
					return fmt.Errorf("queue: bind on key: %w", err)
				}
			}
			o.ID = id
			return committed{errFound} // keep the bound key
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("queue: register on: %w", err)
		}
		if circle, err := reaches(tx, team, to, filter.Session); err != nil {
			return err
		} else if circle {
			return ErrCycle
		}
		if _, err := makeWork(tx, o.ID, below, `INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, cursor, filter, report) VALUES(?,?,?,'',?,?,?,?,?,?,?)`,
			o.ID, team, event, to, string(mk), key, o.Created, from, string(fl), report); err != nil {
			return fmt.Errorf("queue: register on: %w", err)
		}
		// The watched session's turns that have already ended are not this
		// on's to read: control writes a turn's turn.ended after its job ends,
		// so each may already sit before from. Marked read now, in the same
		// write, so none can count as unread for ever (unread).
		if err := markBefore(tx, team, o.ID, filter.Session); err != nil {
			return err
		}
		return startReading(tx, team, event, o.ID, from)
	}()
	return o, err
}

// startReading has the team's shared position ready for on id of event, made in
// tx, which reads what comes after from.
func startReading(tx *sql.Tx, team, event, id string, from int64) error {
	// The first on over a session starts the team's shared position
	// (FireWatchOns) here. A later one finds it set: its events before
	// that position ended before it was made (marked above), and those
	// after from it reads. When this is the only live on of its event,
	// the position moves up to from: the tick read nothing while no on
	// was live (readWatched), and nothing before from is this on's.
	if _, err := tx.Exec(`INSERT INTO watch_cursors(team, kind, seq) VALUES(?1,?2,?3)
			ON CONFLICT(team, kind) DO UPDATE SET seq = excluded.seq
			WHERE watch_cursors.seq < excluded.seq AND NOT EXISTS (SELECT 1 FROM ons WHERE team = ?1 AND event = ?4 AND id != ?5 AND off IS NULL AND subject = '' AND filter IS NOT NULL)`,
		team, recordKindOf(event), from, event, id); err != nil {
		return fmt.Errorf("queue: start the record position: %w", err)
	}
	return nil
}

// RefusedReporter records that on did not deliver work's result to session,
// and why. Control writes it to the record (delivery.refused).
type RefusedReporter func(on, session string, work Job, why string)

// ReportRefusedWith sets how the queue records a delivery it refused. Set it
// before the queue is used; without it a refusal is kept in on_fires only.
func (q *Queue) ReportRefusedWith(r RefusedReporter) { q.refused = r }

// reportRefused records why on did not deliver work's result, when set.
func (q *Queue) reportRefused(on, session string, work Job, why string) {
	if why != "" && q.refused != nil {
		q.refused(on, session, work, why)
	}
}

// errFound ends RegisterWatchOn's transaction when a live on already does
// what was asked.
var errFound = errors.New("queue: on found")

// reaches says whether deliveries into session from reach session target
// through live ons over sessions: from itself, or a session an on watching
// from delivers to, and so on.
func reaches(tx *sql.Tx, team, from, target string) (bool, error) {
	seen := map[string]bool{from: true}
	next := []string{from}
	for len(next) > 0 {
		s := next[0]
		next = next[1:]
		if s == target {
			return true, nil
		}
		rows, err := tx.Query(`SELECT session FROM ons WHERE team = ? AND subject = '' AND off IS NULL AND `+watchedSession+` = ?`, team, s)
		if err != nil {
			return false, fmt.Errorf("queue: read ons: %w", err)
		}
		for rows.Next() {
			var to string
			if err := rows.Scan(&to); err != nil {
				rows.Close()
				return false, fmt.Errorf("queue: read ons: %w", err)
			}
			if !seen[to] {
				seen[to] = true
				next = append(next, to)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return false, fmt.Errorf("queue: read ons: %w", err)
		}
	}
	return false, nil
}

// FireWatchOns is the control loop's check for ons over a session. It reads
// the record's turn.ended events once, past the team's shared position
// (watch_cursors), and hands each to the live ons that watch its turn's
// session, found by index (ons_watched); then it moves the position. An every
// on delivers each turn of its watched session it reads, as FireOns does for
// an on over one turn. A done on holds the turn instead. Then each done on
// that holds a turn (ons_held), and only those, delivers it once its session
// has nothing in flight (waits). It says how many turns it queued. to, name
// and agent are FireOns'. A full queue stops the read of the record with no
// error and leaves its position, and the release of each held turn it meets
// leaves that turn held, to try again later; the check still goes on to the
// held turns, so a backlog of one on never holds back another's release.
// With no live on, the tick reads no record at all.
//
// So a tick costs one record read, plus work per event read and per on that
// holds a result: an on that has reported and holds nothing is not read again
// until a turn of its session ends (#219: 429 standing ons cost an idle
// control 4.6% CPU, each read once a tick). A settled on still hears its
// session's later work, since that work ends in a turn.ended the index leads
// to. This is an informer's shape: one watch of the stream, events routed
// through an index by key (Kubernetes' shared informer and its indexers,
// client-go tools/cache), rather than one list per watcher.
//
// Every write keeps what made a fire once: an on reads a turn once (on_fires),
// and its delivery is keyed (ResultKey). The position moves only past events
// handled, so a restart reads at most a page again and sends nothing twice.
func (q *Queue) FireWatchOns(team string, read RecordReader, to func(session string) (DeliverTo, bool, error), name func(id string) string, agent AgentOf) (int, error) {
	q.watchMu.Lock()
	defer q.watchMu.Unlock()
	if read == nil {
		return 0, nil
	}
	n := 0
	for _, event := range WatchEvents {
		kind := recordKindOf(event)
		// A full queue stops this event's read where it is (its position
		// stays) but not the tick: a done on below may still release its
		// held turn, as a slot can free meanwhile (#219 follow-up, CodeRabbit
		// on df0c86e: one event's backlog held back every release).
		m, _, err := q.readWatched(team, event, kind, read, to, name, agent)
		n += m
		if err != nil {
			return n, err
		}
	}
	held, err := q.watchOns(`held IS NOT NULL AND off IS NULL AND subject = '' AND filter IS NOT NULL`, `team = ?`, team)
	if err != nil {
		return n, err
	}
	for _, o := range held {
		if o.report != OnReportDone {
			continue
		}
		q.seen(o.id)
		did, full, err := q.releaseHeld(team, o, to, name, agent)
		if err != nil {
			return n, err
		}
		if full {
			continue // the queue is full: the turn stays held, try again later
		}
		if did {
			n++
		}
	}
	return n, nil
}

// readWatched reads one page of the record's events of kind past team's
// shared position and hands each to the live ons of event that watch its
// turn's session. stop says the queue was full: the position stays at the
// last event handled.
func (q *Queue) readWatched(team, event, kind string, read RecordReader, to func(session string) (DeliverTo, bool, error), name func(id string) string, agent AgentOf) (n int, stop bool, err error) {
	var pos int64
	switch err := q.db.QueryRow(`SELECT seq FROM watch_cursors WHERE team = ? AND kind = ?`, team, kind).Scan(&pos); {
	case errors.Is(err, sql.ErrNoRows):
		return 0, false, nil // no on over a session was ever made: nothing to read
	case err != nil:
		return 0, false, fmt.Errorf("queue: read the record position: %w", err)
	}
	// With no live on of event the record is not read: no event in it is
	// any on's to hear (#219 follow-up). The position stays; the next on
	// made moves it up to its own start (RegisterWatchOn), so the events
	// skipped meanwhile are never read.
	var live bool
	if err := q.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ons WHERE team = ? AND event = ? AND off IS NULL AND subject = '' AND filter IS NOT NULL)`, team, event).Scan(&live); err != nil {
		return 0, false, fmt.Errorf("queue: list ons: %w", err)
	} else if !live {
		return 0, false, nil
	}
	evs, err := read(kind, pos, recordPage)
	if err != nil {
		return 0, false, err
	}
	upto := pos
	defer func() {
		if upto == pos {
			return
		}
		if _, werr := q.db.Exec(`UPDATE watch_cursors SET seq = ? WHERE team = ? AND kind = ? AND seq < ?`, upto, team, kind, upto); werr != nil && err == nil {
			err = fmt.Errorf("queue: move the record position: %w", werr)
		}
	}()
	for _, e := range evs {
		var session, jobKind string
		switch err := q.db.QueryRow(`SELECT session, kind FROM jobs WHERE turn = ? AND team = ? AND kind != ?`, e.Turn, team, KindExec).Scan(&session, &jobKind); {
		case errors.Is(err, sql.ErrNoRows):
			// A turn this queue never ran: no on of it to read.
		case err != nil:
			return n, false, fmt.Errorf("queue: read job: %w", err)
		case jobKind == KindTurn:
			m, full, err := q.handWatched(team, event, session, e, to, name, agent)
			n += m
			if err != nil || full {
				return n, full, err
			}
		}
		upto = e.Seq
	}
	return n, false, nil
}

// handWatched hands record event e, the end of a turn of session, to each
// live on of event over session, or over any, that has not read it.
func (q *Queue) handWatched(team, event, session string, e RecordEvent, to func(session string) (DeliverTo, bool, error), name func(id string) string, agent AgentOf) (n int, full bool, err error) {
	ons, err := q.watchOns(`subject = '' AND off IS NULL AND filter IS NOT NULL`, `team = ? AND (`+watchedSession+` = ? OR `+watchedSession+` IS NULL) AND event = ?`, team, session, event)
	if err != nil || len(ons) == 0 {
		return 0, false, err
	}
	j, err := q.JobByTurn(team, e.Turn)
	if err != nil {
		return 0, false, err
	}
	// The one place that decides whether an ended turn is a result, for every
	// kind of on: a continue dropped for a later turn (retry.go) never ran, so
	// it is read and is no one's result. Its row says so (noResult), and
	// whatever picks a result reads that.
	dropped := j.Reason == ReasonSuperseded
	for _, o := range ons {
		// An on starts reading after its own cursor: an event at or before it
		// is not its own (made before it, or read before the shared position).
		if e.Seq <= o.cursor {
			continue
		}
		q.seen(o.id)
		// A removal since the ons were read wins, as in FireOns.
		if off, err := q.onOff(o.id); err != nil {
			return n, false, err
		} else if off {
			continue
		}
		// A turn this on has read already, such as one that had ended when
		// the on was made (its row is written then), is not read again, even
		// when its turn.ended is written after that, or read twice across a
		// restart.
		if read, err := q.onRead(o.id, e.Turn); err != nil {
			return n, false, err
		} else if read {
			continue
		}
		if o.automation && !dropped {
			started, wait, err := q.fireEvent(team, o.id, j)
			if err != nil || wait {
				return n, wait, err // read again at the next tick
			}
			if started {
				n++
			}
			continue
		}
		did, why, held := "", "", ""
		if dropped {
			why = noResult
		} else if o.report == OnReportDone {
			held = j.Turn
		} else {
			var err error
			did, why, err = q.deliverResult(team, o.id, o.session, o.maker, j, to, name, agent, nil)
			if errors.Is(err, ErrFull) {
				return n, true, nil // the queue is full: the position stays, try again later
			}
			if err != nil {
				return n, false, err
			}
			if why == "" {
				n++
			}
			q.reportRefused(o.id, o.session, j, why)
		}
		if err := q.tx(func(tx *sql.Tx) error {
			// A held turn is read too: its row says so, with no job yet.
			if _, err := tx.Exec(`INSERT INTO on_fires(on_id, key, job, error, created) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING`,
				o.id, e.Turn, did, why, nanos(q.now())); err != nil {
				return fmt.Errorf("queue: write on fire: %w", err)
			}
			if held != "" {
				if _, err := tx.Exec(`UPDATE ons SET held = ? WHERE id = ?`, held, o.id); err != nil {
					return fmt.Errorf("queue: hold a result: %w", err)
				}
			}
			if _, err := tx.Exec(`UPDATE ons SET cursor = ? WHERE id = ? AND COALESCE(cursor, 0) < ?`, e.Seq, o.id, e.Seq); err != nil {
				return fmt.Errorf("queue: move on cursor: %w", err)
			}
			return nil
		}); err != nil {
			return n, false, err
		}
	}
	return n, false, nil
}

// watchedSession is the session an on over a session watches, as SQL. The
// queries that find ons by it name it exactly so, so SQLite matches them to
// the ons_watched index.
const watchedSession = `json_extract(filter, '$.session')`

// watchOns reads the ons over a session that pass live (which names the
// conditions of the index it should use) and where, oldest first.
func (q *Queue) watchOns(live, where string, args ...any) ([]watchOn, error) {
	rows, err := q.db.Query(`SELECT id, event, session, maker, filter, COALESCE(cursor, 0), COALESCE(report, ''), COALESCE(json_extract(action, '$.automation'), '') != '' FROM ons
		WHERE `+where+` AND `+live+` ORDER BY created, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("queue: list ons: %w", err)
	}
	defer rows.Close()
	var ons []watchOn
	for rows.Next() {
		var l watchOn
		var mk, fl string
		if err := rows.Scan(&l.id, &l.event, &l.session, &mk, &fl, &l.cursor, &l.report, &l.automation); err != nil {
			return nil, fmt.Errorf("queue: list ons: %w", err)
		}
		l.report = storedReport(l.report)
		if err := json.Unmarshal([]byte(mk), &l.maker); err != nil {
			return nil, fmt.Errorf("queue: read on: %w", err)
		}
		if err := json.Unmarshal([]byte(fl), &l.filter); err != nil {
			return nil, fmt.Errorf("queue: read on: %w", err)
		}
		ons = append(ons, l)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: list ons: %w", err)
	}
	return ons, nil
}

// seen counts, in tests, an on the tick looked at (watchSeen).
func (q *Queue) seen(id string) {
	if q.watchSeen != nil {
		q.watchSeen(id)
	}
}

// watchOn is a live on over a session, as FireWatchOns reads it.
type watchOn struct {
	id, event, session, report string
	maker                      Maker
	filter                     OnFilter
	cursor                     int64
	automation                 bool // it starts a run (starts.go)
}

// onOff says whether on id has been removed.
func (q *Queue) onOff(id string) (bool, error) {
	var off sql.NullInt64
	if err := q.db.QueryRow(`SELECT off FROM ons WHERE id = ?`, id).Scan(&off); err != nil {
		return false, fmt.Errorf("queue: read on: %w", err)
	}
	return off.Valid, nil
}

// onRead says whether on onID has an on_fires row for turn: delivered,
// refused, held, or ended when the on was made.
func (q *Queue) onRead(onID, turn string) (bool, error) {
	var one int
	switch err := q.db.QueryRow(`SELECT 1 FROM on_fires WHERE on_id = ? AND key = ?`, onID, turn).Scan(&one); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("queue: read on fires: %w", err)
	}
	return true, nil
}

// releaseHeld delivers the result a done on o holds once its watched session
// has nothing in flight. The result is the session's turn that ended last, by
// the queue's end numbers (lastRead): not the turn whose turn.ended the on read last,
// which the reconciler may write out of order. did says a turn was queued;
// full says the queue is full and the result stays held.
//
// The rule (Codex reviews t_924bacbfe6696a82 and t_55ddc97f98739a77, three
// races in two rounds): the delivery's own write decides. The checks below
// are a cheap first look; the guard then re-reads, in the transaction that
// would insert the delivery, that no turn of the session is unended and that
// the chosen turn is still the one that ended last. The queue's one
// connection makes that transaction exclusive, so no turn can be queued or
// end between the guard and the insert. A guard that fails makes nothing and
// leaves the result held for a later tick. Temporal records a child's
// completion the same way, as a write conditional on the state it read
// (common/persistence, ConditionFailedError).
//
// The delivery's key (ResultKey) is checked before the guard, so a restart
// between the delivery and the release below finds the delivery made and
// releases it: the asker hears once.
func (q *Queue) releaseHeld(team string, o watchOn, to func(session string) (DeliverTo, bool, error), name func(id string) string, agent AgentOf) (did, full bool, err error) {
	var held sql.NullString
	var off sql.NullInt64
	if err := q.db.QueryRow(`SELECT held, off FROM ons WHERE id = ?`, o.id).Scan(&held, &off); err != nil {
		return false, false, fmt.Errorf("queue: read on: %w", err)
	}
	if off.Valid || held.String == "" {
		return false, false, nil
	}
	// A first look outside the write; the guard below decides.
	if busy, err := done(q.db, team, o.id, o.filter.Session); err != nil || busy {
		return false, false, err
	}
	latest, err := lastRead(q.db, team, o.id, o.filter.Session)
	if err != nil {
		return false, false, err
	}
	if latest == "" {
		latest = held.String
	}
	j, err := q.JobByTurn(team, latest)
	switch {
	case errors.Is(err, ErrNotFound):
		// Nothing to deliver: let it go, so the on holds nothing it cannot send.
		_, err := q.db.Exec(`UPDATE ons SET held = NULL WHERE id = ? AND held = ?`, o.id, held.String)
		return false, false, err
	case err != nil:
		return false, false, err
	}
	if q.idleSeen != nil {
		q.idleSeen()
	}
	guard := func(tx *sql.Tx) error {
		if busy, err := done(tx, team, o.id, o.filter.Session); err != nil {
			return err
		} else if busy {
			return errNotDue
		}
		if now, err := lastRead(tx, team, o.id, o.filter.Session); err != nil {
			return err
		} else if now != latest {
			return errNotDue
		}
		return nil
	}
	id, why, err := q.deliverResult(team, o.id, o.session, o.maker, j, to, name, agent, guard)
	switch {
	case errors.Is(err, errNotDue):
		return false, false, nil
	case errors.Is(err, ErrFull):
		return false, true, nil
	case err != nil:
		return false, false, err
	}
	q.reportRefused(o.id, o.session, j, why)
	err = q.tx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO on_fires(on_id, key, job, error, created) VALUES(?,?,?,?,?)
			ON CONFLICT(on_id, key) DO UPDATE SET job = excluded.job, error = excluded.error`,
			o.id, latest, id, why, nanos(q.now())); err != nil {
			return fmt.Errorf("queue: write on fire: %w", err)
		}
		// Only the hold it read: one a later turn set meanwhile stays.
		if _, err := tx.Exec(`UPDATE ons SET held = NULL WHERE id = ? AND held = ?`, o.id, held.String); err != nil {
			return fmt.Errorf("queue: release a result: %w", err)
		}
		return nil
	})
	return why == "" && err == nil, false, err
}

// errNotDue: a held result's session was not idle when its delivery was to be
// written (releaseHeld's guard). Nothing was made; the result stays held.
var errNotDue = errors.New("queue: the held result is not due")

// reader is what reads the queue: the database, or a transaction on it.
type reader interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

// beforeOn is the error column of an on_fires row that marks a turn that had
// ended when the on was made: the on never reads it, and never sends it.
const beforeOn = "ended before the on was made"

// noResult is the error column of an on_fires row for a turn the on read that
// is no result (handWatched): the on never holds it and never sends it.
const noResult = "superseded: it never ran"

// markBefore marks every turn of session that has ended, as of tx, as one on
// onID will never read (beforeOn). RegisterWatchOn calls it in the write that
// makes the on.
func markBefore(tx *sql.Tx, team, onID, session string) error {
	if _, err := tx.Exec(`INSERT INTO on_fires(on_id, key, job, error, created)
		SELECT ?, turn, '', ?, 0 FROM jobs WHERE team = ? AND kind = ? AND session = ? AND ended IS NOT NULL AND COALESCE(turn, '') != ''
		ON CONFLICT DO NOTHING`, onID, beforeOn, team, KindTurn, session); err != nil {
		return fmt.Errorf("queue: mark a session's ended turns: %w", err)
	}
	return nil
}

// lastRead is the result a done on over session sends: of the turns it has
// read itself (never one marked beforeOn or noResult), the one that ended last, by the
// queue's end numbers (end_seq, endNumbers): never a clock, which ties at
// its resolution, and never the record's order, in which control writes a
// turn stopped while queued at once and a started one's end late. "" when
// it has read none.
func lastRead(db reader, team, onID, session string) (string, error) {
	var turn string
	switch err := db.QueryRow(`SELECT j.turn FROM jobs j JOIN on_fires f ON f.on_id = ? AND f.key = j.turn
		WHERE j.team = ? AND j.kind = ? AND j.session = ? AND j.ended IS NOT NULL AND f.error NOT IN (?, ?)
		ORDER BY j.end_seq DESC LIMIT 1`, onID, team, KindTurn, session, beforeOn, noResult).Scan(&turn); {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("queue: read a session's turns: %w", err)
	}
	return turn, nil
}

// done says, as busy, whether session still has work in flight for on onID
// over it: a turn the on has not read (unread), or work of its own that will
// or may deliver into it (waits). It is the whole condition, read the same way
// outside the write and in it.
func done(db reader, team, onID, session string) (busy bool, err error) {
	if busy, err := unread(db, team, onID, session, false); err != nil || busy {
		return busy, err
	}
	return waits(db, team, session)
}

// unread says whether on onID has a turn of session left to read: one not
// ended, or one ended that has no on_fires row of the on. Every turn that had
// ended when the on was made has one (markBefore). An on made before 0.6.11
// (old) has no such marks, so for it only a turn not ended counts: a turn it
// has yet to read may then reach the session after the session's result was
// sent, one message more, never one lost. A turn job with no turn id gets no
// turn.ended, so it counts only while it runs. A message offered as a note
// that ended without running (delivered, or withdrawn) is no turn and gets
// no turn.ended either: the turn that was given it is read (Codex review
// t_fce357b6dda49306, P2). One still pending counts: it may yet run.
func unread(db reader, team, onID, session string, old bool) (bool, error) {
	var one int
	err := db.QueryRow(`SELECT 1 FROM jobs j WHERE j.team = ?1 AND j.kind = ?2 AND j.session = ?3
		AND `+toRead("j", "?5", "?4")+`
		LIMIT 1`, team, KindTurn, session, old, onID).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("queue: read a session's turns: %w", err)
	}
	return true, nil
}

// toRead is, as SQL, "the turn job j is still to be read by the on whose id
// is the SQL on": one not ended, or one ended with a turn id and no on_fires
// row of the on, unless the on is old (old, SQL true for an on from before
// 0.6.11, which has no marks: for it only a turn not ended counts). A hidden
// job that ended (a message delivered as a note, or withdrawn) is no turn and
// gets no turn.ended, so it never counts. unread and waitsSQL both ask it
// through here, so they cannot differ: waitsSQL once left out the hidden
// test, and a session whose message went in as a note waited for ever.
func toRead(j, on, old string) string {
	return `(NOT (` + j + `.ended IS NOT NULL AND ` + hidden(j) + `)
		AND (` + j + `.ended IS NULL OR (NOT (` + old + `) AND COALESCE(` + j + `.turn, '') != ''
			AND NOT EXISTS (SELECT 1 FROM on_fires f WHERE f.on_id = ` + on + ` AND f.key = ` + j + `.turn))))`
}

// waits says whether session has work of its own in flight that will, or
// may, deliver into it: an on over one turn or command into it that has not
// fired while its subject is known, or a live on over another session into it
// that holds a result, has a turn to read, or whose session waits in turn.
//
// It is one query (waitsSQL), not a walk of one query per session asked: a
// held result is checked again every tick, and a coordinator's asks can be
// over a thousand sessions. The walk cost 0.11 s a tick there, with
// ons_into, and 0.8 s without it (2026-12-08, the 99% CPU;
// TestWatchTickWalksOnlyTheAskedOns).
func waits(db reader, team, session string) (bool, error) {
	var busy bool
	if err := db.QueryRow(waitsSQL, team, session, OnTurnCompleted, OnCommandEnded, KindTurn).Scan(&busy); err != nil {
		return false, fmt.Errorf("queue: read ons: %w", err)
	}
	return busy, nil
}

// waitsSQL is waits as one query. ?1 is the team, ?2 the session, ?3 and ?4
// the events of an on over a session and over a command, ?5 the turn kind.
//
// tree is session and every session whose work delivers into it, through
// live ons over a session (subject ”), however deep: UNION keeps each
// session once, so a circle ends (registration refuses one too, ErrCycle).
// Each on into a session of tree is then checked as waits checked it on its
// walk:
//   - an on over one turn or command (subject set) not fired, whose subject
//     a job of this queue runs (one left from before 0.6.8 over a turn this
//     queue never had can never fire, so it does not count);
//   - an on over a session that holds a result;
//   - an on over a session that has a turn of it to read (toRead, as unread
//     reads it; an on from before 0.6.11, report NULL, is old).
//
// Every lookup goes through an index: ons_into by the session delivered
// into (named: with no statistics SQLite picks ons_live, which reads every
// live on of the event, for each session of tree; CROSS JOIN keeps tree
// outside, which SQLite would otherwise scan once per on), jobs_session_latest by a session's turns, on_fires and jobs_turn by
// key (TestWaitsUsesItsIndexes).
var waitsSQL = `WITH RECURSIVE tree(s) AS (
		SELECT ?2
		UNION
		SELECT json_extract(o.filter, '$.session') FROM tree CROSS JOIN ons o INDEXED BY ons_into ON o.team = ?1 AND o.session = tree.s AND o.event = ?3
		WHERE o.off IS NULL AND o.subject = '' AND o.filter IS NOT NULL
	)
	SELECT EXISTS (SELECT 1 FROM tree CROSS JOIN ons o INDEXED BY ons_into ON o.team = ?1 AND o.session = tree.s AND o.event IN (?3, ?4)
			WHERE o.off IS NULL AND o.subject != ''
			AND EXISTS (SELECT 1 FROM jobs j WHERE j.team = o.team AND j.turn = o.subject)
			AND NOT EXISTS (SELECT 1 FROM on_fires f WHERE f.on_id = o.id AND f.key = o.subject))
		OR EXISTS (SELECT 1 FROM tree CROSS JOIN ons o INDEXED BY ons_into ON o.team = ?1 AND o.session = tree.s AND o.event = ?3
			WHERE o.off IS NULL AND o.subject = '' AND o.filter IS NOT NULL
			AND (COALESCE(o.held, '') != ''
				OR EXISTS (SELECT 1 FROM jobs j WHERE j.team = ?1 AND j.kind = ?5 AND j.session = json_extract(o.filter, '$.session')
					AND ` + toRead("j", "o.id", "o.report IS NULL") + `)))`
