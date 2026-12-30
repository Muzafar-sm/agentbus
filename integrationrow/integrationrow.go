// Package integrationrow is a change of an integration as control's database
// keeps it: the shape the queue stores (queue/integrations.go) and the
// integrations' store (package integration) writes. It uses nothing of the
// module, so both may use it, as agentrow is for the saved agents.
package integrationrow

import "encoding/json"

// The kinds of a change.
const (
	// Added keeps a new integration. Its integration.added is due with it.
	Added = "added"
	// Removed forgets one. Its integration.removed is due with it.
	Removed = "removed"
	// Set replaces what is kept of one: the version of its secret, or its
	// tools as its server listed them again. The record gets no event of it.
	Set = "set"
)

// Asker is who asks for a change, as agentrow.Asker is.
type Asker interface{ Asks() }

// Change is one write of an integration, and what the record says of it.
type Change struct {
	Kind string
	Name string
	// Data is the integration as JSON; empty when it is removed.
	Data json.RawMessage
	// By is who asked, the same as the record's event.By in JSON.
	By json.RawMessage
	// Package is the package it was made from, as the record's
	// event.PackageRef in JSON.
	Package json.RawMessage
}
