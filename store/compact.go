package store

// The copy-and-swap rewrite of a record file (research/2026-12-14-record-
// storage.md, "A safe procedure for the live store"). A store's file never
// shrinks: auto_vacuum is off, and a delete frees pages inside the file. So a
// smaller record is a new file beside the old one, checked against it, then
// swapped in by rename. The old file is never written.
//
// Compact builds the new file in one pass, with only what is kept: the same
// schema and page size, every table copied as is, except
//   - calls: a row whose top is whole (top_pieces NULL) goes through
//     body.SplitTop, as KeepCall keeps a call today, and the pieces it makes
//     are added to pieces;
//   - pieces: only those a call, a call's top, a reply or an alias names.
//     The rest are transport copies (runner manifests, protocol-13 whole
//     tops) that ad1d959 stopped keeping;
//   - the search index and its places: left out. The feeder finds no table
//     and fills them again (ensureSearchIndex, ensureSearchPlaces);
//   - a runner's file, given a Confirmer: the turns control holds whole are
//     left out, as RemoveTurn removes them, by the same check.
//
// It is not Store.CopyTo (VACUUM INTO) and a rewrite after: VACUUM INTO
// copies every row, and the rows the rewrite drops then leave free pages
// inside the new file, which shrinks only by a second rewrite that needs the
// room again. One pass needs only the new file's size.
//
// VerifyCompact checks the new file against the old: what it says it checks,
// it reads from both files, and it recomputes a runner's confirmed turns
// itself, so it trusts nothing Compact did.
//
// Both read the old file as immutable: no lock, no write, no WAL. The caller
// holds the store's lock (path+".lock") for the whole run, and has
// checkpointed the WAL, so the file alone is the record (CheckpointFile).

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/body"
)

// Confirmer says whether control holds a runner's turn whole, as the
// runner's trim asks it (runner/trim.go, jobs/history.go held): the turn ran
// on this runner and ended there, and control lacks nothing of h. why says,
// when not, what stopped it.
type Confirmer interface {
	Confirmed(session, turn string, h TurnHolding) (ok bool, why string, err error)
}

// CompactResult is what Compact wrote.
type CompactResult struct {
	// Turns is how many turns the runner's file holds, and Confirmed how
	// many of them control holds whole and were left out. Kept counts the
	// rest by why they were kept. Zero for control's file.
	Turns, Confirmed int
	Kept             map[string]int
	// Removed counts what the confirmed turns held.
	Removed CompactRemoved
	// Split is how many calls had a whole top that was split, and
	// TopPieces how many pieces that made which the old file did not hold.
	Split, TopPieces int64
	// PiecesBefore and PiecesAfter count pieces; LeftOut names the tables
	// not copied (the search index).
	PiecesBefore, PiecesAfter int64
	LeftOut                   []string
	// SeqFloor, when not 0, is the highest seq the old file handed out, kept
	// in meta because the copy left out the events that held it.
	SeqFloor int64
}

// CompactRemoved counts the rows of the confirmed turns.
type CompactRemoved struct {
	Events, Calls, Replies, CallTurns int64
}

