package store

// Where each searched piece is (issue #782): the other half of the search
// index. search_index says which pieces may hold a word; these tables say
// where a session carried them, so a search goes from the word to its pieces
// to this session's places, and reads no call's piece list. Before, every
// page read and parsed the list of every call of the session: 18 to 20 s at
// 15,779 calls, 2.9 million entries naming 60,000 pieces.
//
//   - search_index_places: one row per session and different searched piece
//     (an item of a codex reply is one too), at its first place: the first
//     call, in the order the calls were made, that carried it.
//   - search_index_events: one row per event whose text is searched.
//   - search_index_texts: those texts, in an FTS5 table shaped as
//     search_index is, by the event's seq.
//   - search_index_calls: a call's two events, which order its places.
//
// They are a helper, never a second source of truth, as search_index is. All
// of them are one fold of the record (placeFold), and meta's search_places
// row says how far it has read: the events up to a seq, and the calls and
// replies up to a rowid. The feeder folds the next batch and writes it, in
// the background. Search folds what is past the mark itself, for its one
// session, in memory, and lays it over the rows. So a piece just kept is
// found at once, a half filled index loses no hit, and nothing is written
// with a call, a reply or an event. A row an older AgentBus adds to the same
// file is past the mark too, and is folded when this one runs again.
//
// The fold is driven by the events. A call has a place from the moment its
// model.requested is stored, so folding that event places the call and its
// reply when they are kept by then. The calls and replies streams are for
// those kept later, so they start at the newest row there is when the tables
// are made: every older one is reached from its event.
//
// A place only ever moves to an earlier call: a call's order (its first
// model.requested) and its list never change. So one row is enough, and
// folding anything twice changes nothing. What deletes a row drops the mark
// (resetSearch), and the tables are filled from the start.
//
// A kept call or reply wakes the feeder. An event does not, as each batch is
// a write of its own: placeWakeEvents of them do, so what a search folds
// itself stays small.
//
// Prior art: a search engine's postings, which name the documents of a term
// and are kept apart from the documents, with an in-memory segment for what
// is not flushed yet (Lucene's near-real-time readers).

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
)

// searchPlacesVersion is the tables' shape: a change to what they hold, to
// foldText or to which events are searched raises it, and they are filled
// again.
const searchPlacesVersion = 1

// placeWakeEvents is how many events past the mark wake the feeder.
const placeWakeEvents = 1000

// placeBounds are the bounds a test makes small, to stop a fill at every
// stage and to walk a small session as a large one is.
type placeBounds struct {
	// batch is how many events, calls and replies one feeder batch looks at.
	batch int
	// rare is up to how many matching pieces are looked up one by one. With
	// more, the session's places are walked from the newest, and the index is
	// asked about each run of them: a page fills soon.
	rare int
	// chunk is how many places, or events, a walk reads at a time.
	chunk int
}

var searchPlaceBounds = placeBounds{batch: 2000, rare: 2000, chunk: 512}

// What else bounds one feeder batch: the calls it places, and the rows and
// text it writes under the writer's lock. One call is never split.
const (
	placeBatchCalls  = 128
	placeBatchPlaces = 2000
	placeBatchBytes  = 2 << 20
)

// The tables' names start with search_index_, so a rewrite of the record
// leaves them out (leftOut), an older AgentBus's too: they name pieces and
// calls by rowid, and the copy's rowids are its own.
var searchPlacesTables = []struct{ name, sql string }{
	// made and pos are the place's order among all the session's: the seq of
	// the call's model.requested, then the place in the call. seq and sub are
	// the hit's key (search.go). piece is the rowid of the piece to read, and
	// item the reply item in it, or -1.
	{"search_index_places", `CREATE TABLE search_index_places (
	session TEXT NOT NULL, seq INTEGER NOT NULL, sub INTEGER NOT NULL,
	hash BLOB NOT NULL, made INTEGER NOT NULL, pos INTEGER NOT NULL,
	piece INTEGER NOT NULL, item INTEGER NOT NULL,
	reply INTEGER NOT NULL, kind TEXT NOT NULL, label TEXT NOT NULL,
	PRIMARY KEY (session, seq, sub)) WITHOUT ROWID;
	CREATE UNIQUE INDEX search_index_places_hash ON search_index_places(session, hash);
	CREATE INDEX search_index_places_piece ON search_index_places(session, piece)`},
	{"search_index_events", `CREATE TABLE search_index_events (
	session TEXT NOT NULL, seq INTEGER NOT NULL, kind TEXT NOT NULL,
	turn TEXT NOT NULL, call TEXT NOT NULL, size INTEGER NOT NULL,
	PRIMARY KEY (session, seq)) WITHOUT ROWID;
	CREATE INDEX search_index_events_call ON search_index_events(session, call) WHERE kind = 'model.responded'`},
	{"search_index_texts", `CREATE VIRTUAL TABLE search_index_texts USING fts5(text, content='', columnsize=0, detail=none, tokenize='trigram case_sensitive 1')`},
	// refs is how many pieces the call's request has, or -1 while the call is
	// not placed; replied says its reply is.
	{"search_index_calls", `CREATE TABLE search_index_calls (
	session TEXT NOT NULL, exchange TEXT NOT NULL,
	requested INTEGER NOT NULL, responded INTEGER NOT NULL,
	refs INTEGER NOT NULL, replied INTEGER NOT NULL,
	PRIMARY KEY (session, exchange)) WITHOUT ROWID`},
}

