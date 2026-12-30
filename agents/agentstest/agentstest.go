// Package agentstest gives a test an agent saved in Copy mode. Copy is retired
// (0.7.7): no agent is made or changed to mode copy any more, and one saved in
// it before keeps it. A test of how such an agent goes on gets one the way one
// exists now: its row in the agents' store (agents.Backend) rewritten to mode
// copy, then read back by agents.Open as control reads it at its start. Nothing
// in the product writes an agent so. Only tests import this package.
package agentstest

import (
	"encoding/json"
	"testing"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/settings"
)

// SavedCopy makes the saved agent id of s, in b, one saved in Copy mode, as a
// release before 0.7.7 saved it, and answers the agents read again from b, as a
// start of control reads them. Its key keeps its lines. The test uses the answer in
// place of s.
func SavedCopy(t testing.TB, b agents.Backend, s *agents.Store, id ids.AgentID) (agents.Agent, *agents.Store) {
	t.Helper()
	ag, err := s.Get(id)
	if err != nil {
		t.Fatalf("agentstest: %v", err)
	}
	ag.Mode = settings.ModeCopy
	data, err := json.Marshal(ag)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.SetAgent(string(id), data, agentrow.Change{Keys: []string{string(id) + ".mode"}}); err != nil {
		t.Fatalf("agentstest: the agent could not be saved in Copy mode: %v", err)
	}
	again, err := agents.Open(b, ag.Owner, nil)
	if err != nil {
		t.Fatalf("agentstest: the agents could not be read again: %v", err)
	}
	ag, err = again.Get(id)
	if err != nil || ag.Mode != settings.ModeCopy {
		t.Fatalf("agentstest: read again: %+v %v, want mode copy", ag, err)
	}
	return ag, again
}
