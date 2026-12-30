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
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/store"
)

// The issue's check (#764): a turn whose first calls the vendor refused, and
// which went on with another model and other tools, is explained by one read
// of its calls; and the turn itself counts the failures. The first events hold
// only what a record from before 0.7.4 does.
func TestOneReadSaysWhyCallsFailed(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	const mixed = "Tool definitions/code execution functions cannot be mixed with other content"
	now := time.Now().UTC()
	n := 0
	add := func(evs ...event.Event) {
		t.Helper()
		for _, ev := range evs {
			n++
			ev.ID, ev.Time, ev.Session, ev.Turn = "evt_"+strconv.Itoa(n), now.Add(time.Duration(n)*time.Millisecond), "s1", "t_1"
			if _, _, err := e.store.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
	}
	asked := func(x, model string, tools ...string) event.Event {
		return event.Event{Kind: event.ModelRequested, Exchange: x, Model: model, ToolsOffered: tools}
	}
	side := asked("x-4", "haiku", "Probe")
	side.Side = true
	unread := event.Event{Kind: event.ModelRequested, Exchange: "x-5", Error: "the request could not be read"}
	left := asked("x-7", "sonnet", "ToolSearch", "Bash", "mcp__agentbus__ask_agent")
	left.ReplayChanged = &event.ReplayChanged{ThinkingDropped: 4}
	add(event.Event{Kind: event.TurnStarted, Text: "go", Harness: "claude"},
		asked("x-0", "haiku"), // a title: no tools, and no side mark, as an old record holds it
		event.Event{Kind: event.ModelResponded, Exchange: "x-0", Status: 200, Text: "A title"},
		asked("x-1", "opus", "Bash", "ToolSearch", "mcp__agentbus_1a2b3c4d__ask_agent"),
		event.Event{Kind: event.ModelResponded, Exchange: "x-1", Status: 400, Error: mixed},
		asked("x-2", "opus", "ToolSearch", "Bash", "mcp__agentbus_1a2b3c4d__ask_agent"), // another order only
		event.Event{Kind: event.ModelResponded, Exchange: "x-2", Status: 400, Error: mixed},
		asked("x-3", "sonnet", "Bash", "ToolSearch", "mcp__agentbus__ask_agent"),
		event.Event{Kind: event.ModelResponded, Exchange: "x-3", Status: 529, Error: "Overloaded", ErrorType: "overloaded_error", RequestID: "req_9"},
		side, unread, asked("x-6", "sonnet", "Bash", "ToolSearch", "mcp__agentbus__ask_agent"),
		event.Event{Kind: event.ModelResponded, Exchange: "x-6", Status: 502},
		left, event.Event{Kind: event.ModelResponded, Exchange: "x-7", Status: 200, Text: "done", StopReason: "end_turn"},
		asked("x-8", "sonnet", "Bash", "ToolSearch", "mcp__agentbus__ask_agent"),
		event.Event{Kind: event.ModelResponded, Exchange: "x-8", Error: gateway.AgentClosed})

	var p TurnCallsPage
	if getJSON(t, e, "/api/v0/turns/t_1/calls", &p) != http.StatusOK || len(p.Calls) != 9 {
		t.Fatalf("calls: %+v", p)
	}
	moved := &CallChange{Model: &ModelChange{From: "opus", To: "sonnet"},
		Tools: &ToolsChange{Added: []string{"mcp__agentbus__ask_agent"}, Removed: []string{"mcp__agentbus_1a2b3c4d__ask_agent"}}}
	want := []ModelCall{
		{Exchange: "x-0", Model: "haiku", Status: 200, Side: true},
		{Exchange: "x-1", Model: "opus", Status: 400, Error: mixed},
		{Exchange: "x-2", Model: "opus", Status: 400, Error: mixed},
		{Exchange: "x-3", Model: "sonnet", Status: 529, Error: "Overloaded", ErrorType: "overloaded_error", RequestID: "req_9", Changed: moved},
		{Exchange: "x-4", Model: "haiku", Side: true},
		{Exchange: "x-5"},
		{Exchange: "x-6", Model: "sonnet", Status: 502},
		{Exchange: "x-7", Model: "sonnet", Status: 200, ReplayChanged: &event.ReplayChanged{ThinkingDropped: 4}},
		{Exchange: "x-8", Model: "sonnet", Error: gateway.AgentClosed},
	}
	for i := range want {
		if !reflect.DeepEqual(p.Calls[i], want[i]) {
			got, _ := json.Marshal(p.Calls[i])
			exp, _ := json.Marshal(want[i])
			t.Errorf("call %d\n got %s\nwant %s", i, got, exp)
		}
	}
	// The call that changed says so on a page of its own too.
	var one TurnCallsPage
	if getJSON(t, e, "/api/v0/turns/t_1/calls?limit=1&before=5", &one) != http.StatusOK || len(one.Calls) != 1 || !reflect.DeepEqual(one.Calls[0], want[3]) {
		t.Errorf("the fourth call's page: %+v", one.Calls)
	}

	var got OneTurn
	if getJSON(t, e, "/api/v0/turns/t_1", &got) != http.StatusOK {
		t.Fatal("no turn")
	}
	lines := []store.FailedCalls{{Error: mixed, Status: 400, Count: 2, First: "x-1", Last: "x-2"},
		{Error: "Overloaded", Status: 529, Count: 1, First: "x-3", Last: "x-3"}, {Status: 502, Count: 1, First: "x-6", Last: "x-6"}}
	if !reflect.DeepEqual(got.Turn.FailedCalls, lines) {
		t.Errorf("failed_calls %+v, want %+v", got.Turn.FailedCalls, lines)
	}
	if _, b := do(t, e.req(t, "GET", "/api/v0/turns", nil)); strings.Contains(string(b), "failed_calls") {
		t.Errorf("the turn list holds failed_calls: %s", b)
	}
}

// What failed_calls adds to a read of a turn with many calls.
func BenchmarkTurnFailedCalls(b *testing.B) {
	s, err := store.Open(b.TempDir() + "/events.db")
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	text := strings.Repeat("a word of the reply ", 200) // 4 KB
	now := time.Now().UTC()
	app := func(id string, ev event.Event) {
		ev.ID, ev.Time, ev.Session, ev.Turn = id, now, "s1", "t_1"
		if _, _, err := s.Append(ev); err != nil {
			b.Fatal(err)
		}
	}
	app("e0", event.Event{Kind: event.TurnStarted, Text: "go", Harness: "claude"})
	for i := range 1000 {
		x := strconv.Itoa(i)
		app("q"+x, event.Event{Kind: event.ModelRequested, Exchange: "x-" + x, Model: "m", ToolsOffered: []string{"Bash"}})
		r := event.Event{Kind: event.ModelResponded, Exchange: "x-" + x, Status: 200, Text: text, StopReason: "tool_use"}
		if i%50 == 0 {
			r.Status, r.Text, r.Error = 529, "", "Overloaded"
		}
		app("r"+x, r)
	}
	b.Run("failed_calls", func(b *testing.B) {
		for b.Loop() {
			if f, err := s.FailedCalls("s1", "t_1"); err != nil || len(f) != 1 || f[0].Count != 20 {
				b.Fatal(f, err)
			}
		}
	})
	b.Run("the rest of the read", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.Turns(store.TurnQuery{Turn: "t_1", Limit: 1}); err != nil {
				b.Fatal(err)
			}
			if _, _, _, err := s.TurnText("s1", "t_1"); err != nil {
				b.Fatal(err)
			}
			if _, err := s.TurnOutput("s1", "t_1"); err != nil {
				b.Fatal(err)
			}
			if _, err := s.TurnAnswers("s1", "t_1"); err != nil {
				b.Fatal(err)
			}
		}
	})
}
