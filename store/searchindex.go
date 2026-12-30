package store

// The search index (his ruling, 2026-12-10, 0.6.16 recording): a helper of
// Search, never a second source of truth. It says which kept pieces cannot
// hold a query, so Search does not read them; every piece it may hold is read
// and matched as before, by the one matcher (search.go). So Search gives the
// same hits with the index full, empty or half filled; only how much it reads
// changes.
//
// What it holds: the pieces Search reads, and no other (2026-12-14: two
// thirds of the first index was transport copies and tool definitions,
// which Search never reads). Those are a call's messages and input items but
// its tool items (searchedRef), and each kept reply. For each, by the
// piece's rowid, the text Search reads in it (indexText), each character
// folded to one of its case (canon), in an FTS5 table with the trigram
// tokenizer, case sensitive (its own folding is not Go's). The table keeps
// no copy of the text (contentless), no positions (detail=none) and no
// column sizes: it answers only which pieces hold every trigram of a query,
// a fifth of the size of one that keeps positions. A snippet is cut from the
// piece, as before. A query of fewer than three characters cannot use a
// trigram index, and reads every piece, as before. search_indexed lists the
// pieces the index has read, by rowid, so the filter skips no piece the
// index has not read.
//
// How far it is filled is one row of meta, search_index: its version and
// the highest call and reply rowids read, written in the same transaction as
// the rows they cover. A version other than this build's, or no table, is
// no index: the feeder drops what is there, makes the tables again and
// fills them from the start. Dropping either table by hand does the same.
// It names pieces, calls and replies by rowid, and SQLite hands the rowid of
// a deleted row out again. So whatever deletes one, or may move one, drops
// the marks in the same step (resetSearch), and all of it is filled from the
// start. Only a runner's record does that, and it has no index.
//
// Where a session carried each piece is in tables of its own, which the same
// feeder fills after this index (searchplaces.go).
//
// The feeder runs only where it is started (StartSearchIndex: control's
// store), in the background, a batch of calls and replies per transaction
// under the writer's lock, so an append waits for at most one batch. A kept
// call or reply wakes it. Nothing waits for it at startup.
//
// Prior art: SQLite's own FTS5 trigram tokenizer gives LIKE-style substring
// matching from an index; Kubernetes' informer caches and LiteLLM's daily
// spend tables are both rebuildable views beside the rows they come from.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/body"
)

// searchIndexVersion is the index's shape: a change to what it holds,
// indexText or canon raises it, and the feeder fills the index again.
// Version 2 (2026-12-14): searched pieces only, detail=none.
// Version 3: a tool call's input is read whole, whatever its keys are named.
const searchIndexVersion = 3

// searchIndexBatch bounds one feeder transaction: so many calls and so many
// replies, or so many bytes of new pieces.
const (
	searchIndexBatch      = 128
	searchIndexBatchBytes = 8 << 20
)

const (
	searchIndexTable   = `CREATE VIRTUAL TABLE search_index USING fts5(text, content='', columnsize=0, detail=none, tokenize='trigram case_sensitive 1')`
	searchIndexedTable = `CREATE TABLE search_indexed (piece INTEGER PRIMARY KEY)`
)

// searchMaxTrigrams bounds the trigrams a query asks the index for. Any of
// a query's trigrams, all of them or fewer, name every piece that holds it,
// so a long query loses no hit; it reads a few more pieces.
const searchMaxTrigrams = 32

// indexer is the feeder's state: one per store, started once.
type indexer struct {
	wake chan struct{}
	stop chan struct{}
	done chan struct{}
	once sync.Once // closes stop
}