// querier is a snapshot to read: a read transaction.
type querier interface {
	Query(string, ...any) (*sql.Rows, error)
	QueryRow(string, ...any) *sql.Row
}

// placeMark is how far the fold has read: every event up to a seq, every
// call and reply up to a rowid. topCall and topReply are the highest rowids
// of a call and a reply it has placed: search_index can filter the places
// only while it has read that far (it may have been dropped and be filling).
type placeMark struct{ event, call, reply, topCall, topReply int64 }

// noPlaces is the mark of a record with no tables: the events lead to every
// call and reply there is.
var noPlaces = placeMark{call: math.MaxInt64, reply: math.MaxInt64}

// readPlaceMark reads the mark. ok is false when the tables are not there,
// or are another version's.
func readPlaceMark(q querier) (m placeMark, ok bool, err error) {
	var v string
	err = q.QueryRow(`SELECT value FROM meta WHERE key = 'search_places'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return noPlaces, false, nil
	}
	if err != nil {
		return noPlaces, false, fmt.Errorf("store: search places: %w", err)
	}
	var version int
	if n, err := fmt.Sscan(v, &version, &m.event, &m.call, &m.reply, &m.topCall, &m.topReply); err != nil || n != 6 || version != searchPlacesVersion {
		return noPlaces, false, nil
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table'
		AND name IN ('search_index_places', 'search_index_events', 'search_index_texts', 'search_index_calls')`).Scan(&n); err != nil {
		return noPlaces, false, fmt.Errorf("store: search places: %w", err)
	}
	if n != len(searchPlacesTables) {
		return noPlaces, false, nil
	}
	return m, true, nil
}

