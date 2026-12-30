package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/staysup/agentbus/event"
)

// KindEvent is one event of a kind, as an on over the record reads it: its id,
// seq, time, and the workspace, turn and session it names.
type KindEvent struct {
	ID        string
	Seq       int64
	Time      time.Time
	Workspace string
	Turn      string
	Session   string
	// Archived and Why, of a session.archived; KeyID, of a key.revoked.
	Archived bool
	Why      string
	KeyID    string
}

// EventsOfKind reads the events of kind with seq after after, oldest first, at
// most limit.
func (s *Store) EventsOfKind(kind string, after int64, limit int) ([]KindEvent, error) {
	rows, err := s.r.Query(`SELECT seq, time, session, data FROM events WHERE kind = ? AND seq > ? ORDER BY seq LIMIT ?`, kind, after, limit)
	if err != nil {
		return nil, fmt.Errorf("store: read events: %w", err)
	}
	defer rows.Close()
	var out []KindEvent
	for rows.Next() {
		var e KindEvent
		var when int64
		var data string
		if err := rows.Scan(&e.Seq, &when, &e.Session, &data); err != nil {
			return nil, fmt.Errorf("store: read events: %w", err)
		}
		var head struct {
			ID           string `json:"id"`
			Workspace    string `json:"workspace"`
			JobWorkspace string `json:"job_workspace"`
			Turn         string `json:"turn"`
			Archived     bool   `json:"archived"`
			ArchiveWhy   string `json:"archive_why"`
			KeyID        string `json:"key_id"`
		}
		if err := json.Unmarshal([]byte(data), &head); err != nil {
			return nil, fmt.Errorf("store: read events: %w", err)
		}
		e.ID, e.Workspace, e.Turn, e.Time = head.ID, head.Workspace, head.Turn, time.Unix(0, when).UTC()
		e.Archived, e.Why, e.KeyID = head.Archived, head.ArchiveWhy, head.KeyID
		if e.Workspace == "" {
			// turn.ended names the workspace control gave the turn's job,
			// which a turn that never started has too.
			e.Workspace = head.JobWorkspace
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	// An event that names a turn but no workspace (a turn.ended of a job that
	// named none, or one recorded before job_workspace) happened in the
	// workspace that turn ran in, as its turn.started says.
	for i := range out {
		if out[i].Workspace != "" || out[i].Turn == "" {
			continue
		}
		var ws sql.NullString
		err := s.r.QueryRow(`SELECT COALESCE(NULLIF(json_extract(data, '$.workspace'), ''), session) FROM events
			WHERE turn = ? AND kind = ? ORDER BY seq LIMIT 1`, out[i].Turn, string(event.TurnStarted)).Scan(&ws)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: read events: %w", err)
		}
		out[i].Workspace = ws.String
	}
	return out, nil
}
