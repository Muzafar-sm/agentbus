package replay

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/store"
)

// Synthetic fixtures in Claude Code 2.1.319's layout (2026-11-06), never the
// saved real bodies: message 0 is the person's (reminder blocks, then the
// prompt), message 1 Claude Code's own system message.

type fakeTurn struct {
	prompt, from string
	transcript   bool
	exchanges    []store.Call // newest first
	incomplete   bool
	closed       bool
	end          store.TurnEnd
	ran          store.Ran // a turn that ran no model
	budget       float64   // the history budget its turn.started records; 0 for none
}

type fakeSource struct {
	turns   map[string]fakeTurn // by turn id
	order   []string            // newest first
	calls   map[string]store.CallContext
	replies map[string]body.Reply
	notes   []store.GivenNote // the notes the turns' calls carried
}

func newSource() *fakeSource {
	return &fakeSource{turns: map[string]fakeTurn{}, calls: map[string]store.CallContext{}, replies: map[string]body.Reply{}}
}

func (f *fakeSource) TurnStart(_, turn string) (string, string, bool, bool, error) {
	t, ok := f.turns[turn]
	return t.prompt, t.from, t.transcript, ok, nil
}
func (f *fakeSource) TurnBudget(_, turn string) (float64, bool, error) {
	t, ok := f.turns[turn]
	return t.budget, ok && t.budget > 0, nil
}
func (f *fakeSource) SessionTurns(string) ([]string, error) { return f.order, nil }
func (f *fakeSource) TurnCalls(_, turn string) ([]store.Call, error) {
	return f.turns[turn].exchanges, nil
}
func (f *fakeSource) TurnClosed(_, turn string) (bool, error) { return f.turns[turn].closed, nil }
func (f *fakeSource) TurnNotes(string, string) ([]store.GivenNote, error) {
	return f.notes, nil
}
func (f *fakeSource) TurnEnd(_, turn string) (store.TurnEnd, error) {
	return f.turns[turn].end, nil
}
func (f *fakeSource) TurnRan(_, turn string) (store.Ran, error) {
	return f.turns[turn].ran, nil
}
func (f *fakeSource) TurnIncomplete(_, turn string) (bool, error) {
	return f.turns[turn].incomplete, nil
}
func (f *fakeSource) CallContext(x string, _ bool) (store.CallContext, bool, error) {
	c, ok := f.calls[x]
	return c, ok, nil
}
func (f *fakeSource) Reply(x string) (body.Reply, bool, error) {
	r, ok := f.replies[x]
	return r, ok, nil
}

// addTurn stores a turn, newest first.
func (f *fakeSource) addTurn(id, prompt, from string) {
	f.turns[id] = fakeTurn{prompt: prompt, from: from}
	f.order = append([]string{id}, f.order...)
}

// addCall stores one call of turn: its request, split as the Anthropic
// adapter splits it, and its reply.
func (f *fakeSource) addCall(t *testing.T, turn, exchange, request, reply, stop string) {
	t.Helper()
	req, err := anthropic.Adapter{}.Split([]byte(request))
	if err != nil {
		t.Fatal(err)
	}
	c := store.CallContext{Exchange: exchange, Request: req.Top}
	for _, p := range req.Pieces {
		c.Pieces = append(c.Pieces, store.Piece{Kind: p.Kind, Label: p.Label, JSON: p.JSON})
	}
	f.calls[exchange] = c
	if reply != "" {
		f.replies[exchange] = body.Reply{Exchange: exchange, Status: 200, Stop: stop, Message: json.RawMessage(reply)}
	}
	ft := f.turns[turn]
	ft.exchanges = append([]store.Call{{Exchange: exchange, Responded: true, Status: 200, Stop: stop}}, ft.exchanges...)
	f.turns[turn] = ft
}

const (
	reminder = `{"type":"text","text":"<system-reminder>ctx</system-reminder>"}`
	sys1     = `SessionStart hook additional context: hello\n\n# Environment\nenv one\n\nUserPromptSubmit hook additional context: ups one\n\nToday's date is 2026-11-06.`
	sys2     = `SessionStart hook additional context: hello\n\n# Environment\nenv two\n\nUserPromptSubmit hook additional context: ups two\n\nToday's date is 2026-11-07.`
	cut2     = `SessionStart hook additional context: hello\n\nUserPromptSubmit hook additional context: ups two`
	top      = `"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}],"tools":[{"name":"Bash","input_schema":{}}]`
	bp1h     = `{"type":"ephemeral","ttl":"1h"}`

	// turn 1's last request: a tool loop, with a thinking block, a tool
	// input holding a key named cache_control (the application's data), and
	// breakpoints on its last two messages and inside the tool_result.
	t1Last = `{"model":"claude-x","messages":[` +
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		`{"role":"system","content":"` + sys1 + `"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"U0lHLW9uZQ=="},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo","cache_control":"data"},"caller":{"type":"direct"},"cache_control":` + bp1h + `}]},` +
		`{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":[{"type":"text","text":"out","cache_control":` + bp1h + `}],"is_error":false,"cache_control":` + bp1h + `}]},` +
		`{"role":"system","content":[{"type":"text","text":"a late reminder"},{"type":"text","text":" in two blocks"}]}` +
		`],` + top + `,"safeguards":[{"type":"s","classifier_context":{"v":1,"prior_turn_context":[{"tool_use_ids":["toolu_1"],"context":"c1"}],"classifier_facts":[]}}],"stream":true}`
	t1Reply = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"U0lHLXR3bw=="},{"type":"text","text":"Noted: kiwi."}]}`

	// The same history, laid out as an earlier part of a request.
	t1History = `{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		`{"role":"system","content":"` + sys1 + `"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"U0lHLW9uZQ=="},{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"echo","cache_control":"data"},"caller":{"type":"direct"}}]},` +
		`{"role":"user","content":[{"tool_use_id":"toolu_1","type":"tool_result","content":[{"type":"text","text":"out"}],"is_error":false}]},` +
		`{"role":"system","content":"a late reminder in two blocks"}`
	t1ReplyBP = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"U0lHLXR3bw=="},{"type":"text","text":"Noted: kiwi.","cache_control":` + bp1h + `}]}`
)

// turn 2's first request from a fresh process: the person's message and the
// system message as a list of one block, with its breakpoint.
func t2First(prompt string) string {
	return `{"model":"claude-x","messages":[` +
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":` + jsonQuote(prompt) + `}]},` +
		`{"role":"system","content":[{"type":"text","text":"` + sys2 + `","cache_control":` + bp1h + `}]}` +
		`],` + top + `,"safeguards":[{"type":"s","classifier_context":{"v":1,"classifier_facts":[]}}],"stream":true}`
}

// turn 2's tool-loop request: the system message is now a plain string, and
// the turn's own tool call and result follow.
const t2Loop = `{"model":"claude-x","messages":[` +
	`{"role":"user","content":[` + reminder + `,{"type":"text","text":"which word?"}]},` +
	`{"role":"system","content":"` + sys2 + `"},` +
	`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{},"caller":{"type":"direct"},"cache_control":` + bp1h + `}]},` +
	`{"role":"user","content":[{"tool_use_id":"toolu_2","type":"tool_result","content":"x","is_error":false,"cache_control":` + bp1h + `}]}` +
	`],` + top + `,"safeguards":[{"type":"s","classifier_context":{"v":1,"prior_turn_context":[{"tool_use_ids":["toolu_2"],"context":"c2"}],"classifier_facts":[]}}],"stream":true}`

func jsonQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func twoTurns(t *testing.T) (*fakeSource, *Replayer) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	return src, New(src)
}

