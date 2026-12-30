package replay

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/store"
)

// A request to another model than the history's, as after a switch of agent
// on Claude Code: the history keeps the conversation and loses what belongs
// to the model or process that made it. Thinking blocks go (their
// signatures are that model's), and so do a system message's tool_addition
// blocks and its output_config. A system message left with text only becomes
// a plain string; one left with nothing, and an assistant message of
// thinking only, go. One of thinking only right after a system message
// becomes a note, since a system message must come before an assistant one
// (sound).
func TestSpliceForAnotherModel(t *testing.T) {
	const (
		sysAnnounce = `{"role":"system","content":[{"type":"text","text":"` + sys1 + `"},{"type":"tool_addition","tool":{"name":"mcp_x"}}],"output_config":{"effort":"high"}}`
		toolsOnly   = `{"role":"system","content":[{"type":"tool_removal","name":"mcp_x"}]}`
		thinkOnly   = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"U0lH"}]}`
	)
	last := `{"model":"claude-x","messages":[` +
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		sysAnnounce + `,` + thinkOnly + `,` +
		`{"role":"user","content":[{"type":"text","text":"go on"}]},` + toolsOnly +
		`],` + top + `,"stream":true}`
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", last, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)

	other := strings.Replace(t2Loop, `"model":"claude-x"`, `"model":"deepseek/deepseek-v4.1-flash"`, 1)
	rw := r.Rewrite("s", "t2", []byte(other), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	loop := mustElements(t, field([]byte(t2Loop), "messages"))
	want := `[{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		`{"role":"system","content":"` + sys1 + `"},` +
		string(noteMessage(thinkingLeftOut)) + `,` +
		`{"role":"user","content":[{"type":"text","text":"go on"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]},` +
		`{"role":"user","content":"which word?"},` +
		`{"role":"system","content":"` + cut2 + `"},` +
		string(loop[2]) + `,` + string(loop[3]) + `]`
	if got := field2(t, rw.Body, "messages"); got != want {
		t.Errorf("messages\n got %s\nwant %s", got, want)
	}
	if rw.Replayed != 5 {
		t.Errorf("replayed %d, want 5", rw.Replayed)
	}

	// The same model keeps the history as it was.
	rw = r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	for _, s := range []string{`"signature":"U0lHLXR3bw=="`, `"tool_addition"`, `"output_config"`, `"tool_removal"`} {
		if !strings.Contains(string(rw.Body), s) {
			t.Errorf("same model: the request lacks %s", s)
		}
	}
}

// #372, seen on Claude Code 2.1.341 (2026-12-10): a turn's process announced
// claude.ai connector tools in a system message's tool_addition blocks, and
// the next turn's process, on the same model, announced none, so it sent no
// inline-tools beta. With the earlier blocks replayed, its first call was
// refused: "400 messages.1.content.1: tool_addition blocks require
// anthropic-beta: inline-tools-2026-09-15". The history loses the earlier
// process's tool_addition and tool_removal blocks and its output_config (#763)
// and keeps the rest; the
// thinking after the changed message goes, as after any change before it.
// Every request of the turn sends the same history.
func TestSpliceDropsAnEarlierProcesssToolChanges(t *testing.T) {
	const (
		sysAnnounce = `{"role":"system","content":[{"type":"text","text":"` + sys1 + `"},{"type":"tool_addition","tool":{"name":"mcp_x"}}],"output_config":{"effort":"high"}}`
		toolsOnly   = `{"role":"system","content":[{"type":"tool_removal","name":"mcp_x"}]}`
		going       = `{"role":"assistant","content":[{"type":"text","text":"Going."}]}`
	)
	last := `{"model":"claude-x","messages":[` +
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		sysAnnounce + `,` + going + `,` +
		`{"role":"user","content":[{"type":"text","text":"go on"}]},` + toolsOnly +
		`],` + top + `,"stream":true}`
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", last, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)

	rw := r.Rewrite("s", "t2", []byte(t2Loop), noBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := mustElements(t, field(rw.Body, "messages"))
	want := []string{
		`{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]}`,
		// Without its output_config: "400 messages.60.output_config: Extra
		// inputs are not permitted" (Claude Code 2.1.358, 2026-12-25).
		`{"role":"system","content":"` + sys1 + `"}`,
		going,
		`{"role":"user","content":[{"type":"text","text":"go on"}]}`,
		`{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]}`,
	}
	if len(msgs) < len(want) {
		t.Fatalf("messages %s", field2(t, rw.Body, "messages"))
	}
	for i, w := range want {
		if got := string(msgs[i]); got != w {
			t.Errorf("message %d\n got %s\nwant %s", i, got, w)
		}
	}
	for _, s := range []string{`"tool_addition"`, `"tool_removal"`} {
		if strings.Contains(string(rw.Body), s) {
			t.Errorf("the request still holds %s", s)
		}
	}
	if rw.Replayed != 5 {
		t.Errorf("replayed %d, want 5", rw.Replayed)
	}

	// A later request of the turn, after the process announced its
	// connectors and so with the beta, sends the same history.
	loop := mustElements(t, field([]byte(t2Loop), "messages"))
	later := strings.Replace(t2Loop, string(loop[3]),
		string(loop[3])+`,{"role":"system","content":[{"type":"tool_addition","tool":{"name":"mcp_y"}}]}`, 1)
	again := r.Rewrite("s", "t2", []byte(later), allBetas)
	if again.Refuse != nil || again.Body == nil {
		t.Fatalf("later request refused or unchanged: %+v", again.Events)
	}
	msgs2 := mustElements(t, field(again.Body, "messages"))
	for i := range want {
		if string(msgs2[i]) != string(msgs[i]) {
			t.Errorf("later request's message %d\n got %s\nwant %s", i, msgs2[i], msgs[i])
		}
	}
}

// codex: a request to another model drops the history's reasoning items,
// whose encrypted content only the model that made them can read.
func TestCodexSpliceForAnotherModel(t *testing.T) {
	_, r := codexTwoTurns(t)
	fresh := strings.Replace(codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...),
		`"model":"gpt-x"`, `"model":"gpt-y"`, 1)
	rw := r.Rewrite("s", "t2", []byte(fresh), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	want := append(append(context("a", "read-only"), prompt("a", p1), answer1), prompt("b", p2))
	eqItems(t, "input", inputOf(t, rw.Body), want)
	if rw.Replayed != 6 {
		t.Errorf("replayed %d, want 6", rw.Replayed)
	}
}

// A turn on another harness got the earlier turns as text, then failed
// before any model call. The next turn's history is that turn's prompt and
// the note, never the turn before it, which is the other harness's.
func TestNotReachedTranscriptTurnStandsAlone(t *testing.T) {
	src, _ := twoTurns(t)
	const withContext = "[earlier turns as text]\n\nwhich word?"
	src.turns["t2"] = fakeTurn{prompt: withContext, transcript: true}
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addTurn("t3", "again?", "t2")
	r := New(src)
	rw := r.Rewrite("s", "t3", []byte(t2First("again?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := field2(t, rw.Body, "messages")
	if strings.Contains(msgs, "kiwi") || !strings.Contains(msgs, jsonQuote(withContext)) || !strings.Contains(msgs, "not acted on") {
		t.Errorf("messages %s", msgs)
	}
}

// A turn that failed before any model call carries the history before it,
// and that history's model: a later request to another model still lays it
// out for that model.
func TestNotReachedKeepsTheHistoryModel(t *testing.T) {
	src, _ := twoTurns(t)
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addTurn("t3", "again?", "t2")
	r := New(src)
	other := strings.Replace(t2First("again?"), `"model":"claude-x"`, `"model":"deepseek/deepseek-v4.1-flash"`, 1)
	rw := r.Rewrite("s", "t3", []byte(other), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	if b := string(rw.Body); strings.Contains(b, `"signature"`) || !strings.Contains(b, "kiwi") {
		t.Errorf("body %s", b)
	}
}
