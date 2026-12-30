package settings

// DB is control's settings store: settings.db in the data folder, beside
// events.db and jobs.db. It holds only what the person changed: the policy, as
// an overlay on the defaults (defaults.go). The saved agents are not here: they
// are in jobs.db, beside their keys (queue/agents.go). No settings file is read.
//
// Nothing in the service changes a value (0.7.4): the store reads what is
// there. The changes table holds each change an earlier release made. One not
// yet in the record when that release stopped is handed to the sink, and tried
// again until the sink takes it, so no change is missing from the record. A
// row names keys, never values.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	_ "modernc.org/sqlite"
)

// DBFile is the settings database in the data folder.
const DBFile = "settings.db"

// The settings a settings.changed event names. A change of agents is the
// queue's (queue/agents.go), not one of this database.
const (
	SettingPermissions = "permissions"
	SettingAgents      = "agents"
)

// What a turn's refusal says of a stored setting that cannot be used.
const (
	dbPolicyWhere = "the values in the settings database"
	dbPolicyFix   = "Check settings.db in the data folder"
)

// Change is one change of the settings, as the record keeps it
// (settings.changed): which setting, the names of the keys that changed, and
// the settings version it made. Never a value.
type Change struct {
	ID      string
	Time    time.Time
	Setting string   // permissions; instructions too before 0.7.4
	Keys    []string // such as context.history_budget
	File    string   // on an import: the file the setting came from
	Version int64    // the settings version after the change
	// By is who made the change, as the record's event.By in JSON (the
	// package imports nothing of the module, so it keeps the bytes). Empty
	// for AgentBus's own changes (an import, an upgrade) and before 0.6.16.
	By json.RawMessage
}

// Info is the settings database's state, for GET /api/v0/settings.
type Info struct {
	Version  int64     // moves up by one with every change
	Created  time.Time // when the database was made
	Changed  time.Time // when the last change was made; zero for none
	Imported time.Time // when a release before 0.7.1 imported the files of 0.4; zero for none
	Files    []string  // the files it imported
}

// DB keeps the settings in settings.db.
type DB struct {
	db   *sql.DB
	now  func() time.Time
	mu   sync.Mutex // one use of the database at a time
	pubM sync.Mutex // one publish at a time

	sinkMu sync.Mutex
	sink   func(Change) error
	logf   func(string, ...any)
	stop   chan struct{}
	done   chan struct{}

	protect []string
}

const schema = `
CREATE TABLE IF NOT EXISTS meta(key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS settings(name TEXT PRIMARY KEY, value TEXT NOT NULL, updated TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS changes(seq INTEGER PRIMARY KEY AUTOINCREMENT, id TEXT NOT NULL UNIQUE, time TEXT NOT NULL,
	setting TEXT NOT NULL, keys TEXT NOT NULL, file TEXT NOT NULL DEFAULT '', version INTEGER NOT NULL, published TEXT,
	actor TEXT NOT NULL DEFAULT '');
CREATE INDEX IF NOT EXISTS changes_unpublished ON changes(seq) WHERE published IS NULL;
`

// Open opens or makes the settings database of the data folder dir, whose
// own files Protected then answers. A database it makes starts on the
// defaults, at settings version 0. now nil is time.Now.
func Open(dir string, now func() time.Time) (*DB, error) {
	d, err := OpenDB(filepath.Join(dir, DBFile), now)
	if err != nil {
		return nil, err
	}
	d.SetProtected(dir)
	return d, nil
}

// OpenDB opens or makes the settings database at path. A new one starts on
// the defaults as they are, at settings version 0. now nil is time.Now.
func OpenDB(path string, now func() time.Time) (*DB, error) {
	if now == nil {
		now = time.Now
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "synchronous(FULL)")
	q.Add("_txlock", "immediate")
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("settings: open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("settings: the database %s could not be made: %w", path, err)
	}
	if err := addChangesColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("settings: the database %s could not be made: %w", path, err)
	}
	if err := create(db, now()); err != nil {
		db.Close()
		return nil, fmt.Errorf("settings: the database %s could not be made: %w", path, err)
	}
	return &DB{db: db, now: now}, nil
}

