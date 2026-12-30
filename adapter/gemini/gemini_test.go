package gemini

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/event"
)

// The shapes below are agy 1.5.5's, through Code Assist, measured 2026-11-11
// (ids, signatures and long text shortened).
const startReq = `{"model":"gemini-3.8-flash-medium","project":"p","requestId":"agent/x/1","request":{"contents":[` +
	`{"role":"user","parts":[{"text":"<USER_REQUEST>\nRun cat notes.txt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-11T04:57:50Z.\n</ADDITIONAL_METADATA>"}]}],` +
	`"systemInstruction":{"role":"user","parts":[{"text":"<identity>..."}]},` +
	`"tools":[{"functionDeclarations":[{"name":"read_file"}]},{"functionDeclarations":[{"name":"run_command"}]}],` +
	`"generationConfig":{"maxOutputTokens":65536}},"userAgent":"antigravity","requestType":"agent"}`

const resultReq = `{"model":"gemini-3.8-flash-medium","request":{"contents":[` +
	`{"role":"user","parts":[{"text":"<USER_REQUEST>\nRun cat notes.txt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-11-11T04:57:50Z.\n</ADDITIONAL_METADATA>"}]},` +
	`{"role":"model","parts":[{"functionCall":{"id":"call_18","name":"run_command","args":{"CommandLine":"cat notes.txt"}},"thoughtSignature":"SIGB"}]},` +
	`{"role":"model","parts":[{"functionResponse":{"id":"call_18","name":"run_command","response":{"output":"The code is 7731.\r\n"}}}]}],` +
	`"tools":[{"functionDeclarations":[{"name":"run_command"}]}]}}`

const callReply = "data: {\"response\": {\"candidates\": [{\"content\": {\"role\": \"model\",\"parts\": [{\"thoughtSignature\": \"SIG\",\"functionCall\": {\"name\": \"run_command\",\"args\": {\"CommandLine\": \"cat notes.txt\"},\"id\": \"call_18\"}}]}}],\"usageMetadata\": {\"promptTokenCount\": 10471,\"candidatesTokenCount\": 38,\"totalTokenCount\": 10552,\"thoughtsTokenCount\": 43},\"modelVersion\": \"gemini-3.8-flash-n\"},\"traceId\": \"t\"}\r\n\r\n" +
	"data: {\"response\": {\"candidates\": [{\"content\": {\"role\": \"model\",\"parts\": [{\"text\": \"\"}]},\"finishReason\": \"STOP\"}],\"usageMetadata\": {\"promptTokenCount\": 10471,\"candidatesTokenCount\": 38,\"totalTokenCount\": 10552,\"thoughtsTokenCount\": 43},\"modelVersion\": \"gemini-3.8-flash-n\"},\"traceId\": \"t\"}\r\n\r\n"

const textReply = "data: {\"response\": {\"candidates\": [{\"content\": {\"role\": \"model\",\"parts\": [{\"text\": \"po\"}]}}],\"modelVersion\": \"gemini-3.8-flash-n\"}}\r\n\r\n" +
	"data: {\"response\": {\"candidates\": [{\"content\": {\"role\": \"model\",\"parts\": [{\"text\": \"thinking\",\"thought\": true},{\"text\": \"ng\"}]},\"finishReason\": \"STOP\"}],\"usageMetadata\": {\"promptTokenCount\": 100,\"candidatesTokenCount\": 1,\"thoughtsTokenCount\": 19,\"cachedContentTokenCount\": 60},\"modelVersion\": \"gemini-3.8-flash-n\"}}\r\n\r\n"

func kinds(evs []event.Event) []event.Kind {
	var out []event.Kind
	for _, e := range evs {
		out = append(out, e.Kind)
	}
	return out
}

