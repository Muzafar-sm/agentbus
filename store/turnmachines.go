package store

import (
	"encoding/json"
	"fmt"
)

// turnMachinesSQL reads the machine of each turn of a JSON list of [session,
// turn] pairs, by its place in the list: the runner on its latest turn.taken.
// A turn.taken carries no session of its own (job_session names it), so each
// turn is one search of events_turn_kind with an empty session.
const turnMachinesSQL = `SELECT w.key, COALESCE((SELECT json_extract(e.data, '$.runner') FROM events e INDEXED BY events_turn_kind
		WHERE e.session = '' AND e.turn = json_extract(w.value, '$[1]') AND e.kind = 'turn.taken'
		AND COALESCE(json_extract(e.data, '$.job_session'), '') IN ('', json_extract(w.value, '$[0]'))
		ORDER BY e.seq DESC LIMIT 1), '')
	FROM json_each(?) w`

// TurnMachines is the runner each of turns was last taken by, as its latest
// turn.taken names it, in the order of turns: "" for a turn the record holds
// no turn.taken of. It is one read, however many turns it names.
func (s *Store) TurnMachines(turns []TurnRef) ([]string, error) {
	out := make([]string, len(turns))
	pairs := make([][2]string, len(turns))
	for i, t := range turns {
		pairs[i] = [2]string{t.Session, t.Turn}
	}
	list, err := json.Marshal(pairs)
	if err != nil {
		return nil, fmt.Errorf("store: read turn machines: %w", err)
	}
	rows, err := s.r.Query(turnMachinesSQL, string(list))
	if err != nil {
		return nil, fmt.Errorf("store: read turn machines: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var i int
		var machine string
		if err := rows.Scan(&i, &machine); err != nil {
			return nil, fmt.Errorf("store: read turn machines: %w", err)
		}
		out[i] = machine
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read turn machines: %w", err)
	}
	return out, nil
}