// addChangesColumns gives a changes table made by an older release the
// column added since: actor (0.6.16).
func addChangesColumns(db *sql.DB) error {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('changes')`)
	if err != nil {
		return err
	}
	has := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		has[n] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, col := range []string{"actor"} {
		if has[col] {
			continue
		}
		if _, err := db.Exec(`ALTER TABLE changes ADD COLUMN ` + col + ` TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add %s: %w", col, err)
		}
	}
	return nil
}

// create marks a new database made, at version 0. A database made already is
// left as it is.
func create(db *sql.DB, now time.Time) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	made, err := meta(tx, "created")
	if err != nil || made != "" {
		return err
	}
	t := now.UTC().Format(time.RFC3339Nano)
	if _, err := tx.Exec(`INSERT OR IGNORE INTO meta(key, value) VALUES ('version', '0'), ('created', ?)`, t); err != nil {
		return err
	}
	return tx.Commit()
}

// SetProtected sets what Protected answers: the data folder's own files.
func (d *DB) SetProtected(dir string) { d.protect = protected(dir) }

// Protected are the data folder's own files.
func (d *DB) Protected() []string { return d.protect }

// Close stops publishing and closes the database. Changes not yet stored in
// the record stay, and are stored after the next start.
func (d *DB) Close() error {
	d.sinkMu.Lock()
	stop, done := d.stop, d.done
	d.stop = nil
	d.sinkMu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
	return d.db.Close()
}

// state is what one read of the database holds.
type state struct {
	version int64
	overlay flat
	created time.Time
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	QueryRow(string, ...any) *sql.Row
	Query(string, ...any) (*sql.Rows, error)
}

func meta(q querier, key string) (string, error) {
	var v string
	err := q.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// afterVersionRead, when set, runs in readState between the read of the
// settings version and the reads of the values. Tests only: it lets another
// handle write in between.
var afterVersionRead func()

func readState(q querier) (state, error) {
	var s state
	v, err := meta(q, "version")
	if err != nil {
		return s, err
	}
	if s.version, err = strconv.ParseInt(v, 10, 64); err != nil {
		return s, fmt.Errorf("settings: the stored version %q is not a number", v)
	}
	if afterVersionRead != nil {
		afterVersionRead()
	}
	c, err := meta(q, "created")
	if err != nil {
		return s, err
	}
	s.created, _ = time.Parse(time.RFC3339Nano, c)
	var raw string
	switch err := q.QueryRow(`SELECT value FROM settings WHERE name = ?`, SettingPermissions).Scan(&raw); {
	case errors.Is(err, sql.ErrNoRows):
		s.overlay = flat{}
	case err != nil:
		return s, err
	default:
		if err := json.Unmarshal([]byte(raw), &s.overlay); err != nil {
			s.overlay = nil // read as broken by policyOf
		}
	}
	return s, nil
}

// policyOf is the policy s holds, and its version. A stored overlay that
// cannot be used is an *Error.
func (s state) policyOf() (Policy, Version, error) {
	if s.overlay == nil {
		return Policy{}, "", &Error{Setting: SettingPermissions, Where: dbPolicyWhere, Why: "they are not readable", Fix: dbPolicyFix}
	}
	p, err := applyOverlay(defaultPolicy(), s.overlay)
	if err != nil {
		return Policy{}, "", &Error{Setting: SettingPermissions, Where: dbPolicyWhere, Why: err.Error(), Fix: dbPolicyFix}
	}
	return p, policyVersion(p), nil
}

// read is the database's state, from one transaction: the settings version
// and every value belong together, even when another process writes the
// file in between. The transaction is read-only, so it takes no write lock
// (the database opens with _txlock=immediate, which a read-only one skips):
// a writer elsewhere never holds up a read.
func (d *DB) read() (state, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, err := func() (state, error) {
		tx, err := d.db.BeginTx(context.Background(), &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return state{}, err
		}
		defer tx.Rollback()
		return readState(tx)
	}()
	if err != nil {
		return s, &Error{Setting: "settings", Where: "the settings database", Why: err.Error(), Fix: "Check the data folder"}
	}
	return s, nil
}

// Policy is the policy: the defaults with the person's changes on top.
func (d *DB) Policy() (Policy, Version, error) {
	s, err := d.read()
	if err != nil {
		return Policy{}, "", err
	}
	return s.policyOf()
}

// Snapshot is the policy and the settings version, read at one moment.
func (d *DB) Snapshot() (Snapshot, error) {
	s, err := d.read()
	if err != nil {
		return Snapshot{}, err
	}
	var out Snapshot
	out.Revision = s.version
	if out.Policy, out.PolicyVersion, err = s.policyOf(); err != nil {
		return Snapshot{}, err
	}
	out.HistoryBudget = out.Policy.HistoryBudget()
	return out, nil
}

// Info is the database's state.
func (d *DB) Info() (Info, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s, err := readState(d.db)
	if err != nil {
		return Info{}, err
	}
	in := Info{Version: s.version, Created: s.created}
	var last string
	if err := d.db.QueryRow(`SELECT time FROM changes ORDER BY seq DESC LIMIT 1`).Scan(&last); err == nil {
		in.Changed, _ = time.Parse(time.RFC3339Nano, last)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Info{}, err
	}
	if t, _ := meta(d.db, "imported"); t != "" {
		in.Imported, _ = time.Parse(time.RFC3339Nano, t)
	}
	if f, _ := meta(d.db, "imported_files"); f != "" {
		_ = json.Unmarshal([]byte(f), &in.Files)
	}
	return in, nil
}

// RemovedKey ends the key that says an agent was removed: its change names the
// agent's id and <id>.removed, so the event tells a removal from the agent's
// making, which names the id alone.
const RemovedKey = ".removed"

// RetryEvery is how often changes the sink refused are tried again.
var RetryEvery = 5 * time.Second

// SetSink sets where changes go once stored: sink stores one change's event
// in the record, and must store an id once however often it is called with
// it (store.AppendOnce). Changes waiting from before are handed over now,
// and a change the sink refuses is tried again every RetryEvery until it
// takes it. logf, when set, logs a refusal.
func (d *DB) SetSink(sink func(Change) error, logf func(string, ...any)) {
	d.sinkMu.Lock()
	d.sink, d.logf = sink, logf
	start := d.stop == nil
	if start {
		d.stop, d.done = make(chan struct{}), make(chan struct{})
	}
	stop, done := d.stop, d.done
	d.sinkMu.Unlock()
	if start {
		go d.retry(stop, done, RetryEvery)
	}
	d.Publish()
}

func (d *DB) retry(stop, done chan struct{}, every time.Duration) {
	defer close(done)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			d.Publish()
		}
	}
}

