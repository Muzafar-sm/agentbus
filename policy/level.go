package policy

// Level is how much an action can do: read, write, delete, send or
// permissions (DESIGN_policy.md, sections 3 and 4). Every action is filed
// under one level: each route of the client API names its own next to its op
// (api/routes.go), and an action a handler decides, such as a machine
// action's kind, names its own there.
//
// Decide reads a line on a level as every action filed under it.
type Level uint8

// The levels. The zero value is no level: a route that names none is refused
// by the table's check, so no route is filed by omission.
const (
	// Read reads: the record, the saved agents, the settings' values.
	Read Level = iota + 1
	// Write makes or changes work: turns, sessions, workspaces, an apply.
	Write
	// Delete drops what cannot be had back: a copy's unapplied changes, an
	// on, a pending message.
	Delete
	// Send reaches someone outside: a call of a tool that posts as the person.
	// No route of ours is at it.
	Send
	// Permissions hands on or changes power: keys, sign-in codes, secrets,
	// saved agents, the settings' rules, the runners, a shell turn.
	Permissions
)

var levelNames = [...]string{Read: "read", Write: "write", Delete: "delete", Send: "send", Permissions: "permissions"}

// Levels is every level, from the least to the most.
func Levels() []Level { return []Level{Read, Write, Delete, Send, Permissions} }

// Known says l is one of the five levels.
func (l Level) Known() bool { return l >= Read && l <= Permissions }

// String is l's word, such as read; "" for no level.
func (l Level) String() string {
	if !l.Known() {
		return ""
	}
	return levelNames[l]
}
