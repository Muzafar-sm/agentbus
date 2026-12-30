package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

// The session list is a fold of the record, kept as it goes. Every fact a
// Session carries is a sum, a least or greatest value, or the value of the
// first or latest event of some kind, over the session's events. So what the
// events of one seq range say (a fold) merges with what the next range says
// into what both say, and the store never reads an event twice for it: a
// snapshot at seq hi is the fold kept at some lo ≤ hi, plus the fold of the
// events in (lo, hi]. Events are only ever appended, each with the next seq,
// so a range once folded never changes. This is how NATS keeps a stream's
// per-subject state (stree, in memory, rebuilt from the log at start) and
// Temporal keeps a visibility row per workflow, both updated as records
// arrive rather than recomputed on read.
//
// (2026-11-28: computed from every event on each read, GET /api/v0/sessions
// took 0.5 s to 4.6 s on a record of 41,000 events, and the cockpit asks for
// it after events arrive.)
//
// The fold is the store's own read of the record, at a seq, not a second
// record: the events stay the one source, and a fold is made again from them
// after every start.

// keptFolds is how many folds the store keeps, by their seq: the latest, and
// a few before it, so the later pages of a paged list (pinned to the first
// page's seq) find their fold while new events arrive.
const keptFolds = 4

// folds holds the kept folds, newest last, and the folds being made. mu is
// held only to choose and to keep, never while the record is read: a fold
// from the start reads every event (45 s at 200,000 events, 2026-12-08), and
// a list must not wait behind another's fold (TestListDoesNotWaitForAFold).
type folds struct {
	mu     sync.Mutex
	kept   []*fold
	making map[int64]*making
}

// making is a fold being made up to its seq: done closes when f (or err) is
// set. A list whose own fold would start below it waits for it and folds
// only the rest, so two lists never both read the same events.
type making struct {
	hi   int64
	done chan struct{}
	f    *fold
	err  error
	// waiters is how many lists wait for it, under folds.mu: a test reads it.
	waiters int
}

// fold is what the events with seq in (lo, hi] say about the sessions, or
// with lo 0, every event up to hi.
type fold struct {
	hi       int64
	sessions map[string]*sessionFold
	// sandbox is each workspace's mode, from its latest workspace.created.
	// The value is the mode (modeOf).
	sandbox map[string]atSeq[string]
	// dropAll and dropped: an events.dropped said every session, or named
	// these.
	dropAll bool
	dropped map[string]bool
}

// atSeq is a value and the seq of the event it came from; seq 0 is none.
type atSeq[T any] struct {
	seq int64
	v   T
}

// earlier keeps b when it came first.
func (a *atSeq[T]) earlier(b atSeq[T]) {
	if b.seq != 0 && (a.seq == 0 || b.seq < a.seq) {
		*a = b
	}
}

// later keeps b when it came last.
func (a *atSeq[T]) later(b atSeq[T]) {
	if b.seq > a.seq {
		*a = b
	}
}

// least and most merge an aggregate that may have no value (NULL).
func least(a, b sql.NullInt64) sql.NullInt64 {
	if !a.Valid || (b.Valid && b.Int64 < a.Int64) {
		return b
	}
	return a
}

func most(a, b sql.NullInt64) sql.NullInt64 {
	if !a.Valid || (b.Valid && b.Int64 > a.Int64) {
		return b
	}
	return a
}

// holdKey names a run's hold: its session's hold id, which an older store
// may leave out (NULL).
type holdKey struct {
	hold  string
	valid bool
}

// holdCount counts a hold's run.started and run.ended.
type holdCount struct{ started, ended int }