// openFrozen opens path to read only, as immutable: SQLite takes no lock and
// reads no WAL. Only for a file no process writes (the caller holds its lock)
// whose WAL is checkpointed.
func openFrozen(path string) (*sql.DB, error) {
	q := url.Values{}
	q.Add("mode", "ro")
	q.Add("immutable", "1")
	q.Add("_pragma", "query_only(1)")
	db, err := sql.Open("sqlite", fileURI(path, q))
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	db.SetMaxOpenConns(4)
	var id string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = 'store'`).Scan(&id); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: %s is not a record: %w", path, err)
	}
	return db, nil
}

// frozenStore is a Store that reads db, for the package's own readers
// (HoldingOf, CallContext, joinTop). It writes nothing.
func frozenStore(db *sql.DB) *Store {
	return &Store{r: db, w: db, subs: map[chan struct{}]struct{}{}}
}

// CheckpointFile moves the WAL of the store at path into its file and
// empties it, so the file alone is the record. Call it with the store's lock
// held and no store open. It changes no fact: the WAL's pages are the
// record's own. busy is an error: a reader the lock does not see.
func CheckpointFile(path string) error {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	db, err := sql.Open("sqlite", fileURI(path, q))
	if err != nil {
		return fmt.Errorf("store: open: %w", err)
	}
	defer db.Close()
	var busy, logged, moved int
	if err := db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &moved); err != nil {
		return fmt.Errorf("store: checkpoint: %w", err)
	}
	if busy != 0 {
		return errors.New("store: checkpoint: another connection holds the record")
	}
	return nil
}

// leftOut says a table of the old file is not copied: the search index,
// its FTS5 tables and its places (searchplaces.go), and SQLite's own (sqlite_sequence is copied apart).
func leftOut(name string) bool {
	return name == "search_index" || name == "search_indexed" || strings.HasPrefix(name, "search_index_") ||
		strings.HasPrefix(name, "sqlite_")
}

// schemaObject is one row of sqlite_master.
type schemaObject struct {
	kind, name, table, sql string
}

// schemaOf reads the objects of db's main schema, in the order SQLite keeps
// them, but those leftOut names and those of no SQL (an automatic index).
func schemaOf(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, schema string) ([]schemaObject, error) {
	rows, err := db.Query(`SELECT type, name, tbl_name, COALESCE(sql, '') FROM ` + schema + `.sqlite_master ORDER BY rowid`)
	if err != nil {
		return nil, fmt.Errorf("store: read the schema: %w", err)
	}
	defer rows.Close()
	var out []schemaObject
	for rows.Next() {
		var o schemaObject
		if err := rows.Scan(&o.kind, &o.name, &o.table, &o.sql); err != nil {
			return nil, fmt.Errorf("store: read the schema: %w", err)
		}
		if o.sql == "" || leftOut(o.name) || leftOut(o.table) {
			continue
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// pieceCell is what one row of pieces of n bytes takes in a file of pages of
// pageSize, by SQLite's file format (sqlite.org/fileformat2.html, "B-tree
// Pages"): its cell on a leaf of the table (the record: a header, the
// 64-character hash, the bytes and two integers; the cell's own lengths,
// rowid, overflow pointer and slot), and the overflow pages of what does not
// fit on the leaf.
func pieceCell(n, pageSize int64) (cell, overflow int64) {
	u := pageSize
	payload := n + 90 // header ≤ 10, hash 64, two integers ≤ 8 each
	maxLocal := u - 35
	minLocal := (u-12)*32/255 - 23
	local := payload
	if payload > maxLocal {
		k := minLocal + (payload-minLocal)%(u-4)
		local = minLocal
		if k <= maxLocal {
			local = k
		}
		overflow = (payload - local + u - 5) / (u - 4)
	}
	return local + 24, overflow // payload length and rowid ≤ 9 each, overflow pointer 4, slot 2
}

// pieceIndexEntry is one hash's entry in the hash index (header, hash,
// rowid, length, slot), charged twice over: the index takes the hashes out
// of order, and its pages run half full at the worst.
const pieceIndexEntry = 2 * (3 + 64 + 9 + 9 + 2)

// leafPacker counts the leaves of pieces as Compact fills them. Its rows
// go in rowid order, at the right edge of the table, and SQLite starts a
// new leaf for a cell that does not fit on the last one (balance_quick): so
// a leaf holds the cells that came in a row until the next one did not fit.
// Counting by bytes alone fell short where cells that cannot share a leaf
// come in turn, sizes of 1.5 and 2.7 KB (CodeRabbit t_bde02dd1df438a7a), or
// a 2 KB cell takes a 4 KiB leaf to itself (t_b24fce56fce7151e).
type leafPacker struct {
	space, used, leaves, overflow, rows int64
}

func newLeafPacker(pageSize int64) *leafPacker {
	return &leafPacker{space: pageSize - 8} // a leaf's header
}

func (l *leafPacker) add(n, pageSize int64) {
	cell, overflow := pieceCell(n, pageSize)
	if l.leaves == 0 || l.used+cell > l.space {
		l.leaves++
		l.used = 0
	}
	l.used += cell
	l.overflow += overflow
	l.rows++
}

// bytes is what the rows take: their leaves and overflow pages, their index
// entries, and 2% for the interior pages.
func (l *leafPacker) bytes(pageSize int64) int64 {
	total := (l.leaves+l.overflow)*pageSize + l.rows*pieceIndexEntry
	return total + total/50
}

// CompactEstimate is what EstimateCompact found, in bytes.
type CompactEstimate struct {
	// Bytes is the guess: Used, less the search index, every piece's bytes
	// and the top bytes a split moves out of the calls, plus Rows and
	// References.
	Bytes                          int64
	Used, Index, PieceBytes, Moved int64
	// KeptBytes and SplitBytes are the bytes of the pieces the copy keeps
	// and of those a split makes (one per value a top moves out); Rows is
	// what their rows take, in the order Compact writes them (leafPacker).
	KeptBytes, SplitBytes, Rows int64
	KeptPieces, SplitPieces     int64
	References                  int64
}

// EstimateCompact guesses the new file's size, a hint printed before a run
// that never refuses one: the floor, measured as Compact writes (Room), is
// what keeps the disk. Three rounds of review each found a shape of rows it
// fell short on, which is why it decides nothing. It counts what Compact
// writes: every
// page of the old file in use but the search index's and the pieces' bytes,
// which Compact does not copy as they are, plus the pieces it keeps (those a
// call, a call's top, a reply or an alias names) and the pieces and
// references splitting whole tops makes, with each piece row's own cost.
// Transport copies count for nothing. It reads the calls and the pieces'
// lengths, not their bytes, and walks only the search index's pages. A
// runner's confirmed turns are not taken off.
func EstimateCompact(oldPath string) (CompactEstimate, error) {
	var e CompactEstimate
	db, err := openFrozen(oldPath)
	if err != nil {
		return e, err
	}
	defer db.Close()
	var pages, free, pageSize int64
	if err := db.QueryRow(`SELECT (SELECT page_count FROM pragma_page_count), (SELECT freelist_count FROM pragma_freelist_count),
		(SELECT page_size FROM pragma_page_size)`).Scan(&pages, &free, &pageSize); err != nil {
		return e, fmt.Errorf("store: measure the record: %w", err)
	}
	e.Used = (pages - free) * pageSize
	var names []string
	if err := eachRow(db, func(r *sql.Rows) error {
		var n, t string
		if err := r.Scan(&n, &t); err != nil {
			return err
		}
		if !strings.HasPrefix(n, "sqlite_") && (leftOut(n) || leftOut(t)) {
			names = append(names, n)
		}
		return nil
	}, `SELECT name, tbl_name FROM sqlite_master WHERE rootpage > 0`); err != nil {
		return e, fmt.Errorf("store: measure the record: %w", err)
	}
	for _, n := range names {
		var size int64
		if err := db.QueryRow(`SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name = ?`, n).Scan(&size); err != nil {
			return e, fmt.Errorf("store: measure the record: %w", err)
		}
		e.Index += size
	}
	// named: every piece the copy keeps, by hash; split: the bytes of each
	// piece a split makes, until the old file is found to hold it.
	named := map[string]bool{}
	split := map[string]int64{}
	var splitOrder []string // the split pieces in the order Compact writes them
	if err := eachRow(db, func(r *sql.Rows) error {
		var x, top, list string
		var tops []byte
		if err := r.Scan(&x, &top, &list, &tops); err != nil {
			return err
		}
		var refs []pieceRef
		if err := json.Unmarshal([]byte(list), &refs); err != nil {
			return fmt.Errorf("the pieces of call %s cannot be read", x)
		}
		for _, p := range refs {
			named[p.Hash] = true
		}
		if len(tops) > 0 {
			ts, err := decodeTopPieces(tops)
			if err != nil {
				return fmt.Errorf("the top of call %s cannot be read", x)
			}
			for _, p := range ts {
				named[p.hash] = true
			}
			return nil
		}
		skeleton, ps := body.SplitTop([]byte(top))
		e.Moved += int64(len(top) - len(skeleton))
		e.References += int64(len(encodeTopPieces(ps)))
		for _, p := range ps {
			h := p.Hash()
			named[h] = true
			if _, ok := split[h]; !ok {
				split[h] = int64(len(p.JSON))
				splitOrder = append(splitOrder, h)
			}
		}
		return nil
	}, `SELECT exchange, top, pieces, top_pieces FROM calls ORDER BY rowid`); err != nil {
		return e, fmt.Errorf("store: measure the record: %w", err)
	}
	for _, q := range []string{`SELECT hash FROM replies`, `SELECT kept FROM piece_aliases`} {
		if err := eachRow(db, func(r *sql.Rows) error {
			var h string
			if err := r.Scan(&h); err != nil {
				return err
			}
			named[h] = true
			return nil
		}, q); err != nil {
			return e, fmt.Errorf("store: measure the record: %w", err)
		}
	}
	// Compact writes the kept pieces in the old file's order, then the
	// pieces a split makes that the old file lacks, call by call. length()
	// of a blob reads its header, not its bytes.
	leaves := newLeafPacker(pageSize)
	inOld := map[string]bool{}
	if err := eachRow(db, func(r *sql.Rows) error {
		var h string
		var n int64
		if err := r.Scan(&h, &n); err != nil {
			return err
		}
		e.PieceBytes += n
		if named[h] {
			e.KeptBytes += n
			e.KeptPieces++
			leaves.add(n, pageSize)
			if _, ok := split[h]; ok {
				inOld[h] = true
			}
		}
		return nil
	}, `SELECT hash, length(bytes) FROM pieces NOT INDEXED ORDER BY rowid`); err != nil {
		return e, fmt.Errorf("store: measure the record: %w", err)
	}
	for _, h := range splitOrder {
		if inOld[h] {
			continue
		}
		n := split[h]
		e.SplitBytes += n
		e.SplitPieces++
		leaves.add(n, pageSize)
	}
	e.Rows = leaves.bytes(pageSize)
	e.Bytes = e.Used - e.Index - e.PieceBytes - e.Moved + e.Rows + e.References
	return e, nil
}

// removingExchanges selects, from the record in schema, the calls of
// (session ?1, turn ?2) that RemoveTurn removes with it: those its events
// and its probes' events name, and those it claimed.
func removingExchanges(schema string) string {
	return `SELECT json_extract(data, '$.exchange') FROM ` + schema + `.events WHERE (` + turnEvents + `) AND COALESCE(json_extract(data, '$.exchange'), '') <> ''
		UNION SELECT exchange FROM ` + schema + `.call_turns WHERE session = ?1 AND turn = ?2`
}

// confirmedTurns asks c of every turn the record in db holds, and answers
// the seqs and exchanges of those it confirms, as RemoveTurn would remove
// them, with how many turns there are and why the others are kept.
func confirmedTurns(db *sql.DB, c Confirmer) (seqs map[int64]bool, exchanges map[string]bool, turns, confirmed int, kept map[string]int, err error) {
	seqs, exchanges, kept = map[int64]bool{}, map[string]bool{}, map[string]int{}
	fs := frozenStore(db)
	all, err := fs.RecordedTurns()
	if err != nil {
		return nil, nil, 0, 0, nil, err
	}
	// Every turn's claimed calls, in one read: call_turns has an index by
	// exchange only, and a read per turn scanned all of it each time, which
	// grew with turns times claims (CodeRabbit on the landing, 2026-12-16).
	claims := map[TurnRef][]string{}
	if err := eachRow(db, func(r *sql.Rows) error {
		var t TurnRef
		var x string
		if err := r.Scan(&t.Session, &t.Turn, &x); err != nil {
			return err
		}
		claims[t] = append(claims[t], x)
		return nil
	}, `SELECT session, turn, exchange FROM call_turns`); err != nil {
		return nil, nil, 0, 0, nil, fmt.Errorf("store: read the claimed calls: %w", err)
	}
	// Every turn's events, in one read in seq order, grouped as turnEvents
	// selects them: by turn, or by the run a probe (turn '') names. A read
	// per turn scanned the turn's whole session, as turnEvents' OR keeps
	// SQLite on the session index: a session of many turns made the scan
	// grow with their square (measured on 2026-12-16: 4,000 turns, 55 s).
	events := map[TurnRef][]turnRow{}
	if err := eachRow(db, func(r *sql.Rows) error {
		var t TurnRef
		var run string
		var e turnRow
		if err := r.Scan(&e.seq, &t.Session, &t.Turn, &run, &e.id, &e.kind, &e.exchange); err != nil {
			return err
		}
		if t.Turn == "" {
			if run == "" {
				return nil
			}
			t.Turn = run
		}
		events[t] = append(events[t], e)
		return nil
	}, `SELECT seq, session, turn, CASE WHEN turn = '' THEN COALESCE(json_extract(data, '$.run'), '') ELSE '' END,
		COALESCE(json_extract(data, '$.id'), ''), kind, COALESCE(json_extract(data, '$.exchange'), '')
		FROM events ORDER BY seq`); err != nil {
		return nil, nil, 0, 0, nil, fmt.Errorf("store: read the turns' events: %w", err)
	}
	for _, t := range all {
		ref := TurnRef{Session: t.Session, Turn: t.Turn}
		h, err := fs.holdingFrom(events[ref], claims[ref])
		if err != nil {
			return nil, nil, 0, 0, nil, err
		}
		ok, why, err := c.Confirmed(t.Session, t.Turn, h)
		if err != nil {
			return nil, nil, 0, 0, nil, fmt.Errorf("store: confirm a turn: %w", err)
		}
		if !ok {
			kept[why]++
			continue
		}
		confirmed++
		// What RemoveTurn removes: these events, the calls they name and
		// the calls the turn claimed (removingExchanges).
		removing := map[string]bool{}
		for _, e := range events[ref] {
			if e.exchange != "" {
				removing[e.exchange] = true
			}
		}
		for _, x := range claims[ref] {
			removing[x] = true
		}
		// RemoveTurn's own guard: a call or reply it would remove that the
		// holding control checked does not name makes it refuse
		// (ErrTurnGrew), and the live trim keeps the turn. A call only a
		// session.status_changed event names is one (HoldingOf passes over
		// that kind). The rewrite keeps such a turn too (CodeRabbit on the
		// landing, 2026-12-16; TestCompactRunnerKeepsWhereTheTrimRefuses).
		grew, err := unchecked(db, removing, h)
		if err != nil {
			return nil, nil, 0, 0, nil, err
		}
		if grew {
			confirmed--
			kept[keptUnchecked]++
			continue
		}
		for _, e := range events[ref] {
			seqs[e.seq] = true
		}
		for x := range removing {
			exchanges[x] = true
		}
	}
	return seqs, exchanges, len(all), confirmed, kept, nil
}

// keptUnchecked is why a confirmed turn is kept when RemoveTurn would
// refuse it.
const keptUnchecked = "it names a call its checked holding does not, which the trim refuses to remove"

// unchecked says whether removing names a call or reply db keeps that h
// does not: what makes RemoveTurn answer ErrTurnGrew.
func unchecked(db *sql.DB, removing map[string]bool, h TurnHolding) (bool, error) {
	calls, replies := map[string]bool{}, map[string]bool{}
	for _, x := range h.Calls {
		calls[x] = true
	}
	for _, x := range h.Replies {
		replies[x] = true
	}
	for x := range removing {
		if calls[x] && replies[x] {
			continue
		}
		var call, reply int
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM calls WHERE exchange = ?1), EXISTS(SELECT 1 FROM replies WHERE exchange = ?1)`, x).
			Scan(&call, &reply); err != nil {
			return false, fmt.Errorf("store: read a turn: %w", err)
		}
		if (call == 1 && !calls[x]) || (reply == 1 && !replies[x]) {
			return true, nil
		}
	}
	return false, nil
}

