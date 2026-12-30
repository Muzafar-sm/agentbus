package replay

// What each format knows for the history budget (budget.go): where a turn's
// person's message is, where tool results and tool-call inputs sit, what a
// message says for a summary, and where the summary goes.

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/store"
)

const (
	resultKind = "tool result"
	inputKind  = "tool call's input"
)

// setField is the object o with key's value set to v, every other field kept
// in its order. ok is false when o is not an object.
func setField(o json.RawMessage, key string, v json.RawMessage) (json.RawMessage, bool) {
	fs, err := body.Fields(o)
	if err != nil {
		return o, false
	}
	for i, f := range fs {
		if f.Key == key {
			fs[i].Value = v
			return body.Object(fs), true
		}
	}
	return o, false
}

// mapContent is m with each element of its key list passed through fn, and
// how many fn changed. m stays byte for byte when none changed.
func mapContent(m json.RawMessage, key string, fn func(b json.RawMessage) (json.RawMessage, bool)) (json.RawMessage, int) {
	els, ok := body.Elements(field(m, key))
	if !ok {
		return m, 0
	}
	n := 0
	for i, b := range els {
		if nb, changed := fn(b); changed {
			els[i] = nb
			n++
		}
	}
	if n == 0 {
		return m, 0
	}
	out, ok := setField(m, key, joinArray(els))
	if !ok {
		return m, 0
	}
	return out, n
}

// partsText is the text of a content value: a string, or a list of parts
// whose text is under "text" (an image or a file part says so).
func partsText(c json.RawMessage) string {
	var s string
	if json.Unmarshal(c, &s) == nil {
		return s
	}
	els, ok := body.Elements(c)
	if !ok {
		return string(c)
	}
	var b strings.Builder
	for _, p := range els {
		var t string
		if json.Unmarshal(field(p, "text"), &t) == nil {
			b.WriteString(t)
			continue
		}
		b.WriteString("[" + body.Label(p, "type") + "]")
	}
	return b.String()
}

// Claude Code: Anthropic Messages.

func (claude) isPrompt(m json.RawMessage, prompt string) bool {
	return role(m) == "user" && hasPromptBy([]json.RawMessage{m}, prompt, claudePrompt)
}

// shorten: a tool_result block's content (in a user message), or a tool_use
// block's input (in an assistant message), which stays an object.
func (claude) shorten(m json.RawMessage, inputs bool, over int, stub func(string, int, string) string) (json.RawMessage, int) {
	if want := map[bool]string{false: "user", true: "assistant"}[inputs]; role(m) != want {
		return m, 0
	}
	return mapContent(m, "content", func(b json.RawMessage) (json.RawMessage, bool) {
		switch t := body.Label(b, "type"); {
		case !inputs && t == "tool_result":
			c := field(b, "content")
			if len(c) <= over {
				return b, false
			}
			return setField(b, "content", jsonString(stub(resultKind, len(c), partsText(c))))
		case inputs && t == "tool_use":
			in := field(b, "input")
			if len(in) <= over {
				return b, false
			}
			return setField(b, "input", stubInput(stub(inputKind, len(in), string(in))))
		}
		return b, false
	})
}

func (claude) said(m json.RawMessage) (texts, calls []string) {
	r := role(m)
	if r != "assistant" && r != "user" {
		return nil, nil
	}
	blocks, _ := body.Elements(field(m, "content"))
	for _, b := range blocks {
		switch t := body.Label(b, "type"); {
		case t == "text" && r == "user":
			// The person's words are the segment's prompt; a user text
			// block is said only when it is what a turn with no model ran,
			// or a note the turn was given while it worked.
			if x := textOf(field(b, "text")); store.IsRanText(x) || notice.WhileWorking(x) {
				texts = append(texts, x)
			}
		case r == "user":
		case t == "text":
			if x := textOf(field(b, "text")); strings.TrimSpace(x) != "" {
				texts = append(texts, x)
			}
		case t == "tool_use" || t == "server_tool_use":
			calls = append(calls, callLine(textOf(field(b, "name")), string(field(b, "input"))))
		}
	}
	return texts, calls
}

