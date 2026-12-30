// Package settingstest sets values in a settings database, for tests. The
// service has no way to change one (0.7.4), so a test writes what an earlier
// release stored: the row of the changed keys, and the change waiting to reach
// the record. The package imports nothing of the module.
package settingstest

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"

	_ "modernc.org/sqlite"
)

// Set puts the keys of values, a JSON object by dotted name such as
// {"context.history_budget":0.3}, on top of what the settings database at
// path holds, and moves the settings version up by one. It returns the new
// version. The database is one settings.OpenDB made.
func Set(t testing.TB, path, values string) int64 {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v, err := set(db, values)
	if err != nil {
		t.Fatalf("settingstest: %v", err)
	}
	return v
}

func set(db *sql.DB, values string) (int64, error) {
	tx, err := db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	row := map[string]json.RawMessage{}
	var stored string
	switch err := tx.QueryRow(`SELECT value FROM settings WHERE name = 'permissions'`).Scan(&stored); err {
	case nil:
		if err := json.Unmarshal([]byte(stored), &row); err != nil {
			return 0, err
		}
	case sql.ErrNoRows:
	default:
		return 0, err
	}
	sent := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(values), &sent); err != nil {
		return 0, err
	}
	maps.Copy(row, sent)
	b, err := json.Marshal(row)
	if err != nil {
		return 0, err
	}
	keys, err := json.Marshal(slices.Sorted(maps.Keys(sent)))
	if err != nil {
		return 0, err
	}
	const at = "2026-12-24T00:00:00Z"
	if _, err := tx.Exec(`INSERT INTO settings(name, value, updated) VALUES ('permissions', ?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value`, string(b), at); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'version'`); err != nil {
		return 0, err
	}
	var v int64
	if err := tx.QueryRow(`SELECT value FROM meta WHERE key = 'version'`).Scan(&v); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`INSERT INTO changes(id, time, setting, keys, version) VALUES (?, ?, 'permissions', ?, ?)`,
		fmt.Sprintf("evt_%016x", v), at, string(keys), v); err != nil {
		return 0, err
	}
	return v, tx.Commit()
}