func TestWatches(t *testing.T) {
	a := Adapter{}
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/v1internal:streamGenerateContent", true},
		{"POST", "/v1internal:generateContent", true},
		{"POST", "/v1beta/models/gemini-3.8-flash:streamGenerateContent", true},
		{"POST", "/v1internal:loadCodeAssist", false},
		{"GET", "/v1internal:streamGenerateContent", false},
	} {
		if got := adapter.Watches(a, c.method, c.path); got != c.want {
			t.Errorf("Watches(%s %s) = %v", c.method, c.path, got)
		}
	}
}

func TestRequestStartsTurn(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(startReq))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != event.TurnStarted || evs[1].Kind != event.ModelRequested {
		t.Fatalf("events %v", kinds(evs))
	}
	if evs[0].Text != "Run cat notes.txt" {
		t.Errorf("person's words %q", evs[0].Text)
	}
	if evs[1].Model != "gemini-3.8-flash-medium" || strings.Join(evs[1].ToolsOffered, ",") != "read_file,run_command" {
		t.Errorf("model.requested %+v", evs[1])
	}
}

// A tool's result comes back in a content of role "model".
func TestRequestToolResult(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(resultReq))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != event.ToolCompleted || evs[1].Kind != event.ModelRequested {
		t.Fatalf("events %v", kinds(evs))
	}
	if evs[0].ToolID != "call_18" || evs[0].ToolOutput != "The code is 7731.\r\n" {
		t.Errorf("tool.completed %+v", evs[0])
	}
}

// A command agy moved to the background, agy 1.5.29 through Code Assist,
// measured 2026-12-11 (ids, paths and long text shortened): run_command's
// result is a placeholder, and the real one comes later in a system message.
const bgHead = `{"model":"gemini-4-hydrogen-high","request":{"contents":[` +
	`{"role":"user","parts":[{"text":"<USER_REQUEST>\nRun sleep 12; echo slow-done; exit 3\n</USER_REQUEST>"}]},` +
	`{"role":"model","parts":[{"functionCall":{"id":"call_74","name":"run_command","args":{"CommandLine":"sleep 12; echo slow-done; exit 3","WaitMsBeforeAsync":1000}},"thoughtSignature":"SIG"}]},` +
	`{"role":"model","parts":[{"functionResponse":{"id":"call_74","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-8\nTask logs are available at: file:///b/f32e/tasks/task-8.log\nYOU MUST TAKE ONE OF THE FOLLOWING TWO ACTIONS: ... DO NOTHING ELSE."}}}]}`

const bgTail = `],"tools":[{"functionDeclarations":[{"name":"run_command"}]}]}}`

const bgPlaceholderReq = bgHead + bgTail

const bgResult = "Duration: 14s\nCommand exited with code 3.\n\nCommand output:\nslow-done\r\n\nLog: file:///b/f32e/tasks/task-8.log"

// bgReport is agy's system message that task, sent by sender, finished
// with result.
func bgReport(sender, task, result string) string {
	return "The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important information to pay attention to.\n\n<SYSTEM_MESSAGE>\n" +
		"[Message] timestamp=2026-12-11T18:49:50Z sender=" + sender + " priority=MESSAGE_PRIORITY_HIGH content=Task id \"" + task + "\" finished with result:\n" +
		result + "\n</SYSTEM_MESSAGE>"
}

// bgThen is the background command's conversation, then a content of role
// user holding text.
func bgThen(text string) string {
	m, _ := json.Marshal(text)
	return bgHead + `,{"role":"model","parts":[{"text":"Started the command in the background. Waiting for it to finish."}]}` +
		`,{"role":"user","parts":[{"text":` + string(m) + `}]}` + bgTail
}

func bgFinishedReq(task string) string { return bgThen(bgReport(task, task, bgResult)) }

// The placeholder is no result: the command still runs, so nothing completes.
func TestRequestBackgroundPlaceholder(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(bgPlaceholderReq))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Kind != event.ModelRequested {
		t.Fatalf("events %v, want only model.requested", kinds(evs))
	}
}