func field2(t *testing.T, raw []byte, key string) string {
	t.Helper()
	return string(field(raw, key))
}

// The turn's first request (system message as a list): the history goes in
// front exactly, the prompt becomes a plain-string user message, the system
// message keeps only its hook texts and its own breakpoint, and one
// breakpoint goes on the history's last message with Claude Code's own
// cache_control. Everything else in the request is unchanged.
func TestSpliceFirstRequestListContent(t *testing.T) {
	_, r := twoTurns(t)
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	want := `[` + t1History + `,` + t1ReplyBP + `,` +
		`{"role":"user","content":"which word?"},` +
		`{"role":"system","content":[{"type":"text","text":"` + cut2 + `","cache_control":` + bp1h + `}]}]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}
	if rw.Replayed != 6 {
		t.Errorf("replayed %d, want 6", rw.Replayed)
	}
	for _, k := range []string{"model", "system", "tools", "stream"} {
		if field2(t, rw.Body, k) != field2(t, []byte(t2First("which word?")), k) {
			t.Errorf("%s changed", k)
		}
	}
	if n := countBreakpoints(mustFields(t, rw.Body), mustElements(t, field(rw.Body, "messages"))); n != 4 {
		t.Errorf("%d breakpoints, want 4", n)
	}
}

// A tool-loop request (system message as a plain string): no breakpoint is
// added, and the turn's own messages after the system message are unchanged.
func TestSpliceToolLoopStringContent(t *testing.T) {
	_, r := twoTurns(t)
	rw := r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	loop := mustElements(t, field([]byte(t2Loop), "messages"))
	want := `[` + t1History + `,` + t1Reply + `,` +
		`{"role":"user","content":"which word?"},` +
		`{"role":"system","content":"` + cut2 + `"},` +
		string(loop[2]) + `,` + string(loop[3]) + `]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}
}

// Thinking blocks of the history, with their signatures, are carried byte
// for byte, from the earlier requests and from the stored reply.
func TestThinkingCarriedByteExact(t *testing.T) {
	_, r := twoTurns(t)
	rw := r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	for _, b := range []string{`{"type":"thinking","thinking":"","signature":"U0lHLW9uZQ=="}`,
		`{"type":"thinking","thinking":"","signature":"U0lHLXR3bw=="}`} {
		if !strings.Contains(string(rw.Body), b) {
			t.Errorf("the request lacks %s", b)
		}
	}
}

// prior_turn_context: the earlier turn's list goes before classifier_facts
// when the fresh request has none, and in front of the turn's own when it has.
func TestPriorTurnContextCarried(t *testing.T) {
	_, r := twoTurns(t)
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	want := `[{"type":"s","classifier_context":{"v":1,"prior_turn_context":[{"tool_use_ids":["toolu_1"],"context":"c1"}],"classifier_facts":[]}}]`
	if got := field2(t, rw.Body, "safeguards"); got != want {
		t.Errorf("first request safeguards\n got %s\nwant %s", got, want)
	}
	rw = r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	want = `[{"type":"s","classifier_context":{"v":1,"prior_turn_context":[{"tool_use_ids":["toolu_1"],"context":"c1"},{"tool_use_ids":["toolu_2"],"context":"c2"}],"classifier_facts":[]}}]`
	if got := field2(t, rw.Body, "safeguards"); got != want {
		t.Errorf("tool-loop safeguards\n got %s\nwant %s", got, want)
	}
}

// Turn 3 replays turn 2, whose stored request is itself a spliced one: the
// history grows, with both prompts, and prior_turn_context with it.
func TestChainedTurns(t *testing.T) {
	src, r := twoTurns(t)
	rw := r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	src.addCall(t, "t2", "x-2", string(rw.Body), `{"role":"assistant","content":[{"type":"text","text":"kiwi"}]}`, "end_turn")
	src.addTurn("t3", "and again?", "t2")
	rw3 := r.Rewrite("s", "t3", []byte(strings.ReplaceAll(t2First("and again?"), "env two", "env three")), allBetas)
	if rw3.Refuse != nil || rw3.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw3.Events)
	}
	msgs := mustElements(t, field(rw3.Body, "messages"))
	if rw3.Replayed != 11 || len(msgs) != 13 {
		t.Errorf("replayed %d of %d messages, want 11 of 13", rw3.Replayed, len(msgs))
	}
	s := string(rw3.Body)
	for _, w := range []string{`"remember the word kiwi"`, `{"role":"user","content":"which word?"}`,
		`{"role":"user","content":"and again?"}`, `"context":"c1"},{"tool_use_ids":["toolu_2"],"context":"c2"}`} {
		if !strings.Contains(s, w) {
			t.Errorf("turn 3's request lacks %s", w)
		}
	}
	if n := countBreakpoints(mustFields(t, rw3.Body), msgs); n != 4 {
		t.Errorf("%d breakpoints in turn 3's first request, want 4", n)
	}
}

// A layout the gateway does not know is refused with replay.failed and a
// 400, never sent on without the history.
func TestLayoutChangesAreRefused(t *testing.T) {
	_, r := twoTurns(t)
	for name, req := range map[string]string{
		"no environment marker": strings.ReplaceAll(t2First("which word?"), `# Environment\n`, `# Surroundings\n`),
		"prompt as a string":    `{"messages":[{"role":"user","content":"which word?"},{"role":"system","content":"` + sys2 + `"}],` + top + `}`,
		// Claude Code's reminder layout has no system message, and Claude
		// Code's reminders in the person's message; without them it is no
		// layout the gateway knows.
		"no system message, no reminder": `{"messages":[{"role":"user","content":[{"type":"text","text":"which word?"}]}],` + top + `}`,
	} {
		rw := r.Rewrite("s", "t2", []byte(req), allBetas)
		if rw.Refuse == nil || rw.Refuse.Status != 400 || rw.Body != nil {
			t.Errorf("%s: not refused: %+v", name, rw)
			continue
		}
		if len(rw.Events) != 1 || rw.Events[0].Kind != event.ReplayFailed || rw.Events[0].Error == "" {
			t.Errorf("%s: events %+v, want one replay.failed with error", name, rw.Events)
		}
		var e struct {
			Type  string `json:"type"`
			Error struct{ Type, Message string }
		}
		if json.Unmarshal(rw.Refuse.Body, &e) != nil || e.Type != "error" || e.Error.Type != "invalid_request_error" ||
			!strings.HasPrefix(e.Error.Message, "agentbus replay: ") {
			t.Errorf("%s: body %s, want an Anthropic error", name, rw.Refuse.Body)
		}
	}
}