// reminderMark opens each of Claude Code's own context blocks. Claude Code
// 2.1.3xx (seen 2026-11-26, the coordinator session 2bcc782f239aa890's first
// request) puts its standing context into the session's first user message
// as text blocks in front of the person's words: one with ~/.claude/CLAUDE.md,
// the memory index and the repo's AGENTS.md and CLAUDE.local.md, one with
// facts about the person's account, one with the commit attribution rule,
// each "<system-reminder>\n...\n</system-reminder>". The environment goes in
// the role-system message after it (build's envHeader).
const reminderMark = "<system-reminder>"

// context: the leading text blocks of a user message that open with
// reminderMark, never its last block (the person's words or the summary
// always follow).
func (claude) context(m json.RawMessage) ([]json.RawMessage, json.RawMessage) {
	if role(m) != "user" {
		return nil, m
	}
	blocks, ok := body.Elements(field(m, "content"))
	if !ok {
		return nil, m
	}
	n := 0
	for n < len(blocks)-1 && body.Label(blocks[n], "type") == "text" &&
		strings.HasPrefix(textOf(field(blocks[n], "text")), reminderMark) {
		n++
	}
	if n == 0 {
		return nil, m
	}
	rest, ok := setField(m, "content", joinArray(blocks[n:]))
	if !ok {
		return nil, m
	}
	return blocks[:n], rest
}

// standing is Claude Code's standing context in m, a person's message: its
// reminder blocks (context) without the environment.
func standing(m json.RawMessage) []json.RawMessage {
	ctx, _ := claude{}.context(m)
	var out []json.RawMessage
	for _, b := range ctx {
		if !strings.Contains(textOf(field(b, "text")), envHeader) {
			out = append(out, b)
		}
	}
	return out
}

// withStanding: a history whose first message (the person's) has none of
// Claude Code's context gets the fresh request's, as the environment does in
// build; a first turn that never reached the model has none either. The
// record keeps it there from then on.
//
// A person's message can be more than one user message: every user message
// before the first system message (personsMessage), which Claude Code sends
// when the prompt names a file (2.1.333, 2026-12-01). Both the history's and
// the fresh request's are read whole (joinUser), so context the history's
// first turn has in its second user message is found and not put in again.
// A file read in front of the fresh prompt is a context block too, and goes
// in with the rest, with no cache_control, so it takes none of the request's
// breakpoints. Only a history with none of the context gets it, as after a
// first turn that never reached the model.
func (claude) withStanding(h *history, req request) *history {
	sys := req.person
	if len(h.messages) == 0 || sys < 1 {
		return h
	}
	// The environment in the reminder layout stays with the new prompt
	// (build), never in the history's first message; nor does it count as
	// standing context the history already has: a history whose first
	// message holds only the environment, as a reminder-layout first turn's
	// does, still lacks the person's context (CodeRabbit, 2026-12-14).
	fresh := standing(joinUser(req.msgs[:sys]))
	if len(fresh) == 0 {
		return h
	}
	if have := standing(joinUser(h.messages[:leadingUser(h.messages)])); len(have) > 0 {
		return h
	}
	plain := make([]json.RawMessage, 0, len(fresh))
	for _, b := range fresh {
		c, err := stripBlock(b)
		if err != nil {
			return h
		}
		plain = append(plain, c)
	}
	m := withContext(h.messages[0], plain)
	if bytes.Equal(m, h.messages[0]) {
		return h
	}
	out := *h
	out.messages = append([]json.RawMessage{m}, h.messages[1:]...)
	// The first message changed, so no thinking after it is still valid.
	out.messages = staleThinking(claude{}, h.messages, out.messages)
	return &out
}

