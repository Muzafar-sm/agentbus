package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
)

// toolServedOf reads the store's tool.served events of session, in order.
func toolServedOf(t *testing.T, e *env, session string) []event.Event {
	t.Helper()
	recs, err := e.store.After(0, store.Filter{Session: session, Only: true}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		if r.Kind != event.ToolServed {
			continue
		}
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

// The tool server records how each tool call of a turn ended, whatever the
// harness reports: a call_api call that ran (no error, its route's status),
// one the turn's token may not make (an error, 403, as over HTTP), and one
// refused before it was sent (an error, no status). Only the tool's name: never the input or
// the output.
func TestToolServedRecordsEachCall(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	callAPI(t, e, mcpWriteTok, "GET", "/api/v0/turns", "")
	callAPI(t, e, mcpWriteTok, "GET", "/api/v0/subscriptions", "")
	callAPI(t, e, mcpWriteTok, "GET", "/api/v0/../v0/turns", "")
	got := toolServedOf(t, e, "s1")
	want := []struct {
		isErr  bool
		status int
	}{{false, http.StatusOK}, {true, http.StatusForbidden}, {true, 0}}
	if len(got) != len(want) {
		t.Fatalf("%d tool.served, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		g := got[i]
		if g.Turn != "t_copy" || g.ToolName != CallAPITool || g.ToolError == nil || *g.ToolError != w.isErr || g.Status != w.status {
			t.Errorf("call %d: %+v, want error %v status %d", i, g, w.isErr, w.status)
		}
		if len(g.ToolInput) != 0 || g.ToolOutput != "" || g.Text != "" {
			t.Errorf("call %d keeps the call's input or output: %+v", i, g)
		}
	}
}
