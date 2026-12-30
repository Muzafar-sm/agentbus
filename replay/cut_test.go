package replay

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/store"
)

// cutStream is a streamed Claude reply the output limit cut while the model
// was asking for a tool: some text, then a Write whose input came as these
// input_json_delta parts, then stop_reason max_tokens, as the API sends it.
func cutStream(parts ...string) string { return cutStreamStop("max_tokens", parts...) }

// cutStreamStop is cutStream with another stop reason.
func cutStreamStop(stop string, parts ...string) string {
	ev := func(data string) string { return "event: x\ndata: " + data + "\n\n" }
	s := ev(`{"type":"message_start","message":{"role":"assistant","model":"claude-x","usage":{"input_tokens":5,"output_tokens":1}}}`) +
		ev(`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`) +
		ev(`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Writing the file."}}`) +
		ev(`{"type":"content_block_stop","index":0}`) +
		ev(`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_9","name":"Write","input":{}}}`)
	for _, p := range parts {
		s += ev(`{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":` + jsonQuote(p) + `}}`)
	}
	return s + ev(`{"type":"content_block_stop","index":1}`) +
		ev(`{"type":"message_delta","delta":{"stop_reason":"`+stop+`"},"usage":{"output_tokens":32000}}`) +
		ev(`{"type":"message_stop"}`)
}

// A turn whose last reply the output limit cut while the model was asking
// for a tool (Claude Code writing a large file), whether the cut fell inside
// the tool's input or right after the block started: the session goes on. The
// reply is kept as the gateway keeps it (only what anthropic's Build
// rebuilds), and the next turn's history answers the cut call as not
// finished and says the reply was cut, so the API never sees a tool_use with
// no tool_result after it (it answers 400 to that), and the session never
// waits for a reply that can never be stored.
func TestCutToolCallIsAnsweredAsNotFinished(t *testing.T) {
	for name, c := range map[string]struct {
		stop  string
		parts []string
	}{
		"inside the input":            {"max_tokens", []string{`{"file_path":"/a.txt",`, `"content":"aaaa`}},
		"after block start":           {"max_tokens", nil},
		"context window, inside":      {"model_context_window_exceeded", []string{`{"file_path":"/a.txt","con`}},
		"context window, after start": {"model_context_window_exceeded", nil},
	} {
		t.Run(name, func(t *testing.T) {
			src := newSource()
			src.addTurn("t1", "remember the word kiwi", "")
			src.addCall(t, "t1", "x-1", t1Last, "", c.stop)
			msg, stop, err := anthropic.Adapter{}.Build(200, "text/event-stream", []byte(cutStreamStop(c.stop, c.parts...)))
			if err != nil {
				t.Fatalf("the gateway keeps no reply for a cut tool call: %v", err)
			}
			src.replies["x-1"] = body.Reply{Exchange: "x-1", Status: 200, Stop: stop, Message: msg}
			src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
			r := New(src)
			if _, err := r.Base("s"); err != nil {
				t.Fatalf("Base after the cut turn: %v", err)
			}
			src.addTurn("t2", "which word?", "t1")
			rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
			if rw.Body == nil {
				t.Fatalf("not spliced: %+v %v", rw.Events, rw.Refuse)
			}
			msgs := mustElements(t, field(rw.Body, "messages"))
			at := -1
			for i, m := range msgs {
				if role(m) == "assistant" && strings.Contains(string(m), `"id":"toolu_9"`) {
					at = i
				}
			}
			if at < 0 || at+3 >= len(msgs) {
				t.Fatalf("the cut reply is not in the history, or nothing follows it: %s", rw.Body)
			}
			if !strings.Contains(string(msgs[at]), `"input":{}`) {
				t.Errorf("the cut call's input: %s, want {}", msgs[at])
			}
			res := string(msgs[at+1])
			if role(msgs[at+1]) != "user" || !strings.Contains(res, `"tool_use_id":"toolu_9"`) || !strings.Contains(res, `"is_error":true`) ||
				!strings.Contains(res, jsonQuote(notFinished)) {
				t.Errorf("after the cut call: %s, want its not-finished tool_result", res)
			}
			if note := string(msgs[at+2]); !strings.Contains(note, "cut off (stop reason "+c.stop+") while the model was asking for a tool") {
				t.Errorf("the note: %s, want it to say the reply was cut", note)
			}
			if !strings.Contains(string(msgs[len(msgs)-2]), "which word?") {
				t.Errorf("the new prompt is not last: %s", rw.Body)
			}
		})
	}
}