// eachRow runs q on db and calls f for each row.
func eachRow(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, f func(*sql.Rows) error, q string, args ...any) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := f(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// copyPieces copies the old file's kept pieces in their order. NOT INDEXED
// makes SQLite read the table itself, in rowid order, so the ORDER BY needs
// no sort: by the hash index it sorted every kept piece, bytes and all, in
// memory (Fable t_0a0827587f31c738 P2). TestCopyPiecesSortsNothing reads the
// plan.
//
// It copies one chunk, the rows after rowid ?1 up to and with ?2, so the
// room is measured between chunks (Room).
const copyPieces = `INSERT INTO main.pieces SELECT hash, bytes, size, created FROM old.pieces NOT INDEXED
	WHERE rowid > ?1 AND rowid <= ?2 AND hash IN (SELECT hash FROM temp.named) ORDER BY rowid`

// Room keeps the disk the new file is written to above a floor, measured
// while Compact writes, never predicted: before each chunk of rows it reads
// the free space (Free) and stops with ErrFloor when it is under Floor;
// otherwise it lets the file grow by no more than the room above the floor
// (SQLite's max_page_count), so even one statement between two readings
// stops at the floor, with SQLite's "database or disk is full", which
// Compact answers as ErrFloor too.
//
// Established tools do the same: a full disk is found by writing, not by a
// prediction, and the partial output is removed (rsync writes to a temporary
// file and removes it on ENOSPC; SQLite's VACUUM INTO fails with
// SQLITE_FULL and leaves the source as it was), while a watermark measured
// as it runs keeps room for others (Elasticsearch's flood-stage disk
// watermark).
//
// The floor holds against the copy's own writes. Another program writing to
// the same disk between two readings is not stopped: its writes and the
// room the last reading gave the copy can together take the disk under the
// floor, by at most what that program wrote, until the next reading stops
// the copy and its files are removed. A strict reserve needs the disk's own
// limits (a quota, a volume of its own); this is the best effort a program
// can make on shared storage.
//
// Size reads the new file's size on the disk: what it already took off the
// free space. The caller reads it, since control code reads no file's size.
//
// Stop, when set, is asked at the same points: true stops the copy there
// with ErrStopped, so a caller that was interrupted waits for the writer to
// stop before it removes what it wrote.
type Room struct {
	Free  func() (int64, error)
	Size  func() (int64, error)
	Stop  func() bool
	Floor int64
}

// ErrStopped is Compact stopping because its Room's Stop said so.
var ErrStopped = errors.New("store: the copy was stopped")

// ErrFloor is Compact stopping because writing more would take the disk
// under the Room's floor.
var ErrFloor = errors.New("store: the disk reached its floor")

// roomChunk is how many rows Compact copies between two readings of the
// free space: the events, the pieces and the calls go in chunks of it.
const roomChunk = 2000

// guard is a Room at work on a write.
type guard struct {
	room     *Room
	pageSize int64
}

// room reads the free space and answers it, or ErrFloor when it is under
// the floor.
func (g guard) free() (int64, error) {
	free, err := g.room.Free()
	if err != nil {
		return 0, fmt.Errorf("store: read the free disk space: %w", err)
	}
	if free < g.room.Floor {
		return 0, fmt.Errorf("%w: %d bytes free, the floor is %d", ErrFloor, free, g.room.Floor)
	}
	return free, nil
}

// before is the check before the new file is made: nothing is written when
// the disk has less than one page above the floor, the header page the new
// file's settings write before the first check.
func (g guard) before() error {
	if g.room == nil {
		return nil
	}
	free, err := g.free()
	if err == nil && free-g.room.Floor < g.pageSize {
		err = fmt.Errorf("%w: %d bytes free, the floor is %d, and the new file's first page does not fit", ErrFloor, free, g.room.Floor)
	}
	return err
}

// check reads the free space and sets how far the new file may grow: the
// pages already on the disk (Size) and the room above the floor. Not
// page_count plus the room: page_count also counts the pages SQLite has
// given out and not yet written, which are not off the free space yet, so
// it counted them twice and let the file run past the floor by them
// (CodeRabbit on the landing). When page_count is past the cap already,
// those unwritten pages would take the disk under the floor, and the copy
// stops here: SQLite never sets max_page_count below page_count, so the cap
// alone would not stop it. TestCompactStopsAtTheFloor sweeps the room
// through every phase of the copy.
func (g guard) check(tx *sql.Tx) error {
	if g.room == nil {
		return nil
	}
	if g.room.Stop != nil && g.room.Stop() {
		return ErrStopped
	}
	free, err := g.free()
	if err != nil {
		return err
	}
	onDisk, err := g.room.Size()
	if err != nil {
		return fmt.Errorf("store: read the new record's size: %w", err)
	}
	var pages int64
	if err := tx.QueryRow(`PRAGMA main.page_count`).Scan(&pages); err != nil {
		return fmt.Errorf("store: read the new record's size: %w", err)
	}
	limit := (onDisk + free - g.room.Floor) / g.pageSize
	if limit < 1 || pages > limit {
		return fmt.Errorf("%w: %d bytes free, the floor is %d, and the new file holds %d pages of %d it may", ErrFloor, free, g.room.Floor, pages, limit)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA main.max_page_count = %d`, limit)); err != nil {
		return fmt.Errorf("store: set the new record's room: %w", err)
	}
	return nil
}

// full answers SQLite's full disk, which the room's max_page_count gives
// at the floor, as ErrFloor.
func (g guard) full(err error) error {
	if err != nil && g.room != nil && strings.Contains(err.Error(), "database or disk is full") {
		return fmt.Errorf("%w: the new file reached the room the floor leaves", ErrFloor)
	}
	return err
}

// seqFloorKey is the row of meta that keeps the highest seq a record handed
// out, when a rewrite left out the newest events (a runner's confirmed
// turns): the store's next seq follows it (Store.init), so a seq is never
// handed out twice. The events table has no AUTOINCREMENT, so sqlite_sequence
// cannot keep it.
const seqFloorKey = "seq_floor"

// lastSeq is the highest seq the record in schema has handed out: its
// highest event, or its floor.
func lastSeq(q interface {
	QueryRow(string, ...any) *sql.Row
}, schema string) (int64, error) {
	var n int64
	err := q.QueryRow(`SELECT MAX(COALESCE((SELECT MAX(seq) FROM ` + schema + `.events), 0),
		COALESCE((SELECT CAST(value AS INTEGER) FROM ` + schema + `.meta WHERE key = '` + seqFloorKey + `'), 0))`).Scan(&n)
	return n, err
}

// Compact writes the new record at newPath from the one at oldPath, which
// it only reads. newPath must not exist. With c, oldPath is a runner's
// record, and the turns c confirms are left out. On an error the new file
// may be left part written; it is never the record until a swap.
func Compact(oldPath, newPath string, c Confirmer) (CompactResult, error) {
	return CompactIn(oldPath, newPath, c, nil)
}

// CompactIn is Compact keeping the disk above room's floor (Room); with a
// nil room it is Compact. Stopped at the floor, it answers ErrFloor and the
// new file is part written: the caller removes it.
func CompactIn(oldPath, newPath string, c Confirmer, room *Room) (CompactResult, error) {
	res, g, err := compact(oldPath, newPath, c, room)
	return res, g.full(err)
}

func compact(oldPath, newPath string, c Confirmer, room *Room) (CompactResult, guard, error) {
	g := guard{room: room}
	res, err := compactWith(oldPath, newPath, c, &g)
	return res, g, err
}

func compactWith(oldPath, newPath string, c Confirmer, g *guard) (CompactResult, error) {
	var res CompactResult
	old, err := openFrozen(oldPath)
	if err != nil {
		return res, err
	}
	defer old.Close()

	rmSeq, rmX := map[int64]bool{}, map[string]bool{}
	if c != nil {
		rmSeq, rmX, res.Turns, res.Confirmed, res.Kept, err = confirmedTurns(old, c)
		if err != nil {
			return res, err
		}
	}

	var pageSize, autoVacuum, userVersion, appID int64
	if err := old.QueryRow(`SELECT (SELECT page_size FROM pragma_page_size), (SELECT auto_vacuum FROM pragma_auto_vacuum),
		(SELECT user_version FROM pragma_user_version), (SELECT application_id FROM pragma_application_id)`).
		Scan(&pageSize, &autoVacuum, &userVersion, &appID); err != nil {
		return res, fmt.Errorf("store: read the record's settings: %w", err)
	}
	g.pageSize = pageSize
	if err := g.before(); err != nil {
		return res, err
	}
	objs, err := schemaOf(old, "main")
	if err != nil {
		return res, err
	}
	if err := eachRow(old, func(r *sql.Rows) error {
		var n string
		if err := r.Scan(&n); err != nil {
			return err
		}
		res.LeftOut = append(res.LeftOut, n)
		return nil
	}, `SELECT name FROM sqlite_master WHERE type = 'table' AND (name IN ('search_index', 'search_indexed') OR name LIKE 'search\_index\_%' ESCAPE '\') ORDER BY name`); err != nil {
		return res, fmt.Errorf("store: read the schema: %w", err)
	}

	// The new file: no journal (a failed build is not the record, and is
	// built again from the start), one connection, the old file attached.
	q := url.Values{}
	q.Add("_pragma", "journal_mode(OFF)")
	q.Add("_pragma", "synchronous(OFF)")
	q.Add("_pragma", "temp_store(MEMORY)")
	nw, err := sql.Open("sqlite", fileURI(newPath, q))
	if err != nil {
		return res, fmt.Errorf("store: open the new record: %w", err)
	}
	defer nw.Close()
	nw.SetMaxOpenConns(1)
	var existing int
	if err := nw.QueryRow(`SELECT COUNT(*) FROM sqlite_master`).Scan(&existing); err != nil {
		return res, fmt.Errorf("store: open the new record: %w", err)
	}
	if existing != 0 {
		return res, errors.New("store: the new record's file is not empty")
	}
	for _, p := range []string{
		fmt.Sprintf(`PRAGMA page_size = %d`, pageSize),
		fmt.Sprintf(`PRAGMA auto_vacuum = %d`, autoVacuum),
		fmt.Sprintf(`PRAGMA user_version = %d`, userVersion),
		fmt.Sprintf(`PRAGMA application_id = %d`, appID),
	} {
		if _, err := nw.Exec(p); err != nil {
			return res, fmt.Errorf("store: set up the new record: %w", err)
		}
	}
	oq := url.Values{}
	oq.Add("mode", "ro")
	oq.Add("immutable", "1")
	if _, err := nw.Exec(`ATTACH DATABASE ? AS old`, fileURI(oldPath, oq)); err != nil {
		return res, fmt.Errorf("store: attach the old record: %w", err)
	}

	tx, err := nw.Begin()
	if err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := g.check(tx); err != nil {
		return res, err
	}
	// Tables first, then their rows, then indexes and triggers: an index
	// built once is faster than kept up row by row, and a trigger made after
	// the rows does not fire for them (plan_latest is copied as is).
	for _, o := range objs {
		if o.kind != "table" {
			continue
		}
		if _, err := tx.Exec(o.sql); err != nil {
			return res, fmt.Errorf("store: make table %s: %w", o.name, err)
		}
	}
	if _, err := tx.Exec(`CREATE TEMP TABLE rm_seq (seq INTEGER PRIMARY KEY);
		CREATE TEMP TABLE rm_x (exchange TEXT PRIMARY KEY);
		CREATE TEMP TABLE named (hash TEXT PRIMARY KEY)`); err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	if err := insertEach(tx, `INSERT INTO temp.rm_seq(seq) VALUES(?)`, keysOf(rmSeq)); err != nil {
		return res, err
	}
	if err := insertEach(tx, `INSERT INTO temp.rm_x(exchange) VALUES(?)`, keysOf(rmX)); err != nil {
		return res, err
	}
	for _, o := range objs {
		if o.kind != "table" {
			continue
		}
		var copyQ string
		switch o.name {
		case "pieces", "calls":
			continue // below
		case "events":
			// In chunks of seqs, the room read before each.
			if err := chunks(tx, *g, `SELECT seq FROM old.events ORDER BY seq`,
				`INSERT INTO main.events SELECT * FROM old.events WHERE seq > ?1 AND seq <= ?2 AND seq NOT IN (SELECT seq FROM temp.rm_seq) ORDER BY seq`); err != nil {
				return res, fmt.Errorf("store: copy table events: %w", err)
			}
			continue
		case "replies", "call_turns":
			copyQ = `INSERT INTO main.` + o.name + ` SELECT * FROM old.` + o.name + ` WHERE exchange NOT IN (SELECT exchange FROM temp.rm_x)`
		default:
			copyQ = `INSERT INTO main."` + o.name + `" SELECT * FROM old."` + o.name + `"`
		}
		if err := g.check(tx); err != nil {
			return res, err
		}
		if _, err := tx.Exec(copyQ); err != nil {
			return res, fmt.Errorf("store: copy table %s: %w", o.name, err)
		}
	}
	// The removed counts are what the old file held of the confirmed turns.
	if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM old.events WHERE seq IN (SELECT seq FROM temp.rm_seq)),
		(SELECT COUNT(*) FROM old.calls WHERE exchange IN (SELECT exchange FROM temp.rm_x)),
		(SELECT COUNT(*) FROM old.replies WHERE exchange IN (SELECT exchange FROM temp.rm_x)),
		(SELECT COUNT(*) FROM old.call_turns WHERE exchange IN (SELECT exchange FROM temp.rm_x))`).
		Scan(&res.Removed.Events, &res.Removed.Calls, &res.Removed.Replies, &res.Removed.CallTurns); err != nil {
		return res, fmt.Errorf("store: count the confirmed turns: %w", err)
	}

	// Pieces keep their order, the order they were kept in, which is time
	// order: the search index bounds a session's read by its pieces' rowids
	// (searchFilter). So it goes in two passes over the calls. The first
	// names every piece a kept call, its top (split here when whole), a
	// reply or an alias names; the old file's named pieces are then copied in
	// rowid order. The second writes the calls, and adds after them the
	// pieces a split made that the old file did not hold.
	const callsQ = `SELECT exchange, session, vendor, time, size, top, pieces, top_pieces FROM calls ORDER BY rowid`
	type oldCall struct {
		x, session, vendor, top, list string
		t, size                       int64
		tops                          []byte
	}
	// eachCall calls f with each kept call, its piece list read, and its
	// skeleton and top pieces as the new file keeps them.
	eachCall := func(f func(c oldCall, refs []pieceRef, skeleton []byte, split []body.TopPiece, tops []topRef) error) error {
		return eachRow(old, func(r *sql.Rows) error {
			var c oldCall
			if err := r.Scan(&c.x, &c.session, &c.vendor, &c.t, &c.size, &c.top, &c.list, &c.tops); err != nil {
				return err
			}
			if rmX[c.x] {
				return nil
			}
			var refs []pieceRef
			if err := json.Unmarshal([]byte(c.list), &refs); err != nil {
				return fmt.Errorf("the pieces of call %s cannot be read", c.x)
			}
			if len(c.tops) == 0 {
				skeleton, split := body.SplitTop([]byte(c.top))
				return f(c, refs, skeleton, split, nil)
			}
			ts, err := decodeTopPieces(c.tops)
			if err != nil {
				return fmt.Errorf("the top of call %s cannot be read", c.x)
			}
			return f(c, refs, []byte(c.top), nil, ts)
		}, callsQ)
	}
	insNamed, err := tx.Prepare(`INSERT OR IGNORE INTO temp.named(hash) VALUES(?)`)
	if err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	defer insNamed.Close()
	if err := eachCall(func(_ oldCall, refs []pieceRef, _ []byte, split []body.TopPiece, tops []topRef) error {
		for _, p := range refs {
			if _, err := insNamed.Exec(p.Hash); err != nil {
				return err
			}
		}
		for _, p := range split {
			if _, err := insNamed.Exec(p.Hash()); err != nil {
				return err
			}
		}
		for _, p := range tops {
			if _, err := insNamed.Exec(p.hash); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return res, fmt.Errorf("store: read the calls: %w", err)
	}
	for _, s := range []string{
		`INSERT OR IGNORE INTO temp.named(hash) SELECT hash FROM main.replies`,
		`INSERT OR IGNORE INTO temp.named(hash) SELECT kept FROM main.piece_aliases`,
	} {
		if _, err := tx.Exec(s); err != nil {
			return res, fmt.Errorf("store: copy the pieces: %w", err)
		}
	}
	if err := chunks(tx, *g, `SELECT rowid FROM old.pieces NOT INDEXED ORDER BY rowid`, copyPieces); err != nil {
		return res, fmt.Errorf("store: copy the pieces: %w", err)
	}
	insPiece, err := tx.Prepare(`INSERT INTO main.pieces(hash, bytes, size, created) VALUES(?, ?, ?, ?) ON CONFLICT(hash) DO NOTHING`)
	if err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	defer insPiece.Close()
	insCall, err := tx.Prepare(`INSERT INTO main.calls(exchange, session, vendor, time, size, top, pieces, top_pieces) VALUES(?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	defer insCall.Close()
	calls := 0
	if err := eachCall(func(c oldCall, _ []pieceRef, skeleton []byte, split []body.TopPiece, _ []topRef) error {
		if calls++; calls%roomChunk == 0 {
			if err := g.check(tx); err != nil {
				return err
			}
		}
		tops := c.tops
		if len(tops) == 0 {
			if len(split) > 0 {
				res.Split++
			}
			for _, p := range split {
				if _, err := insPiece.Exec(p.Hash(), p.JSON, len(p.JSON), c.t); err != nil {
					return err
				}
			}
			tops = encodeTopPieces(split)
		}
		_, err := insCall.Exec(c.x, c.session, c.vendor, c.t, c.size, string(skeleton), c.list, tops)
		return err
	}); err != nil {
		return res, fmt.Errorf("store: copy the calls: %w", err)
	}
	if err := tx.QueryRow(`SELECT (SELECT COUNT(*) FROM old.pieces), (SELECT COUNT(*) FROM main.pieces),
		(SELECT COUNT(*) FROM main.pieces WHERE hash NOT IN (SELECT hash FROM old.pieces))`).
		Scan(&res.PiecesBefore, &res.PiecesAfter, &res.TopPieces); err != nil {
		return res, fmt.Errorf("store: count the pieces: %w", err)
	}
	// AUTOINCREMENT's counters, when the old file keeps any.
	var seqTable int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM old.sqlite_master WHERE name = 'sqlite_sequence'`).Scan(&seqTable); err != nil {
		return res, fmt.Errorf("store: read the schema: %w", err)
	}
	if seqTable == 1 {
		if _, err := tx.Exec(`DELETE FROM main.sqlite_sequence; INSERT INTO main.sqlite_sequence SELECT * FROM old.sqlite_sequence`); err != nil {
			return res, fmt.Errorf("store: copy sqlite_sequence: %w", err)
		}
	}
	// The highest seq handed out stays: when the copy left out the newest
	// events, the floor keeps it.
	oldLast, err := lastSeq(tx, "old")
	if err != nil {
		return res, fmt.Errorf("store: read the last seq: %w", err)
	}
	var newMax int64
	if err := tx.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM main.events`).Scan(&newMax); err != nil {
		return res, fmt.Errorf("store: read the last seq: %w", err)
	}
	if newMax < oldLast {
		if _, err := tx.Exec(`INSERT INTO main.meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			seqFloorKey, strconv.FormatInt(oldLast, 10)); err != nil {
			return res, fmt.Errorf("store: keep the last seq: %w", err)
		}
		res.SeqFloor = oldLast
	}
	for _, kind := range []string{"index", "trigger", "view"} {
		for _, o := range objs {
			if o.kind != kind {
				continue
			}
			if err := g.check(tx); err != nil {
				return res, err
			}
			if _, err := tx.Exec(o.sql); err != nil {
				return res, fmt.Errorf("store: make %s %s: %w", o.kind, o.name, err)
			}
		}
	}
	if _, err := tx.Exec(`DROP TABLE temp.rm_seq; DROP TABLE temp.rm_x; DROP TABLE temp.named`); err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	if _, err := nw.Exec(`DETACH DATABASE old`); err != nil {
		return res, fmt.Errorf("store: write the new record: %w", err)
	}
	return res, nil
}

// chunks runs ins once for each run of roomChunk keys keys reads, in their
// order, with the first key before the run (?1, exclusive) and its last
// (?2, inclusive), the room read before each.
func chunks(tx *sql.Tx, g guard, keys, ins string) error {
	rows, err := tx.Query(keys)
	if err != nil {
		return err
	}
	var bounds []int64
	n := 0
	var last int64
	for rows.Next() {
		if err := rows.Scan(&last); err != nil {
			rows.Close()
			return err
		}
		if n++; n%roomChunk == 0 {
			bounds = append(bounds, last)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if n%roomChunk != 0 {
		bounds = append(bounds, last)
	}
	from := int64(math.MinInt64)
	for _, to := range bounds {
		if err := g.check(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(ins, from, to); err != nil {
			return err
		}
		from = to
	}
	return nil
}

// insertEach runs q once for each value.
func insertEach[T any](tx *sql.Tx, q string, vs []T) error {
	st, err := tx.Prepare(q)
	if err != nil {
		return fmt.Errorf("store: write the new record: %w", err)
	}
	defer st.Close()
	for _, v := range vs {
		if _, err := st.Exec(v); err != nil {
			return fmt.Errorf("store: write the new record: %w", err)
		}
	}
	return nil
}

func keysOf[K comparable](m map[K]bool) []K {
	out := make([]K, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Check is one of VerifyCompact's checks: its name, whether it passed, and
// what it found.
type Check struct {
	Name   string
	OK     bool
	Detail string
}

// VerifyReport is every check VerifyCompact ran, in order.
type VerifyReport struct {
	Checks []Check
	// Removed is what the runner's file lost, as the checks found it: the
	// rows of the turns control holds whole, no other. Turns and Confirmed
	// count the turns the check found.
	Removed          CompactRemoved
	Turns, Confirmed int
	Kept             map[string]int
	// OldFlaws are the pieces the old file names that are not as named, and
	// the new file the same: copied as they were, not the copy's failure.
	OldFlaws []PieceFlaw
}

// OK says every check passed.
func (r VerifyReport) OK() bool {
	if len(r.Checks) == 0 {
		return false
	}
	for _, c := range r.Checks {
		if !c.OK {
			return false
		}
	}
	return true
}

func (r *VerifyReport) add(name string, ok bool, detail string, args ...any) {
	r.Checks = append(r.Checks, Check{Name: name, OK: ok, Detail: fmt.Sprintf(detail, args...)})
}

// VerifySample is how many calls VerifyCompact reads through CallContext
// from both files.
const VerifySample = 100

// VerifyCompact checks the record at newPath against the one at oldPath,
// which Compact made it from: with c, as a runner's file, where the turns c
// confirms are left out. The error is for a file that could not be read; a
// difference is a failed check in the report.
func VerifyCompact(oldPath, newPath string, c Confirmer) (VerifyReport, error) {
	var rep VerifyReport
	old, err := openFrozen(oldPath)
	if err != nil {
		return rep, err
	}
	defer old.Close()
	nw, err := openFrozen(newPath)
	if err != nil {
		return rep, err
	}
	defer nw.Close()

	// 1. The new file is a sound SQLite file.
	var problems []string
	if err := eachRow(nw, func(r *sql.Rows) error {
		var s string
		if err := r.Scan(&s); err != nil {
			return err
		}
		problems = append(problems, s)
		return nil
	}, `PRAGMA integrity_check`); err != nil {
		return rep, fmt.Errorf("store: integrity check: %w", err)
	}
	rep.add("integrity_check", len(problems) == 1 && problems[0] == "ok", "%s", firstOf(problems, 3))

	// 2. The same schema, the search index left out.
	oldObjs, err := schemaOf(old, "main")
	if err != nil {
		return rep, err
	}
	newObjs, err := schemaOf(nw, "main")
	if err != nil {
		return rep, err
	}
	rep.add("schema", sameSchema(oldObjs, newObjs), "%d tables, indexes and triggers", len(oldObjs))

	// The search index is not in the new file: it names pieces by rowid,
	// and the copy's rowids are its own, so a copied index would point
	// search at the wrong pieces. The feeder builds it again.
	var indexLeft []string
	if err := eachRow(nw, func(r *sql.Rows) error {
		var n string
		if err := r.Scan(&n); err != nil {
			return err
		}
		if !strings.HasPrefix(n, "sqlite_") && leftOut(n) {
			indexLeft = append(indexLeft, n)
		}
		return nil
	}, `SELECT name FROM sqlite_master`); err != nil {
		return rep, fmt.Errorf("store: read the schema: %w", err)
	}
	rep.add("no search index", len(indexLeft) == 0, "%d search index objects in the new file%s", len(indexLeft),
		map[bool]string{true: "", false: ": " + firstOf(indexLeft, 3)}[len(indexLeft) == 0])

	// What the runner's file loses, recomputed here from the old file.
	rmSeq, rmX := map[int64]bool{}, map[string]bool{}
	if c != nil {
		rmSeq, rmX, rep.Turns, rep.Confirmed, rep.Kept, err = confirmedTurns(old, c)
		if err != nil {
			return rep, err
		}
	}

	// 3. Events: the same rows but the confirmed ones, by one hash each.
	ev, err := compareEvents(old, nw, rmSeq)
	if err != nil {
		return rep, err
	}
	rep.Removed.Events = ev.removed
	rep.add("events", ev.ok(), "%d kept, %d removed (%d confirmed); hash %s new %s%s",
		ev.kept, ev.removed, len(rmSeq), short(ev.oldHash), short(ev.newHash), ev.problem)

	// 4. Calls: each one's fields and joined top.
	cs, err := compareCalls(old, nw, rmX)
	if err != nil {
		return rep, err
	}
	rep.Removed.Calls = cs.removed
	rep.add("calls", cs.ok(), "%d kept (%d with a top in pieces), %d removed, %d with a top the old file cannot read either%s",
		cs.kept, cs.split, cs.removed, cs.oldFlaws, cs.problem)

	// 5. Every other table, row by row; replies and call_turns but the
	// confirmed turns' calls.
	for _, o := range oldObjs {
		if o.kind != "table" || o.name == "events" || o.name == "calls" || o.name == "pieces" {
			continue
		}
		var skip map[string]bool
		if o.name == "replies" || o.name == "call_turns" {
			skip = rmX
		}
		tc, err := compareTable(old, nw, o.name, skip)
		if err != nil {
			return rep, err
		}
		switch o.name {
		case "replies":
			rep.Removed.Replies = tc.removed
		case "call_turns":
			rep.Removed.CallTurns = tc.removed
		}
		rep.add("table "+o.name, tc.ok(), "%d rows kept, %d removed%s", tc.kept, tc.removed, tc.problem)
	}

	// AUTOINCREMENT's counters, which schemaOf leaves out with SQLite's own
	// tables: a lower one would hand out an id again.
	var seqTable int
	if err := old.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name = 'sqlite_sequence'`).Scan(&seqTable); err != nil {
		return rep, fmt.Errorf("store: read the schema: %w", err)
	}
	if seqTable == 1 {
		tc, err := compareTable(old, nw, "sqlite_sequence", nil)
		if err != nil {
			return rep, err
		}
		rep.add("table sqlite_sequence", tc.ok(), "%d counters%s", tc.kept, tc.problem)
	}

	// The highest seq handed out is the same: the next seq is never one
	// handed out before.
	ol, err := lastSeq(old, "main")
	if err != nil {
		return rep, fmt.Errorf("store: read the last seq: %w", err)
	}
	nl, err := lastSeq(nw, "main")
	if err != nil {
		return rep, fmt.Errorf("store: read the last seq: %w", err)
	}
	rep.add("last_seq", ol == nl, "the old file handed out up to %d, the new one up to %d", ol, nl)

	// 6. Every piece the new file names is there, under its own hash, but
	// where the old file has the same flaw.
	pc, err := checkPieces(old, nw)
	if err != nil {
		return rep, err
	}
	rep.OldFlaws = pc.old
	rep.add("pieces", pc.problem == "", "%d named, %d held, every one hashes to its name but %d flaws the old file has the same (listed)%s",
		pc.named, pc.held, len(pc.old), pc.problem)

	// 7. Calls read through the store, from both files.
	sc, err := sampleCalls(old, nw, VerifySample, flawedCalls(pc.old))
	if err != nil {
		return rep, err
	}
	rep.add("call_context", sc.problem == "", "%d random calls read in full from both files, byte for byte; %d of them unreadable in both, by a flaw of the old file%s",
		sc.n, sc.oldFlaws, sc.problem)
	return rep, nil
}

func firstOf(s []string, n int) string {
	if len(s) > n {
		return strings.Join(s[:n], "; ") + fmt.Sprintf("; and %d more", len(s)-n)
	}
	return strings.Join(s, "; ")
}

func short(h []byte) string {
	if len(h) == 0 {
		return "-"
	}
	return hex.EncodeToString(h)
}

func sameSchema(a, b []schemaObject) bool {
	key := func(os []schemaObject) []string {
		out := make([]string, len(os))
		for i, o := range os {
			out[i] = o.kind + "\x00" + o.name + "\x00" + o.table + "\x00" + o.sql
		}
		sort.Strings(out)
		return out
	}
	return slices.Equal(key(a), key(b))
}

// diff is what one comparison found.
type diff struct {
	kept, removed, split int64
	// oldFlaws counts rows the old file cannot read either, copied as is.
	oldFlaws         int64
	oldHash, newHash []byte
	problem          string
}

func (d diff) ok() bool { return d.problem == "" }

func (d *diff) fail(format string, args ...any) {
	if d.problem == "" {
		d.problem = "; " + fmt.Sprintf(format, args...)
	}
}

// field writes one value to h with its type and length, so no two rows
// write the same bytes.
func field(h interface{ Write([]byte) (int, error) }, v any) {
	var b [binary.MaxVarintLen64 + 1]byte
	switch x := v.(type) {
	case nil:
		h.Write([]byte{0})
	case int64:
		b[0] = 1
		n := binary.PutVarint(b[1:], x)
		h.Write(b[:n+1])
	case float64:
		b[0] = 2
		binary.BigEndian.PutUint64(b[1:9], math.Float64bits(x))
		h.Write(b[:9])
	case string:
		b[0] = 3
		n := binary.PutUvarint(b[1:], uint64(len(x)))
		h.Write(b[:n+1])
		h.Write([]byte(x))
	case []byte:
		b[0] = 4
		n := binary.PutUvarint(b[1:], uint64(len(x)))
		h.Write(b[:n+1])
		h.Write(x)
	default:
		fmt.Fprintf(writerOf{h}, "\x05%T:%v", v, v)
	}
}

type writerOf struct {
	h interface{ Write([]byte) (int, error) }
}

func (w writerOf) Write(p []byte) (int, error) { return w.h.Write(p) }

// compareEvents walks both files' events in seq order: every old event is
// in the new file unchanged, but those of rm; none of rm is; the new file
// has no other. One hash over (seq, session, turn, kind, time, client, data)
// of the events kept, in each file, must be equal.
func compareEvents(old, nw *sql.DB, rm map[int64]bool) (diff, error) {
	var d diff
	const q = `SELECT seq, session, turn, kind, time, client, data FROM events ORDER BY seq`
	or, err := old.Query(q)
	if err != nil {
		return d, fmt.Errorf("store: read events: %w", err)
	}
	defer or.Close()
	nr, err := nw.Query(q)
	if err != nil {
		return d, fmt.Errorf("store: read events: %w", err)
	}
	defer nr.Close()
	type ev struct {
		seq, time                         int64
		session, turn, kind, client, data string
	}
	next := func(r *sql.Rows) (ev, bool, error) {
		var e ev
		if !r.Next() {
			return e, false, r.Err()
		}
		err := r.Scan(&e.seq, &e.session, &e.turn, &e.kind, &e.time, &e.client, &e.data)
		return e, true, err
	}
	hash := func(h interface{ Write([]byte) (int, error) }, e ev) {
		field(h, e.seq)
		field(h, e.session)
		field(h, e.turn)
		field(h, e.kind)
		field(h, e.time)
		field(h, e.client)
		field(h, e.data)
	}
	oh, nh := sha256.New(), sha256.New()
	o, oOK, err := next(or)
	if err != nil {
		return d, fmt.Errorf("store: read events: %w", err)
	}
	n, nOK, err := next(nr)
	if err != nil {
		return d, fmt.Errorf("store: read events: %w", err)
	}
	for oOK || nOK {
		switch {
		case oOK && (!nOK || o.seq < n.seq):
			if rm[o.seq] {
				d.removed++
			} else {
				d.fail("event %d is missing from the new file", o.seq)
			}
			if o, oOK, err = next(or); err != nil {
				return d, fmt.Errorf("store: read events: %w", err)
			}
		case nOK && (!oOK || n.seq < o.seq):
			d.fail("event %d is in the new file only", n.seq)
			if n, nOK, err = next(nr); err != nil {
				return d, fmt.Errorf("store: read events: %w", err)
			}
		default:
			if rm[o.seq] {
				d.fail("event %d of a confirmed turn is still in the new file", o.seq)
			}
			d.kept++
			hash(oh, o)
			hash(nh, n)
			if o != n {
				d.fail("event %d differs", o.seq)
			}
			if o, oOK, err = next(or); err != nil {
				return d, fmt.Errorf("store: read events: %w", err)
			}
			if n, nOK, err = next(nr); err != nil {
				return d, fmt.Errorf("store: read events: %w", err)
			}
		}
	}
	d.oldHash, d.newHash = oh.Sum(nil), nh.Sum(nil)
	if !bytes.Equal(d.oldHash, d.newHash) {
		d.fail("the events' hashes differ")
	}
	if d.removed != int64(len(rm)) {
		d.fail("%d events were confirmed and %d removed", len(rm), d.removed)
	}
	return d, nil
}

// compareCalls walks both files' calls by exchange: each kept call has the
// same session, vendor, time, size and piece list, and its top, joined from
// its pieces in each file, has the same SHA-256.
func compareCalls(old, nw *sql.DB, rm map[string]bool) (diff, error) {
	var d diff
	const q = `SELECT exchange, session, vendor, time, size, top, pieces, top_pieces FROM calls ORDER BY exchange`
	or, err := old.Query(q)
	if err != nil {
		return d, fmt.Errorf("store: read calls: %w", err)
	}
	defer or.Close()
	nr, err := nw.Query(q)
	if err != nil {
		return d, fmt.Errorf("store: read calls: %w", err)
	}
	defer nr.Close()
	type call struct {
		exchange, session, vendor, top, list string
		time, size                           int64
		tops                                 []byte
	}
	next := func(r *sql.Rows) (call, bool, error) {
		var c call
		if !r.Next() {
			return c, false, r.Err()
		}
		err := r.Scan(&c.exchange, &c.session, &c.vendor, &c.time, &c.size, &c.top, &c.list, &c.tops)
		return c, true, err
	}
	oldS, newS := frozenStore(old), frozenStore(nw)
	o, oOK, err := next(or)
	if err != nil {
		return d, fmt.Errorf("store: read calls: %w", err)
	}
	n, nOK, err := next(nr)
	if err != nil {
		return d, fmt.Errorf("store: read calls: %w", err)
	}
	for oOK || nOK {
		switch {
		case oOK && (!nOK || o.exchange < n.exchange):
			if rm[o.exchange] {
				d.removed++
			} else {
				d.fail("call %s is missing from the new file", o.exchange)
			}
			if o, oOK, err = next(or); err != nil {
				return d, fmt.Errorf("store: read calls: %w", err)
			}
		case nOK && (!oOK || n.exchange < o.exchange):
			d.fail("call %s is in the new file only", n.exchange)
			if n, nOK, err = next(nr); err != nil {
				return d, fmt.Errorf("store: read calls: %w", err)
			}
		default:
			if rm[o.exchange] {
				d.fail("call %s of a confirmed turn is still in the new file", o.exchange)
			}
			d.kept++
			if len(n.tops) > 0 {
				d.split++
			}
			if o.session != n.session || o.vendor != n.vendor || o.time != n.time || o.size != n.size || o.list != n.list {
				d.fail("call %s differs in its fields or pieces", o.exchange)
			}
			ot, oerr := oldS.joinTop([]byte(o.top), o.tops)
			nt, nerr := newS.joinTop([]byte(n.top), n.tops)
			switch {
			case oerr != nil && nerr != nil && o.top == n.top && bytes.Equal(o.tops, n.tops):
				// A piece of the top is missing in the old file too: the row
				// is copied as is, and the piece check lists the flaw.
				d.oldFlaws++
			case oerr != nil:
				d.fail("call %s: the old top cannot be read", o.exchange)
			case nerr != nil:
				d.fail("call %s: the new top cannot be read", o.exchange)
			case sha256.Sum256(ot) != sha256.Sum256(nt):
				d.fail("call %s: the joined top differs", o.exchange)
			}
			if o, oOK, err = next(or); err != nil {
				return d, fmt.Errorf("store: read calls: %w", err)
			}
			if n, nOK, err = next(nr); err != nil {
				return d, fmt.Errorf("store: read calls: %w", err)
			}
		}
	}
	if d.removed != int64(countCalls(old, rm)) {
		d.fail("the confirmed turns name %d calls and %d were removed", countCalls(old, rm), d.removed)
	}
	return d, nil
}

// countCalls counts the calls of rm the old file keeps.
func countCalls(old *sql.DB, rm map[string]bool) int {
	n := 0
	_ = eachRow(old, func(r *sql.Rows) error {
		var x string
		if err := r.Scan(&x); err != nil {
			return err
		}
		if rm[x] {
			n++
		}
		return nil
	}, `SELECT exchange FROM calls`)
	return n
}

// compareTable compares a table's rows in both files, every column, in the
// order of all its columns. With skip, an old row whose exchange it names
// is not in the new file, and no new row is.
func compareTable(old, nw *sql.DB, table string, skip map[string]bool) (diff, error) {
	var d diff
	var cols []string
	if err := eachRow(old, func(r *sql.Rows) error {
		var c string
		if err := r.Scan(&c); err != nil {
			return err
		}
		cols = append(cols, `"`+c+`"`)
		return nil
	}, `SELECT name FROM pragma_table_info(?) ORDER BY cid`, table); err != nil {
		return d, fmt.Errorf("store: read table %s: %w", table, err)
	}
	if len(cols) == 0 {
		return d, fmt.Errorf("store: table %s has no columns", table)
	}
	xi := slices.Index(cols, `"exchange"`)
	q := `SELECT ` + strings.Join(cols, ", ") + ` FROM "` + table + `" ORDER BY ` + strings.Join(cols, ", ")
	read := func(db *sql.DB, isOld bool) ([]byte, int64, int64, error) {
		h := sha256.New()
		var kept, removed int64
		rows, err := db.Query(q)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("store: read table %s: %w", table, err)
		}
		defer rows.Close()
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		for rows.Next() {
			if err := rows.Scan(ptrs...); err != nil {
				return nil, 0, 0, fmt.Errorf("store: read table %s: %w", table, err)
			}
			// The seq floor is the copy's own row; the seq check reads it.
			if table == "meta" && vals[0] == seqFloorKey {
				continue
			}
			if skip != nil && xi >= 0 {
				x, _ := vals[xi].(string)
				if skip[x] {
					if isOld {
						removed++
						continue
					}
					d.fail("a row of %s names %s, a call of a confirmed turn", table, x)
				}
			}
			kept++
			for _, v := range vals {
				field(h, v)
			}
		}
		return h.Sum(nil), kept, removed, rows.Err()
	}
	oh, ok, removed, err := read(old, true)
	if err != nil {
		return d, err
	}
	nh, nk, _, err := read(nw, false)
	if err != nil {
		return d, err
	}
	d.kept, d.removed, d.oldHash, d.newHash = ok, removed, oh, nh
	if ok != nk {
		d.fail("%d rows in the old file, %d in the new", ok, nk)
	} else if !bytes.Equal(oh, nh) {
		d.fail("the rows differ")
	}
	return d, nil
}

// PieceFlaw is a piece a record names that is not as named: missing, or
// its bytes not hashing to its name, or its size not theirs. Owner says
// what names it: "call X", "call X's top", "reply X", "alias X", or the
// table that holds a misnamed row.
type PieceFlaw struct {
	Owner, Piece, Kind string
}

func (f PieceFlaw) String() string { return f.Owner + ": piece " + f.Piece + ": " + f.Kind }

// heldPiece is what a record holds under a hash: in pieces or, waiting,
// sent_pieces, and what is wrong with it ("" when nothing).
type heldPiece struct {
	inPieces, inSent bool
	flaw             string
}

// flawsOf reads every piece the record in db holds, and every piece its
// calls, their tops, its replies and its aliases name, and answers each
// flaw, how many pieces are named and how many held.
func flawsOf(db *sql.DB) (flaws []PieceFlaw, named, held int, err error) {
	pieces := map[string]*heldPiece{}
	for _, t := range []string{"pieces", "sent_pieces"} {
		var exists int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, t).Scan(&exists); err != nil {
			return nil, 0, 0, fmt.Errorf("store: read pieces: %w", err)
		}
		if exists == 0 {
			continue
		}
		if err := eachRow(db, func(r *sql.Rows) error {
			var h string
			var b []byte
			var size int
			if err := r.Scan(&h, &b, &size); err != nil {
				return err
			}
			hp := pieces[h]
			if hp == nil {
				hp = &heldPiece{}
				pieces[h] = hp
			}
			var flaw string
			if sum := sha256.Sum256(b); hex.EncodeToString(sum[:]) != h {
				flaw = "its bytes hash to " + hex.EncodeToString(sum[:])
			} else if size != len(b) {
				flaw = fmt.Sprintf("it says %d bytes and holds %d", size, len(b))
			}
			if t == "pieces" {
				hp.inPieces = true
				held++
				hp.flaw = flaw
			} else {
				hp.inSent = true
				if !hp.inPieces {
					hp.flaw = flaw
				}
			}
			if flaw != "" {
				flaws = append(flaws, PieceFlaw{Owner: "a row of " + t, Piece: h, Kind: flaw})
			}
			return nil
		}, `SELECT hash, bytes, size FROM `+t); err != nil {
			return nil, 0, 0, fmt.Errorf("store: read pieces: %w", err)
		}
	}
	seen := map[string]bool{}
	// need checks a piece owner names; sent says it may be waiting in
	// sent_pieces (an alias's).
	need := func(owner, h string, sent bool) {
		seen[h] = true
		hp := pieces[h]
		switch {
		case hp == nil || (!hp.inPieces && !(sent && hp.inSent)):
			flaws = append(flaws, PieceFlaw{Owner: owner, Piece: h, Kind: "missing"})
		case hp.flaw != "":
			flaws = append(flaws, PieceFlaw{Owner: owner, Piece: h, Kind: hp.flaw})
		}
	}
	if err := eachRow(db, func(r *sql.Rows) error {
		var x, list string
		var tops []byte
		if err := r.Scan(&x, &list, &tops); err != nil {
			return err
		}
		var refs []pieceRef
		if err := json.Unmarshal([]byte(list), &refs); err != nil {
			flaws = append(flaws, PieceFlaw{Owner: "call " + x, Kind: "its piece list cannot be read"})
			return nil
		}
		for _, p := range refs {
			need("call "+x, p.Hash, false)
		}
		ts, err := decodeTopPieces(tops)
		if err != nil {
			flaws = append(flaws, PieceFlaw{Owner: "call " + x + "'s top", Kind: "its top pieces cannot be read"})
			return nil
		}
		for _, p := range ts {
			need("call "+x+"'s top", p.hash, false)
		}
		return nil
	}, `SELECT exchange, pieces, top_pieces FROM calls`); err != nil {
		return nil, 0, 0, fmt.Errorf("store: read calls: %w", err)
	}
	if err := eachRow(db, func(r *sql.Rows) error {
		var x, h string
		if err := r.Scan(&x, &h); err != nil {
			return err
		}
		need("reply "+x, h, false)
		return nil
	}, `SELECT exchange, hash FROM replies`); err != nil {
		return nil, 0, 0, fmt.Errorf("store: read replies: %w", err)
	}
	if err := eachRow(db, func(r *sql.Rows) error {
		var sent, h string
		if err := r.Scan(&sent, &h); err != nil {
			return err
		}
		need("alias "+sent, h, true)
		return nil
	}, `SELECT sent, kept FROM piece_aliases`); err != nil {
		return nil, 0, 0, fmt.Errorf("store: read aliases: %w", err)
	}
	return flaws, len(seen), held, nil
}