// sessionFold is what one range of events says about one session.
type sessionFold struct {
	// The activity bounds: activity is every event but a rename, a stored
	// preview, an archive and the session's agent; all is every event. A session with no activity
	// takes all's.
	firstAct, firstAll, lastAct, lastAll sql.NullInt64 // times
	lastActSeq, lastAllSeq               sql.NullInt64
	turns                                int
	withUsage, usageMissing, costMissing int
	usage                                event.Usage
	outputIncomplete                     bool
	cost                                 float64
	client                               atSeq[string]            // the latest that named one
	agent                                atSeq[[2]string]         // the latest model turn's harness and folder; only the folder is read
	own                                  atSeq[[2]string]         // the session's agent (session.agent): its id, its harness
	ran                                  map[string]atSeq[string] // by saved agent id: the harness of the latest turn on it
	turnOrigin                           atSeq[string]            // the first turn.started's
	createdOrigin                        atSeq[*event.Origin]
	owners                               atSeq[[]string] // the first session.created's
	firstText, createdTitle, rename      atSeq[string]
	archived                             atSeq[[2]int64] // archived flag, time
	// continues: AgentBus made the session (a session.created that names
	// a workspace), or a run.ended gave it a resume_id. Either way its
	// next turn can run (Session.Resumable).
	continues bool
	// ownPlace: its session.created names itself as its place. With no
	// workspace.created of that id, that is a scratch (Store.ScratchAt).
	ownPlace  bool
	workspace atSeq[string]
	holds     map[holdKey]holdCount
}

func newFold(hi int64) *fold {
	return &fold{hi: hi, sessions: map[string]*sessionFold{}, sandbox: map[string]atSeq[string]{}, dropped: map[string]bool{}}
}

func (f *fold) session(id string) *sessionFold {
	x := f.sessions[id]
	if x == nil {
		x = &sessionFold{holds: map[holdKey]holdCount{}}
		f.sessions[id] = x
	}
	return x
}

// merge returns the fold of f's range followed by g's, g starting where f
// ends. Neither is changed.
func (f *fold) merge(g *fold) *fold {
	out := newFold(g.hi)
	for id, x := range f.sessions {
		c := *x
		c.holds = make(map[holdKey]holdCount, len(x.holds))
		for k, v := range x.holds {
			c.holds[k] = v
		}
		if x.ran != nil {
			c.ran = make(map[string]atSeq[string], len(x.ran))
			for k, v := range x.ran {
				c.ran[k] = v
			}
		}
		out.sessions[id] = &c
	}
	for id, y := range g.sessions {
		x := out.session(id)
		x.firstAct, x.firstAll = least(x.firstAct, y.firstAct), least(x.firstAll, y.firstAll)
		x.lastAct, x.lastAll = most(x.lastAct, y.lastAct), most(x.lastAll, y.lastAll)
		x.lastActSeq, x.lastAllSeq = most(x.lastActSeq, y.lastActSeq), most(x.lastAllSeq, y.lastAllSeq)
		x.turns += y.turns
		x.withUsage += y.withUsage
		x.usageMissing += y.usageMissing
		x.costMissing += y.costMissing
		x.usage.InputTokens += y.usage.InputTokens
		x.usage.OutputTokens += y.usage.OutputTokens
		x.usage.CacheReadTokens += y.usage.CacheReadTokens
		x.usage.CacheWriteTokens += y.usage.CacheWriteTokens
		x.usage.CacheWrite5mTokens += y.usage.CacheWrite5mTokens
		x.usage.CacheWrite1hTokens += y.usage.CacheWrite1hTokens
		x.usage.CacheWrite30mTokens += y.usage.CacheWrite30mTokens
		x.usage.CacheWrite12hTokens += y.usage.CacheWrite12hTokens
		x.outputIncomplete = x.outputIncomplete || y.outputIncomplete
		x.cost += y.cost
		x.client.later(y.client)
		x.agent.later(y.agent)
		x.own.earlier(y.own)
		for k, v := range y.ran {
			c := x.ran[k]
			c.later(v)
			if x.ran == nil {
				x.ran = map[string]atSeq[string]{}
			}
			x.ran[k] = c
		}
		x.turnOrigin.earlier(y.turnOrigin)
		x.createdOrigin.earlier(y.createdOrigin)
		x.owners.earlier(y.owners)
		x.firstText.earlier(y.firstText)
		x.createdTitle.later(y.createdTitle)
		x.rename.later(y.rename)
		x.archived.later(y.archived)
		x.continues = x.continues || y.continues
		x.ownPlace = x.ownPlace || y.ownPlace
		x.workspace.later(y.workspace)
		for k, v := range y.holds {
			c := x.holds[k]
			x.holds[k] = holdCount{c.started + v.started, c.ended + v.ended}
		}
	}
	for ws, v := range f.sandbox {
		out.sandbox[ws] = v
	}
	for ws, v := range g.sandbox {
		c := out.sandbox[ws]
		c.later(v)
		out.sandbox[ws] = c
	}
	out.dropAll = f.dropAll || g.dropAll
	for id := range f.dropped {
		out.dropped[id] = true
	}
	for id := range g.dropped {
		out.dropped[id] = true
	}
	return out
}