// Publish hands each change not yet in the record to the sink, oldest first,
// and marks it once the sink took it. It stops at the first the sink
// refuses: the next try starts there. It reports how many are still waiting.
func (d *DB) Publish() (waiting int) {
	d.sinkMu.Lock()
	sink, logf := d.sink, d.logf
	d.sinkMu.Unlock()
	if sink == nil {
		return -1
	}
	d.pubM.Lock()
	defer d.pubM.Unlock()
	pending, err := d.pending()
	if err != nil {
		if logf != nil {
			logf("settings.unpublished reason=read")
		}
		return -1
	}
	for i, c := range pending {
		if err := sink(c); err != nil {
			if logf != nil {
				logf("settings.unpublished id=%s setting=%s reason=record", c.ID, c.Setting)
			}
			return len(pending) - i
		}
		d.mu.Lock()
		_, err := d.db.Exec(`UPDATE changes SET published = ? WHERE id = ?`, d.now().UTC().Format(time.RFC3339Nano), c.ID)
		d.mu.Unlock()
		if err != nil {
			if logf != nil {
				logf("settings.unpublished id=%s setting=%s reason=mark", c.ID, c.Setting)
			}
			return len(pending) - i
		}
	}
	return 0
}

func (d *DB) pending() ([]Change, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	rows, err := d.db.Query(`SELECT id, time, setting, keys, file, version, actor FROM changes WHERE published IS NULL ORDER BY seq`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		var t, keys, by string
		if err := rows.Scan(&c.ID, &t, &c.Setting, &keys, &c.File, &c.Version, &by); err != nil {
			return nil, err
		}
		if by != "" {
			c.By = json.RawMessage(by)
		}
		c.Time, _ = time.Parse(time.RFC3339Nano, t)
		_ = json.Unmarshal([]byte(keys), &c.Keys)
		out = append(out, c)
	}
	return out, rows.Err()
}