// leadingUser is how many of msgs, from the first, are user messages; at
// least 1 when msgs is not empty, so a history that opens with another role
// is read by its first message, as before.
func leadingUser(msgs []json.RawMessage) int {
	n := 0
	for n < len(msgs) && role(msgs[n]) == "user" {
		n++
	}
	return max(n, min(1, len(msgs)))
}

// joinUser is msgs, user messages, as one: their content blocks in order, a
// string content as one text block. One message is returned as it is.
func joinUser(msgs []json.RawMessage) json.RawMessage {
	if len(msgs) == 1 {
		return msgs[0]
	}
	var blocks []json.RawMessage
	for _, m := range msgs {
		c := field(m, "content")
		if body.IsString(c) {
			blocks = append(blocks, body.Object([]body.Field{{Key: "type", Value: json.RawMessage(`"text"`)}, {Key: "text", Value: c}}))
		} else if els, ok := body.Elements(c); ok {
			blocks = append(blocks, els...)
		}
	}
	return body.Object([]body.Field{{Key: "role", Value: json.RawMessage(`"user"`)}, {Key: "content", Value: joinArray(blocks)}})
}

// withContext is m, a user message, with ctx in front of its content.
func withContext(m json.RawMessage, ctx []json.RawMessage) json.RawMessage {
	if len(ctx) == 0 || role(m) != "user" {
		return m
	}
	c := field(m, "content")
	var blocks []json.RawMessage
	if body.IsString(c) {
		blocks = []json.RawMessage{body.Object([]body.Field{{Key: "type", Value: json.RawMessage(`"text"`)}, {Key: "text", Value: c}})}
	} else if els, ok := body.Elements(c); ok {
		blocks = els
	} else {
		return m
	}
	out, ok := setField(m, "content", joinArray(append(append([]json.RawMessage{}, ctx...), blocks...)))
	if !ok {
		return m
	}
	return out
}

// summaryIn: the summary is the first text block of a user message after
// Claude Code's context.
func (claude) summaryIn(m json.RawMessage) (string, json.RawMessage, bool) {
	if role(m) != "user" {
		return "", nil, false
	}
	_, m = claude{}.context(m)
	blocks, ok := body.Elements(field(m, "content"))
	if !ok || len(blocks) == 0 || body.Label(blocks[0], "type") != "text" {
		return "", nil, false
	}
	t := textOf(field(blocks[0], "text"))
	if !strings.HasPrefix(t, summaryMark) {
		return "", nil, false
	}
	if len(blocks) == 1 {
		return t, nil, true
	}
	rest, _ := setField(m, "content", joinArray(blocks[1:]))
	return t, rest, true
}

// withSummary: the summary goes in as the first text block of the person's
// message after Claude Code's context, so the history still alternates and
// starts with the person, as Claude Code's layout does; no message is made up
// for the model. A summary that takes every turn (first nil) is a user
// message of ctx and that one block, which build puts in front of the new
// prompt (mergeSummary).
func (claude) withSummary(ctx []json.RawMessage, first json.RawMessage, text string) []json.RawMessage {
	block := body.Object([]body.Field{{Key: "type", Value: json.RawMessage(`"text"`)}, {Key: "text", Value: jsonString(text)}})
	if first == nil {
		return []json.RawMessage{body.Object([]body.Field{{Key: "role", Value: json.RawMessage(`"user"`)},
			{Key: "content", Value: joinArray(append(append([]json.RawMessage{}, ctx...), block))}})}
	}
	_, first = claude{}.context(first)
	c := field(first, "content")
	var blocks []json.RawMessage
	if body.IsString(c) {
		blocks = []json.RawMessage{block, body.Object([]body.Field{{Key: "type", Value: json.RawMessage(`"text"`)}, {Key: "text", Value: c}})}
	} else if els, ok := body.Elements(c); ok {
		blocks = append([]json.RawMessage{block}, els...)
	}
	if role(first) == "user" && blocks != nil {
		if out, ok := setField(first, "content", joinArray(append(append([]json.RawMessage{}, ctx...), blocks...))); ok {
			return []json.RawMessage{out}
		}
	}
	return []json.RawMessage{withContext(claude{}.prompt(text), ctx), first}
}

