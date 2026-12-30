// Package agentrow is a saved agent as control's database keeps it: the
// shape the queue stores (queue/agents.go) and the saved agents (package
// agents) read. It uses nothing of the module, so both may use it.
package agentrow

import "encoding/json"

// The states of a row.
const (
	// Saved is an agent the person has.
	Saved = ""
	// Removed is an agent that was removed. Its key has ended. One with no
	// Data was never an agent of the person's: a harness that a release before
	// 0.7.6 let a turn name by itself.
	Removed = "removed"
)

// Row is one agent. Data is the agent as JSON.
type Row struct {
	ID    string
	Data  json.RawMessage
	State string
	// Key is the id of the agent's own key. The database fills it: a write
	// never names one.
	Key string
}

// Asker is who asks for a change, as the queue knows them (*queue.By). It is no id:
// a caller may belong to several keys, and an id names one.
type Asker interface{ Asks() }

// Change is who changes an agent, and what the record says of it.
type Change struct {
	// Asker is who asks; nil is the person with no key.
	Asker Asker
	// By is the same as the record's event.By in JSON.
	By json.RawMessage
	// Keys are the names of what changed: the agent's id, id.field, or
	// id.removed. Never a value.
	Keys []string
	// Package is the package a new agent was made from, as the record's
	// event.PackageRef in JSON.
	Package json.RawMessage
}