// StartSearchIndex starts the feeder that fills the search index in the
// background, and keeps it filled as pieces are kept. Close stops it. A
// second call does nothing. logf, when set, hears of a batch that failed;
// the next wake tries again.
func (s *Store) StartSearchIndex(logf func(string, ...any)) {
	s.mu.Lock()
	if s.closed || s.idxStopped || s.idx != nil || s.lock == nil {
		s.mu.Unlock()
		return
	}
	ix := &indexer{wake: make(chan struct{}, 1), stop: make(chan struct{}), done: make(chan struct{})}
	s.idx = ix
	s.mu.Unlock()
	ix.wake <- struct{}{}
	go func() {
		defer close(ix.done)
		for {
			select {
			case <-ix.stop:
				return
			case <-ix.wake:
			}
			for {
				more, err := s.indexBatch(0, 0)
				if err == nil {
					// The places go after the pieces they lead to.
					var placed bool
					placed, err = s.placeBatch()
					more = more || placed
				}
				if err != nil {
					if logf != nil && !errors.Is(err, ErrClosed) {
						logf("store.search_index_failed")
					}
					break
				}
				if !more {
					break
				}
				select {
				case <-ix.stop:
					return
				default:
				}
			}
		}
	}()
}

// wakeIndex tells the feeder a piece was kept. It never waits.
func (s *Store) wakeIndex() {
	if ix := s.idx; ix != nil {
		select {
		case ix.wake <- struct{}{}:
		default:
		}
	}
}

// stopIndex stops the feeder and waits for it, before Close takes the lock.
// It may be called more than once, and at once: the stop is closed once.
// After it no feeder starts, so none outlives Close's handles.
func (s *Store) stopIndex() {
	s.mu.Lock()
	ix := s.idx
	s.idxStopped = true
	s.mu.Unlock()
	if ix == nil {
		return
	}
	ix.once.Do(func() { close(ix.stop) })
	<-ix.done
}

// fillSearchIndex fills the index up to call rowid calls and reply rowid
// replies (0: every one, -1: none), at once: a test's way to have it full or half
// filled.
func (s *Store) fillSearchIndex(calls, replies int64) error {
	for {
		more, err := s.indexBatch(calls, replies)
		if err != nil || !more {
			return err
		}
	}
}

// indexMark is how far the index is filled: the highest call and reply
// rowids it has read.
type indexMark struct{ call, reply int64 }

// readMark is the index's version and mark as meta holds them; 0 and none
// for none, or a mark this build cannot read.
func readMark(q querier) (version int, mark indexMark, err error) {
	var v string
	err = q.QueryRow(`SELECT value FROM meta WHERE key = 'search_index'`).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, indexMark{}, nil
	}
	if err != nil {
		return 0, indexMark{}, err
	}
	f := strings.Fields(v)
	if len(f) != 3 {
		return 0, indexMark{}, nil
	}
	version, err1 := strconv.Atoi(f[0])
	c, err2 := strconv.ParseInt(f[1], 10, 64)
	r, err3 := strconv.ParseInt(f[2], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, indexMark{}, nil
	}
	return version, indexMark{c, r}, nil
}

// resetSearch drops the marks of the search index and its places: neither is
// used until the feeder has made them again, and the next event wakes it
// (notify). Called with s.mu held.
func (s *Store) resetSearch(x execer) error {
	s.placesTo = 0
	_, err := x.Exec(`DELETE FROM meta WHERE key IN ('search_index', 'search_places')`)
	return err
}