// pieceCheck is what checkPieces found.
type pieceCheck struct {
	named, held int
	// old are the new file's flaws the old file has the same; problem the
	// first one it has not.
	old     []PieceFlaw
	problem string
}

// checkPieces checks every piece the new file names and holds (flawsOf),
// judged against the old file: a flaw the old file has the same, the same
// piece of the same owner wrong the same way, is the old file's and is
// listed, not failed. Any other flaw fails. The old file is read only when
// the new one has a flaw.
func checkPieces(old, nw *sql.DB) (pieceCheck, error) {
	var pc pieceCheck
	nf, named, held, err := flawsOf(nw)
	if err != nil {
		return pc, err
	}
	pc.named, pc.held = named, held
	if len(nf) == 0 {
		return pc, nil
	}
	of, _, _, err := flawsOf(old)
	if err != nil {
		return pc, err
	}
	inOld := map[PieceFlaw]bool{}
	for _, f := range of {
		inOld[f] = true
	}
	for _, f := range nf {
		if inOld[f] {
			pc.old = append(pc.old, f)
		} else if pc.problem == "" {
			pc.problem = "; a flaw the old file does not have: " + f.String()
		}
	}
	return pc, nil
}

// flawedCalls are the calls a flaw's owner names: a call, its top, or its
// reply. Reading them through CallContext fails in both files the same way.
func flawedCalls(fs []PieceFlaw) map[string]bool {
	out := map[string]bool{}
	for _, f := range fs {
		for _, pre := range []string{"call ", "reply "} {
			if x, ok := strings.CutPrefix(f.Owner, pre); ok {
				out[strings.TrimSuffix(x, "'s top")] = true
			}
		}
	}
	return out
}

