package replay

// chatCompletions is OpenCode's format: the OpenAI Chat Completions API as
// OpenCode 1.19.6 sends it through @ai-sdk/openai-compatible on OpenRouter
// (2026-11-21):
//
//   - A fresh process puts its system message first, then the prompt as a
//     user message, then the turn's own tool loop (assistant with tool_calls,
//     then role-tool results).
//   - A resumed OpenCode turn would send the earlier messages, then the new
//     prompt. Own replay starts the child without --session and puts that
//     history in front of the fresh request's prompt.
//   - Subagents (task) use another system prompt, which is the main-thread
//     identity, as Claude Code's system prompt is.

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/store"
)

type chatCompletions struct{}

func chatIdentity(msgs []json.RawMessage) string {
	var b []byte
	for _, m := range msgs {
		b = append(b, m...)
		b = append(b, '\n')
	}
	return string(b)
}

func (chatCompletions) recoverable() bool { return true }

func (chatCompletions) replyKept(stop string) bool { return stop != "" }

func (chatCompletions) carry(*history, store.CallContext) {}

var chatReasoning = map[string]bool{
	"reasoning": true, "reasoning_content": true, "reasoning_details": true,
	"reasoning_opaque": true, "reasoning_text": true,
}

func (chatCompletions) otherModel(msgs []json.RawMessage) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, 0, len(msgs))
	for _, m := range msgs {
		if role(m) != "assistant" {
			out = append(out, m)
			continue
		}
		stripped, err := dropFields(m, chatReasoning)
		if err != nil {
			return nil, err
		}
		out = append(out, stripped)
	}
	return out, nil
}

func dropFields(m json.RawMessage, keys map[string]bool) (json.RawMessage, error) {
	fields, err := body.Fields(m)
	if err != nil {
		return nil, err
	}
	kept := make([]body.Field, 0, len(fields))
	for _, f := range fields {
		if !keys[f.Key] {
			kept = append(kept, f)
		}
	}
	return body.Object(kept), nil
}

func (chatCompletions) asHistory(m json.RawMessage) (json.RawMessage, error) {
	fields, err := body.Fields(m)
	if err != nil {
		return nil, err
	}
	if body.Label(m, "role") == "" {
		return nil, errors.New("a message has no role")
	}
	out := make([]body.Field, 0, len(fields))
	for _, f := range fields {
		if f.Key == "cache_control" {
			continue
		}
		if f.Key == "content" {
			if els, ok := body.Elements(f.Value); ok {
				parts := make([]json.RawMessage, 0, len(els))
				for _, e := range els {
					p, err := dropFields(e, map[string]bool{"cache_control": true})
					if err != nil {
						return nil, err
					}
					parts = append(parts, p)
				}
				f.Value = joinArray(parts)
			}
		}
		out = append(out, f)
	}
	return body.Object(out), nil
}

// reply: the assistant message. One with tool_calls asked for tools,
// whatever its finish reason (some providers send stop with them): each gets
// a tool message with unanswered, since Chat Completions refuses a history in
// which a tool call has no tool message after it. One that finished for
// length was cut off by the output limit: its call may never have been whole.
func (chatCompletions) reply(rep body.Reply, stop, unanswered string) ([]json.RawMessage, ending, error) {
	if role(rep.Message) != "assistant" {
		return nil, ending{}, errors.New("the kept reply is not an assistant message")
	}
	asked := stop == "tool_calls" || stop == "function_call"
	if !asked && !hasToolCalls(rep.Message) {
		return []json.RawMessage{rep.Message}, ending{finished: true}, nil
	}
	ids, err := chatToolIDs(rep.Message)
	if err != nil {
		return nil, ending{}, err
	}
	e := ending{asked: true, cut: stop == "length"}
	for _, id := range ids {
		e.results = append(e.results, body.Object([]body.Field{
			{Key: "role", Value: json.RawMessage(`"tool"`)},
			{Key: "tool_call_id", Value: jsonString(id)},
			{Key: "content", Value: jsonString(unanswered)},
		}))
	}
	return []json.RawMessage{rep.Message}, e, nil
}

// hasToolCalls says m holds at least one tool call.
func hasToolCalls(m json.RawMessage) bool {
	calls, ok := body.Elements(field(m, "tool_calls"))
	return ok && len(calls) > 0
}

func chatToolIDs(m json.RawMessage) ([]string, error) {
	calls, ok := body.Elements(field(m, "tool_calls"))
	if !ok {
		return nil, errors.New("an assistant message that asked for tools has no tool_calls")
	}
	var ids []string
	for _, c := range calls {
		var id string
		if json.Unmarshal(field(c, "id"), &id) != nil || id == "" {
			return nil, errors.New("a tool call has no id")
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return nil, errors.New("an assistant message that asked for tools has no tool_calls")
	}
	return ids, nil
}

func (chatCompletions) prompt(text string) json.RawMessage { return chatUserMessage(text) }

func (chatCompletions) note(text string) json.RawMessage { return chatUserMessage(text) }

// ran: one user message, as AgentBus's notes are in this format. Only an
// assistant's tool_calls need their tool messages next to them; a user
// message may follow a user message.
func (chatCompletions) ran(text string) []json.RawMessage {
	return []json.RawMessage{chatUserMessage(text)}
}

func chatUserMessage(text string) json.RawMessage {
	return body.Object([]body.Field{
		{Key: "role", Value: json.RawMessage(`"user"`)},
		{Key: "content", Value: jsonString(text)},
	})
}

func (chatCompletions) refusal(msg string) *gateway.Refusal {
	b, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg,
		"type": "invalid_request_error", "code": "agentbus_replay_failed"}})
	return &gateway.Refusal{Status: 400, ContentType: "application/json", Body: b}
}

func chatPromptAt(msgs []json.RawMessage, prompt string) int {
	i := 0
	for i < len(msgs) {
		r := role(msgs[i])
		if r == "system" || r == "developer" {
			i++
			continue
		}
		break
	}
	if i < len(msgs) && role(msgs[i]) == "user" && hasPrompt(msgs[i:i+1], prompt) {
		return i
	}
	return -1
}

// isNote says m is a user message the gateway added for a note: its content
// is a string that is such a notice (notice.WhileWorking).
func isNote(m json.RawMessage) bool {
	var s string
	return json.Unmarshal(field(m, "content"), &s) == nil && notice.WhileWorking(s)
}

func (chatCompletions) freshRule() string {
	return "(its system prompt) does not carry the turn's prompt as its first user message after system and developer messages"
}

func (c chatCompletions) build(req request, h *history, prompt string) ([]byte, func(http.Header), error) {
	p := req.at.at
	if p < 0 {
		return nil, nil, errors.New("the request does not carry the turn's prompt as its first user message")
	}
	leading, tail := req.msgs[:p], req.msgs[p:]
	var msgs []json.RawMessage
	if !chatHasSys(h.messages) {
		msgs = append(msgs, leading...)
	}
	msgs = append(msgs, h.messages...)
	msgs = append(msgs, tail...)
	for i, f := range req.fields {
		if f.Key == "messages" {
			req.fields[i].Value = joinArray(msgs)
		}
	}
	return body.Object(req.fields), nil, nil
}

// passOn: the request goes on as sent; its identity is its system prompt.
func (chatCompletions) passOn(request, *history) ([]byte, func(http.Header)) { return nil, nil }

func chatHasSys(msgs []json.RawMessage) bool {
	for _, m := range msgs {
		r := role(m)
		if r == "system" || r == "developer" {
			return true
		}
	}
	return false
}
