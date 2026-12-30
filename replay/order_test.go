package replay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/notice"
)

// soundCase is one conversation and whether the vendor's order rules allow
// it.
type soundCase struct {
	name string
	msgs string // the messages, a JSON array's elements
	ok   bool
}

func checkSound(t *testing.T, f format, cases []soundCase) {
	t.Helper()
	for _, c := range cases {
		msgs, ok := body.Elements(json.RawMessage("[" + c.msgs + "]"))
		if !ok {
			t.Fatalf("%s: not JSON", c.name)
		}
		if err := f.sound(msgs); (err == nil) != c.ok {
			t.Errorf("%s: sound said %v, want ok %v", c.name, err, c.ok)
		}
	}
}

const (
	cUser         = `{"role":"user","content":"hi"}`
	cSys          = `{"role":"system","content":"# Environment update"}`
	cEmpty        = `{"role":"system","content":[],"output_config":{"effort":"high"}}`
	cAsst         = `{"role":"assistant","content":[{"type":"text","text":"ok"}]}`
	cCall         = `{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}]}`
	cResult       = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"out"}]}`
	cServer       = `{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}}]}`
	cServerResult = `{"role":"assistant","content":[{"type":"server_tool_use","id":"srvtoolu_1","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_1","content":[]}]}`
	cAsstString   = `{"role":"assistant","content":"I checked."}`
	cNote         = `{"role":"user","content":[{"type":"text","text":"[AgentBus notice: note, from AgentBus]\n\nx"}]}`
	cOther        = `{"role":"user","content":[{"type":"text","text":"another"}]}`
	cResult2      = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"out"}]}`
)

// Anthropic's rules for a role-system message, and the pairing AgentBus could
// break. The refused shape of 2026-12-14 is "trailing system, then a note".
func TestClaudeSound(t *testing.T) {
	checkSound(t, claude{}, []soundCase{
		{"system ends the array", cUser + "," + cSys, true},
		{"system before an assistant", cUser + "," + cSys + "," + cAsst, true},
		{"a run of system messages", cUser + "," + cSys + "," + cSys + "," + cAsst, true},
		{"system then a note (the 94 refused calls)", cUser + "," + cCall + "," + cResult + "," + cSys + "," + cNote, false},
		{"note before the system message", cUser + "," + cCall + "," + cResult + "," + cNote + "," + cSys, true},
		{"system first", cSys + "," + cUser, false},
		{"system after an assistant", cUser + "," + cAsst + "," + cSys, false},
		{"system after a server tool", cUser + "," + cServer + "," + cSys, true},
		{"system after a server tool's result", cUser + "," + cServerResult + "," + cSys, true},
		{"system after an assistant's plain string", cUser + "," + cAsstString + "," + cSys, false},
		{"a plain string assistant answered by a user", cUser + "," + cAsstString + "," + cUser, true},
		{"directive-only system anywhere", cEmpty + "," + cUser + "," + cEmpty + "," + cAsst, true},
		{"two assistants in a row (a pause_turn continuation)", cUser + "," + cAsst + "," + cAsst, true},
		{"a tool call answered", cUser + "," + cCall + "," + cResult + "," + cAsst, true},
		{"a tool call followed by a note", cUser + "," + cCall + "," + cNote, false},
		{"a tool call answered by another id", cUser + "," + cCall + "," + cResult2, false},
		{"a tool call last", cUser + "," + cCall, true},
	})
}

const (
	xUser   = `{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}`
	xCall   = `{"type":"function_call","call_id":"c1","name":"exec","arguments":"{}"}`
	xOut    = `{"type":"function_call_output","call_id":"c1","output":"a.go"}`
	xCustom = `{"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"x"}`
	xCOut   = `{"type":"custom_tool_call_output","call_id":"c2","output":"done"}`
	xAsst   = `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`
)