// codex: OpenAI Responses input items.

func (codex) isPrompt(m json.RawMessage, prompt string) bool {
	if !openai.IsPrompt(m) {
		return false
	}
	s, ok := openai.PromptText(m)
	return ok && samePrompt(s, prompt)
}

// shorten: a function_call_output or custom_tool_call_output's output, or a
// function_call's arguments (a JSON text, which stays one) or a
// custom_tool_call's input.
func (codex) shorten(m json.RawMessage, inputs bool, over int, stub func(string, int, string) string) (json.RawMessage, int) {
	key, kind := "", resultKind
	switch t := body.Label(m, "type"); {
	case !inputs && (t == "function_call_output" || t == "custom_tool_call_output"):
		key = "output"
	case inputs && t == "function_call":
		key, kind = "arguments", inputKind
	case inputs && t == "custom_tool_call":
		key, kind = "input", inputKind
	default:
		return m, 0
	}
	v := field(m, key)
	if len(v) <= over {
		return m, 0
	}
	text := stub(kind, len(v), partsText(v))
	nv := jsonString(text)
	if key == "arguments" {
		nv = jsonString(string(stubInput(text)))
	}
	out, ok := setField(m, key, nv)
	if !ok {
		return m, 0
	}
	return out, 1
}

func (codex) said(m json.RawMessage) (texts, calls []string) {
	switch body.Label(m, "type") {
	case "message", "":
		r := role(m)
		if r != "assistant" && r != "developer" && r != "user" {
			return nil, nil
		}
		parts, _ := body.Elements(field(m, "content"))
		for _, p := range parts {
			t := textOf(field(p, "text"))
			if strings.TrimSpace(t) == "" || (r == "developer" && !strings.HasPrefix(t, notePrefix)) ||
				(r == "user" && !store.IsRanText(t) && !notice.WhileWorking(t)) {
				continue
			}
			texts = append(texts, t)
		}
	case "function_call":
		calls = append(calls, callLine(textOf(field(m, "name")), textOf(field(m, "arguments"))))
	case "custom_tool_call":
		calls = append(calls, callLine(textOf(field(m, "name")), textOf(field(m, "input"))))
	case "local_shell_call":
		calls = append(calls, callLine("local_shell", string(field(m, "action"))))
	}
	return texts, calls
}

// summaryIn: the summary is a developer message of its own.
func (codex) summaryIn(m json.RawMessage) (string, json.RawMessage, bool) {
	if role(m) != "developer" {
		return "", nil, false
	}
	parts, _ := body.Elements(field(m, "content"))
	if len(parts) == 1 {
		if t := textOf(field(parts[0], "text")); strings.HasPrefix(t, summaryMark) {
			return t, nil, true
		}
	}
	return "", nil, false
}

// context: codex's context items are messages of their own, in the head.
func (codex) context(m json.RawMessage) ([]json.RawMessage, json.RawMessage) { return nil, m }

// withStanding: codex's context items come with each fresh request (build).
func (codex) withStanding(h *history, _ request) *history { return h }

// withoutRefused: codex's tools come with each request; its history announces none.
func (codex) withoutRefused(msgs []json.RawMessage, _ gateway.Betas) ([]json.RawMessage, error) {
	return msgs, nil
}

// withoutThinking: reasoning items stay as the vendor sent them. OpenAI
// documents that the API drops a reasoning item that follows a changed
// prefix, not that the request fails (the reasoning guide, read 2026-11-29),
// so a step costs no request here.
func (codex) withoutThinking(m json.RawMessage) (json.RawMessage, bool) { return m, true }