// snapshotAt is every session as the events up to hi describe them, so a
// page taken at one hi is stable while later events arrive: a session's
// activity after hi does not move it, so paging it never skips or repeats
// one. It starts from the latest kept fold at or below hi and reads only the
// events after it.
func (s *Store) snapshotAt(hi int64) (Snapshot, error) {
	var waited *fold
	for {
		s.folds.mu.Lock()
		base := newFold(0)
		for _, f := range s.folds.kept {
			if f.hi <= hi && f.hi >= base.hi {
				base = f
			}
		}
		if waited != nil && waited.hi > base.hi {
			base = waited
		}
		if base.hi == hi {
			s.folds.mu.Unlock()
			return base.snapshot(s.id), nil
		}
		// A fold being made above base and up to hi: wait for it and fold
		// only what lies past it.
		var wait *making
		for _, m := range s.folds.making {
			if m.hi > base.hi && m.hi <= hi && (wait == nil || m.hi > wait.hi) {
				wait = m
			}
		}
		if wait != nil {
			wait.waiters++
			s.folds.mu.Unlock()
			<-wait.done
			if wait.err == nil {
				waited = wait.f
			}
			continue // a failed one is gone from making: this list makes its own
		}
		m := &making{hi: hi, done: make(chan struct{})}
		if s.folds.making == nil {
			s.folds.making = map[int64]*making{}
		}
		s.folds.making[hi] = m
		s.folds.mu.Unlock()

		f := base
		delta, err := s.foldRange(base.hi, hi)
		if err == nil {
			f = base.merge(delta)
		}
		s.folds.mu.Lock()
		if err == nil {
			s.folds.keep(f)
		}
		delete(s.folds.making, hi)
		m.f, m.err = f, err
		close(m.done)
		s.folds.mu.Unlock()
		if err != nil {
			return Snapshot{Store: s.id, Seq: hi, Sessions: []Session{}}, err
		}
		return f.snapshot(s.id), nil
	}
}

// keep adds f to the kept folds, dropping the oldest past keptFolds.
func (k *folds) keep(f *fold) {
	k.kept = append(k.kept, f)
	sort.Slice(k.kept, func(i, j int) bool { return k.kept[i].hi < k.kept[j].hi })
	if len(k.kept) > keptFolds {
		k.kept = k.kept[len(k.kept)-keptFolds:]
	}
}