// A reply the output limit cut with no tool call in it is replayed as it is,
// finished, as before: only a tool call needs its answer.
func TestCutReplyWithoutToolCallIsFinished(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "max_tokens")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v %v", rw.Events, rw.Refuse)
	}
	if b := string(rw.Body); !strings.Contains(b, "Noted: kiwi.") || strings.Contains(b, "did not finish") {
		t.Fatalf("a cut reply with no tool call: %s", b)
	}
}

// OpenCode: a Chat Completions reply the output limit cut (finish_reason
// length) after the model began a tool call: the call gets its not-finished
// tool message and the note, so the history is one Chat Completions accepts.
func TestChatCompletionsCutToolCallIsAnswered(t *testing.T) {
	src := newSource()
	src.addTurn("t1", chatP1, "")
	src.addChatCall(t, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)),
		store.Call{Responded: true, Status: 200, Stop: "length"}, chatCall)
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addTurn("t2", chatP2, "t1")
	rw := NewChatCompletions(src).Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v %v", rw.Events, rw.Refuse)
	}
	msgs := messagesOf(t, rw.Body)
	at := -1
	for i, m := range msgs {
		if strings.Contains(m, `"tool_calls"`) {
			at = i
		}
	}
	if at < 0 || at+2 >= len(msgs) {
		t.Fatalf("the cut call is not in the history: %s", strings.Join(msgs, "\n"))
	}
	if m := msgs[at+1]; !strings.Contains(m, `"role":"tool"`) || !strings.Contains(m, `"tool_call_id":"call_1"`) {
		t.Errorf("after the cut call: %s, want its tool message", m)
	}
	if !strings.Contains(strings.Join(msgs[at+2:], "\n"), "cut off (stop reason length)") {
		t.Errorf("no note says the reply was cut:\n%s", strings.Join(msgs, "\n"))
	}
}

// Some Chat Completions providers finish a reply that asks for tools with
// stop, not tool_calls. Its calls get their tool messages too, and the note
// does not call it cut off: only length is.
func TestChatCompletionsToolCallsWithStopAreAnswered(t *testing.T) {
	src := newSource()
	src.addTurn("t1", chatP1, "")
	src.addChatCall(t, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)), chatStop, chatCall)
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addTurn("t2", chatP2, "t1")
	rw := NewChatCompletions(src).Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v %v", rw.Events, rw.Refuse)
	}
	chatSession.paired(t, mustElements(t, field(rw.Body, "messages")))
	if all := strings.Join(messagesOf(t, rw.Body), "\n"); strings.Contains(all, "cut off") {
		t.Errorf("a reply that finished with stop is called cut off:\n%s", all)
	}
}

// A harness that compacted its context after a reply the output limit cut
// while the model was asking for a tool: that call is not one that ran, so the
// history never answers it as "ran, in the record" (compactedResult).
func TestCompactedTurnPassesOverACutCall(t *testing.T) {
	src := newSource()
	src.addTurn("t1", chatP1, "")
	r := NewChatCompletions(src)
	cut := store.Call{Responded: true, Status: 200, Stop: "length"}
	src.through(t, r, "t1", "x0", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)), func(b string) { src.addChatCall(t, "t1", "x0", b, cut, chatCall) })
	src.through(t, r, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser("summary of the turn so far")), func(b string) {
		src.addChatCall(t, "t1", "x1", b, chatStop, chatAns2)
	})
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", chatP2, "t1")
	rw := r.Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v %v", rw.Events, rw.Refuse)
	}
	if all := strings.Join(messagesOf(t, rw.Body), "\n"); strings.Contains(all, compactedResult) {
		t.Errorf("a cut call is answered as one that ran:\n%s", all)
	}
	chatSession.paired(t, mustElements(t, field(rw.Body, "messages")))
}
