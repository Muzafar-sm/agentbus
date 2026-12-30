package queue

import (
	"strings"

	"github.com/staysup/agentbus/harness"
)

// Who goes ahead of whom when a command runs in a workspace. The rule is here
// and nowhere else, once as SQL for control's lane (laneTake) and once as Go
// for the runner's line of a copy (copyHolder.waitsFor). TestPassesInSQL holds
// the two to one answer.

// HandedOver says j is a command an agent's turn handed over (run_command). It
// only runs in its workspace. A person's "!" line is none, nor is a command of an
// automation's step: each is a turn of its session. An exec job, a command of a build before
// 0.6.10, which nothing makes any more, was always one.
func HandedOver(j Job) bool {
	return j.Kind == KindExec || j.Kind == KindTurn && isCommand(j.Spec) && j.Links.Step == nil && j.Links.AskedBy() != ""
}

// Passes says j does not wait for o, a job of the same workspace that is ahead
// of it: j is a turn that runs an agent, and o is a command a turn handed over.
// So the person can talk to a session while its long command runs. Nothing else
// passes anything: a command waits for every turn and command ahead of it, and
// a removal for a command too, since it removes the files under it. In one session nothing passes
// either: a session runs one turn at a time (run/slots.go). In a scratch the
// next turn waits, as in 0.7.5.
func Passes(j, o Job) bool {
	return j.Kind == KindTurn && !isCommand(j.Spec) && HandedOver(o) && o.Spec.Scratch == "" && j.Session != o.Session
}

// commandHarnesses are the harnesses with no model, as an SQL list.
var commandHarnesses = func() string {
	var names []string
	for _, h := range harness.All() {
		if i := h.Info(); i.NoModel {
			names = append(names, "'"+i.Name+"'")
		}
	}
	return "(" + strings.Join(names, ", ") + ")"
}()

// passes is Passes in SQL, for the jobs of aliases j and o.
func passes(j, o string) string {
	command := func(a string) string {
		return `COALESCE(json_extract(` + a + `.spec, '$.agent'), '') IN ` + commandHarnesses
	}
	return `(` + j + `.kind = 'turn' AND NOT ` + command(j) + `
		AND (` + o + `.kind = '` + KindExec + `' OR ` + o + `.kind = 'turn' AND ` + command(o) + ` AND json_extract(` + o + `.links, '$.step') IS NULL
			AND COALESCE(json_extract(` + o + `.links, '$.chain.by'), '') != '')
		AND COALESCE(json_extract(` + o + `.spec, '$.scratch'), '') = ''
		AND COALESCE(` + j + `.session, '') != COALESCE(` + o + `.session, ''))`
}
