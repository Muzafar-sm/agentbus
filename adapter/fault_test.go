package adapter_test

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/adapter/chatcompletions"
	"github.com/staysup/agentbus/adapter/gemini"
	"github.com/staysup/agentbus/adapter/openai"
)

// A failed reply keeps the vendor's error type and request id beside its
// message, from the body only, in each vendor's shape, whole or in a stream
// (#764). A body without them reads as before.
func TestFaultInEachFormat(t *testing.T) {
	const sse = "text/event-stream"
	for _, c := range []struct {
		name   string
		a      adapter.Adapter
		status int
		ct     string
		body   string
		why    string
		typ    string
		id     string
	}{
		{"anthropic", anthropic.Adapter{}, 400, "application/json",
			`{"type":"error","error":{"type":"invalid_request_error","message":"no"},"request_id":"req_011CSHoEeqs5C35K2UUqR7Fy"}`,
			"no", "invalid_request_error", "req_011CSHoEeqs5C35K2UUqR7Fy"},
		{"anthropic stream", anthropic.Adapter{}, 200, sse,
			"event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"Overloaded\"},\"request_id\":\"req_1\"}\n\n",
			"Overloaded", "overloaded_error", "req_1"},
		{"openai", openai.Adapter{}, 400, "application/json",
			`{"error":{"message":"too long","type":"invalid_request_error","param":null,"code":"context_length_exceeded"}}`,
			"too long", "invalid_request_error", ""},
		{"openai stream error", openai.Adapter{}, 200, sse,
			"data: {\"type\":\"error\",\"code\":\"rate_limit_exceeded\",\"message\":\"slow down\"}\n\n",
			"slow down", "rate_limit_exceeded", ""},
		{"openai failed response", openai.Adapter{}, 200, sse,
			"data: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"broke\"}}}\n\n",
			"broke", "server_error", ""},
		{"openrouter's number", chatcompletions.Adapter{}, 429, "application/json",
			`{"error":{"code":429,"message":"busy"},"user_id":"u"}`, "busy", "", ""},
		{"chat stream", chatcompletions.Adapter{}, 200, sse,
			"data: {\"error\":{\"type\":\"server_error\",\"message\":\"broke\"}}\n\n", "broke", "server_error", ""},
		{"gemini", gemini.Adapter{}, 429, "application/json",
			`[{"error":{"code":429,"message":"quota","status":"RESOURCE_EXHAUSTED"}}]`, "quota", "RESOURCE_EXHAUSTED", ""},
		{"gemini stream", gemini.Adapter{}, 200, sse,
			"data: {\"error\":{\"code\":503,\"message\":\"busy\",\"status\":\"UNAVAILABLE\"}}\n\n", "busy", "UNAVAILABLE", ""},
		{"gemini, no message after a finish", gemini.Adapter{}, 200, sse,
			"data: {\"candidates\":[{\"finishReason\":\"STOP\"}]}\n\ndata: {\"error\":{\"code\":503,\"status\":\"UNAVAILABLE\"}}\n\n",
			"the stream reported an error", "UNAVAILABLE", ""},
		{"gemini list, the error's own fields", gemini.Adapter{}, 200, "application/json",
			`[{"candidates":[]},{"error":{"message":"no","type":"bad_thing","request_id":"r1"}}]`, "no", "bad_thing", "r1"},
		{"openai, an error with no code, then a failed response", openai.Adapter{}, 200, sse,
			"data: {\"type\":\"error\",\"message\":\"oops\"}\n\ndata: {\"type\":\"response.failed\",\"response\":{\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"broke\"}}}\n\n",
			"oops", "server_error", ""},
		{"AgentBus's own refusal", anthropic.Adapter{}, 403, "application/json", `{"error":"no secret"}`, "no secret", "", ""},
		{"no JSON", anthropic.Adapter{}, 502, "text/html", `<html>bad gateway</html>`, "<html>bad gateway</html>", "", ""},
		{"text and a key in their place", anthropic.Adapter{}, 400, "application/json",
			`{"error":{"type":"you sent a key","message":"no"},"request_id":"sk-ant-api03-FAKEfake0123456789FAKEfake"}`, "no", "", ""},
	} {
		evs, err := c.a.ResponseEvents(c.status, c.ct, []byte(c.body))
		if err != nil || len(evs) == 0 {
			t.Errorf("%s: %v, %d events", c.name, err, len(evs))
			continue
		}
		if len(evs) > 1 {
			t.Errorf("%s: a failed reply gave more than its model.responded: %+v", c.name, evs[1:])
		}
		if e := evs[0]; e.Error != c.why || e.ErrorType != c.typ || e.RequestID != c.id {
			t.Errorf("%s: error %q, type %q, id %q; want %q, %q, %q", c.name, e.Error, e.ErrorType, e.RequestID, c.why, c.typ, c.id)
		}
	}
	// A reply that did not fail has neither.
	evs, err := anthropic.Adapter{}.ResponseEvents(200, "application/json",
		[]byte(`{"model":"m","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","request_id":"req_1"}`))
	if err != nil || evs[0].ErrorType != "" || evs[0].RequestID != "" || !strings.Contains(evs[0].Text, "hi") {
		t.Errorf("a whole reply: %+v, %v", evs, err)
	}
}