func writePlaceMark(tx *sql.Tx, m placeMark) error {
	_, err := tx.Exec(`INSERT INTO meta(key, value) VALUES('search_places', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		fmt.Sprint(searchPlacesVersion, " ", m.event, " ", m.call, " ", m.reply, " ", m.topCall, " ", m.topReply))
	return err
}

// ensureSearchPlaces makes the tables when they are not this build's.
func (s *Store) ensureSearchPlaces() error {
	if _, ok, err := readPlaceMark(s.r); err != nil || ok {
		return err
	}
	return s.write("search places", func(tx *sql.Tx) error {
		for _, t := range searchPlacesTables {
			if _, err := tx.Exec(`DROP TABLE IF EXISTS ` + t.name + `; ` + t.sql); err != nil {
				return err
			}
		}
		var m placeMark
		if err := tx.QueryRow(`SELECT (SELECT COALESCE(MAX(rowid), 0) FROM calls), (SELECT COALESCE(MAX(rowid), 0) FROM replies)`).
			Scan(&m.call, &m.reply); err != nil {
			return err
		}
		return writePlaceMark(tx, m)
	})
}

// write runs f in one transaction under the writer's lock.
func (s *Store) write(what string, f func(*sql.Tx) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	tx, err := s.w.Begin()
	if err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := f(tx); err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: %s: %w", what, err)
	}
	return nil
}

// inSession names a call or a piece within its session.
type inSession struct{ session, name string }

// place is where a session first carried a piece.
type place struct {
	at     key    // the hit's key
	order  key    // its order among the session's places
	hash   string // the piece, or the reply item, it is the place of
	source string // the hash of the piece to read: a reply item's is its reply
	item   int
	reply  bool
	kind   string
	label  string
}

// placeRow is a place with the key its row has, when it has one.
type placeRow struct {
	place
	old    key
	stored bool
	dirty  bool
}

// placeCall is a call's row.
type placeCall struct {
	requested, responded int64
	refs                 int
	replied              bool
	dirty                bool
}

// placeEvent is an event whose text is searched.
type placeEvent struct {
	session string
	candidate
	size int
	text string // folded, for the feeder only
}

// placeFold folds the record past a mark into what the tables lack. It only
// reads. The feeder's fold takes every session and stops at a batch's bounds;
// a search's takes its one session, with no bound.
type placeFold struct {
	q       querier
	feeder  bool
	batch   int    // the feeder's bound on rows
	session string // a search's
	stored  bool   // the tables are there to be read
	mark    placeMark
	// indexed is how far search_index has read. The feeder places no call
	// or reply past it, so every place's piece is in it.
	indexed indexMark

	calls  map[inSession]*placeCall
	places map[inSession]*placeRow
	// dirty lists the places to write, in the order they were first changed.
	dirty  []inSession
	events map[int64]*placeEvent
	// replies are, of events, the model.responded of each call.
	replies map[inSession][]int64
	// gone are the rows of events that are searched as a reply after all.
	gone   map[inSession][]int64
	placed int // calls placed
	size   int // the text read
}

func newPlaceFold(q querier, stored bool, mark placeMark) *placeFold {
	return &placeFold{q: q, stored: stored, mark: mark,
		indexed: indexMark{math.MaxInt64, math.MaxInt64},
		calls:   map[inSession]*placeCall{}, places: map[inSession]*placeRow{},
		events: map[int64]*placeEvent{}, replies: map[inSession][]int64{}, gone: map[inSession][]int64{}}
}

// full says a feeder's batch holds enough.
func (f *placeFold) full() bool {
	return f.feeder && (f.placed >= placeBatchCalls || len(f.dirty) >= placeBatchPlaces || f.size >= placeBatchBytes)
}

// errNotIndexed stops a batch at a call search_index has not read.
var errNotIndexed = errors.New("store: search places: past the search index")

// The events a search reads something of: a call's two, and those with text.
// A session's are found by its kinds, never by reading each event.
const (
	placeKinds      = `(kind IN ('model.requested', 'model.responded', 'turn.started') OR (kind >= 'x.' AND kind < 'x/'))`
	placeEventsSQL  = `SELECT seq, session, kind, turn, COALESCE(json_extract(data, '$.exchange'), '') FROM events WHERE seq > ? AND seq <= ? AND ` + placeKinds + ` ORDER BY seq`
	placeSessionSQL = placeSessionCols + `kind IN ('model.requested', 'model.responded', 'turn.started') AND seq > ?2
		UNION ALL ` + placeSessionCols + `kind >= 'x.' AND kind < 'x/' AND seq > ?2 ORDER BY seq`
	placeSessionCols = `SELECT seq, session, kind, turn, COALESCE(json_extract(data, '$.exchange'), '') FROM events INDEXED BY events_session_kind WHERE session = ?1 AND `
	placeCallsSQL    = `SELECT rowid, session, exchange FROM calls NOT INDEXED WHERE rowid > ? ORDER BY rowid LIMIT ?`
	placeRepliesSQL  = `SELECT r.rowid, c.session, r.exchange FROM replies r NOT INDEXED LEFT JOIN calls c ON c.exchange = r.exchange WHERE r.rowid > ? ORDER BY r.rowid LIMIT ?`
	// A search's own reads of the same: its session's calls alone, by their
	// index. The record's tail may hold every other session's.
	placeSessionCallsSQL   = `SELECT rowid, session, exchange FROM calls INDEXED BY calls_session WHERE session = ? AND rowid > ? ORDER BY rowid`
	placeSessionRepliesSQL = `SELECT r.rowid, c.session, r.exchange FROM calls c INDEXED BY calls_session CROSS JOIN replies r ON r.exchange = c.exchange WHERE c.session = ? AND r.rowid > ? ORDER BY r.rowid`
	placeByHashSQL         = `SELECT seq, sub, made, pos FROM search_index_places WHERE session = ? AND hash = ?`
	placeColumns           = `seq, sub, made, piece, item, reply, kind, label`
	placesByPieceSQL       = `SELECT ` + placeColumns + ` FROM search_index_places INDEXED BY search_index_places_piece WHERE session = ? AND piece = ?`
	placesBeforeSQL        = `SELECT ` + placeColumns + ` FROM search_index_places WHERE session = ? AND (seq, sub) < (?, ?) ORDER BY seq DESC, sub DESC LIMIT ?`
	placesSpanSQL          = `SELECT (SELECT MIN(piece) FROM search_index_places WHERE session = ?1), (SELECT MAX(piece) FROM search_index_places WHERE session = ?1)`
	placeEventsBefore      = `SELECT seq, kind, turn, call, size FROM search_index_events WHERE session = ? AND seq < ? ORDER BY seq DESC LIMIT ?`
)

// run folds what is past the mark, the feeder up to its bounds, and moves
// the mark.
func (f *placeFold) run() error {
	err := f.foldEvents()
	if err == nil {
		err = f.foldKept(placeCallsSQL, placeSessionCallsSQL, &f.mark.call)
	}
	if err == nil {
		err = f.foldKept(placeRepliesSQL, placeSessionRepliesSQL, &f.mark.reply)
	}
	if errors.Is(err, errNotIndexed) {
		return nil // the mark is before it
	}
	return err
}

func (f *placeFold) foldEvents() error {
	type ev struct {
		seq                           int64
		session, kind, turn, exchange string
	}
	var evs []ev
	var rows *sql.Rows
	var err error
	hi := int64(0)
	if !f.feeder {
		rows, err = f.q.Query(placeSessionSQL, f.session, f.mark.event)
	} else {
		if err := f.q.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM events`).Scan(&hi); err != nil {
			return err
		}
		hi = max(f.mark.event, min(hi, f.mark.event+int64(f.batch)))
		rows, err = f.q.Query(placeEventsSQL, f.mark.event, hi)
	}
	if err != nil {
		return err
	}
	defer rows.Close()
	// A call's reply is ordered by its model.responded: known ahead, the
	// reply is placed once, not placed and then moved.
	responded := map[inSession]int64{}
	for rows.Next() {
		var e ev
		if err := rows.Scan(&e.seq, &e.session, &e.kind, &e.turn, &e.exchange); err != nil {
			return err
		}
		x := inSession{e.session, e.exchange}
		if e.kind == string(event.ModelResponded) && e.exchange != "" && responded[x] == 0 {
			responded[x] = e.seq
		}
		evs = append(evs, e)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, e := range evs {
		if f.full() {
			return nil
		}
		x := inSession{e.session, e.exchange}
		replied := false
		if e.exchange != "" && e.kind != string(event.TurnStarted) && !strings.HasPrefix(e.kind, "x.") {
			c, err := f.call(x)
			if err != nil {
				return err
			}
			if c.requested == 0 && e.kind == string(event.ModelRequested) {
				c.requested, c.dirty = e.seq, true
			}
			if c.responded == 0 && responded[x] != 0 {
				c.responded, c.dirty = responded[x], true
				if c.replied {
					c.replied = false // placed by its request: it moves
				}
			}
			if err := f.touch(x, c); err != nil {
				return err
			}
			replied = c.replied
		}
		if e.kind != string(event.ModelRequested) && !(e.kind == string(event.ModelResponded) && replied) {
			if err := f.text(e.session, candidate{key: key{seq: e.seq}, source: "event", turn: e.turn, call: e.exchange, kind: e.kind}); err != nil {
				return err
			}
		}
		f.mark.event = e.seq
	}
	if f.feeder && !f.full() {
		f.mark.event = hi
	}
	return nil
}

