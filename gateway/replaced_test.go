package gateway

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
)

// A harness's replacements (harness.Info.Replacements) are refused at the
// gateway, on any turn with them: a whole tool by its
// name, a tool in a mode when its input holds the mode's value. The refusal
// names the replacement, and is recorded with it as its rule. The gateway reads
// the entries as data; these tests take Claude Code's from the registry.

func claudeReplacements(t *testing.T) []harness.Replacement {
	t.Helper()
	h, ok := harness.Get("claude")
	if !ok {
		t.Fatal("no claude harness")
	}
	return h.Info().Replacements
}

// replacedWith runs the guard over a reply on a turn with the replacements rs.
func replacedWith(t *testing.T, reply string, rs []harness.Replacement, a adapter.Adapter) (string, []event.Event) {
	t.Helper()
	mem := &event.Memory{}
	if a == nil {
		a = anthropic.Adapter{}
	}
	g := New(&url.URL{}, a, mem)
	b := g.guardReply(&exchange{id: "x1", session: "s1", turn: "t_1", replaced: rs}, io.NopCloser(strings.NewReader(reply)), func(error) {})
	raw, _ := io.ReadAll(b)
	b.Close()
	g.Close()
	return string(raw), mem.Events()
}

func toolReply(streamed bool, calls ...[2]string) string {
	if !streamed {
		var blocks []string
		for i, c := range calls {
			blocks = append(blocks, `{"type":"tool_use","id":"toolu_`+string(rune('a'+i))+`","name":`+jsonString(c[0])+`,"input":`+c[1]+`}`)
		}
		return `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[` + strings.Join(blocks, ",") +
			`],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":1}}`
	}
	frames := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}`,
	}
	for i, c := range calls {
		idx := string(rune('0' + i))
		frames = append(frames,
			`{"type":"content_block_start","index":`+idx+`,"content_block":{"type":"tool_use","id":"toolu_`+string(rune('a'+i))+`","name":`+jsonString(c[0])+`,"input":{}}}`,
			`{"type":"content_block_delta","index":`+idx+`,"delta":{"type":"input_json_delta","partial_json":`+jsonString(c[1])+`}}`,
			`{"type":"content_block_stop","index":`+idx+`}`)
	}
	frames = append(frames,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":9}}`,
		`{"type":"message_stop"}`)
	return sse(frames...)
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func count(events []event.Event, kind event.Kind) int {
	n := 0
	for _, e := range events {
		if e.Kind == kind {
			n++
		}
	}
	return n
}

// A shell call passes the gateway as the model wrote it, byte for byte,
// whatever it runs, on a turn with replacements and on one without: no rule
// reads a command.
func TestShellCallPassesUnchanged(t *testing.T) {
	for _, streamed := range []bool{true, false} {
		for _, cmd := range []string{"git push --force", "rm -rf build", "$DIR/tool", `sh -c "`, "sudo env X=1 make"} {
			in, _ := json.Marshal(map[string]string{"command": cmd})
			reply := toolReply(streamed, [2]string{"Bash", string(in)}, [2]string{"mcp__x__send", `{"to":"a"}`})
			for _, rs := range [][]harness.Replacement{claudeReplacements(t), nil} {
				got, events := replacedWith(t, reply, rs, nil)
				if got != reply || len(events) != 0 {
					t.Errorf("streamed=%v %q: %d events, reply\n%s", streamed, cmd, len(events), got)
				}
			}
		}
	}
}