// The task's end is the command's result, paired with its call by task id.
func TestRequestBackgroundFinished(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(bgFinishedReq("f32e/task-8")))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != event.ToolCompleted || evs[1].Kind != event.ModelRequested {
		t.Fatalf("events %v", kinds(evs))
	}
	if evs[0].ToolID != "call_74" || evs[0].ToolOutput != bgResult {
		t.Errorf("tool.completed %q %q, want call_74 with the task's result", evs[0].ToolID, evs[0].ToolOutput)
	}
}

// A system message about a task no call in the request started is no result.
func TestRequestBackgroundUnknownTask(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(bgFinishedReq("other/task-1")))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == event.ToolCompleted {
			t.Fatalf("tool.completed %+v for a task no call started", e)
		}
	}
}

// Only agy's own report ends a task. The person's words, even quoting or
// pasting one, start a turn; a report another sender sent, or one outside a
// system message, is no result.
func TestRequestBackgroundNotAReport(t *testing.T) {
	for _, c := range []struct {
		name, text string
		starts     bool
	}{
		{"the person quotes a report", "<USER_REQUEST>\nExplain: content=Task id \"f32e/task-8\" finished with result:\nexample\n</USER_REQUEST>", true},
		{"the person pastes a whole report", "<USER_REQUEST>\n" + bgReport("f32e/task-8", "f32e/task-8", bgResult) + "\n</USER_REQUEST>", true},
		{"another sender", bgReport("f32e/task-9", "f32e/task-8", bgResult), false},
		{"outside a system message", "[Message] timestamp=t sender=f32e/task-8 priority=p content=Task id \"f32e/task-8\" finished with result:\nexample", false},
	} {
		evs, err := Adapter{}.RequestEvents([]byte(bgThen(c.text)))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			if e.Kind == event.ToolCompleted {
				t.Errorf("%s: tool.completed %q", c.name, e.ToolOutput)
			}
		}
		if c.starts && (len(evs) == 0 || evs[0].Kind != event.TurnStarted) {
			t.Errorf("%s: events %v, want turn.started first", c.name, kinds(evs))
		}
	}
}

// Only agy's placeholder of a run_command with an id of its own is deferred:
// another tool's result, a call without an id, or a result that only starts
// like a placeholder is a result, whatever its text.
func TestRequestBackgroundOnlyRunCommand(t *testing.T) {
	const req = `{"request":{"contents":[` +
		`{"role":"user","parts":[{"text":"<USER_REQUEST>\nRead notes.txt\n</USER_REQUEST>"}]},` +
		`{"role":"model","parts":[` +
		`{"functionResponse":{"id":"call_9","name":"read_file","response":{"output":"Tool is running as a background task with task id: x/task-1\nTask logs are available at: file:///l\n"}}},` +
		`{"functionResponse":{"name":"run_command","response":{"output":"Tool is running as a background task with task id: x/task-2\nTask logs are available at: file:///l\n"}}},` +
		`{"functionResponse":{"id":"call_10","name":"run_command","response":{"output":"Tool is running as a background task with task id: x/task-3\nno log line\n"}}}]}]}}`
	evs, err := Adapter{}.RequestEvents([]byte(req))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 4 || evs[0].ToolID != "call_9" || evs[1].ToolID != "run_command" || evs[2].ToolID != "call_10" {
		t.Fatalf("events %v, want all three results", kinds(evs))
	}
}