// A turn whose earlier turn has no stored reply cannot be continued: refused.
func TestMissingHistoryIsRefused(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, "", "end_turn")
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse == nil || len(rw.Events) != 1 || !strings.Contains(rw.Events[0].Error, "t1") {
		t.Errorf("got %+v, want a refusal naming t1", rw)
	}
}

// Requests that are not the replayed turn's main thread go on unchanged: a
// first turn, a side call with no tools, a subagent's request.
func TestUnchangedRequests(t *testing.T) {
	_, r := twoTurns(t)
	if rw := r.Rewrite("s", "t1", []byte(t1Last), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Error("a first turn's request was changed")
	}
	if rw := r.Rewrite("s", "unknown", []byte(t2Loop), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Error("a turn with no turn.started was changed")
	}
	// Claude Code's quota check, before the main thread's first request.
	quota := `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"quota"}]}`
	if rw := r.Rewrite("s", "t2", []byte(quota), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Error("a side call without tools was changed")
	}
	// A subagent's request, after the main thread's first: its own system
	// prompt, its own prompt.
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatal("the main thread's first request was not spliced")
	}
	if rw := r.Rewrite("s", "t2", []byte(subagentBody), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Errorf("a subagent's request was changed: %+v", rw)
	}
}

// A subagent's request: a system prompt of its own, a prompt of its own.
var subagentBody = strings.Replace(t2First("look for the parser in ./src"),
	`{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}`, `{"type":"text","text":"You are a search agent."}`, 1)

// passedCompacted checks a main request the harness compacted went on as it
// was sent, with the gateway's verdict, history.compacted, on its call.
func passedCompacted(t *testing.T, rw gateway.Rewrite) {
	t.Helper()
	if rw.Body != nil || rw.Refuse != nil {
		t.Fatalf("a compacted main request was changed or refused: %+v", rw)
	}
	if !judgedCompacted(rw) || len(rw.Events) != 1 {
		t.Fatalf("events %+v, want one history.compacted", rw.Events)
	}
}

// judgedCompacted is the gateway's verdict in a Rewrite.
func judgedCompacted(rw gateway.Rewrite) bool {
	for _, e := range rw.Events {
		if e.Kind == event.HistoryCompacted {
			return true
		}
	}
	return false
}

// through sends req of turn through the gateway's rewriter, as the gateway
// does, stores what went on with add (exchange x, newest), and records the
// gateway's verdict on the call, as the store does from history.compacted.
func (f *fakeSource) through(t *testing.T, r *Replayer, turn, x, req string, add func(sent string)) gateway.Rewrite {
	t.Helper()
	rw := r.Rewrite("s", turn, []byte(req), allBetas)
	if rw.Refuse != nil {
		t.Fatalf("%s %s refused: %+v", turn, x, rw.Events)
	}
	sent := req
	if rw.Body != nil {
		sent = string(rw.Body)
	}
	add(sent)
	if judgedCompacted(rw) {
		ft := f.turns[turn]
		if ft.exchanges[0].Exchange != x {
			t.Fatalf("%s is not the newest call", x)
		}
		ft.exchanges[0].Compacted = true
		f.turns[turn] = ft
	}
	return rw
}

// After a compaction, the main thread's request no longer carries the
// prompt block. It keeps the main system prompt: it goes on as the harness
// sent it, recorded once. Its earlier requests carried the history, so the
// harness's summary covers it; the next turn is built from the record. A
// request with tools before any main one is still refused.
func TestCompactedMainRequestPasses(t *testing.T) {
	_, r := twoTurns(t)
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. Summary: ..."}]},` +
		`{"role":"system","content":"` + sys2 + `"}],` + top + `,"stream":true}`
	if rw := r.Rewrite("s", "t2", []byte(compacted), allBetas); rw.Refuse == nil {
		t.Error("a request before the main thread's first was not refused")
	}
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatal("the main thread's first request was not spliced")
	}
	passedCompacted(t, r.Rewrite("s", "t2", []byte(compacted), allBetas))
	// The billing header (system[0]) may differ; the identity leaves it out.
	other := strings.Replace(compacted, `"text":"a","cache_control"`, `"text":"a2","cache_control"`, 1)
	passedCompacted(t, r.Rewrite("s", "t2", []byte(other), allBetas))
}

// While the newest finished reply of the earlier turn is not stored, an
// older finished one is never used, and nothing read meanwhile is kept:
// once the newest arrives, it is the one replayed.
func TestPendingReplyIsNotPassedOver(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-0", t1Last, `{"role":"assistant","content":[{"type":"text","text":"cut short"}]}`, "max_tokens")
	src.addCall(t, "t1", "x-1", t1Last, "", "end_turn") // reply not stored yet
	src.addTurn("t2", "which word?", "t1")
	src.order = []string{"t1"} // Base is read before t2 starts
	r := New(src)
	if got, err := r.Base("s"); !errors.Is(err, ErrPending) {
		t.Errorf("base %q %v, want ErrPending", got, err)
	}
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Refuse == nil {
		t.Errorf("spliced with an older reply while the newest was pending: %s", rw.Body)
	}
	src.replies["x-1"] = body.Reply{Exchange: "x-1", Status: 200, Stop: "end_turn", Message: json.RawMessage(t1Reply)}
	if got, err := r.Base("s"); err != nil || got.Turn != "t1" || got.Failed != "" {
		t.Errorf("base %+v %v, want t1", got, err)
	}
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Body == nil || !strings.Contains(string(rw.Body), "Noted: kiwi.") || strings.Contains(string(rw.Body), "cut short") {
		t.Errorf("got %s, want the newest reply replayed", rw.Body)
	}
}