// sampleCheck is what sampleCalls found.
type sampleCheck struct {
	n, oldFlaws int
	problem     string
}

// sampleCalls reads n random calls of the new file, all when it has fewer,
// through CallContext with full, from both files, and compares them byte for
// byte.
func sampleCalls(old, nw *sql.DB, n int, flawed map[string]bool) (sampleCheck, error) {
	var sc sampleCheck
	var all []string
	if err := eachRow(nw, func(r *sql.Rows) error {
		var x string
		if err := r.Scan(&x); err != nil {
			return err
		}
		all = append(all, x)
		return nil
	}, `SELECT exchange FROM calls ORDER BY exchange`); err != nil {
		return sc, fmt.Errorf("store: read calls: %w", err)
	}
	// A partial Fisher-Yates shuffle from crypto/rand.
	for i := 0; i < len(all) && i < n; i++ {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(len(all)-i)))
		if err != nil {
			return sc, fmt.Errorf("store: pick calls: %w", err)
		}
		k := i + int(j.Int64())
		all[i], all[k] = all[k], all[i]
	}
	oldS, newS := frozenStore(old), frozenStore(nw)
	for _, x := range all[:min(n, len(all))] {
		sc.n++
		oc, of, oerr := oldS.CallContext(x, true)
		nc, nf, nerr := newS.CallContext(x, true)
		if oerr != nil && nerr != nil && flawed[x] {
			// A piece of the call is flawed in the old file the same way.
			sc.oldFlaws++
			continue
		}
		if oerr != nil || nerr != nil || !of || !nf {
			if sc.problem == "" {
				sc.problem = "; call " + x + " cannot be read from both files"
			}
			continue
		}
		ob, _ := json.Marshal(oc)
		nb, _ := json.Marshal(nc)
		if !bytes.Equal(ob, nb) && sc.problem == "" {
			sc.problem = "; call " + x + " reads differently"
		}
	}
	return sc, nil
}