// The Responses API keeps no order of roles; every call needs its output,
// after it.
func TestCodexSound(t *testing.T) {
	checkSound(t, codex{}, []soundCase{
		{"a note after the outputs", xUser + "," + xCall + "," + xOut + "," + xUser, true},
		{"a note between a call and its output", xUser + "," + xCall + "," + xUser + "," + xOut, true},
		{"a call with no output", xUser + "," + xCall + "," + xUser, false},
		{"an output before its call", xUser + "," + xOut + "," + xCall, false},
		{"an output with no call", xUser + "," + xOut, false},
		{"a custom tool answered", xUser + "," + xCustom + "," + xCOut + "," + xAsst, true},
		{"an assistant last", xUser + "," + xAsst, true},
	})
}

const (
	kSys  = `{"role":"system","content":"You are opencode."}`
	kUser = `{"role":"user","content":"hi"}`
	kCall = `{"role":"assistant","content":null,"tool_calls":[{"id":"k1","type":"function","function":{"name":"bash","arguments":"{}"}},{"id":"k2","type":"function","function":{"name":"bash","arguments":"{}"}}]}`
	kT1   = `{"role":"tool","tool_call_id":"k1","content":"a"}`
	kT2   = `{"role":"tool","tool_call_id":"k2","content":"b"}`
	kAsst = `{"role":"assistant","content":"ok"}`
)

// Chat Completions: an assistant's tool calls are answered by tool messages
// right after it.
func TestChatCompletionsSound(t *testing.T) {
	checkSound(t, chatCompletions{}, []soundCase{
		{"a note after the tool messages", kSys + "," + kUser + "," + kCall + "," + kT1 + "," + kT2 + "," + kUser, true},
		{"a note between the tool messages", kSys + "," + kUser + "," + kCall + "," + kT1 + "," + kUser + "," + kT2, false},
		{"a note right after the tool calls", kSys + "," + kUser + "," + kCall + "," + kUser, false},
		{"a tool message with no call", kSys + "," + kUser + "," + kT1, false},
		{"tool calls last", kSys + "," + kUser + "," + kCall, true},
		{"two users in a row", kSys + "," + kUser + "," + kUser + "," + kAsst, true},
	})
}

// place puts a message AgentBus adds where each format's rules allow it:
// before Claude Code's trailing system messages, at the end for the others.
func TestPlace(t *testing.T) {
	split := func(s string) []json.RawMessage {
		els, _ := body.Elements(json.RawMessage("[" + s + "]"))
		return els
	}
	for _, c := range []struct {
		f    format
		msgs string
		want int
	}{
		{claude{}, cUser + "," + cCall + "," + cResult + "," + cSys, 3},
		{claude{}, cUser + "," + cSys + "," + cSys, 1},
		{claude{}, cUser + "," + cCall + "," + cResult, 3},
		{codex{}, xUser + "," + xCall + "," + xOut, 3},
		{chatCompletions{}, kSys + "," + kUser + "," + kCall + "," + kT1 + "," + kT2, 5},
	} {
		if got := c.f.place(split(c.msgs)); got != c.want {
			t.Errorf("%T %s: place %d, want %d", c.f, c.msgs, got, c.want)
		}
	}
}

// mend reads a stored note after system messages in front of them, and
// leaves every other order as it is.
func TestClaudeMend(t *testing.T) {
	for _, text := range []string{notice.Of(notice.Note, "x"), notice.Of(notice.Context, "x"), "[AgentBus] A note from AgentBus, not from the person: x"} {
		note := `{"role":"user","content":[{"type":"text","text":` + jsonQuote(text) + `}]}`
		msgs, _ := body.Elements(json.RawMessage("[" + strings.Join([]string{cUser, cCall, cResult, cSys, cSys, note, note}, ",") + "]"))
		if got, want := (claude{}).mend(msgs), []int{0, 1, 2, 5, 6, 3, 4}; !equalInts(got, want) {
			t.Errorf("mend %v, want %v, with %q", got, want, text)
		}
	}
	plain, _ := body.Elements(json.RawMessage("[" + strings.Join([]string{cUser, cSys, cAsst, cOther}, ",") + "]"))
	if got := (claude{}).mend(plain); !equalInts(got, []int{0, 1, 2, 3}) {
		t.Errorf("mend changed a sound order: %v", got)
	}
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