// Base names the session's newest turn, never an older one in its place. A
// turn that failed before reaching the model, or stopped inside its tool
// loop, is still the base, with Failed saying how it ended.
func TestBase(t *testing.T) {
	src, r := twoTurns(t)
	delete(src.turns, "t2")
	src.order = src.order[1:]
	src.addTurn("t2", "this one failed to start", "t1")
	src.setEnd("t2", store.TurnEnd{Closed: true, Error: "the agent could not be started"})
	if got, err := r.Base("s"); err != nil || got.Turn != "t2" || !strings.Contains(got.Failed, "not acted on") {
		t.Errorf("base %+v %v, want t2, failed", got, err)
	}
	src2 := newSource()
	src2.addTurn("t1", "remember the word kiwi", "")
	src2.addCall(t, "t1", "x-1", t1Last, `{"role":"assistant","content":[{"type":"tool_use","id":"a","name":"b","input":{}}]}`, "tool_use")
	src2.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(143)})
	if got, err := New(src2).Base("s"); err != nil || got.Turn != "t1" || !strings.Contains(got.Failed, "while a tool was running") {
		t.Errorf("base %+v %v, want t1, failed inside its tool loop", got, err)
	}
	if got, err := New(newSource()).Base("s"); !errors.Is(err, ErrNoBase) {
		t.Errorf("base %+v %v, want ErrNoBase for a session with no turn", got, err)
	}
}

func intp(n int) *int { return &n }

func (f *fakeSource) setEnd(turn string, e store.TurnEnd) {
	ft := f.turns[turn]
	ft.end = e
	ft.closed = e.Closed
	f.turns[turn] = ft
}

// Without a UserPromptSubmit hook the cut keeps what comes before the
// environment; with no hook text at all the system message goes.
func TestCutWithoutHooks(t *testing.T) {
	got, err := cutTurnSystem("SessionStart hook additional context: x\n\n# Environment\nenv\n\nToday's date is d.", "")
	if err != nil || got != "SessionStart hook additional context: x" {
		t.Errorf("got %q %v", got, err)
	}
	m, err := cutMessage(json.RawMessage(`{"role":"system","content":"# Environment\nenv\n\nToday's date is d."}`), "")
	if err != nil || m != nil {
		t.Errorf("got %s %v, want the message dropped", m, err)
	}
}

// The environment's parts that the history lacks are kept: a deferred tool
// it never named, under Claude Code's own header, and an MCP instructions
// section it does not hold. This is a turn given the tool server after the
// earlier turn ran without it (his runner, 2026-11-11). What the history
// already says is not said again.
func TestCutKeepsWhatTheEnvironmentAdds(t *testing.T) {
	const header = "The following deferred tools are now available via ToolSearch. Their schemas are NOT loaded."
	env := func(names, mcp string) string {
		s := "SessionStart hook additional context: x\n\n# Environment\nenv\n\n" + header + "\n" + names
		if mcp != "" {
			s += "\n\n# MCP Server Instructions\n\nThe following MCP servers have provided instructions:\n\n## agentbus\n" + mcp
		}
		return s + "\n\nThe following skills are available for use with the Skill tool:\n\n- a\n\n" +
			"UserPromptSubmit hook additional context: u\n\nToday's date is d."
	}
	prior := env("CronCreate\nWebFetch", "")
	fresh := env("CronCreate\nWebFetch\nmcp__agentbus__list_agents\nmcp__agentbus__ask_agent", "Ask other agents.")
	got, err := cutTurnSystem(fresh, prior)
	want := "SessionStart hook additional context: x\n\n" +
		header + "\nmcp__agentbus__list_agents\nmcp__agentbus__ask_agent\n\n" +
		"# MCP Server Instructions\n\nThe following MCP servers have provided instructions:\n\n## agentbus\nAsk other agents.\n\n" +
		"UserPromptSubmit hook additional context: u"
	if err != nil || got != want {
		t.Errorf("got  %q %v\nwant %q", got, err, want)
	}
	// The next turn's history holds what this one added: nothing again.
	if got, err := cutTurnSystem(fresh, prior+"\n"+got); err != nil || got != "SessionStart hook additional context: x\n\nUserPromptSubmit hook additional context: u" {
		t.Errorf("again: got %q %v", got, err)
	}
	// An unchanged environment adds nothing.
	if got, err := cutTurnSystem(prior, prior); err != nil || got != "SessionStart hook additional context: x\n\nUserPromptSubmit hook additional context: u" {
		t.Errorf("unchanged: got %q %v", got, err)
	}
}

// The same two cuts as TestCutWithoutHooks and TestCutKeepsWhatTheEnvironmentAdds,
// in the <system-reminder>-wrapped shape a live run against Claude Code
// 2.1.318 sent on 2026-12-14 (each block of its own, blocks separated by a
// blank line). Without reading this shape too, a session's second turn was
// refused on every real run, Direct or Copy alike: "the first system
// message has no \"# Environment\" section, so the harness's layout is not
// one the gateway knows".
func TestCutWithoutHooksWrapped(t *testing.T) {
	got, err := cutTurnSystem("SessionStart hook additional context: x\n\n"+
		"<system-reminder>\n# Environment\nenv\n</system-reminder>\n\n"+
		"<system-reminder>\nToday's date is d.\n</system-reminder>", "")
	if err != nil || got != "SessionStart hook additional context: x" {
		t.Errorf("got %q %v", got, err)
	}
	m, err := cutMessage(json.RawMessage(`{"role":"system","content":"<system-reminder>\n# Environment\nenv\n</system-reminder>\n\n<system-reminder>\nToday's date is d.\n</system-reminder>"}`), "")
	if err != nil || m != nil {
		t.Errorf("got %s %v, want the message dropped", m, err)
	}
}

func TestCutKeepsWhatTheEnvironmentAddsWrapped(t *testing.T) {
	const header = "The following deferred tools are now available via ToolSearch. Their schemas are NOT loaded."
	env := func(names, mcp string) string {
		s := "SessionStart hook additional context: x\n\n<system-reminder>\n# Environment\nenv\n</system-reminder>\n\n" +
			"<system-reminder>\n" + header + "\n" + names + "\n</system-reminder>"
		if mcp != "" {
			s += "\n\n<system-reminder>\n# MCP Server Instructions\n\nThe following MCP servers have provided instructions:\n\n## agentbus\n" + mcp + "\n</system-reminder>"
		}
		return s + "\n\n<system-reminder>\nThe following skills are available for use with the Skill tool:\n\n- a\n</system-reminder>\n\n" +
			"<system-reminder>\nUserPromptSubmit hook additional context: u\n</system-reminder>\n\n<system-reminder>\nToday's date is d.\n</system-reminder>"
	}
	prior := env("CronCreate\nWebFetch", "")
	fresh := env("CronCreate\nWebFetch\nmcp__agentbus__list_agents\nmcp__agentbus__ask_agent", "Ask other agents.")
	got, err := cutTurnSystem(fresh, prior)
	const ups = "<system-reminder>\nUserPromptSubmit hook additional context: u\n</system-reminder>"
	want := "SessionStart hook additional context: x\n\n" +
		header + "\nmcp__agentbus__list_agents\nmcp__agentbus__ask_agent\n\n" +
		"# MCP Server Instructions\n\nThe following MCP servers have provided instructions:\n\n## agentbus\nAsk other agents.\n\n" +
		ups
	if err != nil || got != want {
		t.Errorf("got  %q %v\nwant %q", got, err, want)
	}
	// The next turn's history holds what this one added: nothing again.
	if got, err := cutTurnSystem(fresh, prior+"\n"+got); err != nil || got != "SessionStart hook additional context: x\n\n"+ups {
		t.Errorf("again: got %q %v", got, err)
	}
	// An unchanged environment adds nothing.
	if got, err := cutTurnSystem(prior, prior); err != nil || got != "SessionStart hook additional context: x\n\n"+ups {
		t.Errorf("unchanged: got %q %v", got, err)
	}
}