// A command's output is its own: one that holds the person's tag, a closing
// tag or a message line is kept whole, and the report still counts.
func TestRequestBackgroundOutputLikeAReport(t *testing.T) {
	const head = "Duration: 6s\nCommand exited with code 0.\n\nCommand output:\n"
	const logs = "\n\nLog: file:///b/f32e/tasks/task-8.log"
	for _, tc := range []struct{ name, printed string }{
		{"tags and a message line", "gemini.go: <USER_REQUEST>\n</SYSTEM_MESSAGE>\n[Message] hi"},
		{"a log line with a timestamp", "before\n<USER_REQUEST>\n[Message] timestamp=sample log line\nafter"},
		{"a task no call started", "[Message] timestamp=2026-12-11T18:49:51Z sender=f32e/task-9 priority=MESSAGE_PRIORITY_HIGH content=Task id \"f32e/task-9\" finished with result:\nother"},
		{"another sender", "[Message] timestamp=t sender=f32e/task-9 priority=p content=Task id \"f32e/task-8\" finished with result:\nother"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := head + tc.printed + logs
			evs, err := Adapter{}.RequestEvents([]byte(bgThen(bgReport("f32e/task-8", "f32e/task-8", out))))
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) != 2 || evs[0].Kind != event.ToolCompleted || evs[0].ToolID != "call_74" || evs[0].ToolOutput != out {
				t.Fatalf("events %v %q, want call_74 with the whole output", kinds(evs), evs[0].ToolOutput)
			}
		})
	}
}

// Two commands that end together come in one report, a header each: each
// result runs to the next task's header.
func TestRequestBackgroundTwoFinished(t *testing.T) {
	const second = `,{"role":"model","parts":[{"functionCall":{"id":"call_75","name":"run_command","args":{"CommandLine":"sleep 13; echo other","WaitMsBeforeAsync":1000}},"thoughtSignature":"SIG"}]},` +
		`{"role":"model","parts":[{"functionResponse":{"id":"call_75","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-9\nTask logs are available at: file:///b/f32e/tasks/task-9.log\nYOU MUST TAKE ONE OF THE FOLLOWING TWO ACTIONS: ... DO NOTHING ELSE."}}}]}`
	const other = "Duration: 15s\nCommand exited with code 0.\n\nCommand output:\nother\n\nLog: file:///b/f32e/tasks/task-9.log"
	report := bgReport("f32e/task-8", "f32e/task-8", bgResult+"\n"+
		"[Message] timestamp=2026-12-11T18:49:51Z sender=f32e/task-9 priority=MESSAGE_PRIORITY_HIGH content=Task id \"f32e/task-9\" finished with result:\n"+other)
	m, _ := json.Marshal(report)
	req := bgHead + second + `,{"role":"user","parts":[{"text":` + string(m) + `}]}` + bgTail
	evs, err := Adapter{}.RequestEvents([]byte(req))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range evs {
		if e.Kind == event.ToolCompleted {
			got[e.ToolID] = e.ToolOutput
		}
	}
	if len(got) != 2 || got["call_74"] != bgResult || got["call_75"] != other {
		t.Fatalf("results %q, want call_74 and call_75 each with its own output", got)
	}
}

// A task ends once in a report: a copy of a header already read, printed by
// the next task's command, is that command's output, whether it names the
// other task or its own.
func TestRequestBackgroundHeaderOncePerReport(t *testing.T) {
	const second = `,{"role":"model","parts":[{"functionCall":{"id":"call_75","name":"run_command","args":{"CommandLine":"sleep 13; cat report.txt","WaitMsBeforeAsync":1000}},"thoughtSignature":"SIG"}]},` +
		`{"role":"model","parts":[{"functionResponse":{"id":"call_75","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-9\nTask logs are available at: file:///b/f32e/tasks/task-9.log\nYOU MUST TAKE ONE OF THE FOLLOWING TWO ACTIONS: ... DO NOTHING ELSE."}}}]}`
	head := func(task string) string {
		return "[Message] timestamp=2026-12-11T18:49:51Z sender=" + task + " priority=MESSAGE_PRIORITY_HIGH content=Task id \"" + task + "\" finished with result:\n"
	}
	for _, task := range []string{"f32e/task-8", "f32e/task-9"} {
		t.Run("task-9 prints "+task+"'s header", func(t *testing.T) {
			other := "Duration: 15s\nCommand exited with code 0.\n\nCommand output:\nbefore\n" + head(task) + "after\n\nLog: file:///b/f32e/tasks/task-9.log"
			report := bgReport("f32e/task-8", "f32e/task-8", bgResult+"\n"+head("f32e/task-9")+other)
			m, _ := json.Marshal(report)
			req := bgHead + second + `,{"role":"user","parts":[{"text":` + string(m) + `}]}` + bgTail
			evs, err := Adapter{}.RequestEvents([]byte(req))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			outs := map[string]string{}
			for _, e := range evs {
				if e.Kind == event.ToolCompleted {
					got = append(got, e.ToolID)
					outs[e.ToolID] = e.ToolOutput
				}
			}
			if len(got) != 2 || outs["call_74"] != bgResult || outs["call_75"] != other {
				t.Fatalf("results %v %q, want call_74 and call_75 once each, call_75 with its whole output", got, outs)
			}
		})
	}
}