// snapshot is the sessions f describes.
func (f *fold) snapshot(store string) Snapshot {
	snap := Snapshot{Store: store, Seq: f.hi, Sessions: make([]Session, 0, len(f.sessions))}
	for id, y := range f.sessions {
		if !y.lastAll.Valid {
			continue // named by an event without a session's activity row
		}
		x := Session{ID: id, Turns: y.turns, Client: y.client.v,
			UsageMissing: y.usageMissing, OutputIncomplete: y.outputIncomplete, CostMissing: y.costMissing}
		first, last, lastSeq := y.firstAct, y.lastAct, y.lastActSeq
		if !first.Valid {
			first = y.firstAll
		}
		if !last.Valid {
			last = y.lastAll
		}
		if !lastSeq.Valid {
			lastSeq = y.lastAllSeq
		}
		x.Started, x.Last, x.LastSeq = time.Unix(0, first.Int64).UTC(), time.Unix(0, last.Int64).UTC(), lastSeq.Int64
		if y.withUsage > 0 {
			u := y.usage
			u.OutputIncomplete = y.outputIncomplete
			x.Usage = &u
		}
		// The session's own agent decides agent, agent_id and first_agent:
		// shell for a command session, never a turn's. The folder is still the
		// latest model turn's.
		x.Folder = y.agent.v[1]
		x.AgentID = y.own.v[0]
		x.Harness = ownHarness(y.own.v[0], y.own.v[1], y.ran)
		x.FirstAgent, x.FirstAgentID = x.Harness, x.AgentID
		// The first turn.started's origin wins; without one, the first
		// session.created that names one (an asked session before its turn).
		if y.turnOrigin.v != "" {
			var o event.Origin
			if json.Unmarshal([]byte(y.turnOrigin.v), &o) == nil {
				x.Origin = &o
			}
		}
		if y.createdOrigin.v != nil {
			x.OpenedBy = y.createdOrigin.v.Session
		}
		x.OwnerKeys = y.owners.v
		if x.Origin == nil && y.createdOrigin.v != nil {
			o := *y.createdOrigin.v
			x.Origin = &o
		}
		// A rename wins, then a title the session was created with, then
		// the first turn's text.
		switch {
		case y.rename.seq != 0:
			x.Title = titleOf(false, y.rename.v)
		case y.createdTitle.seq != 0:
			x.Title = titleOf(false, y.createdTitle.v)
		case y.firstText.seq != 0:
			x.Title = titleOf(true, y.firstText.v)
		}
		if y.archived.seq != 0 && y.archived.v[0] != 0 {
			t := time.Unix(0, y.archived.v[1]).UTC()
			x.Archived = &t
		}
		for _, c := range y.holds {
			if c.started > 0 && c.ended == 0 {
				x.Open = true
			}
		}
		x.Resumable = y.continues && !x.Open
		x.EventsDropped = f.dropAll || f.dropped[id]
		ws := y.workspace.v
		if ws == "" {
			ws = id // a migrated session's workspace is its own id
		}
		if at := f.sessions[ws]; at != nil && at.ownPlace && f.sandbox[ws].seq == 0 {
			x.Scratch = ids.SessionID(ws)
		} else {
			// A session whose workspace has no workspace.created here is direct.
			x.Workspace, x.Mode = ws, f.sandbox[ws].v
			if x.Mode == "" {
				x.Mode = ModeDirect
			}
		}
		// A call without a complete cost covers no usage, an incomplete
		// output count and a model without a price: the cost step marks
		// each of those incomplete.
		x.CostComplete = x.CostMissing == 0 && x.UsageMissing == 0 && !x.OutputIncomplete && !x.EventsDropped
		x.CostUSD = event.KnownCost(y.cost, x.CostComplete)
		snap.Sessions = append(snap.Sessions, x)
	}
	// Newest activity first, by the time of the activity, not the seq it was
	// stored at: a remote runner can forward an older event later, so a higher
	// seq is not always a later moment. LastSeq is only the page cursor, unique
	// per session, not the order.
	sort.Slice(snap.Sessions, func(i, j int) bool {
		a, b := snap.Sessions[i], snap.Sessions[j]
		if !a.Last.Equal(b.Last) {
			return a.Last.After(b.Last)
		}
		return a.ID < b.ID
	})
	return snap
}