func writeMark(tx *sql.Tx, m indexMark) error {
	_, err := tx.Exec(`INSERT INTO meta(key, value) VALUES('search_index', ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
		strconv.Itoa(searchIndexVersion)+" "+strconv.FormatInt(m.call, 10)+" "+strconv.FormatInt(m.reply, 10))
	return err
}

// searchedRef says Search reads the piece a call names (searchCandidates):
// a message or an input item, but an item of tool definitions.
func searchedRef(r pieceRef) bool {
	return (r.Kind == body.Message || r.Kind == body.InputItem) && !toolItems[r.Label]
}

// indexBatch indexes the pieces of the next batch of calls and replies past
// the mark, up to call rowid calls and reply rowid replies when they are not
// 0 (-1: none of them), and says whether there may be more.
func (s *Store) indexBatch(calls, replies int64) (more bool, err error) {
	if err := s.ensureSearchIndex(); err != nil {
		return false, err
	}
	_, mark, err := readMark(s.r)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	type row struct {
		id   int64
		text string
	}
	var batch []row
	next := mark
	size := 0
	seen := map[string]bool{}
	// add reads the piece named hash when the index has not read it.
	add := func(hash string) error {
		if seen[hash] {
			return nil
		}
		seen[hash] = true
		var id int64
		var b []byte
		err := s.r.QueryRow(`SELECT p.rowid, p.bytes FROM pieces p WHERE p.hash = ?
			AND NOT EXISTS (SELECT 1 FROM search_indexed i WHERE i.piece = p.rowid)`, hash).Scan(&id, &b)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		size += len(b)
		batch = append(batch, row{id, indexText(b)})
		return nil
	}
	upTo := func(hi int64) int64 {
		if hi != 0 {
			return hi // -1: none
		}
		return 1<<63 - 1
	}
	rows, err := s.r.Query(`SELECT rowid, pieces FROM calls WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`,
		mark.call, upTo(calls), searchIndexBatch)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	type call struct {
		id   int64
		refs []pieceRef
	}
	var cs []call
	for rows.Next() {
		var c call
		var list string
		if err := rows.Scan(&c.id, &list); err != nil {
			rows.Close()
			return false, fmt.Errorf("store: search index: %w", err)
		}
		if json.Unmarshal([]byte(list), &c.refs) != nil {
			c.refs = nil // a list this build cannot read: Search reads none of it either
		}
		cs = append(cs, c)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	for _, c := range cs {
		if size >= searchIndexBatchBytes {
			break
		}
		for _, r := range c.refs {
			if !searchedRef(r) {
				continue
			}
			if err := add(r.Hash); err != nil {
				return false, fmt.Errorf("store: search index: %w", err)
			}
		}
		next.call = c.id
	}
	type reply struct {
		id   int64
		hash string
	}
	var rs []reply
	rows, err = s.r.Query(`SELECT rowid, hash FROM replies WHERE rowid > ? AND rowid <= ? ORDER BY rowid LIMIT ?`,
		mark.reply, upTo(replies), searchIndexBatch)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	for rows.Next() {
		var r reply
		if err := rows.Scan(&r.id, &r.hash); err != nil {
			rows.Close()
			return false, fmt.Errorf("store: search index: %w", err)
		}
		rs = append(rs, r)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	for _, r := range rs {
		if size >= searchIndexBatchBytes {
			break
		}
		if err := add(r.hash); err != nil {
			return false, fmt.Errorf("store: search index: %w", err)
		}
		next.reply = r.id
	}
	if next == mark {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	tx, err := s.w.Begin()
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Only one feeder moves the mark; a mark moved meanwhile (a second
	// store handle, a test's fill) makes this batch's work be done again.
	v, now, err := readMark(tx)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	if v != searchIndexVersion || now != mark {
		return true, nil
	}
	read, err := tx.Prepare(`INSERT INTO search_indexed(piece) VALUES(?) ON CONFLICT DO NOTHING`)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	defer read.Close()
	ins, err := tx.Prepare(`INSERT INTO search_index(rowid, text) VALUES(?, ?)`)
	if err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	defer ins.Close()
	for _, r := range batch {
		res, err := read.Exec(r.id)
		if err != nil {
			return false, fmt.Errorf("store: search index: %w", err)
		}
		// A piece two calls of the batch named is read once.
		if n, err := res.RowsAffected(); err != nil || n == 0 || r.text == "" {
			continue
		}
		if _, err := ins.Exec(r.id, r.text); err != nil {
			return false, fmt.Errorf("store: search index: %w", err)
		}
	}
	if err := writeMark(tx, next); err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("store: search index: %w", err)
	}
	return true, nil
}

// searchIndexThereSQL counts the index's tables: 2 when both are there.
const searchIndexThereSQL = `SELECT COUNT(*) FROM sqlite_master WHERE name IN ('search_index', 'search_indexed')`

// ensureSearchIndex makes the index's tables and mark when they are not this
// build's: no table (a new store, or one dropped by hand) or another
// version. What was there is dropped, and the mark starts at 0.
func (s *Store) ensureSearchIndex() error {
	v, _, err := readMark(s.r)
	if err != nil {
		return fmt.Errorf("store: search index: %w", err)
	}
	var n int
	if err := s.r.QueryRow(searchIndexThereSQL).Scan(&n); err != nil {
		return fmt.Errorf("store: search index: %w", err)
	}
	if v == searchIndexVersion && n == 2 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	tx, err := s.w.Begin()
	if err != nil {
		return fmt.Errorf("store: search index: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, q := range []string{`DROP TABLE IF EXISTS search_index`, `DROP TABLE IF EXISTS search_indexed`, searchIndexTable, searchIndexedTable} {
		if _, err := tx.Exec(q); err != nil {
			return fmt.Errorf("store: search index: %w", err)
		}
	}
	if err := writeMark(tx, indexMark{}); err != nil {
		return fmt.Errorf("store: search index: %w", err)
	}
	return tx.Commit()
}

// pieceFilter is what the index says of one query: the pieces, by hash,
// that the index has read and that cannot hold it (cannot). Any other
// piece is read: one that may hold the query, and one the index has not
// read yet, kept after the filter was made included. A nil filter says
// nothing: every piece is read.
type pieceFilter struct {
	cannot map[string]bool
}

// searchFilterChunk bounds the hashes one filter query names, under
// SQLite's limit on a statement's parameters.
const searchFilterChunk = 500

// searchFilter asks the index which of hashes, a session's searched pieces,
// cannot hold q. nil when it cannot say: no index of this version, or a
// query of fewer than three characters. What it keeps is as large as the
// session, never the store (Codex, 2026-12-12: a filter of the whole store's
// pieces made a small session's search 1,000 times slower): the session's
// pieces the index has read are looked up by hash, and the index's matches
// are run once and kept only for them. The version and both reads come
// from tx, one snapshot, so a rebuild meanwhile cannot pair a version with
// another index; a piece the index has not read is read.
//
// Search asks it only about the pieces past the places' mark
// (searchplaces.go): the rest are led to by the index itself.
func (s *Store) searchFilter(tx querier, q string, hashes []string) *pieceFilter {
	folded := foldText(q)
	if utf8.RuneCountInString(folded) < 3 {
		return nil
	}
	if v, _, err := readMark(tx); err != nil || v != searchIndexVersion {
		return nil
	}
	// The session's pieces the index has read, by rowid.
	indexed := map[int64]string{}
	lo, hi := int64(-1), int64(-1) // the session's span of indexed rowids
	for len(hashes) > 0 {
		n := min(len(hashes), searchFilterChunk)
		args := []any{}
		for _, h := range hashes[:n] {
			args = append(args, h)
		}
		hashes = hashes[n:]
		rows, err := tx.Query(`SELECT p.rowid, p.hash FROM pieces p JOIN search_indexed i ON i.piece = p.rowid
			WHERE p.hash IN (?`+strings.Repeat(",?", n-1)+`)`, args...)
		if err != nil {
			return nil // no table: read every piece
		}
		for rows.Next() {
			var id int64
			var h string
			if rows.Scan(&id, &h) != nil {
				rows.Close()
				return nil
			}
			indexed[id] = h
			if lo < 0 || id < lo {
				lo = id
			}
			hi = max(hi, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil
		}
	}
	if len(indexed) == 0 {
		return &pieceFilter{} // nothing indexed: every piece is read
	}
	// The index's matches, once, within the session's span of rowids: a
	// session's piece among them may hold q. Pieces are kept in time order,
	// so the span is the session's lifetime, and the index reads only the
	// matches kept in it, never the rest of the store's (Codex, 2026-12-12:
	// 50,000 matches in other sessions made a one-piece session's filter
	// 660 times slower). The rowid range is FTS5's own bound on what a
	// MATCH reads, as a log search narrows by time first.
	rows, err := tx.Query(`SELECT rowid FROM search_index WHERE search_index MATCH ? AND rowid >= ? AND rowid <= ?`, trigramQuery(folded), lo, hi)
	if err != nil {
		return nil // no table, or a read that failed: read every piece
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) != nil {
			return nil
		}
		if s.indexMatchRead != nil {
			s.indexMatchRead()
		}
		delete(indexed, id)
	}
	if rows.Err() != nil {
		return nil
	}
	f := &pieceFilter{cannot: make(map[string]bool, len(indexed))}
	for _, h := range indexed {
		f.cannot[h] = true
	}
	return f
}

// trigramQuery is the FTS5 query for a folded text of three characters or
// more: its trigrams, each a string, joined by AND. An index without
// positions (detail=none) takes no phrase, so it names every piece that
// holds each trigram somewhere, the pieces that hold the text among them.
// At most searchMaxTrigrams of them, spread over the text.
func trigramQuery(folded string) string {
	rs := []rune(folded)
	var grams []string
	seen := map[string]bool{}
	for i := 0; i+3 <= len(rs); i++ {
		g := string(rs[i : i+3])
		if !seen[g] {
			seen[g] = true
			grams = append(grams, g)
		}
	}
	if len(grams) > searchMaxTrigrams {
		spread := make([]string, 0, searchMaxTrigrams)
		for i := range searchMaxTrigrams {
			spread = append(spread, grams[i*(len(grams)-1)/(searchMaxTrigrams-1)])
		}
		grams = spread
	}
	for i, g := range grams {
		grams[i] = `"` + strings.ReplaceAll(g, `"`, `""`) + `"`
	}
	return strings.Join(grams, " AND ")
}

