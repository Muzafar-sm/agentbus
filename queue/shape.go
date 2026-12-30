package queue

// The shape of control's data: one row of meta, written as the file is made. A
// file of another shape is not read, and nothing here upgrades one: the release
// a shape came with ships the program that does.

import (
	"database/sql"
	"errors"
	"fmt"
)

// ShapeKey and Shape are the row of meta that says a jobs.db has this shape.
const (
	ShapeKey = "shape"
	Shape    = "0.7.6"
)

var (
	// ErrTooOld: the file is from before Shape.
	ErrTooOld = errors.New("queue: the data is from before " + Shape)
	// ErrOtherShape: the file names a shape this build does not know, such as
	// a later release's.
	ErrOtherShape = errors.New("queue: the data is of a release this one does not know")
)

// CheckShape says which of these errors holds for the file at path, which is
// there, or nil. It changes nothing.
func CheckShape(path string) error {
	db, err := OpenFile(path, true)
	if err != nil {
		return err
	}
	defer db.Close()
	_, err = shapeOf(db)
	return err
}

// shapeOf says whether the file is empty, or why it is not of this shape.
func shapeOf(db rowReader) (empty bool, err error) {
	var tables, hasMeta int
	if err := db.QueryRow(`SELECT COUNT(*), COUNT(*) FILTER (WHERE name = 'meta') FROM sqlite_master WHERE type = 'table'`).Scan(&tables, &hasMeta); err != nil {
		return false, fmt.Errorf("queue: read tables: %w", err)
	}
	if tables == 0 {
		return true, nil
	}
	var v string
	if hasMeta > 0 {
		if err := db.QueryRow(`SELECT value FROM meta WHERE key = ?`, ShapeKey).Scan(&v); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("queue: read meta: %w", err)
		}
	}
	switch v {
	case Shape:
		return false, nil
	case "", "0.7.3", "0.7.4":
		return false, ErrTooOld
	}
	return false, ErrOtherShape
}

// shape marks an empty file as one of this shape, before any other table is
// made, and refuses one of another shape.
func shape(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return fmt.Errorf("queue: read tables: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	empty, err := shapeOf(tx)
	if err != nil || !empty {
		return err
	}
	if _, err := tx.Exec(`CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("queue: create tables: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO meta(key, value) VALUES (?, ?)`, ShapeKey, Shape); err != nil {
		return fmt.Errorf("queue: write meta: %w", err)
	}
	return tx.Commit()
}
