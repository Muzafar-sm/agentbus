package api

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// The gateway stores a call's tool.refused before its tool.requested: the
// call still names the rule, and its command.
func TestTurnToolsKeepARefusalStoredFirst(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := time.Now().UTC()
	for _, ev := range []event.Event{
		{ID: "evt_1", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_1", Text: "push it", Harness: "claude"},
		{ID: "evt_2", Kind: event.ToolRefused, Time: now, Session: "s1", Turn: "t_1", Vendor: "anthropic", ToolID: "toolu_1",
			ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"git push"}`), Rule: "git push"},
		{ID: "evt_3", Kind: event.ToolRequested, Time: now, Session: "s1", Turn: "t_1", Vendor: "anthropic", ToolID: "toolu_1",
			ToolName: "Bash", ToolInput: json.RawMessage(`{"command":"git push"}`)},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	// The tool calls route holds the call, its refusal and its command.
	resp, body := do(t, e.req(t, "GET", "/api/v0/turns/t_1/tools", nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools: %d %s", resp.StatusCode, body)
	}
	var tp TurnToolsPage
	if err := json.Unmarshal([]byte(body), &tp); err != nil {
		t.Fatal(err)
	}
	if tp.Count != 1 || len(tp.Calls) != 1 || tp.Calls[0].RefusedRule != "git push" ||
		len(tp.Calls[0].Commands) != 1 || tp.Calls[0].Commands[0] != "git push" || tp.NextBefore != nil {
		t.Fatalf("tools: %s", body)
	}
}

// A call recorded before #94 holds cost_usd 0 beside cost_complete false. The
// calls list reads it unknown, as the turn's own sum does, while a complete $0
// and an incomplete lower bound keep their number.
func TestTurnCallsOldUnknownCostReadsAbsent(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := time.Now().UTC()
	zero, part, yes, no := 0.0, 0.25, true, false
	evs := []event.Event{{ID: "evt_0", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_1", Text: "go", Harness: "claude"}}
	for i, c := range []struct {
		usd      *float64
		complete *bool
	}{{&zero, &no}, {&zero, &yes}, {&part, &no}, {&zero, nil}} {
		x := "x-" + strconv.Itoa(i)
		evs = append(evs,
			event.Event{ID: "evt_q" + x, Kind: event.ModelRequested, Time: now, Session: "s1", Turn: "t_1", Exchange: x, Model: "m"},
			event.Event{ID: "evt_r" + x, Kind: event.ModelResponded, Time: now, Session: "s1", Turn: "t_1", Exchange: x, Status: 200,
				CostUSD: c.usd, CostComplete: c.complete})
	}
	for _, ev := range evs {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	resp, body := do(t, e.req(t, "GET", "/api/v0/turns/t_1/calls", nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, body)
	}
	var p TurnCallsPage
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Calls) != 4 {
		t.Fatalf("calls: %s", body)
	}
	show := func(f *float64) string {
		if f == nil {
			return "absent"
		}
		return strconv.FormatFloat(*f, 'f', -1, 64)
	}
	for i, want := range []string{"absent", "0", "0.25", "absent"} {
		if got := show(p.Calls[i].CostUSD); got != want {
			t.Errorf("call %d: cost_usd %s, want %s", i, got, want)
		}
	}
}

// Null cost_usd means nothing has a known cost above $0, not that no call has
// one: an incomplete sum of calls that each cost $0 is null too (#94 review).
func TestCostNullDocSaysAboveZero(t *testing.T) {
	t.Parallel()
	f, _ := reflect.TypeOf(CallsSummary{}).FieldByName("CostUSD")
	if d := f.Tag.Get("doc"); !strings.Contains(d, "known cost above $0") || strings.Contains(d, "none of its calls") {
		t.Errorf("CallsSummary.cost_usd: %s", d)
	}
	f, _ = reflect.TypeOf(ModelCall{}).FieldByName("CostUSD")
	if d := f.Tag.Get("doc"); !strings.Contains(d, "Absent when it is unknown") {
		t.Errorf("ModelCall.cost_usd: %s", d)
	}
}

// GET /api/v0/turns/{id} says a turn's changes were discarded, from an old
// record: the turn the discard dropped, not another of its workspace, and not one
// of another workspace that has its id (#424).
func TestATurnSaysItsChangesWereDiscarded(t *testing.T) {
	e := newEnv(t)
	now := time.Now().UTC()
	for _, ev := range []event.Event{
		{ID: "evt_1", Kind: event.TurnStarted, Time: now, Session: "s1", Workspace: "ws1", Turn: "t_a", Text: "one", Harness: "claude"},
		{ID: "evt_2", Kind: event.TurnStarted, Time: now.Add(time.Second), Session: "s1", Workspace: "ws1", Turn: "t_b", Text: "two", Harness: "claude"},
		{ID: "evt_3", Kind: event.TurnStarted, Time: now.Add(2 * time.Second), Session: "s2", Workspace: "ws2", Turn: "t_b", Text: "three", Harness: "claude"},
		{ID: "evt_4", Kind: event.WorkspaceDiscarded, Time: now.Add(3 * time.Second), Session: "s1", Workspace: "ws1",
			Discarded: &event.Discarded{ResetTo: "base", DroppedTurns: []string{"t_b"}}},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		turn, session string
		want          bool
	}{{"t_b", "s1", true}, {"t_a", "s1", false}, {"t_b", "s2", false}} {
		var one OneTurn
		if code := getJSON(t, e, "/api/v0/turns/"+c.turn+"?session="+c.session, &one); code != http.StatusOK || one.Turn.Discarded != c.want {
			t.Errorf("turn %s in %s: %d, discarded %v, want %v", c.turn, c.session, code, one.Turn.Discarded, c.want)
		}
	}
}