// withSummary: a developer message before the person's, as the note is.
func (codex) withSummary(_ []json.RawMessage, first json.RawMessage, text string) []json.RawMessage {
	if first == nil {
		return []json.RawMessage{openai.DeveloperMessage(text)}
	}
	return []json.RawMessage{openai.DeveloperMessage(text), first}
}

// OpenCode: OpenAI Chat Completions.

func (chatCompletions) isPrompt(m json.RawMessage, prompt string) bool {
	return role(m) == "user" && hasPrompt([]json.RawMessage{m}, prompt)
}

// shorten: a role-tool message's content, or an assistant tool call's
// function.arguments (a JSON text, which stays one).
func (chatCompletions) shorten(m json.RawMessage, inputs bool, over int, stub func(string, int, string) string) (json.RawMessage, int) {
	switch {
	case !inputs && role(m) == "tool":
		c := field(m, "content")
		if len(c) <= over {
			return m, 0
		}
		out, ok := setField(m, "content", jsonString(stub(resultKind, len(c), partsText(c))))
		if !ok {
			return m, 0
		}
		return out, 1
	case inputs && role(m) == "assistant":
		return mapContent(m, "tool_calls", func(c json.RawMessage) (json.RawMessage, bool) {
			fn := field(c, "function")
			args := field(fn, "arguments")
			if len(args) <= over {
				return c, false
			}
			nf, ok := setField(fn, "arguments", jsonString(string(stubInput(stub(inputKind, len(args), textOf(args))))))
			if !ok {
				return c, false
			}
			return setField(c, "function", nf)
		})
	}
	return m, 0
}

func (chatCompletions) said(m json.RawMessage) (texts, calls []string) {
	switch role(m) {
	case "assistant":
		if t := partsText(field(m, "content")); strings.TrimSpace(t) != "" && t != "null" {
			texts = append(texts, t)
		}
		tcs, _ := body.Elements(field(m, "tool_calls"))
		for _, c := range tcs {
			fn := field(c, "function")
			calls = append(calls, callLine(textOf(field(fn, "name")), textOf(field(fn, "arguments"))))
		}
	case "user":
		if t := textOf(field(m, "content")); strings.HasPrefix(t, notePrefix) || store.IsRanText(t) || notice.WhileWorking(t) {
			texts = append(texts, t)
		}
	}
	return texts, calls
}

// summaryIn: the summary is a user message of its own, as the note is.
func (chatCompletions) summaryIn(m json.RawMessage) (string, json.RawMessage, bool) {
	if role(m) != "user" {
		return "", nil, false
	}
	if t := textOf(field(m, "content")); strings.HasPrefix(t, summaryMark) {
		return t, nil, true
	}
	return "", nil, false
}

// withStanding: OpenCode's system message comes with a fresh request (build).
func (chatCompletions) withStanding(h *history, _ request) *history { return h }

// withoutRefused: OpenCode's tools come with each request; its history announces none.
func (chatCompletions) withoutRefused(msgs []json.RawMessage, _ gateway.Betas) ([]json.RawMessage, error) {
	return msgs, nil
}

// withoutThinking: reasoning fields stay as the vendor sent them. The Chat
// Completions format has no documented rule that a changed prefix fails a
// reasoning field (read 2026-11-29), and its vendors differ.
func (chatCompletions) withoutThinking(m json.RawMessage) (json.RawMessage, bool) { return m, true }

// context: OpenCode's system message is a message of its own, in the head.
func (chatCompletions) context(m json.RawMessage) ([]json.RawMessage, json.RawMessage) { return nil, m }

func (chatCompletions) withSummary(_ []json.RawMessage, first json.RawMessage, text string) []json.RawMessage {
	if first == nil {
		return []json.RawMessage{chatUserMessage(text)}
	}
	return []json.RawMessage{chatUserMessage(text), first}
}
