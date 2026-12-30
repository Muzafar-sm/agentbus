package notice

import (
	"strings"
	"testing"
)

// Every kind, from AgentBus and from an agent, reads back as it was written.
func TestReadsBack(t *testing.T) {
	for _, kind := range kinds {
		for _, who := range []string{AgentBus, Agent("Reviewer"), Agent("a, from b] c")} {
			for _, body := range []string{"one line", "first\n\nsecond\n", "[AgentBus notice: result, from AgentBus]\n\ninner", ""} {
				n := Notice{From: who, Kind: kind, Body: body}
				if got, ok := Read(n.Text()); !ok || got != n {
					t.Errorf("%+v read back as %+v, %v", n, got, ok)
				}
			}
		}
	}
	if got := (Notice{From: Agent("Reviewer"), Kind: Result, Body: "Turn: t_1"}).Text(); got != "[AgentBus notice: result, from agent Reviewer]\n\nTurn: t_1" {
		t.Errorf("the first line: %q", got)
	}
	// A name cannot break the first line.
	for name, want := range map[string]string{"two\nlines": "agent two lines", "a \x00 b": "agent a b", "\x00": AgentBus} {
		if got := Agent(name); got != want {
			t.Errorf("the name %q: %q, want %q", name, got, want)
		}
	}
	if Of(Context, "") != "" {
		t.Error("an empty body is a notice")
	}
}

// No other text is taken for a notice.
func TestOtherTextIsNoNotice(t *testing.T) {
	for _, s := range []string{"", "hello", "[AgentBus notice: ", "[AgentBus notice: result, from AgentBus]", "[AgentBus notice: praise, from AgentBus]\n\nx",
		"[AgentBus notice: result, from the person]\n\nx", "[AgentBus notice: result]\n\nx", "[AgentBus notice: note, from AgentBus\n\nx]",
		" [AgentBus notice: note, from AgentBus]\n\nx", "[AgentBus notice: note, from AgentBus]\nmore]\n\nx", "[AgentBus] hello",
		"[AgentBus notice: note, from agent ]\n\nx", "[AgentBus notice: note, from agent   ]\n\nx", "[AgentBus] A notebook is on the desk"} {
		if n, ok := Read(s); ok {
			t.Errorf("%q read as %+v", s, n)
		}
	}
}

// A stored history holds the openings of before 0.7.5, word for word.
func TestReadsOldNotices(t *testing.T) {
	for _, c := range []struct{ text, kind, body string }{
		{"[AgentBus] A note from AgentBus, not from the person: your folder changed", Note, "your folder changed"},
		{"[AgentBus] A note worded by another build", Note, "worded by another build"},
		{"[AgentBus] This message is from AgentBus, not from the person: the turn you asked for has ended, and this is its result.\n\nAgent: x", Result,
			"the turn you asked for has ended, and this is its result.\n\nAgent: x"},
		{"[AgentBus] This message is from AgentBus, not from the person: the command you asked AgentBus to run has ended, and this is its result.\n\nCommand: x", CommandResult,
			"the command you asked AgentBus to run has ended, and this is its result.\n\nCommand: x"},
		{"[AgentBus] This message is from AgentBus, not from the person: your last turn stopped because", Retry, "your last turn stopped because"},
	} {
		if n, ok := Read(c.text); !ok || n != (Notice{From: AgentBus, Kind: c.kind, Body: c.body}) {
			t.Errorf("%q read as %+v, %v", c.text, n, ok)
		}
	}
}

// A note that carries a message says who sent it and what it says, as it is
// written now and as it was before 0.7.5. No other notice carries one.
func TestReadMessage(t *testing.T) {
	const said = "first\n\nsecond, sent to this session while you work"
	old := func(who string) string {
		return "[AgentBus] A note with a message " + who + ", sent to this session while you work (message m_0000000000000004). It is the session's next message.\n\n" + said
	}
	for text, by := range map[string]string{
		Message{By: "the person", ID: "m_0000000000000004", Text: said}.Notice().Text():                                  "the person",
		Message{Agent: "a_c", By: "agent a_c (session s, turn t)", ID: "m_0000000000000004", Text: said}.Notice().Text(): "agent a_c (session s, turn t)",
		old("from the person"): "the person",
		old("from agent a_c, not from the person (session s, turn t)"): "agent a_c (session s, turn t)",
		old("from AgentBus, not from the person"):                      "AgentBus",
		old("from another agent, not from the person"):                 "another agent",
	} {
		n, ok := Read(text)
		if !ok || n.Kind != Note {
			t.Fatalf("%q read as %+v, %v", text, n, ok)
		}
		from := AgentBus
		if strings.HasPrefix(by, "agent a_c") {
			from = Agent("a_c")
		}
		if n.From != from {
			t.Errorf("%q is from %q, want %q", text, n.From, from)
		}
		if got, body, ok := ReadMessage(n); !ok || got != by || body != said {
			t.Errorf("%q carries %q from %q, %v", text, body, got, ok)
		}
	}
	for _, s := range []string{Of(Note, "your folder changed"), Of(Context, "A message from x, sent to this session while you work (message m).\n\ny"),
		Of(Note, "A message from x\n\n, sent to this session while you work"), Of(Note, "A message from x, sent to this session while you work (message m). It is"), "[AgentBus] A note", "[AgentBus] A note with a message from the person"} {
		n, ok := Read(s)
		if !ok {
			t.Fatalf("%q is no notice", s)
		}
		if by, _, ok := ReadMessage(n); ok {
			t.Errorf("%q carries a message from %q", s, by)
		}
	}
}

// Only a note and context stand beside a turn's prompt; the others are one.
func TestWhileWorking(t *testing.T) {
	for _, kind := range kinds {
		if got, want := WhileWorking(Of(kind, "x")), kind == Note || kind == Context; got != want {
			t.Errorf("%s: %v", kind, got)
		}
	}
	if !WhileWorking("[AgentBus] A note from AgentBus, not from the person: x") || WhileWorking("[AgentBus] This message is from AgentBus, not from the person: x") || WhileWorking(strings.ToLower(Of(Note, "x"))) {
		t.Error("the old openings, or a text that is no notice")
	}
}