// Through the splice: turn 1 ran without the tool server, turn 2 has it. The
// tools' names reach turn 2's request, in its own system message after the
// history, and are not lost with the environment it shares with turn 1.
func TestSpliceAnnouncesNewDeferredTools(t *testing.T) {
	src := newSource()
	sysA := `# Environment\nenv\n\nThe following deferred tools are now available via ToolSearch.\nWebFetch\n\nToday's date is d.`
	sysB := `# Environment\nenv\n\nThe following deferred tools are now available via ToolSearch.\nWebFetch\nmcp__agentbus__list_agents\n\nToday's date is d.`
	src.addTurn("t1", "hello", "")
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"hello"}]},`+
		`{"role":"system","content":"`+sysA+`"}],`+top+`,"stream":true}`, `{"role":"assistant","content":[{"type":"text","text":"hi"}]}`, "end_turn")
	src.addTurn("t2", "list agents", "t1")
	req := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"list agents"}]},` +
		`{"role":"system","content":[{"type":"text","text":"` + sysB + `"}]}],` + top + `,"stream":true}`
	rw := New(src).Rewrite("s", "t2", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := mustElements(t, field(rw.Body, "messages"))
	last := string(msgs[len(msgs)-1])
	want := `{"role":"system","content":[{"type":"text","text":"The following deferred tools are now available via ToolSearch.\nmcp__agentbus__list_agents"}]}`
	if last != want {
		t.Errorf("last message\n got %s\nwant %s", last, want)
	}
}

// A tool the earlier turn loaded with ToolSearch goes back in the request's
// tools, as that turn sent it: the history's tool_reference names it, and the
// API refuses a request without it (400 on his runner, 2026-11-11). A tool
// the new process does not list as deferred is not added.
func TestSpliceCarriesLoadedTools(t *testing.T) {
	const def = `{"name":"mcp__agentbus__list_agents","description":"d","input_schema":{"type":"object"},"defer_loading":true}`
	env := func(names string) string {
		return `# Environment\nenv\n\nThe following deferred tools are now available via ToolSearch.\n` + names + `\n\nToday's date is d.`
	}
	run := func(names string) []string {
		src := newSource()
		src.addTurn("t1", "list agents", "")
		src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"list agents"}]},`+
			`{"role":"system","content":"`+env("mcp__agentbus__list_agents")+`"},`+
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{"query":"select:mcp__agentbus__list_agents"}}]},`+
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"tool_reference","tool_name":"mcp__agentbus__list_agents"}]}]}],`+
			`"tools":[{"name":"Bash","input_schema":{}},`+def+`],"stream":true}`,
			`{"role":"assistant","content":[{"type":"text","text":"done"}]}`, "end_turn")
		src.addTurn("t2", "again", "t1")
		req := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"again"}]},` +
			`{"role":"system","content":[{"type":"text","text":"` + env(names) + `"}]}],"tools":[{"name":"Bash","input_schema":{}},{"name":"ToolSearch","input_schema":{}}],"stream":true}`
		rw := New(src).Rewrite("s", "t2", []byte(req), allBetas)
		if rw.Refuse != nil || rw.Body == nil {
			t.Fatalf("refused or unchanged: %+v", rw.Events)
		}
		var out []string
		for _, e := range mustElements(t, field(rw.Body, "tools")) {
			out = append(out, string(e))
		}
		return out
	}
	if got := run("mcp__agentbus__list_agents"); len(got) != 3 || got[2] != def {
		t.Errorf("tools %v, want Bash, ToolSearch and the loaded tool as turn 1 sent it", got)
	}
	if got := run("WebFetch"); len(got) != 2 {
		t.Errorf("tools %v, want Bash and ToolSearch: the new process has no such tool", got)
	}
}

// A turn that never reached the model between them passes the loaded tools
// on, as it passes the messages that reference them (found in review).
func TestNotReachedTurnKeepsLoadedTools(t *testing.T) {
	const def = `{"name":"mcp__agentbus__list_agents","description":"d","input_schema":{"type":"object"},"defer_loading":true}`
	env := `# Environment\nenv\n\nThe following deferred tools are now available via ToolSearch.\nmcp__agentbus__list_agents\n\nToday's date is d.`
	src := newSource()
	src.addTurn("t1", "list agents", "")
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"list agents"}]},`+
		`{"role":"system","content":"`+env+`"},`+
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{"query":"select:mcp__agentbus__list_agents"}}]},`+
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"tool_reference","tool_name":"mcp__agentbus__list_agents"}]}]}],`+
		`"tools":[{"name":"Bash","input_schema":{}},`+def+`],"stream":true}`,
		`{"role":"assistant","content":[{"type":"text","text":"done"}]}`, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "this one failed to start", "t1")
	src.setEnd("t2", store.TurnEnd{Closed: true, Error: "the agent could not be started"})
	src.addTurn("t3", "again", "t2")
	req := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"again"}]},` +
		`{"role":"system","content":[{"type":"text","text":"` + env + `"}]}],"tools":[{"name":"Bash","input_schema":{}},{"name":"ToolSearch","input_schema":{}}],"stream":true}`
	rw := New(src).Rewrite("s", "t3", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	if got := mustElements(t, field(rw.Body, "tools")); len(got) != 3 || string(got[2]) != def {
		t.Errorf("tools %s, want Bash, ToolSearch and the tool t1 loaded", got)
	}
}

