package queue

import (
	"encoding/json"
	"fmt"
)

// firstTurnKeysSQL is the key that asked for each named session's first turn
// (links.key_id), as latestTurnsSQL reads the latest: one search of
// jobs_session_latest per session, oldest first, never a scan of jobs. A
// hidden job (a message offered as a note) is no turn.
var firstTurnKeysSQL = `SELECT session, COALESCE(json_extract(links, '$.key_id'), '') FROM jobs WHERE rowid IN (
	SELECT (SELECT j.rowid FROM jobs j WHERE j.team = ?1 AND j.session = s.value AND j.kind = 'turn'
		AND NOT ` + hidden("j") + `
		ORDER BY j.created, j.rowid LIMIT 1)
	FROM json_each(?2) s)`

// FirstTurnKeys is the key that asked for the first turn of each of sessions
// that has a turn job, keyed by session, in one read however many it names:
// "" for a first turn no key asked for.
func (q *Queue) FirstTurnKeys(team string, sessions []string) (map[string]string, error) {
	out := map[string]string{}
	if len(sessions) == 0 {
		return out, nil
	}
	names, err := json.Marshal(sessions)
	if err != nil {
		return nil, fmt.Errorf("queue: read jobs: %w", err)
	}
	rows, err := q.rd.Query(firstTurnKeysSQL, team, string(names))
	if err != nil {
		return nil, fmt.Errorf("queue: read jobs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var session, key string
		if err := rows.Scan(&session, &key); err != nil {
			return nil, fmt.Errorf("queue: read jobs: %w", err)
		}
		out[session] = key
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: read jobs: %w", err)
	}
	return out, nil
}

// startersSQL are the rows of api_keys whose sessions are ?2's own: ?2 itself,
// every key below it that is not an agent's, and the sign-ins from before
// 0.7.7 (rows that are no key, isKeyRow) that either made. Revoked ones too: a
// revoked key still started what it started.
const startersSQL = `WITH RECURSIVE below(id) AS (
		SELECT ?2 UNION SELECT k.id FROM below b CROSS JOIN api_keys k ON k.team = ?1 AND k.made_by = b.id)
	SELECT k.id FROM below b JOIN api_keys k ON k.id = b.id AND k.team = ?1
	WHERE k.id = ?2 OR k.agent IS NULL`

// Starters is who started sessions that are a key's own (Queue.Starters).
type Starters struct {
	// Keys are the rows of api_keys a session the key owns was started by.
	Keys map[string]bool
	// First is the team's first key, the root made first, revoked or not: who
	// started a session from before there were keys. "" when there is none.
	First string
}

// Starters are the keys whose sessions are key's own, and the team's first
// key, in one read of the keys. Nil keys for an empty key.
func (q *Queue) Starters(team, key string) (Starters, error) {
	var out Starters
	err := q.rd.QueryRow(`SELECT COALESCE((SELECT id FROM api_keys WHERE team = ? AND made_by IS NULL AND `+isKeyRow+` ORDER BY created, id LIMIT 1), '')`, team).Scan(&out.First)
	if err != nil {
		return Starters{}, fmt.Errorf("queue: read keys: %w", err)
	}
	if key == "" {
		return out, nil
	}
	rows, err := q.rd.Query(startersSQL, team, key)
	if err != nil {
		return Starters{}, fmt.Errorf("queue: read keys: %w", err)
	}
	defer rows.Close()
	out.Keys = map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return Starters{}, fmt.Errorf("queue: read keys: %w", err)
		}
		out.Keys[id] = true
	}
	if err := rows.Err(); err != nil {
		return Starters{}, fmt.Errorf("queue: read keys: %w", err)
	}
	return out, nil
}
