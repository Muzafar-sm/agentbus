package adapter

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/redact"
)

// The shapes of an error's type and of a request's id. Anything else in their
// place is left out: they are a word and an id, never text.
var (
	faultType = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
	faultID   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
)

// Fault puts on e, a failed model.responded, the type and the request id that
// the vendor's error body names beside its message. b is that body, or the
// stream event that carried the error. It reads each vendor's shape, and a
// body it does not know adds nothing:
//
//	Anthropic   {"type":"error","error":{"type":"overloaded_error"},"request_id":"req_..."}
//	OpenAI      {"error":{"type":"invalid_request_error","code":"..."}}; a stream's error
//	            event has code at the top, and a failed response code only
//	OpenRouter  {"error":{"code":429}}: a number, which the status says already
//	Google      {"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}, or a list of one
//
// The headers hold a request id too, but no header is read (AGENTS.md).
func Fault(e *event.Event, b []byte) {
	var list []json.RawMessage
	if json.Unmarshal(b, &list) == nil && len(list) > 0 {
		b = list[0]
	}
	var top, in map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return
	}
	_ = json.Unmarshal(top["error"], &in)
	// What an earlier event of the same reply named stays when this names none.
	if t := firstShaped(faultType, in["type"], in["code"], in["status"], top["code"]); t != "" {
		e.ErrorType = t
	}
	if id := firstShaped(faultID, top["request_id"], in["request_id"]); id != "" {
		e.RequestID = id
	}
}

// firstShaped is the first of raws that is a string of the shape and does not
// look like a credential, as a copy that keeps no reply in memory.
func firstShaped(shape *regexp.Regexp, raws ...json.RawMessage) string {
	for _, raw := range raws {
		var s string
		if json.Unmarshal(raw, &s) == nil && shape.MatchString(s) && redact.String(s) == s {
			return strings.Clone(s)
		}
	}
	return ""
}