// foldKept places the calls, or the replies, kept past the mark whose
// model.requested was folded before them: the feeder every session's, a
// search its own session's.
func (f *placeFold) foldKept(feeder, search string, mark *int64) error {
	query, args := feeder, []any{*mark, f.batch}
	if !f.feeder {
		query, args = search, []any{f.session, *mark}
	}
	rows, err := f.q.Query(query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	type kept struct {
		id int64
		x  inSession
	}
	var ks []kept
	for rows.Next() {
		var k kept
		var session sql.NullString
		if err := rows.Scan(&k.id, &session, &k.x.name); err != nil {
			return err
		}
		k.x.session = session.String
		ks = append(ks, k)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows.Close()
	for _, k := range ks {
		if f.full() {
			return nil
		}
		c, err := f.call(k.x)
		if err != nil {
			return err
		}
		if err := f.touch(k.x, c); err != nil {
			return err
		}
		*mark = k.id
	}
	return nil
}

// call is the row of x: folded, stored, or a new one.
func (f *placeFold) call(x inSession) (*placeCall, error) {
	if c := f.calls[x]; c != nil {
		return c, nil
	}
	c := &placeCall{refs: -1}
	if f.stored {
		err := f.q.QueryRow(`SELECT requested, responded, refs, replied FROM search_index_calls WHERE session = ? AND exchange = ?`, x.session, x.name).
			Scan(&c.requested, &c.responded, &c.refs, &c.replied)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	f.calls[x] = c
	return c, nil
}

// touch places what is kept of x and not placed yet: its request's pieces,
// then its reply. A call with no model.requested has no place.
func (f *placeFold) touch(x inSession, c *placeCall) error {
	if c.requested == 0 || c.refs >= 0 && c.replied {
		return nil
	}
	if c.refs < 0 {
		var id int64
		var list string
		err := f.q.QueryRow(`SELECT rowid, pieces FROM calls WHERE exchange = ? AND session = ?`, x.name, x.session).Scan(&id, &list)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if id > f.indexed.call {
			return errNotIndexed
		}
		var refs []pieceRef
		if json.Unmarshal([]byte(list), &refs) != nil {
			refs = nil // as search_index reads it: no pieces
		}
		for n, r := range refs {
			if !searchedRef(r) {
				continue
			}
			at := key{c.requested, n + 1}
			if err := f.put(x.session, place{at: at, order: at, hash: r.Hash, source: r.Hash, item: -1, kind: r.Kind, label: r.Label}); err != nil {
				return err
			}
		}
		c.refs, c.dirty = len(refs), true
		f.mark.topCall = max(f.mark.topCall, id)
		f.placed++
	}
	if c.replied {
		return nil
	}
	var id int64
	var hash string
	err := f.q.QueryRow(`SELECT rowid, hash FROM replies WHERE exchange = ?`, x.name).Scan(&id, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if id > f.indexed.reply {
		return errNotIndexed
	}
	data, err := pieceBytes(f.q, hash)
	if err != nil {
		return err
	}
	f.size += len(data)
	order := key{c.requested, c.refs + 1}
	at := order
	if c.responded != 0 {
		at = key{c.responded, 0}
	}
	if items, list := splitReply(data); !list {
		err = f.put(x.session, place{at: at, order: order, hash: hash, source: hash, item: -1, reply: true, kind: body.Message, label: "assistant"})
	} else {
		// A codex reply is a list of output items, and a later request
		// carries them one by one (own replay sends them back byte for
		// byte). Each item has a place of its own, under the hash a request
		// piece of the same bytes has, so it is searched once, and an item
		// carrying tool definitions is left out as in a request.
		for i, it := range items {
			label := itemLabel(it)
			if toolItems[label] {
				continue
			}
			if err = f.put(x.session, place{at: key{at.seq, at.sub + i}, order: key{order.seq, order.sub + i},
				hash: body.Piece{JSON: it}.Hash(), source: hash, item: i, reply: true, kind: body.InputItem, label: label}); err != nil {
				break
			}
		}
	}
	if err != nil {
		return err
	}
	c.replied, c.dirty = true, true
	f.mark.topReply = max(f.mark.topReply, id)
	return f.hide(x)
}

// put gives a piece its place when it has none, or a later one. The same
// place with another key is a reply whose model.responded came: it moves.
func (f *placeFold) put(session string, p place) error {
	k := inSession{session, p.hash}
	r := f.places[k]
	if r == nil {
		r = &placeRow{}
		if f.stored {
			h, err := hex.DecodeString(p.hash)
			if err != nil {
				return err
			}
			err = f.q.QueryRow(placeByHashSQL, session, h).Scan(&r.old.seq, &r.old.sub, &r.order.seq, &r.order.sub)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			r.stored = err == nil
			r.at = r.old
		}
		f.places[k] = r
	}
	if (r.stored || r.dirty) && (r.order.less(p.order) || r.order == p.order && r.at == p.at) {
		return nil
	}
	if !r.dirty {
		f.dirty = append(f.dirty, k)
	}
	r.place, r.dirty = p, true
	return nil
}

// text adds an event with text to search.
func (f *placeFold) text(session string, c candidate) error {
	// json_type, not a comparison of the text: SQLite's text functions stop
	// at a NUL, which a prompt can hold.
	var data string
	err := f.q.QueryRow(`SELECT data FROM events WHERE seq = ? AND json_type(data, '$.text') = 'text'`, c.seq).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	e := &placeEvent{session: session, candidate: c, size: len(data)}
	if f.feeder {
		text, _ := eventText([]byte(data))
		e.text = foldText(text)
		f.size += len(data)
	}
	f.events[c.seq] = e
	if c.kind == string(event.ModelResponded) {
		x := inSession{session, c.call}
		f.replies[x] = append(f.replies[x], c.seq)
	}
	return nil
}

// hide takes away the model.responded texts of x: its reply is searched.
func (f *placeFold) hide(x inSession) error {
	for _, seq := range f.replies[x] {
		delete(f.events, seq)
	}
	if !f.stored {
		return nil
	}
	rows, err := f.q.Query(`SELECT seq FROM search_index_events WHERE session = ? AND call = ? AND kind = 'model.responded'`, x.session, x.name)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var seq int64
		if err := rows.Scan(&seq); err != nil {
			return err
		}
		f.gone[x] = append(f.gone[x], seq)
	}
	return rows.Err()
}

// placeBatch folds the next batch into the tables, and says whether it
// moved. It reads with no lock held; the lock is taken to write.
func (s *Store) placeBatch() (more bool, err error) {
	if err := s.ensureSearchPlaces(); err != nil {
		return false, err
	}
	f, from, err := s.foldBatch()
	if err != nil {
		return false, fmt.Errorf("store: search places: %w", err)
	}
	if f == nil {
		return false, nil
	}
	if f.mark == from {
		s.mu.Lock()
		s.placesTo = from.event
		s.mu.Unlock()
		return false, nil
	}
	err = s.write("search places", func(tx *sql.Tx) error {
		// Only one feeder moves the mark. One moved meanwhile makes this
		// batch's work be done again.
		if now, ok, err := readPlaceMark(tx); err != nil || !ok || now != from {
			return err
		}
		s.placesTo = f.mark.event // write holds the lock
		return f.writeTo(tx)
	})
	if err != nil {
		s.mu.Lock()
		s.placesTo = 0 // not written: the next event wakes the feeder
		s.mu.Unlock()
	}
	return err == nil, err
}

// foldBatch is the fold of the next batch, from one snapshot; nil when
// search_index is not there to go before it.
func (s *Store) foldBatch() (*placeFold, placeMark, error) {
	tx, err := s.r.Begin()
	if err != nil {
		return nil, placeMark{}, err
	}
	defer func() { _ = tx.Rollback() }()
	from, ok, err := readPlaceMark(tx)
	if err != nil || !ok {
		return nil, from, err
	}
	version, indexed, err := readMark(tx)
	if err != nil || version != searchIndexVersion {
		return nil, from, err
	}
	f := newPlaceFold(tx, true, from)
	f.feeder, f.batch = true, s.placeBounds.batch
	f.indexed = indexed
	return f, from, f.run()
}

// writeTo writes the fold and its mark.
func (f *placeFold) writeTo(tx *sql.Tx) error {
	del, err := tx.Prepare(`DELETE FROM search_index_places WHERE session = ? AND seq = ? AND sub = ?`)
	if err != nil {
		return err
	}
	defer del.Close()
	ins, err := tx.Prepare(`INSERT INTO search_index_places(session, seq, sub, hash, made, pos, piece, item, reply, kind, label)
		VALUES(?, ?, ?, ?, ?, ?, (SELECT rowid FROM pieces WHERE hash = ?), ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	// The moved rows go first: one may take the key another leaves.
	for _, k := range f.dirty {
		if r := f.places[k]; r.stored {
			if _, err := del.Exec(k.session, r.old.seq, r.old.sub); err != nil {
				return err
			}
		}
	}
	for _, k := range f.dirty {
		r := f.places[k]
		h, err := hex.DecodeString(r.hash)
		if err != nil {
			return err
		}
		if _, err := ins.Exec(k.session, r.at.seq, r.at.sub, h, r.order.seq, r.order.sub, r.source, r.item, r.reply, r.kind, r.label); err != nil {
			return err
		}
	}
	for x, c := range f.calls {
		if !c.dirty {
			continue
		}
		if _, err := tx.Exec(`INSERT INTO search_index_calls(session, exchange, requested, responded, refs, replied) VALUES(?, ?, ?, ?, ?, ?)
			ON CONFLICT(session, exchange) DO UPDATE SET requested = excluded.requested, responded = excluded.responded, refs = excluded.refs, replied = excluded.replied`,
			x.session, x.name, c.requested, c.responded, c.refs, c.replied); err != nil {
			return err
		}
	}
	for x, seqs := range f.gone {
		for _, seq := range seqs {
			// Its text stays in search_index_texts, which nothing leads to.
			if _, err := tx.Exec(`DELETE FROM search_index_events WHERE session = ? AND seq = ?`, x.session, seq); err != nil {
				return err
			}
		}
	}
	seqs := make([]int64, 0, len(f.events))
	for seq := range f.events {
		seqs = append(seqs, seq)
	}
	slices.Sort(seqs) // FTS5 takes rowids in order
	for _, seq := range seqs {
		e := f.events[seq]
		if _, err := tx.Exec(`INSERT INTO search_index_events(session, seq, kind, turn, call, size) VALUES(?, ?, ?, ?, ?, ?)`,
			e.session, seq, e.kind, e.turn, e.call, e.size); err != nil {
			return err
		}
		if e.text != "" {
			if _, err := tx.Exec(`INSERT INTO search_index_texts(rowid, text) VALUES(?, ?)`, seq, e.text); err != nil {
				return err
			}
		}
	}
	return writePlaceMark(tx, f.mark)
}

// Reading the places of one session, newest first.

// placeGap parts two runs of rows: the index is asked about each run's
// rowids apart, so one old row among new ones does not make it read every
// match between them.
const placeGap = 4096

// candidates gives what a search reads, newest first: the places and events
// of the tables, with the fold of what is past their mark laid over them.
type candidates struct {
	q       querier
	s       *Store
	session string
	grams   string // the index's query, or "" when it cannot say
	// filtered: search_index has read every place's piece.
	filtered bool

	over    []candidate // the fold's, newest first
	hidden  map[key]bool
	noEvent map[int64]bool

	places, events         []candidate
	placesAt               key
	eventsAt               int64
	placesDone, eventsDone bool
}

// newCandidates reads, from the snapshot q, what session holds before a
// cursor.
func (s *Store) newCandidates(q querier, session, query string, before key) (*candidates, error) {
	mark, stored, err := readPlaceMark(q)
	if err != nil {
		return nil, err
	}
	f := newPlaceFold(q, stored, mark)
	f.session = session
	if err := f.run(); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	c := &candidates{q: q, s: s, session: session, hidden: map[key]bool{}, noEvent: map[int64]bool{},
		placesAt: before, eventsAt: before.seq, placesDone: !stored, eventsDone: !stored}
	if before.sub > 0 && before.seq < math.MaxInt64 {
		c.eventsAt++ // an event's sub is 0
	}
	if folded := foldText(query); len([]rune(folded)) >= 3 {
		c.grams = trigramQuery(folded)
	}
	version, indexed, err := readMark(q)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	var tables int
	if err := q.QueryRow(searchIndexThereSQL).Scan(&tables); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	c.filtered = tables == 2 && c.grams != "" && version == searchIndexVersion && indexed.call >= mark.topCall && indexed.reply >= mark.topReply

	// The fold's own places are filtered by the piece, as it may not be
	// indexed yet.
	hashes := make([]string, 0, len(f.dirty))
	asked := map[string]bool{}
	for _, k := range f.dirty {
		if h := f.places[k].source; !asked[h] {
			asked[h] = true
			hashes = append(hashes, h)
		}
	}
	filter := s.searchFilter(q, query, hashes)
	for _, k := range f.dirty {
		r := f.places[k]
		if r.stored {
			c.hidden[r.old] = true
		}
		if r.at.less(before) && !filter.skips(r.source) {
			c.over = append(c.over, candidate{key: r.at, source: sourceOf(r.reply), made: r.order.seq,
				piece: r.order.sub - 1, item: r.item, hash: r.source, kind: r.kind, label: r.label})
		}
	}
	for _, seqs := range f.gone {
		for _, seq := range seqs {
			c.noEvent[seq] = true
		}
	}
	for _, e := range f.events {
		if e.key.less(before) {
			c.over = append(c.over, e.candidate)
		}
	}
	slices.SortFunc(c.over, newestFirst)
	if c.filtered && !c.placesDone {
		if err := c.rare(before); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func newestFirst(a, b candidate) int {
	switch {
	case b.key.less(a.key):
		return -1
	case a.key.less(b.key):
		return 1
	}
	return 0
}

func sourceOf(reply bool) string {
	if reply {
		return "reply"
	}
	return "request"
}

// matches lists the rowids of an index table that may hold the query, from
// lo to hi: at most limit of them, -1 for all.
func (c *candidates) matches(table string, lo, hi int64, limit int) ([]int64, error) {
	rows, err := c.q.Query(`SELECT rowid FROM `+table+` WHERE `+table+` MATCH ? AND rowid >= ? AND rowid <= ? LIMIT ?`, c.grams, lo, hi, limit)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
		if c.s.indexMatchRead != nil {
			c.s.indexMatchRead()
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	return out, nil
}

// mayHold says which of ids, rows of an index table, may hold the query. It
// asks about each run of them apart (placeGap).
func (c *candidates) mayHold(table string, ids []int64) (map[int64]bool, error) {
	may := map[int64]bool{}
	ids = slices.Clone(ids)
	slices.Sort(ids)
	for i := 0; i < len(ids); {
		j := i + 1
		for j < len(ids) && ids[j]-ids[j-1] <= placeGap {
			j++
		}
		found, err := c.matches(table, ids[i], ids[j-1], -1)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			may[id] = true
		}
		i = j
	}
	return may, nil
}

// rare reads every place of the query's pieces, when they are few.
func (c *candidates) rare(before key) error {
	var lo, hi sql.NullInt64
	if err := c.q.QueryRow(placesSpanSQL, c.session).Scan(&lo, &hi); err != nil {
		return fmt.Errorf("store: search: %w", err)
	}
	if !lo.Valid {
		c.placesDone = true
		return nil
	}
	ids, err := c.matches("search_index", lo.Int64, hi.Int64, c.s.placeBounds.rare+1)
	if err != nil || len(ids) > c.s.placeBounds.rare {
		return err
	}
	for _, id := range ids {
		ps, _, err := c.readPlaces(placesByPieceSQL, c.session, id)
		if err != nil {
			return err
		}
		for _, p := range ps {
			if p.key.less(before) && !c.hidden[p.key] {
				c.places = append(c.places, p)
			}
		}
	}
	slices.SortFunc(c.places, newestFirst)
	c.placesDone = true
	return nil
}

func (c *candidates) readPlaces(query string, args ...any) (out []candidate, pieces []int64, err error) {
	rows, err := c.q.Query(query, args...)
	if err != nil {
		return nil, nil, fmt.Errorf("store: search: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p candidate
		var reply bool
		if err := rows.Scan(&p.seq, &p.sub, &p.made, &p.row, &p.item, &reply, &p.kind, &p.label); err != nil {
			return nil, nil, fmt.Errorf("store: search: %w", err)
		}
		p.source, p.piece = sourceOf(reply), p.sub-1
		out, pieces = append(out, p), append(pieces, p.row)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: search: %w", err)
	}
	return out, pieces, nil
}

// morePlaces reads the next chunk of the session's places, those that may
// hold the query.
func (c *candidates) morePlaces() error {
	for len(c.places) == 0 && !c.placesDone {
		ps, pieces, err := c.readPlaces(placesBeforeSQL, c.session, c.placesAt.seq, c.placesAt.sub, c.s.placeBounds.chunk)
		if err != nil {
			return err
		}
		c.placesDone = len(ps) < c.s.placeBounds.chunk
		if len(ps) == 0 {
			return nil
		}
		c.placesAt = ps[len(ps)-1].key
		var may map[int64]bool
		if c.filtered {
			if may, err = c.mayHold("search_index", pieces); err != nil {
				return err
			}
		}
		for _, p := range ps {
			if (!c.filtered || may[p.row]) && !c.hidden[p.key] {
				c.places = append(c.places, p)
			}
		}
	}
	return nil
}

// moreEvents reads the next chunk of the session's events with text. One
// that cannot hold the query is not read, but still counts as if it were
// (candidate.skip), so a page ends where it always did.
func (c *candidates) moreEvents() error {
	for len(c.events) == 0 && !c.eventsDone {
		rows, err := c.q.Query(placeEventsBefore, c.session, c.eventsAt, c.s.placeBounds.chunk)
		if err != nil {
			return fmt.Errorf("store: search: %w", err)
		}
		var es []candidate
		var seqs []int64
		for rows.Next() {
			e := candidate{source: "event"}
			if err := rows.Scan(&e.seq, &e.kind, &e.turn, &e.call, &e.size); err != nil {
				rows.Close()
				return fmt.Errorf("store: search: %w", err)
			}
			es, seqs = append(es, e), append(seqs, e.seq)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("store: search: %w", err)
		}
		c.eventsDone = len(es) < c.s.placeBounds.chunk
		if len(es) == 0 {
			return nil
		}
		c.eventsAt = es[len(es)-1].seq
		var may map[int64]bool
		if c.grams != "" {
			if may, err = c.mayHold("search_index_texts", seqs); err != nil {
				return err
			}
		}
		for _, e := range es {
			if !c.noEvent[e.seq] {
				e.skip = c.grams != "" && !may[e.seq]
				c.events = append(c.events, e)
			}
		}
	}
	return nil
}

// next is the newest candidate not given yet; nil when none is left.
func (c *candidates) next() (*candidate, error) {
	if err := c.morePlaces(); err != nil {
		return nil, err
	}
	if err := c.moreEvents(); err != nil {
		return nil, err
	}
	var from *[]candidate
	for _, l := range []*[]candidate{&c.over, &c.places, &c.events} {
		if len(*l) > 0 && (from == nil || (*from)[0].key.less((*l)[0].key)) {
			from = l
		}
	}
	if from == nil {
		return nil, nil
	}
	next := (*from)[0]
	*from = (*from)[1:]
	if next.source != "event" {
		// The call is named by its model.requested.
		if err := c.q.QueryRow(`SELECT turn, json_extract(data, '$.exchange') FROM events WHERE seq = ?`, next.made).Scan(&next.turn, &next.call); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
	}
	return &next, nil
}