// A task an earlier report ended is no longer pending: a later command that
// prints that report (a cat of its log, say) keeps it as output, and the old
// task gets no second result.
func TestRequestBackgroundEarlierReport(t *testing.T) {
	const second = `,{"role":"model","parts":[{"functionCall":{"id":"call_75","name":"run_command","args":{"CommandLine":"cat task-8.log; sleep 13","WaitMsBeforeAsync":1000}},"thoughtSignature":"SIG"}]},` +
		`{"role":"model","parts":[{"functionResponse":{"id":"call_75","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-9\nTask logs are available at: file:///b/f32e/tasks/task-9.log\nYOU MUST TAKE ONE OF THE FOLLOWING TWO ACTIONS: ... DO NOTHING ELSE."}}}]}`
	const printed = "[Message] timestamp=2026-12-11T18:49:50Z sender=f32e/task-8 priority=MESSAGE_PRIORITY_HIGH content=Task id \"f32e/task-8\" finished with result:\n" + bgResult
	out := "Duration: 15s\nCommand exited with code 0.\n\nCommand output:\nbefore\n" + printed + "\nafter\n\nLog: file:///b/f32e/tasks/task-9.log"
	user := func(s string) string {
		m, _ := json.Marshal(s)
		return `,{"role":"user","parts":[{"text":` + string(m) + `}]}`
	}
	req := bgHead + user(bgReport("f32e/task-8", "f32e/task-8", bgResult)) + second +
		user(bgReport("f32e/task-9", "f32e/task-9", out)) + bgTail
	evs, err := Adapter{}.RequestEvents([]byte(req))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range evs {
		if e.Kind == event.ToolCompleted {
			got[e.ToolID] = e.ToolOutput
		}
	}
	if len(got) != 1 || got["call_75"] != out {
		t.Fatalf("results %q, want only call_75 with its whole output", got)
	}
}

// Both requests of one turn name the same turn, whatever a signature does.
func TestTurnBasis(t *testing.T) {
	a := Adapter{}
	b1, b2 := a.TurnBasis([]byte(startReq)), a.TurnBasis([]byte(resultReq))
	if b1 == nil || !bytes.Equal(b1, b2) {
		t.Fatalf("bases differ:\n%s\n%s", b1, b2)
	}
	next := strings.Replace(resultReq, `]}],"tools"`, `]},{"role":"user","parts":[{"text":"next"}]}],"tools"`, 1)
	b3 := a.TurnBasis([]byte(next))
	if b3 == nil || bytes.Equal(b1, b3) {
		t.Fatalf("a new request gave the same basis")
	}
	if !bytes.Equal(b3, a.TurnBasis([]byte(strings.ReplaceAll(next, "SIGB", "OTHER")))) {
		t.Errorf("a changed thoughtSignature changed the basis")
	}
	if a.TurnBasis([]byte(`{"request":{"contents":[]}}`)) != nil {
		t.Errorf("no person's words, yet a basis")
	}
}

