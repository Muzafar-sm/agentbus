package api

// startTurn is decided on the turn's agent alone, with the asker's key
// (DESIGN_policy.md, section 5): once the agent is known, so a follow-up turn
// that names none is decided on its session's. What the turn then does is
// decided by the key it acts with.

import (
	"net/http"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// agentNamed is the object a line names agent ag by: Agent::<name>, or, for a
// command, its harness: a session opened for one names it as its agent.
func agentNamed(ag agents.Agent) string {
	name := ag.Name
	if name == "" {
		name = string(ag.ID)
	}
	if name == "" {
		name = ag.Harness
	}
	return policy.Named(policy.Agent, name)
}

// turnAsk is what a turn of ag in session, or in one not made yet for "", asks
// of c's key. The door asks it (decideTurn), and so does the add of an
// automation that starts by itself, for each turn its steps start (needsOf).
//
// A command line is no agent's, so it is no startTurn on one: the person's is
// runShell, and a turn's (run_command) is runCommand in session. An agent whose
// key forbids startTurn except on its reviewer still runs its tests.
func (c *caller) turnAsk(session string, ag agents.Agent) policy.Ask {
	h, ok := harness.Get(ag.Harness)
	switch {
	case !ok || !h.Info().NoModel:
		return policy.Ask{Action: "startTurn", On: agentNamed(ag)}
	case c.Turn == "":
		return policy.Ask{Action: "runShell"}
	case session == "":
		return policy.Ask{Action: "runCommand", On: policy.New(policy.Session)}
	}
	return policy.Ask{Action: "runCommand", On: inSessionOn(session)}
}

// decideTurn decides a turn of ag for c. It has answered when it says no.
func (c *caller) decideTurn(a *API, w http.ResponseWriter, session string, ag agents.Agent) bool {
	return c.decideAsk(a, w, c.turnAsk(session, ag))
}

// withAgent fills spec's agent fields from ag, as the job is made: its
// harness, access, mode, box and home.
func (a *API) withAgent(spec *queue.Spec, ag agents.Agent) {
	spec.AgentName = ag.Name
	spec.Harness, spec.AgentID, spec.Access, spec.KeyEnv, spec.AgentMode, spec.AgentBox, spec.AgentHome = ag.Harness, ag.ID, ag.Access, ag.KeyEnv, ag.Mode, ag.Box, ag.Home
}