// A reference to a tool this turn does not offer becomes text, or the API
// refuses the request: a read-only turn has no ToolSearch, so every
// reference goes (six 400s after a turn that loaded the agentbus tools,
// 2026-11-11); a turn whose process lacks the tool loses that reference
// only. Messages without one stay byte for byte.
func TestReferenceToAToolNotOfferedBecomesText(t *testing.T) {
	const ref = `{"type":"tool_reference","tool_name":"mcp__agentbus__list_agents"}`
	const text = `{"type":"text","text":"Tool mcp__agentbus__list_agents was loaded in an earlier turn. This turn does not have it."}`
	env := `# Environment\nenv\n\nToday's date is d.`
	run := func(tools string) string {
		src := newSource()
		src.addTurn("t1", "list agents", "")
		src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"list agents"}]},`+
			`{"role":"system","content":"`+env+`"},`+
			`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{}}]},`+
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[`+ref+`]}]}],`+
			`"tools":[{"name":"Bash","input_schema":{}},{"name":"mcp__agentbus__list_agents","input_schema":{},"defer_loading":true}],"stream":true}`,
			`{"role":"assistant","content":[{"type":"text","text":"done"}]}`, "end_turn")
		src.addTurn("t2", "again", "t1")
		req := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"again"}]},` +
			`{"role":"system","content":[{"type":"text","text":"` + env + `"}]}],"tools":` + tools + `,"stream":true}`
		rw := New(src).Rewrite("s", "t2", []byte(req), allBetas)
		if rw.Refuse != nil || rw.Body == nil {
			t.Fatalf("refused or unchanged: %+v", rw.Events)
		}
		if got := string(field(rw.Body, "tools")); got != tools {
			t.Errorf("tools %s, want them unchanged: %s", got, tools)
		}
		return string(field(rw.Body, "messages"))
	}
	for name, tools := range map[string]string{
		"read-only, no ToolSearch":  `[{"name":"Read","input_schema":{}}]`,
		"ToolSearch, tool not here": `[{"name":"Bash","input_schema":{}},{"name":"ToolSearch","input_schema":{}}]`,
	} {
		msgs := run(tools)
		if strings.Contains(msgs, ref) || !strings.Contains(msgs, text) {
			t.Errorf("%s: messages %s, want the reference made text", name, msgs)
		}
		if !strings.Contains(msgs, `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"ToolSearch","input":{}}]}`) {
			t.Errorf("%s: the tool_use changed: %s", name, msgs)
		}
	}
}

// A tool_result that still loads a tool holds references only. The API refused
// every request where a reference made text stood beside one that stayed:
// "Tool definitions/code execution functions cannot be mixed with other
// content" (Claude Code 2.1.355 and 2.1.358, 2026-12-24 and 12-25). The first
// result here loaded two tools and one is gone; the second is as an earlier
// turn left it, already mixed; the third lost all of its tools.
func TestAResultThatLoadsAToolHoldsReferencesOnly(t *testing.T) {
	ref := func(n string) string { return `{"type":"tool_reference","tool_name":"` + n + `"}` }
	gone := func(n string) string {
		return `{"type":"text","text":"Tool ` + n + ` was loaded in an earlier turn. This turn does not have it."}`
	}
	result := func(id, inner string) string {
		return `{"type":"tool_result","tool_use_id":"` + id + `","content":[` + inner + `]}`
	}
	msg := func(blocks string) json.RawMessage {
		return json.RawMessage(`{"role":"user","content":[` + blocks + `]}`)
	}
	other := `{"type":"text","text":"Tool loaded."}`
	msgs := []json.RawMessage{
		msg(result("toolu_1", ref("old__ask")+","+ref("browser__run")) + "," + other),
		msg(result("toolu_2", gone("old__ask")+","+ref("browser__run"))),
		msg(result("toolu_3", ref("old__ask")+","+ref("old__call"))),
		msg(result("toolu_4", ref("browser__run"))),
		msg(result("toolu_5", other)),
		// One that names no tool loads nothing, and never holds back the text.
		msg(result("toolu_6", `{"type":"tool_reference"},`+ref("old__ask"))),
	}
	want := []json.RawMessage{
		msg(result("toolu_1", ref("browser__run")) + "," + other),
		msg(result("toolu_2", ref("browser__run"))),
		msg(result("toolu_3", gone("old__ask")+","+gone("old__call"))),
		msgs[3],
		msgs[4],
		msg(result("toolu_6", `{"type":"tool_reference"},`+gone("old__ask"))),
	}
	got, err := unreferenced(msgs, map[string]bool{"browser__run": true, "ToolSearch": true})
	if err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if string(got[i]) != string(want[i]) {
			t.Errorf("message %d\n got %s\nwant %s", i, got[i], want[i])
		}
	}
}

func mustFields(t *testing.T, raw []byte) []body.Field {
	t.Helper()
	f, err := body.Fields(raw)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func mustElements(t *testing.T, raw json.RawMessage) []json.RawMessage {
	t.Helper()
	e, ok := body.Elements(raw)
	if !ok {
		t.Fatal("not an array")
	}
	return e
}

// A history's system message of text blocks becomes a string; one with other
// blocks (MCP tool_addition) stays a list, without cache_control.
func TestHistorySystemMessages(t *testing.T) {
	got, err := asHistory(json.RawMessage(`{"role":"system","content":[{"type":"text","text":"a"},{"type":"tool_addition","tool":{"definition":{"name":"m"}},"cache_control":{"type":"ephemeral"}}]}`))
	if err != nil || string(got) != `{"role":"system","content":[{"type":"text","text":"a"},{"type":"tool_addition","tool":{"definition":{"name":"m"}}}]}` {
		t.Errorf("got %s %v", got, err)
	}
}

// Seen live on 2026-11-06 (Claude Code 2.1.319 with MCP servers): the first
// system message is a text block then tool_addition blocks, and Claude Code's
// 1h breakpoint is on the last of them. The history's breakpoint copies that
// one: a 5m block before a 1h block is refused with 400.
func TestBreakpointFollowsClaudeCodesLifetime(t *testing.T) {
	_, r := twoTurns(t)
	req := `{"model":"claude-x","messages":[` +
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":"which word?"}]},` +
		`{"role":"system","content":[{"type":"text","text":"` + sys2 + `"},{"type":"tool_addition","tool":{"definition":{"name":"m1"}}},{"type":"tool_addition","tool":{"definition":{"name":"m2"}},"cache_control":` + bp1h + `}]}` +
		`],` + top + `,"stream":true}`
	rw := r.Rewrite("s", "t2", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := mustElements(t, field(rw.Body, "messages"))
	if got := string(msgs[5]); got != t1ReplyBP {
		t.Errorf("history's last message %s\nwant %s", got, t1ReplyBP)
	}
	want := `{"role":"system","content":[{"type":"text","text":"` + cut2 + `"},{"type":"tool_addition","tool":{"definition":{"name":"m1"}}},{"type":"tool_addition","tool":{"definition":{"name":"m2"}},"cache_control":` + bp1h + `}]}`
	if got := string(msgs[7]); got != want {
		t.Errorf("system message %s\nwant %s", got, want)
	}
}

// A request that offers no tools is a side call, whatever its layout: the
// gateway's rule (sideCall), which marks its events side. AgentBus's turns
// always offer tools on their own line (the harness's, and AgentBus's own on
// claude, codex and opencode), so an earlier premise here, a claude run with
// --tools "" whose main requests had none, is no layout AgentBus runs. A side
// call goes on as the harness sent it, never spliced, refused or judged a
// compaction, even with the main thread's system prompt and the prompt; and
// a turn whose calls are all side calls never reached its own line.
func TestRequestsWithoutToolsAreSideCalls(t *testing.T) {
	src, r := twoTurns(t)
	strip := func(b string) string {
		return strings.ReplaceAll(b, `,"tools":[{"name":"Bash","input_schema":{}}]`, "")
	}
	unchanged := func(what string, rw gateway.Rewrite) {
		t.Helper()
		if rw.Body != nil || rw.Refuse != nil || len(rw.Events) != 0 {
			t.Errorf("%s was not passed on as sent: %+v", what, rw)
		}
	}
	unchanged("a main-layout request without tools", r.Rewrite("s", "t2", []byte(strip(t2First("which word?"))), allBetas))
	compacted := strip(`{"model":"claude-x","messages":[{"role":"user","content":"Summary: ..."},{"role":"system","content":"` + sys2 + `"}],` + top + `}`)
	unchanged("a compacted-layout request without tools", r.Rewrite("s", "t2", []byte(compacted), allBetas))
	title := `{"model":"claude-y","system":[{"type":"text","text":"h"},{"type":"text","text":"Write a title."}],"messages":[{"role":"user","content":"Summary: ..."}]}`
	unchanged("a title call", r.Rewrite("s", "t2", []byte(title), allBetas))
	// The main thread still goes on: its first request with tools is spliced.
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil || rw.Replayed != 6 {
		t.Fatalf("the main thread's first request after side calls was not spliced: %+v", rw)
	}
	// A stored turn whose only call offered no tools never reached its own
	// line: its history is that of a turn that made no model call, never one
	// built from the side call.
	src.calls["x-1"] = func() store.CallContext {
		c := src.calls["x-1"]
		var kept []store.Piece
		for _, p := range c.Pieces {
			if p.Kind != body.Tool {
				kept = append(kept, p)
			}
		}
		c.Pieces = kept
		return c
	}()
	if _, err := New(src).history("s", "t1", false); err == nil || !strings.Contains(err.Error(), "made no model call") {
		t.Errorf("a turn of side calls only: err %v, want one that made no model call", err)
	}
}

// A turn (here a first turn, not replayed) whose last main-thread request was
// compacted by its harness is rebuilt from the record, never from the
// harness's summary: its newest request from before the compaction, then a
// note that the turn went on, with the model's last words. The next turn
// continues from it.
func TestCompactedTurnIsRebuiltFromTheRecord(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	r := New(src)
	src.through(t, r, "t1", "x-0", t1Last, func(b string) {
		src.addCall(t, "t1", "x-0", b, `{"role":"assistant","content":[{"type":"text","text":"cut short"}]}`, "max_tokens")
	})
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":"Summary: the person asked to remember a word."},` +
		`{"role":"system","content":"` + sys1 + `"}],` + top + `}`
	if rw := src.through(t, r, "t1", "x-1", compacted, func(b string) { src.addCall(t, "t1", "x-1", b, t1Reply, "end_turn") }); !judgedCompacted(rw) {
		t.Fatalf("a first turn's compacted request was not judged: %+v", rw)
	}
	src.addTurn("t2", "which word?", "t1")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.order = []string{"t1"} // Base is read before t2 starts
	if got, err := r.Base("s"); err != nil || got.Turn != "t1" || got.Failed != "" {
		t.Errorf("base %+v %v, want t1, finished", got, err)
	}
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Body == nil || rw.Refuse != nil {
		t.Fatalf("not spliced: %+v", rw)
	}
	msgs := mustElements(t, field(rw.Body, "messages"))
	if countIn(msgs, "Summary: the person asked") != 0 || countIn(msgs, "remember the word kiwi") != 1 {
		t.Errorf("history %s\nwant the record's request, not the harness's summary", msgText(msgs))
	}
	if countIn(msgs, "compacted its context") != 1 || countIn(msgs, "Noted: kiwi.") != 1 || countIn(msgs, "cut short") != 0 ||
		countIn(msgs, "for 1 more model call, but") != 1 {
		t.Errorf("history %s\nwant one note with the model's last words", msgText(msgs))
	}
	if roles(msgs[:7]) != "user,system,assistant,user,system,assistant,user" {
		t.Errorf("roles %s", roles(msgs))
	}
}

// A subagent given the person's words verbatim, in the fresh layout but with
// its own system prompt, is not main: it passes unchanged, does not take
// over the main thread's identity, and a compacted main request after it is
// still the main thread's (it passes, recorded). In a stored turn, the same subagent's later end_turn call
// is not the turn's last main call.
func TestSubagentWithTheSamePromptIsNotMain(t *testing.T) {
	src, r := twoTurns(t)
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatal("the main thread's first request was not spliced")
	}
	sub := strings.Replace(t2First("which word?"), `{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}`,
		`{"type":"text","text":"You are a search agent."}`, 1)
	if rw := r.Rewrite("s", "t2", []byte(sub), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Errorf("a subagent with the person's words was changed: %+v", rw)
	}
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":"Summary: ..."},{"role":"system","content":"` + sys2 + `"}],` + top + `}`
	passedCompacted(t, r.Rewrite("s", "t2", []byte(compacted), allBetas))

	// Stored: the subagent's end_turn call is newer than the main thread's
	// last call, and is not taken for it.
	subStored := strings.Replace(t1Last, `{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}`,
		`{"type":"text","text":"You are a search agent."}`, 1)
	src.addCall(t, "t1", "x-9", subStored, `{"role":"assistant","content":[{"type":"text","text":"subagent report"}]}`, "end_turn")
	h, err := New(src).history("s", "t1", false)
	if err != nil {
		t.Fatal(err)
	}
	last := string(h.messages[len(h.messages)-1])
	if !strings.Contains(last, "Noted: kiwi.") || strings.Contains(last, "subagent report") {
		t.Errorf("history ends with %s, want the main thread's reply", last)
	}
}

// Calls come from model.requested. A newest main call whose reply event is
// missing, or that failed, got no 2xx, so it is no base (Codex review,
// 2026-12-14; until then its own request was replayed): the history is the
// older call the vendor accepted, with its reply, and the turn's plan says
// how the newest one ended. A turn that may be missing events has no history
// at all.
func TestNewestCallWithoutA2xxIsNoBase(t *testing.T) {
	for name, c := range map[string]struct {
		edit func(*fakeSource)
		note string // "" for a refusal
	}{
		"no reply event": {func(f *fakeSource) {
			ft := f.turns["t1"]
			ft.exchanges[0].Responded, ft.exchanges[0].Status, ft.exchanges[0].Stop = false, 0, ""
			f.turns["t1"] = ft
		}, "its last model request got no reply"},
		"failed": {func(f *fakeSource) {
			ft := f.turns["t1"]
			ft.exchanges[0].Status, ft.exchanges[0].Stop = 529, ""
			f.turns["t1"] = ft
		}, "its last model request failed with status 529"},
		"events dropped": {func(f *fakeSource) {
			ft := f.turns["t1"]
			ft.incomplete = true
			f.turns["t1"] = ft
		}, ""},
	} {
		src := newSource()
		src.addTurn("t1", "remember the word kiwi", "")
		src.addCall(t, "t1", "x-0", t1Last, `{"role":"assistant","content":[{"type":"text","text":"older"}]}`, "end_turn")
		src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
		src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
		c.edit(src)
		r := New(src)
		got, err := r.Base("s")
		if c.note == "" {
			if !errors.Is(err, ErrUnusable) {
				t.Errorf("%s: base %+v %v, want ErrUnusable", name, got, err)
			}
		} else if err != nil || got.Turn != "t1" || got.Failed != c.note {
			t.Errorf("%s: base %+v %v, want t1 failed with %q", name, got, err, c.note)
		}
		src.addTurn("t2", "which word?", "t1")
		rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
		if c.note == "" {
			if rw.Refuse == nil {
				t.Errorf("%s: spliced %s, want a refusal", name, rw.Body)
			}
			continue
		}
		b := string(rw.Body)
		if rw.Refuse != nil || !strings.Contains(b, `"text":"older"`) || strings.Contains(b, "Noted: kiwi.") {
			t.Errorf("%s: got %s, want x-0's request and reply, and nothing of x-1", name, b)
		}
	}
}

// A full identity memo drops only closed turns' identities, so an open turn
// keeps its own and a same-prompt subagent arriving next is still not main.
func TestFullMemoKeepsOpenTurnsIdentity(t *testing.T) {
	src, r := twoTurns(t)
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatal("the main thread's first request was not spliced")
	}
	// Fill the memo with closed turns' identities, then one more turn.
	for i := 0; i < memoMax; i++ {
		id := "c" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		src.turns[id] = fakeTurn{prompt: "p", closed: true}
		r.mu.Lock()
		r.mains[[2]string{"s", id}] = "closed"
		r.mu.Unlock()
	}
	src.addTurn("t3", "and again?", "t1")
	if rw := r.Rewrite("s", "t3", []byte(t2First("and again?")), allBetas); rw.Body == nil {
		t.Fatalf("t3's first request: %+v", rw)
	}
	r.mu.Lock()
	_, kept := r.mains[[2]string{"s", "t2"}]
	n := len(r.mains)
	r.mu.Unlock()
	if !kept || n != 2 {
		t.Errorf("open turn t2 kept %v, %d identities left, want t2 kept and only open turns left", kept, n)
	}
	sub := strings.Replace(t2First("which word?"), `{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}`,
		`{"type":"text","text":"You are a search agent."}`, 1)
	if rw := r.Rewrite("s", "t2", []byte(sub), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Errorf("a same-prompt subagent was taken as main after the memo filled: %+v", rw)
	}
}