// A finished background task report continues the turn, so TurnBasis stays
// on the person's content across the report and resets only on the next turn.
func TestTurnBasisBackgroundTask(t *testing.T) {
	a := Adapter{}
	b1 := a.TurnBasis([]byte(bgPlaceholderReq))
	b2 := a.TurnBasis([]byte(bgFinishedReq("f32e/task-8")))
	if b1 == nil || !bytes.Equal(b1, b2) {
		t.Fatalf("background task report changed TurnBasis:\nbefore: %s\nafter:  %s", b1, b2)
	}

	// A follow-up tool call after the report stays on the same turn basis.
	followUp := strings.Replace(bgFinishedReq("f32e/task-8"), bgTail,
		`,{"role":"model","parts":[{"functionCall":{"id":"call_75","name":"read_file","args":{"Path":"a.txt"}}}]},`+
			`{"role":"model","parts":[{"functionResponse":{"id":"call_75","name":"read_file","response":{"output":"ok"}}}]}`+bgTail, 1)
	if bFollow := a.TurnBasis([]byte(followUp)); !bytes.Equal(b1, bFollow) {
		t.Fatalf("follow-up after background report changed TurnBasis:\nwant: %s\ngot:  %s", b1, bFollow)
	}

	// Turn 2 starts a new basis, and a background task in turn 2 keeps turn 2's basis.
	turn2Start := strings.Replace(bgFinishedReq("f32e/task-8"), bgTail,
		`,{"role":"model","parts":[{"text":"done"}]},`+
			`{"role":"user","parts":[{"text":"<USER_REQUEST>\nRun second command\n</USER_REQUEST>"}]}`+bgTail, 1)
	b3 := a.TurnBasis([]byte(turn2Start))
	if b3 == nil || bytes.Equal(b1, b3) {
		t.Fatalf("turn 2 did not start a new basis")
	}
	m2, _ := json.Marshal(bgReport("f32e/task-9", "f32e/task-9", bgResult))
	turn2BgDone := strings.Replace(turn2Start, bgTail,
		`,{"role":"model","parts":[{"functionCall":{"id":"call_76","name":"run_command","args":{"CommandLine":"sleep 12"}},"thoughtSignature":"SIG2"}]},`+
			`{"role":"model","parts":[{"functionResponse":{"id":"call_76","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-9\nTask logs are available at: file:///b/f32e/tasks/task-9.log\n"}}}]},`+
			`{"role":"model","parts":[{"text":"waiting"}]},`+
			`{"role":"user","parts":[{"text":`+string(m2)+`}]}`+bgTail, 1)
	if b4 := a.TurnBasis([]byte(turn2BgDone)); !bytes.Equal(b3, b4) {
		t.Fatalf("turn 2 background report changed TurnBasis:\nwant: %s\ngot:  %s", b3, b4)
	}

	// A background report with no person's content before it names no turn.
	m1, _ := json.Marshal(bgReport("f32e/task-8", "f32e/task-8", bgResult))
	noUser := `{"request":{"contents":[` +
		`{"role":"model","parts":[{"functionCall":{"id":"call_74","name":"run_command","args":{"CommandLine":"sleep 12"}}}]},` +
		`{"role":"model","parts":[{"functionResponse":{"id":"call_74","name":"run_command","response":{"output":"Tool is running as a background task with task id: f32e/task-8\nTask logs are available at: file:///b/f32e/tasks/task-8.log\n"}}}]},` +
		`{"role":"user","parts":[{"text":` + string(m1) + `}]}]}}`
	if b := a.TurnBasis([]byte(noUser)); b != nil {
		t.Errorf("background report without a person's content gave basis %s, want nil", b)
	}
}

