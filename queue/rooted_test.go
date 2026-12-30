package queue

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// openRooted is Open with a first key, the root, when the queue has had none,
// as control's start makes it, and the agents the tests name
// (queuetest.Open, for tests in this package).
func openRooted(path string, now func() time.Time, owner ids.OwnerID) (*Queue, error) {
	q, err := Open(path, now, owner)
	if err != nil {
		return nil, err
	}
	has, err := q.HasKeys(DefaultTeam)
	if err == nil && !has {
		if _, err = q.CreateKey(DefaultTeam, "root", policy.Spec{}, nil, "hash-of-the-test-root", q.now()); err == nil {
			err = testAgents(q)
		}
	}
	if err != nil {
		q.Close()
		return nil, err
	}
	return q, nil
}

// testAgents saves the agents this package's tests name, with nothing of it
// due to the record.
func testAgents(q *Queue) error {
	for _, id := range []string{"a_1", "a_builder", "a_coord", "a_copy", "claude", "codex", "agy", "opencode"} {
		if _, err := q.AddAgent(id, json.RawMessage(`{"id":"`+id+`"}`), policy.Spec{}, agentrow.Change{Keys: []string{id}}); err != nil {
			return err
		}
	}
	_, err := q.db.Exec(`UPDATE agent_changes SET due = NULL; UPDATE api_keys SET made_due = NULL`)
	return err
}

// saveAgents saves a bare agent row for each id, made by the root.
func saveAgents(t testing.TB, q *Queue, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if _, err := q.AddAgent(id, json.RawMessage(`{"id":"`+id+`"}`), policy.Spec{}, agentrow.Change{Keys: []string{id}}); err != nil {
			t.Fatal(err)
		}
	}
}

// personKeys are the keys of team that are no agent's.
func personKeys(t testing.TB, q *Queue) []Key {
	t.Helper()
	all, err := q.Keys(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	out := []Key{}
	for _, k := range all {
		if k.Agent == "" {
			out = append(out, k)
		}
	}
	return out
}
