package queue

import "fmt"

// NamedKey is a key by its name, one that ended too: for a read of what was
// done with it.
type NamedKey struct {
	Name string
	// Ended says it, or a key above it, is revoked.
	Ended bool
}

// KeyNames are team's keys by id, those that ended too: a key's row stays
// after it is revoked.
func (q *Queue) KeyNames(team string) (map[string]NamedKey, error) {
	rows, err := q.rd.Query(`SELECT id, name FROM api_keys WHERE team = ?`, team)
	if err != nil {
		return nil, fmt.Errorf("queue: read key names: %w", err)
	}
	out := map[string]NamedKey{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: read key names: %w", err)
		}
		out[id] = NamedKey{Name: name, Ended: true}
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("queue: read key names: %w", err)
	}
	live, err := q.Keys(team)
	if err != nil {
		return nil, err
	}
	for _, k := range live {
		out[k.ID] = NamedKey{Name: k.Name}
	}
	return out, nil
}