// inRange bounds each of foldRange's reads to its range, (lo, hi]. A fold
// from the start (lo 0) reads with wholeRange instead, the same two
// arguments with no lower bound on the seq, so SQLite reads the whole list
// through an index (events_activity) rather than every row by its seq.
const (
	inRange    = `seq > ? AND seq <= ?`
	wholeRange = `? = 0 AND seq <= ?`
)

// notActivity are the kinds of a session's events that are no activity of it.
const notActivity = `('session.renamed', 'changes.previewed', 'session.archived', 'session.agent', 'session.status_changed', 'files.removed')`

// activitySQL is each session's activity in a range: its bounds, turns and
// latest client's seq. Every column it reads is in events_activity.
const activitySQL = `SELECT session,
			MIN(CASE WHEN kind NOT IN ` + notActivity + ` THEN time END), MIN(time),
			MAX(CASE WHEN kind NOT IN ` + notActivity + ` THEN time END), MAX(time),
			MAX(CASE WHEN kind NOT IN ` + notActivity + ` THEN seq END), MAX(seq),
			SUM(kind = 'turn.started'),
			MAX(CASE WHEN client <> '' THEN seq END)
		FROM events
		WHERE ` + inRange + ` AND session <> ''
		GROUP BY session`

// usageSums is what usageSQL and usageFromStartSQL add up of each session's
// replies. Each field is spelled as events_replies spells it, so a read
// through that index takes them from it.
const usageSums = `SELECT session,
			SUM(COALESCE(json_type(data, '$.usage'), 'null') = 'object'),
			SUM(COALESCE(json_type(data, '$.usage'), 'null') <> 'object'),
			COALESCE(SUM(json_extract(data, '$.usage.input_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.output_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_read_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_write_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_write_5m_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_write_1h_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_write_30m_tokens')), 0),
			COALESCE(SUM(json_extract(data, '$.usage.cache_write_12h_tokens')), 0),
			COALESCE(MAX(json_extract(data, '$.usage.output_incomplete') = 1), 0),
			COALESCE(SUM(json_extract(data, '$.cost_usd')), 0),
			SUM(COALESCE(json_extract(data, '$.cost_complete'), 0) <> 1)`

// usageSQL sums each session's replies in a range: the one read of the list
// that needs an event's data, so only model.responded rows are read. A
// range is a few new events, found by their seq through events_kind.
const usageSQL = usageSums + `
		FROM events
		WHERE ` + inRange + ` AND kind = 'model.responded' AND session <> ''
		GROUP BY session`

// usageFromStartSQL is usageSQL for a fold from the start: it reads
// events_replies end to end, in session order, and never a reply's row
// (0.7.0: through events_kind it read every reply's row, 9.6 s of a 16.8 s
// first fold at 50,000 replies; TestFoldFromStartReadsNoReplyRow).
const usageFromStartSQL = usageSums + `
		FROM events INDEXED BY events_replies
		WHERE ` + wholeRange + ` AND kind = 'model.responded' AND session <> ''
		GROUP BY session`

// usageOf is the read of the replies' usage for a fold from lo.
func usageOf(lo int64) string {
	if lo == 0 {
		return usageFromStartSQL
	}
	return usageSQL
}