// skips says the piece named hash cannot hold the query.
func (f *pieceFilter) skips(hash string) bool {
	return f != nil && f.cannot[hash]
}

// indexText is the text Search reads in a piece (matcher.find): every string
// value outside skipKeys when the piece is JSON, else its bytes, folded
// (foldText), the values apart by a separator. It holds every string the
// matcher may match, so a piece whose text lacks a query's folded form
// cannot match it.
func indexText(data []byte) string {
	var v any
	if json.Unmarshal(data, &v) != nil {
		return foldText(string(data))
	}
	var b strings.Builder
	walk(v, "", false, func(text, _ string) bool {
		foldInto(&b, text)
		b.WriteRune(indexSep)
		return false
	})
	return b.String()
}

// indexSep parts two string values in the index, and stands for NUL, which
// the index is never given: a match across it is only a piece read in vain.
const indexSep = '\x01'

// foldText is s with each character as canon gives it, read as the matcher
// reads it (a byte that is not UTF-8 is U+FFFD).
func foldText(s string) string {
	var b strings.Builder
	foldInto(&b, s)
	return b.String()
}

func foldInto(b *strings.Builder, s string) {
	b.Grow(len(s))
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			b.WriteByte(asciiCanon[c])
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		b.WriteRune(canon(r))
		i += size
	}
}

// canon is the smallest rune of r's case orbit (unicode.SimpleFold): two
// runes the matcher holds equal (foldsTo) have the same canon. NUL is
// indexSep.
func canon(r rune) rune {
	m := r
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < m {
			m = f
		}
	}
	if m == 0 {
		return indexSep
	}
	return m
}

// asciiCanon is canon of each ASCII byte. Every ASCII rune's orbit has an
// ASCII smallest rune: K's holds the Kelvin sign, s's the long s, both above
// ASCII.
var asciiCanon = func() (t [utf8.RuneSelf]byte) {
	for c := range t {
		t[c] = byte(canon(rune(c)))
	}
	return t
}()