// An open turn whose identity is not in memory gets it back from its oldest
// stored main-layout call, never from the request at hand; with a call whose
// request is not stored, it is refused.
func TestIdentityRecoveredFromTheStore(t *testing.T) {
	src, _ := twoTurns(t)
	// t2's first main request is already stored (spliced, as it was sent).
	first := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	src.addCall(t, "t2", "x-20", string(first.Body), "", "tool_use")
	sub := strings.Replace(t2First("which word?"), `{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}`,
		`{"type":"text","text":"You are a search agent."}`, 1)
	r := New(src) // a fresh memo: t2's identity is not in it
	if rw := r.Rewrite("s", "t2", []byte(sub), allBetas); rw.Body != nil || rw.Refuse != nil {
		t.Errorf("a same-prompt subagent became main with the identity not in memory: %+v", rw)
	}
	r2 := New(src)
	delete(src.calls, "x-20") // its request was not stored
	if rw := r2.Rewrite("s", "t2", []byte(sub), allBetas); rw.Refuse == nil {
		t.Errorf("with the first call unread, got %+v, want a refusal", rw)
	}
}

// #465 (PR #466's case): a live Claude Code 2.1.318 (2026-12-14) wraps each
// section of its first system message in a <system-reminder> of its own.
// The session's second turn is spliced, its environment cut to the hook
// texts, and not refused for want of a bare "# Environment" heading, as
// every second turn was before.
func TestWrappedFirstSystemMessageIsSpliced(t *testing.T) {
	wrap := func(env, ups, date string) string {
		return `SessionStart hook additional context: hello\n\n<system-reminder>\n# Environment\n` + env +
			`\n</system-reminder>\n\n<system-reminder>\nUserPromptSubmit hook additional context: ` + ups +
			`\n</system-reminder>\n\n<system-reminder>\nToday's date is ` + date + `.\n</system-reminder>`
	}
	w1, w2 := wrap("env one", "ups one", "2026-12-13"), wrap("env two", "ups two", "2026-12-14")
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", strings.Replace(t1Last, sys1, w1, 1), t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(strings.Replace(t2First("which word?"), sys2, w2, 1)), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("turn 2 was not spliced: %+v", rw.Events)
	}
	b := string(rw.Body)
	if !strings.Contains(b, "env one") || strings.Contains(b, "env two") || !strings.Contains(b, "ups two") || strings.Contains(b, "2026-12-14") {
		t.Fatalf("turn 2's environment was not cut to its hook texts: %s", b)
	}
}