// foldRange folds the events with seq in (lo, hi]. Each query reads that
// range only, through the seq (the rowid), so a small range costs little
// however large the record.
func (s *Store) foldRange(lo, hi int64) (*fold, error) {
	if s.foldStarts != nil {
		s.foldStarts(lo, hi)
	}
	f := newFold(hi)
	each := func(q string, scan func(*sql.Rows) error) error {
		if lo == 0 {
			q = strings.Replace(q, inRange, wholeRange, 1)
		}
		rows, err := s.r.Query(q, lo, hi)
		if err != nil {
			return fmt.Errorf("store: snapshot: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			if err := scan(rows); err != nil {
				return fmt.Errorf("store: snapshot: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("store: snapshot: %w", err)
		}
		return nil
	}
	// A rename, a stored preview, an archive, what it removed or the session's
	// agent is not activity: each leaves started and last as they were.
	err := each(activitySQL, func(rows *sql.Rows) error {
		var id string
		var y sessionFold
		var clientSeq sql.NullInt64
		if err := rows.Scan(&id, &y.firstAct, &y.firstAll, &y.lastAct, &y.lastAll, &y.lastActSeq, &y.lastAllSeq,
			&y.turns, &clientSeq); err != nil {
			return err
		}
		y.holds = map[holdKey]holdCount{}
		f.sessions[id] = &y
		if clientSeq.Valid {
			y.client.seq = clientSeq.Int64
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The usage and cost of the session's replies: the one part of the list
	// that reads an event's data, so only the model.responded rows are read.
	if err := each(usageOf(lo), func(rows *sql.Rows) error {
		var id string
		var u event.Usage
		var withUsage, usageMissing, costMissing int
		var outputIncomplete bool
		var cost float64
		if err := rows.Scan(&id, &withUsage, &usageMissing,
			&u.InputTokens, &u.OutputTokens, &u.CacheReadTokens, &u.CacheWriteTokens,
			&u.CacheWrite5mTokens, &u.CacheWrite1hTokens, &u.CacheWrite30mTokens, &u.CacheWrite12hTokens,
			&outputIncomplete, &cost, &costMissing); err != nil {
			return err
		}
		y := f.session(id)
		y.usage, y.withUsage, y.usageMissing, y.costMissing = u, withUsage, usageMissing, costMissing
		y.outputIncomplete, y.cost = outputIncomplete, cost
		return nil
	}); err != nil {
		return nil, err
	}
	// The harness of the session's latest event that named one: the scan
	// above found its seq, so each is one read by seq, not a second scan.
	for _, y := range f.sessions {
		if y.client.seq == 0 {
			continue
		}
		if err := s.r.QueryRow(`SELECT client FROM events WHERE seq = ?`, y.client.seq).Scan(&y.client.v); err != nil {
			return nil, fmt.Errorf("store: snapshot: %w", err)
		}
	}
	// The latest turn or run that names them gives the agent and the folder
	// (agentFrom), but a turn that ran no model (withModel): it is not the
	// session's agent.
	if err := each(`SELECT session, COALESCE(json_extract(data, '$.agent'), ''), COALESCE(json_extract(data, '$.folder'), ''), MAX(seq)
		FROM events WHERE `+inRange+` AND `+agentFrom+` AND `+withModel+` GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var v atSeq[[2]string]
		if err := rows.Scan(&id, &v.v[0], &v.v[1], &v.seq); err != nil {
			return err
		}
		f.session(id).agent = v
		return nil
	}); err != nil {
		return nil, err
	}
	// The session's agent: its one session.agent, the first stored (store's
	// SessionAgent reads the same one). It names the agent's harness since
	// 0.6.15.
	if err := each(`SELECT session, COALESCE(json_extract(data, '$.agent_id'), ''), COALESCE(json_extract(data, '$.agent'), ''), MIN(seq)
		FROM events WHERE `+inRange+` AND kind = 'session.agent' GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var v atSeq[[2]string]
		if err := rows.Scan(&id, &v.v[0], &v.v[1], &v.seq); err != nil {
			return err
		}
		f.session(id).own = v
		return nil
	}); err != nil {
		return nil, err
	}
	// The harness each saved agent ran on in the session, for a session.agent
	// from 0.6.14, which names only the agent's id (ownHarness).
	if err := each(`SELECT session, json_extract(data, '$.agent_id'), json_extract(data, '$.agent'), MAX(seq)
		FROM events WHERE `+inRange+` AND kind = 'turn.started' AND COALESCE(json_extract(data, '$.agent_id'), '') <> ''
		AND COALESCE(json_extract(data, '$.agent'), '') <> '' GROUP BY session, json_extract(data, '$.agent_id')`, func(rows *sql.Rows) error {
		var id, agentID string
		var v atSeq[string]
		if err := rows.Scan(&id, &agentID, &v.v, &v.seq); err != nil {
			return err
		}
		y := f.session(id)
		if y.ran == nil {
			y.ran = map[string]atSeq[string]{}
		}
		y.ran[agentID] = v
		return nil
	}); err != nil {
		return nil, err
	}
	// The origin of the session's first turn.started: who started the session
	// when the person did not (ask_agent gives kind asked).
	if err := each(`SELECT session, COALESCE(json_extract(data, '$.origin'), ''), MIN(seq)
		FROM events WHERE `+inRange+` AND kind = 'turn.started' GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var v atSeq[string]
		if err := rows.Scan(&id, &v.v, &v.seq); err != nil {
			return err
		}
		f.session(id).turnOrigin = v
		return nil
	}); err != nil {
		return nil, err
	}
	// An asked session (POST /api/v0/sessions by a turn token) carries the
	// asker's origin on session.created, so it names who asked even before its
	// turn starts: the first such event whose origin reads.
	if err := each(`SELECT session, json_extract(data, '$.origin'), seq FROM events
		WHERE `+inRange+` AND kind = 'session.created' AND COALESCE(json_extract(data, '$.origin'), '') <> ''`, func(rows *sql.Rows) error {
		var id, origin string
		var seq int64
		if err := rows.Scan(&id, &origin, &seq); err != nil {
			return err
		}
		var o event.Origin
		if json.Unmarshal([]byte(origin), &o) == nil {
			f.session(id).createdOrigin.earlier(atSeq[*event.Origin]{seq, &o})
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// The keys the session belongs to, as its first session.created says
	// (SessionOpening reads the same one): empty before 0.7.6.
	if err := each(`SELECT session, COALESCE(json_extract(data, '$.owners'), '[]'), MIN(seq) FROM events
		WHERE `+inRange+` AND kind = 'session.created' GROUP BY session`, func(rows *sql.Rows) error {
		var id, keys string
		var v atSeq[[]string]
		if err := rows.Scan(&id, &keys, &v.seq); err != nil {
			return err
		}
		if json.Unmarshal([]byte(keys), &v.v) != nil {
			v.v = nil
		}
		f.session(id).owners = v
		return nil
	}); err != nil {
		return nil, err
	}
	// Each run's hold: open while it has a run.started and no run.ended.
	if err := each(`SELECT session, json_extract(data, '$.hold'), SUM(kind = 'run.started'), SUM(kind = 'run.ended') FROM events
		WHERE `+inRange+` AND kind IN ('run.started', 'run.ended') GROUP BY session, json_extract(data, '$.hold')`, func(rows *sql.Rows) error {
		var id string
		var hold sql.NullString
		var c holdCount
		if err := rows.Scan(&id, &hold, &c.started, &c.ended); err != nil {
			return err
		}
		f.session(id).holds[holdKey{hold.String, hold.Valid}] = c
		return nil
	}); err != nil {
		return nil, err
	}
	// The title's three sources (firstText, createdTitle, latestRename): a
	// probe (Claude Code's startup quota check, marked probe: true) never
	// names one. SQLite takes the bare column from the row MAX(seq) or
	// MIN(seq) picked.
	for _, t := range []struct {
		q   string
		set func(*sessionFold, atSeq[string])
	}{
		{firstText, func(x *sessionFold, v atSeq[string]) { x.firstText = v }},
		{createdTitle, func(x *sessionFold, v atSeq[string]) { x.createdTitle = v }},
		{latestRename, func(x *sessionFold, v atSeq[string]) { x.rename = v }},
	} {
		if err := each(t.q+` AND `+inRange+` GROUP BY session`, func(rows *sql.Rows) error {
			var id string
			var v atSeq[string]
			if err := rows.Scan(&id, &v.v, &v.seq); err != nil {
				return err
			}
			t.set(f.session(id), v)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	// The latest session.archived decides whether a session is archived, and
	// when. archived 0 (the un-archive) leaves it not archived.
	if err := each(latestArchived+` AND `+inRange+` GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var v atSeq[[2]int64]
		if err := rows.Scan(&id, &v.v[0], &v.v[1], &v.seq); err != nil {
			return err
		}
		f.session(id).archived = v
		return nil
	}); err != nil {
		return nil, err
	}
	// A session can take its next turn when AgentBus made it (madeHere):
	// AgentBus builds each turn's context from its own record (own replay,
	// or the earlier turns as text), so no vendor's resume_id is needed,
	// and a session whose turns so far ran no model (a shell turn)
	// continues too. A session AgentBus did not make, one first seen from
	// a terminal, can when a run.ended gave it a resume_id.
	if err := each(`SELECT session, MAX(kind = 'session.created' AND json_extract(data, '$.workspace') = session) FROM events
		WHERE `+inRange+` AND ((`+madeHere+`)
			OR (kind = 'run.ended' AND json_extract(data, '$.resume_id') IS NOT NULL)) GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var own bool
		if err := rows.Scan(&id, &own); err != nil {
			return err
		}
		y := f.session(id)
		y.continues, y.ownPlace = true, own
		return nil
	}); err != nil {
		return nil, err
	}
	if err := each(`SELECT json_extract(data, '$.all_sessions'), json_extract(data, '$.sessions')
		FROM events WHERE `+inRange+` AND kind = 'events.dropped'`, func(rows *sql.Rows) error {
		var all sql.NullInt64
		var list sql.NullString
		if err := rows.Scan(&all, &list); err != nil {
			return err
		}
		if all.Int64 == 1 {
			f.dropAll = true
		}
		for _, id := range decodeList(list.String) {
			f.dropped[id] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	// Each session's workspace: the latest its session.created or turn.started
	// events name, or (none named) the session's own id, which is a migrated
	// session's workspace id. session.created carries it for a session with no
	// turn yet.
	if err := each(`SELECT session, json_extract(data, '$.workspace'), MAX(seq) FROM events
		WHERE `+inRange+` AND kind IN ('session.created', 'turn.started') AND COALESCE(json_extract(data, '$.workspace'), '') <> ''
		GROUP BY session`, func(rows *sql.Rows) error {
		var id string
		var v atSeq[string]
		if err := rows.Scan(&id, &v.v, &v.seq); err != nil {
			return err
		}
		f.session(id).workspace = v
		return nil
	}); err != nil {
		return nil, err
	}
	// A workspace's mode: its latest workspace.created's sandbox.
	if err := each(`SELECT json_extract(data, '$.workspace'), COALESCE(json_extract(data, '$.sandbox'), 0), MAX(seq) FROM events
		WHERE `+inRange+` AND kind = 'workspace.created' GROUP BY json_extract(data, '$.workspace')`, func(rows *sql.Rows) error {
		var ws string
		var sandbox int
		var seq int64
		if err := rows.Scan(&ws, &sandbox, &seq); err != nil {
			return err
		}
		f.sandbox[ws] = atSeq[string]{seq, modeOf(sandbox != 0)}
		return nil
	}); err != nil {
		return nil, err
	}
	return f, nil
}

// ownHarness is the harness of a session's agent id: the one its session.agent
// names (h, from 0.6.15 on); else the id itself when it is a harness name (a
// default agent, or shell); else, for a saved agent of a session.agent from
// 0.6.14, the harness of the session's latest turn on that agent (ran). ""
// for a session with no agent.
func ownHarness(id, h string, ran map[string]atSeq[string]) string {
	switch {
	case id == "":
		return ""
	case h != "":
		return h
	}
	if _, ok := harness.Get(id); ok {
		return id
	}
	return ran[id].v
}