func TestReplacedModeIsRefused(t *testing.T) {
	rs := claudeReplacements(t)
	for _, tc := range []struct {
		name, tool, input string
		refused           bool
		rule              string
		says              string // what the refusal names as replaced
	}{
		{"bash in the background", "Bash", `{"command":"sleep 600","run_in_background":true}`, true, "Bash run_in_background=true -> run_command", "Bash with run_in_background=true is replaced by run_command"},
		{"bash in the foreground", "Bash", `{"command":"sleep 600","run_in_background":false}`, false, "", ""},
		{"bash with no mode", "Bash", `{"command":"sleep 600"}`, false, "", ""},
		{"bash with the mode as text", "Bash", `{"command":"sleep 600","run_in_background":"true"}`, false, "", ""},
		{"monitor", "Monitor", `{"command":"tail -f log"}`, true, "Monitor -> run_command", "Monitor is replaced by run_command"},
		{"background output", "TaskOutput", `{"task_id":"b1"}`, true, "TaskOutput -> run_command", "TaskOutput is replaced by run_command"},
		{"background stop", "TaskStop", `{"task_id":"b1"}`, true, "TaskStop -> run_command", "TaskStop is replaced by run_command"},
		{"read", "Read", `{"file_path":"/x","run_in_background":true}`, false, "", ""},
	} {
		for _, streamed := range []bool{true, false} {
			t.Run(tc.name, func(t *testing.T) {
				got, events := replacedWith(t, toolReply(streamed, [2]string{tc.tool, tc.input}), rs, nil)
				renamed := strings.Contains(got, RefusedPrefix+tc.tool)
				var ref []event.Event
				for _, e := range events {
					if e.Kind == event.ToolRefused {
						ref = append(ref, e)
					}
				}
				if !tc.refused {
					if renamed || len(ref) != 0 {
						t.Fatalf("streamed=%v: want the call left alone: renamed=%v refused=%d\n%s", streamed, renamed, len(ref), got)
					}
					return
				}
				if !renamed || len(ref) != 1 {
					t.Fatalf("streamed=%v: want the call refused: renamed=%v refused=%d\n%s", streamed, renamed, len(ref), got)
				}
				e := ref[0]
				if e.Rule != tc.rule || e.ToolName != tc.tool || !strings.Contains(e.Text, "run_command") ||
					!strings.Contains(e.Text, "end your turn and the result comes back") || string(e.ToolInput) == "" ||
					!strings.Contains(e.Text, "gateway: "+tc.says+" here.") {
					t.Errorf("streamed=%v: tool.refused = rule %q tool %q input %s text %q", streamed, e.Rule, e.ToolName, e.ToolInput, e.Text)
				}
			})
		}
	}
}

// A call replaced in one mode is refused, and the reply's other calls pass.
func TestReplacedRefusesOnlyItsCall(t *testing.T) {
	got, events := replacedWith(t, toolReply(true,
		[2]string{"Bash", `{"command":"ls"}`},
		[2]string{"Bash", `{"command":"npm run dev","run_in_background":true}`},
	), claudeReplacements(t), nil)
	if n := strings.Count(got, RefusedPrefix); n != 1 || count(events, event.ToolRefused) != 1 {
		t.Errorf("want one refusal, of the background call: %d renames, %d refused\n%s", n, count(events, event.ToolRefused), got)
	}
}

// The gateway applies any API format's replacements alike: an OpenAI function
// call whose arguments hold the mode is refused, by the same data.
func TestReplacedReadsFunctionArguments(t *testing.T) {
	rs := []harness.Replacement{{Tool: "exec_command", Field: "detach", Value: "true", By: "run_command", Why: "Long commands go to run_command."}}
	reply := func(args string) string {
		return sse(
			`{"type":"response.output_item.added","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"exec_command","arguments":""}}`,
			`{"type":"response.output_item.done","item":{"id":"fc_1","type":"function_call","call_id":"call_1","name":"exec_command","arguments":`+jsonString(args)+`}}`,
			`{"type":"response.completed","response":{"id":"r1","output":[{"id":"fc_1","type":"function_call","call_id":"call_1","name":"exec_command","arguments":`+jsonString(args)+`}]}}`)
	}
	got, events := replacedWith(t, reply(`{"cmd":"sleep 9","detach":true}`), rs, openai.Adapter{})
	if !strings.Contains(got, RefusedPrefix+"exec_command") || count(events, event.ToolRefused) != 1 {
		t.Errorf("want the detached call refused:\n%s", got)
	}
	got, events = replacedWith(t, reply(`{"cmd":"sleep 9"}`), rs, openai.Adapter{})
	if strings.Contains(got, RefusedPrefix) || count(events, event.ToolRefused) != 0 {
		t.Errorf("want the plain call left alone:\n%s", got)
	}
}

// replacedGuard is a Guard with the replacements rs on turn s1/t_1.
type replacedGuard struct{ rs []harness.Replacement }

