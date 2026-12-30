package queue

// The integrations control keeps (0.7.3; package integration). They are here,
// beside the agents and the keys, so that a change of one and the mark that its
// event is due are one transaction (due.go): after a stop at any point the
// record comes to say what is kept, once.
//
// The queue does not read what it keeps of one: Data is package integration's.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/staysup/agentbus/integrationrow"
)

// integrationsSchema makes the integrations' tables.
const integrationsSchema = `
CREATE TABLE IF NOT EXISTS integrations (
	name    TEXT PRIMARY KEY,
	data    TEXT NOT NULL,
	updated INTEGER NOT NULL
);
-- One row per add and per removal: the integration.added or integration.removed
-- event the record gets (due.go), under the row's id. due is its mark, cleared
-- once the record holds it.
CREATE TABLE IF NOT EXISTS integration_changes (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	id      TEXT NOT NULL UNIQUE,
	time    INTEGER NOT NULL,
	kind    TEXT NOT NULL CHECK (kind IN ('added', 'removed')),
	name    TEXT NOT NULL,
	actor   TEXT NOT NULL DEFAULT '',
	package TEXT NOT NULL DEFAULT '',
	due     INTEGER
);
`

// Integrations are every integration kept, as JSON, by name.
func (q *Queue) Integrations() ([]json.RawMessage, error) {
	rows, err := q.rd.Query(`SELECT data FROM integrations ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("queue: read integrations: %w", err)
	}
	var out []json.RawMessage
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: read integrations: %w", err)
		}
		out = append(out, json.RawMessage(data))
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("queue: read integrations: %w", err)
	}
	return out, nil
}

// ChangeIntegration runs fn and writes the change it answers, in one
// transaction, only if asker, who asks for it, may still act (as WithLive
// says). The event of an add and of a removal is due with it. An error
// of fn, or no change, writes nothing. fn is held to WithLive's rule: it is
// short, and never calls back into the queue.
func (q *Queue) ChangeIntegration(asker integrationrow.Asker, fn func() (*integrationrow.Change, error)) error {
	now := q.now()
	by, err := askerOf(asker)
	if err != nil {
		return err
	}
	err = q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, DefaultTeam, by); err != nil {
			return err
		}
		c, err := fn()
		if err != nil || c == nil {
			return err
		}
		switch c.Kind {
		case integrationrow.Added:
			_, err = tx.Exec(`INSERT INTO integrations(name, data, updated) VALUES (?, ?, ?)`, c.Name, string(c.Data), nanos(now))
		case integrationrow.Removed:
			err = oneIntegration(tx.Exec(`DELETE FROM integrations WHERE name = ?`, c.Name))
		case integrationrow.Set:
			return oneIntegration(tx.Exec(`UPDATE integrations SET data = ?, updated = ? WHERE name = ?`, string(c.Data), nanos(now), c.Name))
		default:
			err = errors.New("no such kind of change")
		}
		if err != nil {
			return fmt.Errorf("queue: write integration: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO integration_changes(id, time, kind, name, actor, package, due) VALUES (?, ?, ?, ?, ?, ?, `+nextDue+`)`,
			NewID("evt_"), nanos(now), c.Kind, c.Name, string(c.By), string(c.Package)); err != nil {
			return fmt.Errorf("queue: write integration change: %w", err)
		}
		return nil
	})
	if err == nil {
		q.tell()
	}
	return err
}

// oneIntegration is a write's error, or ErrNotFound when it changed no row.
func oneIntegration(res sql.Result, err error) error {
	if err != nil {
		return fmt.Errorf("queue: write integration: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return fmt.Errorf("queue: write integration: %w", err)
	} else if n == 0 {
		return ErrNotFound
	}
	return nil
}

// dueIntegration fills d's add or removal of an integration.
func (q *Queue) dueIntegration(d *Due) error {
	var by, from string
	if err := q.rd.QueryRow(`SELECT time, kind, name, actor, package FROM integration_changes WHERE id = ?`, d.ID).Scan(&d.At,
		&d.Integration.Kind, &d.Integration.Name, &by, &from); err != nil {
		return err
	}
	d.Integration.By, d.Integration.Package = json.RawMessage(by), json.RawMessage(from)
	return nil
}