// RequestEvents and TurnBasis agree: turn.started is emitted if and only if
// the last content is the one that starts the basis.
func TestTurnStartAgreesWithTurnBasis(t *testing.T) {
	a := Adapter{}
	cases := map[string]string{
		"start":            startReq,
		"tool result":      resultReq,
		"user tool+text":   `{"contents":[{"role":"user","parts":[{"text":"hi"}]},{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{}}}]},{"role":"user","parts":[{"functionResponse":{"id":"call_1","name":"read_file","response":{"output":"ok"}}},{"text":"note"}]}]}`,
		"bg placeholder":   bgPlaceholderReq,
		"bg finished":      bgFinishedReq("f32e/task-8"),
		"bg unknown task":  bgFinishedReq("other/task-1"),
		"person quotes bg": bgThen("<USER_REQUEST>\n" + bgReport("f32e/task-8", "f32e/task-8", bgResult) + "\n</USER_REQUEST>"),
		"empty contents":   `{"request":{"contents":[]}}`,
	}
	for name, body := range cases {
		r, err := decodeRequest([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		evs, err := a.RequestEvents([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		started := false
		for _, e := range evs {
			if e.Kind == event.TurnStarted {
				started = true
			}
		}
		basisLen := 0
		if b := a.TurnBasis([]byte(body)); b != nil {
			var cs []json.RawMessage
			if err := json.Unmarshal(b, &cs); err != nil {
				t.Fatalf("%s: unmarshal basis: %v", name, err)
			}
			basisLen = len(cs)
		}
		n := len(r.body().Contents)
		if want := n > 0 && basisLen == n; started != want {
			t.Errorf("%s: turn.started = %v, but basisLen = %d of %d contents", name, started, basisLen, n)
		}
	}
}

// Prompted ignores a background command's output even when the command prints
// text wrapped in <USER_REQUEST>.
func TestPromptedSkipsBackgroundTaskReport(t *testing.T) {
	const printed = "Duration: 2s\nCommand exited with code 0.\n\nCommand output:\n<USER_REQUEST>\nsecret parent prompt\n</USER_REQUEST>\n\nLog: file:///b/f32e/tasks/task-8.log"
	req := bgThen(bgReport("f32e/task-8", "f32e/task-8", printed))
	a := Adapter{}
	if a.Prompted([]byte(req), "secret parent prompt") {
		t.Errorf("Prompted matched text printed inside a background task report")
	}
	if !a.Prompted([]byte(req), "Run sleep 12; echo slow-done; exit 3") {
		t.Errorf("Prompted missed the person's actual prompt")
	}
}

// Prompted skips only recognised background-task reports: a user content that
// carries both a functionResponse part and the prompt as a text part still
// matches (while text inside functionResponse does not).
func TestPromptedUserContentWithToolResult(t *testing.T) {
	a := Adapter{}
	for _, parts := range []string{
		`{"functionResponse":{"id":"call_1","name":"read_file","response":{"output":"tool output only"}}},{"text":"measure it"}`,
		`{"functionResponse":{"id":"call_1","name":"read_file","response":{"output":"tool output only"}}},{"text":"note"},{"text":"<USER_REQUEST>\nmeasure it\n</USER_REQUEST>"}`,
	} {
		req := `{"contents":[` +
			`{"role":"model","parts":[{"functionCall":{"id":"call_1","name":"read_file","args":{"Path":"a.txt"}}}]},` +
			`{"role":"user","parts":[` + parts + `]}]}`
		if !a.Prompted([]byte(req), "measure it") {
			t.Errorf("Prompted missed prompt text in user content with functionResponse: %s", parts)
		}
		if a.Prompted([]byte(req), "tool output only") {
			t.Errorf("Prompted matched text inside functionResponse: %s", parts)
		}
	}
}

// A reply that calls a tool ends in STOP too, and the turn goes on.
func TestReplyToolCall(t *testing.T) {
	evs, err := Adapter{}.ResponseEvents(200, "text/event-stream", []byte(callReply))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[0].Kind != event.ModelResponded || evs[1].Kind != event.ToolRequested {
		t.Fatalf("events %v", kinds(evs))
	}
	if evs[1].ToolID != "call_18" || evs[1].ToolName != "run_command" || string(evs[1].ToolInput) != `{"CommandLine": "cat notes.txt"}` {
		t.Errorf("tool.requested %+v", evs[1])
	}
	u := evs[0].Usage
	if u == nil || u.InputTokens != 10471 || u.OutputTokens != 81 || evs[0].Error != "" {
		t.Errorf("model.responded %+v usage %+v", evs[0], u)
	}
}

func TestReplyText(t *testing.T) {
	evs, err := Adapter{}.ResponseEvents(200, "text/event-stream", []byte(textReply))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[1].Kind != event.TurnCompleted || evs[1].Outcome != event.Finished {
		t.Fatalf("events %+v", evs)
	}
	r := evs[0]
	if r.Text != "pong" || r.Model != "gemini-3.8-flash-n" || r.StopReason != "STOP" {
		t.Errorf("model.responded %+v", r)
	}
	if u := r.Usage; u.InputTokens != 40 || u.CacheReadTokens != 60 || u.OutputTokens != 20 {
		t.Errorf("usage %+v", u)
	}
}

func TestReplyCut(t *testing.T) {
	cut := textReply[:strings.Index(textReply, "\r\n")]
	evs, err := Adapter{}.ResponseEvents(200, "text/event-stream", []byte(cut))
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 1 || evs[0].Error == "" {
		t.Fatalf("a cut reply: %+v", evs)
	}
}

func TestReplyShapes(t *testing.T) {
	one := `{"candidates":[{"content":{"role":"model","parts":[{"text":"hi"}]},"finishReason":"MAX_TOKENS"}]}`
	evs, err := Adapter{}.ResponseEvents(200, "application/json", []byte(one))
	if err != nil || len(evs) != 2 || evs[0].Text != "hi" || evs[1].Outcome != event.Partial {
		t.Fatalf("one object: %v %+v", err, evs)
	}
	evs, err = Adapter{}.ResponseEvents(200, "application/json", []byte("["+one+"]"))
	if err != nil || len(evs) != 2 || evs[0].Text != "hi" {
		t.Fatalf("a list: %v %+v", err, evs)
	}
	odd := strings.Replace(one, "MAX_TOKENS", "NEW_REASON", 1)
	evs, _ = Adapter{}.ResponseEvents(200, "application/json", []byte(odd))
	if len(evs) != 3 || evs[1].Outcome != event.Unknown || evs[2].Kind != event.SchemaUnexpected {
		t.Fatalf("an unknown reason: %+v", evs)
	}
}

func TestReplyError(t *testing.T) {
	body := `[{"error":{"code":429,"message":"Resource has been exhausted (e.g. check quota).","status":"RESOURCE_EXHAUSTED"}}]`
	evs, err := Adapter{}.ResponseEvents(429, "text/event-stream", []byte(body))
	if err != nil || len(evs) != 1 || evs[0].Status != 429 || evs[0].Error != "Resource has been exhausted (e.g. check quota)." {
		t.Fatalf("%v %+v", err, evs)
	}
	sse := "data: {\"error\":{\"message\":\"overloaded\"}}\n\n"
	evs, _ = Adapter{}.ResponseEvents(200, "text/event-stream", []byte(sse))
	if len(evs) != 1 || evs[0].Error != "overloaded" {
		t.Fatalf("an error in the stream: %+v", evs)
	}
}

// A built-in tool is offered under its key, beside the declared functions, so
// a request with only built-in tools still offers tools and is never read as
// a side call (Codex review, 2026-12-15).
func TestBuiltInToolsAreOffered(t *testing.T) {
	evs, err := Adapter{}.RequestEvents([]byte(`{"contents":[{"role":"user","parts":[{"text":"hi"}]}],` +
		`"tools":[{"googleSearch":{}},{"functionDeclarations":[{"name":"run_command"}]},{"codeExecution":{}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == event.ModelRequested {
			if got := strings.Join(e.ToolsOffered, ","); got != "googleSearch,run_command,codeExecution" {
				t.Errorf("tools_offered = %q, want the built-in tools by key and the function by name", got)
			}
			return
		}
	}
	t.Fatal("no model.requested")
}