func (g replacedGuard) Replaced(s, turn string) []harness.Replacement {
	if s == "s1" && turn == "t_1" {
		return g.rs
	}
	return nil
}

// Through the gateway: the background call is
// refused in the reply and recorded, and the next request carries the refusal,
// naming run_command, in place of the agent's own error. Another turn of the
// same gateway, with no replacements, gets the call as the model wrote it.
func TestReplacedThroughTheGateway(t *testing.T) {
	reply := toolReply(true, [2]string{"Bash", `{"command":"npm run dev","run_in_background":true}`})
	var mu sync.Mutex
	var sent []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, reply)
	}))
	t.Cleanup(upstream.Close)
	u, _ := url.Parse(upstream.URL)
	mem := &event.Memory{}
	g := New(u, anthropic.Adapter{}, mem)
	g.SetGuard(replacedGuard{rs: claudeReplacements(t)})
	srv := httptest.NewServer(g)
	t.Cleanup(func() { srv.Close(); g.Close() })

	if got := post(t, srv.URL+"/s/s1/t/t_2/v1/messages", runBody); strings.Contains(got, RefusedPrefix) {
		t.Fatalf("a turn without replacements got a refusal:\n%s", got)
	}
	got := post(t, srv.URL+"/s/s1/t/t_1/v1/messages", runBody)
	if !strings.Contains(got, RefusedPrefix+"Bash") {
		t.Fatalf("the background call passed:\n%s", got)
	}
	e := refusedEvents(t, mem, 1)[0]
	if e.Turn != "t_1" || e.Rule != "Bash run_in_background=true -> run_command" || !strings.Contains(e.Text, "run_command") {
		t.Errorf("tool.refused = turn %q rule %q text %q", e.Turn, e.Rule, e.Text)
	}
	next := `{"model":"m","stream":true,"tools":[{"name":"Bash"}],"messages":[{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_a","name":"AgentBusRefused_Bash","input":{"command":"npm run dev","run_in_background":true}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_a","content":"<tool_use_error>Error: No such tool available: AgentBusRefused_Bash</tool_use_error>","is_error":true}]}]}`
	post(t, srv.URL+"/s/s1/t/t_1/v1/messages", next)
	mu.Lock()
	last := sent[len(sent)-1]
	mu.Unlock()
	if strings.Contains(last, RefusedPrefix) || strings.Contains(last, "No such tool") ||
		!strings.Contains(last, `"name":"Bash"`) || !strings.Contains(last, "end your turn and the result comes back") {
		t.Errorf("history not fixed: %s", last)
	}
}

// A mode's value is compared as a JSON value: a number by its value however
// it is written, an object or array member by member, and a string is never a
// number or a boolean.
func TestReplacedComparesJSONValues(t *testing.T) {
	for _, tc := range []struct {
		value, input string
		match        bool
	}{
		{"3", `{"f":3}`, true},
		{"3", `{"f":3.0}`, true},
		{"3.0", `{"f":3}`, true},
		{"3", `{"f":3e0}`, true},
		{"300", `{"f":3e2}`, true},
		{"3", `{"f":3.5}`, false},
		{"3", `{"f":"3"}`, false},
		{"true", `{"f":true}`, true},
		{"true", `{"f":"true"}`, false},
		{"true", `{"f":1}`, false},
		{`"x"`, `{"f":"x"}`, true},
		{`{"a":[1,2]}`, `{"f":{"a":[1.0,2]}}`, true},
		{`{"a":[1,2]}`, `{"f":{"a":[2,1]}}`, false},
		{`[1]`, `{"f":[1,1]}`, false},
		{"null", `{"f":null}`, true},
		{"null", `{"g":null}`, false},
		{"not json", `{"f":"not json"}`, false},
	} {
		rs := []harness.Replacement{{Tool: "T", Field: "f", Value: tc.value, By: "run_command", Why: "w"}}
		_, _, got := replacedCall(rs, "T", []json.RawMessage{json.RawMessage(tc.input)})
		if got != tc.match {
			t.Errorf("value %s, input %s: match %v, want %v", tc.value, tc.input, got, tc.match)
		}
	}
}
