//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/store"
)

func TestPersonAskAndReviewEventIdentity(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	var err error
	e.api.cfg.Agents, err = agents.Open(e.q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(e.store.Owner())}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Saved in Copy mode before Copy was retired; their asks open in the
	// root's copy, which exists (copyWorkspace).
	save := func(name, harness string) string {
		t.Helper()
		return string(saveWorker(t, e, fmt.Sprintf(`{"name":%q,"harness":%q,"access":"subscription","mode":"direct"}`, name, harness)).ID)
	}
	caller, worker, reviewer := save("caller", "claude"), save("worker", "claude"), save("reviewer", "codex")
	root := e.firstTurn(t, t.TempDir(), caller, "root")
	tok := tokenOf(t, dir, "root")
	asked, askedSession := callAskAgent(t, e, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":%q,"prompt":"quick"}}}`, worker))
	review, reviewSession := callAskAgent(t, e, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":%q,"prompt":"Review PR #1 at commit abc"}}}`, reviewer))
	release(dir, "root")
	for _, turn := range []string{root.Turn, asked, review} {
		waitEnded(t, e, turn)
	}
	for _, c := range []struct {
		turn, session, agent string
		kind                 event.CallerKind
		from                 ids.CallerID
		by                   ids.TurnID
	}{
		{root.Turn, root.Session, caller, event.CallerPerson, ids.CallerID(e.store.Owner()), ""},
		{asked, askedSession, worker, event.CallerAgent, ids.CallerID(caller), ids.TurnID(root.Turn)},
		{review, reviewSession, reviewer, event.CallerAgent, ids.CallerID(caller), ids.TurnID(root.Turn)},
	} {
		records, err := e.store.After(0, store.Filter{Turn: c.turn}, 1000)
		if err != nil || len(records) < 3 {
			t.Fatalf("%s events: %d %v", c.turn, len(records), err)
		}
		for _, r := range records {
			var ev event.Event
			if err := json.Unmarshal(r.Data, &ev); err != nil {
				t.Fatal(err)
			}
			if ev.From == nil || ev.From.Kind != c.kind || ev.From.ID != c.from || ev.From.Turn != c.by ||
				ev.To != ids.AgentID(c.agent) || ev.For == nil || ev.For.Kind != event.OwnerPerson || ev.For.ID != ids.OwnerID(e.store.Owner()) {
				t.Errorf("%s %s: from=%+v to=%s for=%+v", c.session, ev.Kind, ev.From, ev.To, ev.For)
			}
		}
	}
}
