package jobs

import (
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// modeOf is the mode the record says turn job j ran under: direct in a folder of
// the person's, none for a session with no folder, and copy for a turn of a copy
// an older release queued. What its token may do is its key's chain's, and its box
// is not read from it (queue.WallOf).
func modeOf(j queue.Job) string {
	switch {
	case j.Kind != queue.KindTurn || j.Spec.Scratch != "":
		return ""
	case queue.InFolder(j.Kind, j.Spec):
		return policy.Direct
	}
	return policy.Copy
}

// TurnGrant is the authority a turn's job gives its token, the one function
// that builds it: the job's owner, whether it works in a folder, its place in its
// request tree and the agent it runs as. Its chain (queue.Chain) is the API's to
// read at its door.
func TurnGrant(j queue.Job) run.Grant {
	g := run.Grant{Owner: j.Owner, Session: j.Session, Turn: j.Turn, Root: j.Tree, InFolder: queue.InFolder(j.Kind, j.Spec),
		Agent: j.Spec.AgentID, Acts: j.Spec.AgentKey, Harness: j.Spec.Harness}
	if c := j.Links.Chain; c != nil {
		g.Depth = c.Depth
	}
	return run.ForTurn(g)
}
