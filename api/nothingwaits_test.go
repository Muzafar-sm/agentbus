package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// An AgentBus tool is decided as its route is, by the lines of the key the turn
// acts with, and by nothing else: what the key allows runs at once, and what it
// forbids is refused at once with one action.refused that names the line. No
// call waits for a person and none is refused by a rule of its own.
func TestAToolCallIsDecidedByTheKeyAlone(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	free := saveAgentBody(t, e, `{"name":"Free","harness":"claude","access":"subscription","mode":"direct"}`)
	held := saveAgentBody(t, e, `{"name":"Held","harness":"claude","access":"subscription","mode":"direct","policy":{"forbid":[{"action":"writeEvent"}]}}`)
	for _, c := range []struct {
		name    string
		tok     string
		refused bool
	}{
		{"free", "tok_" + startTurnOf(t, e, e.newSession(t, t.TempDir(), false), free), false},
		{"narrowed", "tok_" + startTurnOf(t, e, e.newSession(t, t.TempDir(), false), held), true},
	} {
		j, err := e.q.JobByTurn(queue.DefaultTeam, strings.TrimPrefix(c.tok, "tok_"))
		if err != nil {
			t.Fatal(err)
		}
		before := e.store.Last()
		v := callAPI(t, e, c.tok, "POST", "/api/v0/events", `{"kind":"x.test.note","session":"`+j.Session+`","text":"hi"}`)
		if got := callStatus(t, v); (got == http.StatusForbidden) != c.refused || !c.refused && got != http.StatusOK {
			t.Errorf("%s: %d %s", c.name, got, resultText(v))
		}
		recs, _, err := e.store.Page(before, store.Filter{}, 100, store.PageBytes)
		if err != nil {
			t.Fatal(err)
		}
		kinds := map[event.Kind]int{}
		for _, r := range recs {
			kinds[r.Kind]++
			var ev event.Event
			if r.Kind == event.ActionRefused && (json.Unmarshal(r.Data, &ev) != nil || !strings.HasSuffix(ev.Rule, " forbid writeEvent")) {
				t.Errorf("%s: the refusal names %q", c.name, ev.Rule)
			}
		}
		want := map[bool]int{true: 1}[c.refused]
		if kinds[event.ActionRefused] != want || kinds["x.test.note"] != 1-want || kinds[event.ApprovalRequested]+kinds[event.ToolRefused] != 0 {
			t.Errorf("%s: recorded %v", c.name, kinds)
		}
	}
}

// The approvals routes are gone, for a key and a turn alike, and an approval an
// earlier release recorded is still read, as its session's event.
func TestApprovalsAreGoneAndTheirEventsRead(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	for _, ev := range []event.Event{
		{ID: "ar", Kind: event.ApprovalRequested, Session: "s1", Turn: "t_1", Approval: "ap_1", ToolName: "Bash", Commands: []string{"git push"}, Rule: "git push"},
		{ID: "ad", Kind: event.ApprovalDecided, Session: "s1", Turn: "t_1", Approval: "ap_1", Text: "allowed once by a person"},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	for _, tok := range []string{token, mcpWriteTok} {
		for _, c := range [][3]string{{"GET", "/api/v0/approvals", ""}, {"POST", "/api/v0/approvals/ap_1", `{"decision":"once"}`}} {
			if code, out := callAs(t, e, tok, c[0], c[1], c[2]); code != http.StatusNotFound {
				t.Errorf("%s %s: %d %s, want 404", c[0], c[1], code, out)
			}
		}
		if code, out := callAs(t, e, tok, "GET", "/api/v0/sessions/s1/events", ""); code != http.StatusOK || !strings.Contains(out, `"approval.requested"`) || !strings.Contains(out, `"approval.decided"`) {
			t.Errorf("the session's events: %d %s", code, out)
		}
	}
	for _, a := range []string{"listApprovals", "decideApproval", "getPermissions", "putPermissions", "patchPermissions"} {
		if _, ok := policy.ActionLevel(a); ok {
			t.Errorf("%s is still an action of the vocabulary", a)
		}
	}
}