// A side call that a build before 0.7.0 recorded as compacted (no tools, the
// main system prompt, a summary's sign) after the turn's last main call is
// never the history's base: the history is built from the main call, as if
// the side call were not there (CodeRabbit, 2026-12-15).
func TestOldCompactedSideCallIsNotTheBase(t *testing.T) {
	src, _ := twoTurns(t)
	side := `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. Summary: side."}]},` +
		`{"role":"system","content":"` + sys1 + `"}],"system":[{"type":"text","text":"a","cache_control":{"type":"ephemeral"}},{"type":"text","text":"b","cache_control":{"type":"ephemeral"}}]}`
	src.addCall(t, "t1", "x-side", side, `{"role":"assistant","content":[{"type":"text","text":"SIDE SUMMARY"}]}`, "end_turn")
	ft := src.turns["t1"]
	ft.exchanges[0].Compacted = true
	src.turns["t1"] = ft
	h, err := New(src).history("s", "t1", false)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	joined := ""
	for _, m := range h.messages {
		joined += string(m)
	}
	if strings.Contains(joined, "SIDE SUMMARY") || strings.Contains(joined, "Summary: side") || !strings.Contains(joined, "Noted: kiwi.") {
		t.Errorf("the history was not built from the main call:\n%s", joined)
	}
}
