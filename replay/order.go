package replay

// The vendors' order rules, one check per format (sound), and the one place
// AgentBus adds a message (place).
//
// AgentBus adds only user messages to an agent's conversation: a note
// (notes.go), the person's message of a turn that ran no model (format.ran),
// a summary. Each goes where the vendor's own order rules allow a user
// message, and the format decides that place, never a count of messages.
// Every body AgentBus changed passes sound before it is sent: a note that
// would break it waits for the next call (withNotes), and a history that
// breaks it is not used (soundHistory).
//
// Found 2026-12-14 (Claude Code 2.1.333 and 2.1.341, 94 calls since 12-01):
// a note put at the end of a request whose last message was Claude Code's own
// role-system message was refused with 400 ("role system must precede an
// assistant message or end the array"). Claude Code then sent the same
// conversation again in its older layout, which was read as a compaction, so
// the turn went on without its history; and the refused request was the next
// turn's history, so the pair came back every turn.

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/notice"
)

// changedSound checks after, a body AgentBus changed from before, the
// harness's own, against the format's order rules. AgentBus never makes a
// sound conversation unsound; a conversation the harness itself sent outside
// those rules is not AgentBus's to judge, so only what AgentBus broke is an
// error.
func changedSound(f format, before, after []json.RawMessage) error {
	err := f.sound(after)
	if err == nil || f.sound(before) != nil {
		return nil
	}
	return err
}

// soundHistory checks h as the earlier part of a request: its messages, then
// a person's message after them, as a turn's request puts one.
func soundHistory(f format, h *history) error {
	msgs := make([]json.RawMessage, 0, len(h.messages)+1)
	msgs = append(msgs, h.messages...)
	return f.sound(append(msgs, f.prompt("next")))
}

// canFollow checks msgs followed by m, as a history ends with AgentBus's
// note (endUnfinished, compactedHistory): for codex and OpenCode a tool call
// needs its result before it. For Claude Code the note is an assistant
// message, which AgentBus never puts after an assistant message: it would
// read as the model's own words going on (a prefill).
func canFollow(f format, msgs []json.RawMessage, m json.RawMessage) error {
	if n := len(msgs); n > 0 && role(m) == "assistant" && role(msgs[n-1]) == "assistant" {
		return errors.New("the history ends with an assistant message, which AgentBus's note cannot follow")
	}
	out := make([]json.RawMessage, 0, len(msgs)+1)
	out = append(out, msgs...)
	return f.sound(append(out, m))
}

// inOrder is the identity order of n messages.
func inOrder(n int) []int {
	out := make([]int, n)
	for i := range out {
		out[i] = i
	}
	return out
}

// Claude (Anthropic Messages). The rule for a role-system message in the
// middle of messages, from Anthropic's docs ("Mid-conversation system
// messages", read 2026-11-03, cached in the claude-api skill): it must
// follow a user message, or an assistant message ending in server-tool use;
// it must end the array or be followed by an assistant message; it cannot be
// messages[0]. One with empty content (the directive-only form, which only
// sets output_config) may stand anywhere. Claude Code sends a run of them
// together (the deferred tools and an MCP addition, 2.1.341), read here as
// one.
//
// One more rule holds the pairing AgentBus could break: an assistant
// message's tool_use blocks are answered by tool_result blocks in the next
// message, a user one. Two assistant messages in a row are allowed: the API
// joins them, as after a pause_turn continuation; only AgentBus's own note
// for a turn that did not finish, an assistant message, never follows one
// (canFollow).
func (claude) sound(all []json.RawMessage) error {
	msgs := make([]json.RawMessage, 0, len(all))
	for _, m := range all {
		if !(role(m) == "system" && emptyContent(m)) {
			msgs = append(msgs, m)
		}
	}
	for i := 0; i < len(msgs); i++ {
		m := msgs[i]
		switch role(m) {
		case "system":
			if i == 0 {
				return errors.New("a role-system message is the first message")
			}
			if prev := msgs[i-1]; role(prev) != "user" && !endsInServerTool(prev) {
				return errors.New("a role-system message follows a message that is not a user message")
			}
			j := i
			for j < len(msgs) && role(msgs[j]) == "system" {
				j++
			}
			if j < len(msgs) && role(msgs[j]) != "assistant" {
				return errors.New("a role-system message is followed by a message that is not an assistant message: it must end the messages or come before an assistant message")
			}
			i = j - 1
		case "assistant":
			// Content as a plain string holds no tool call.
			var ids []string
			if _, ok := body.Elements(field(m, "content")); ok {
				var err error
				if ids, err = toolUseIDs(m); err != nil {
					return errors.New("an assistant message cannot be read")
				}
			}
			if len(ids) == 0 || i+1 == len(msgs) {
				continue
			}
			next := msgs[i+1]
			if role(next) != "user" {
				return errors.New("an assistant message's tool calls are followed by a message that is not a user message with their results")
			}
			got := toolResultIDs(next)
			for _, id := range ids {
				if !got[id] {
					return errors.New("a tool call has no result in the message after it")
				}
			}
		}
	}
	return nil
}

// place: right after the last message that is not role-system, so a note
// goes before Claude Code's trailing system messages, never after them: the
// system message still follows a user message and still ends the array, and
// on later calls the assistant's reply follows it.
func (claude) place(msgs []json.RawMessage) int {
	i := len(msgs)
	for i > 0 && role(msgs[i-1]) == "system" {
		i--
	}
	return i
}

// fits: not right after a role-system message, nor between a tool call and
// its result.
func (claude) fits(msgs []json.RawMessage, i int) bool {
	if i <= 0 || i > len(msgs) {
		return i == 0 && (len(msgs) == 0 || role(msgs[0]) != "system")
	}
	prev := msgs[i-1]
	switch role(prev) {
	case "system":
		return false
	case "assistant":
		if _, ok := body.Elements(field(prev, "content")); !ok {
			return true
		}
		ids, _ := toolUseIDs(prev)
		return len(ids) == 0
	}
	return true
}

// mend: an AgentBus note right after role-system messages goes in front of
// them, where place puts a note now. Builds before 0.6.16 put a note at the
// end of a request, after Claude Code's trailing system message; the vendor
// refused that request, and it became the next turn's history (seen in five
// sessions, 2026-12-01 to 12-14). Read this way, such a history is sound
// again.
func (claude) mend(msgs []json.RawMessage) []int {
	out := make([]int, 0, len(msgs))
	for i := 0; i < len(msgs); {
		if role(msgs[i]) != "system" {
			out = append(out, i)
			i++
			continue
		}
		j := i
		for j < len(msgs) && role(msgs[j]) == "system" {
			j++
		}
		k := j
		for k < len(msgs) && isClaudeNote(msgs[k]) {
			k++
		}
		for x := j; x < k; x++ {
			out = append(out, x)
		}
		for x := i; x < j; x++ {
			out = append(out, x)
		}
		i = k
	}
	return out
}

// compactMark starts the summary Claude Code puts in place of a conversation
// it compacted ("This session is being continued from a previous
// conversation that ran out of context.", 2.1.3xx).
const compactMark = "This session is being continued from a previous conversation"

// summarised: the request holds Claude Code's summary, or no longer holds
// the person's message at all. Claude Code's older layout, which it sends
// after a system_role_* error or to a model without system-role messages,
// keeps the person's message, so it is not a compaction (fresh reads it).
// The person's own message is never the summary, even when it starts like
// one, as a pasted handover does (Codex review, 2026-12-14). In a stored
// request that carried a history, an earlier turn's message may too: there
// the gateway's recorded verdict decides (Replayer.compacted), not this.
func (claude) summarised(req request, prompt string) bool {
	if !req.prompted {
		return true
	}
	isSummary := func(s string) bool {
		return strings.HasPrefix(strings.TrimSpace(s), compactMark) && !samePrompt(s, prompt)
	}
	for _, m := range req.msgs {
		if role(m) != "user" {
			continue
		}
		var s string
		if json.Unmarshal(field(m, "content"), &s) == nil {
			if isSummary(s) {
				return true
			}
			continue
		}
		blocks, _ := body.Elements(field(m, "content"))
		for _, b := range blocks {
			if body.Label(b, "type") == "text" && isSummary(textOf(field(b, "text"))) {
				return true
			}
		}
	}
	return false
}

// isClaudeNote says m is a note AgentBus added (userNote): a user message of
// one text block that is such a notice (notice.WhileWorking).
func isClaudeNote(m json.RawMessage) bool {
	if role(m) != "user" {
		return false
	}
	blocks, ok := body.Elements(field(m, "content"))
	return ok && len(blocks) == 1 && body.Label(blocks[0], "type") == "text" &&
		notice.WhileWorking(textOf(field(blocks[0], "text")))
}

// emptyContent says m's content is an empty list or string, or absent.
func emptyContent(m json.RawMessage) bool {
	c := field(m, "content")
	if c == nil {
		return true
	}
	if els, ok := body.Elements(c); ok {
		return len(els) == 0
	}
	var s string
	return json.Unmarshal(c, &s) == nil && s == ""
}

// endsInServerTool says m is an assistant message that ends in a server
// tool's use: its call (server_tool_use) or the result the API put after it
// in the same message (web_search_tool_result, web_fetch_tool_result,
// code_execution_tool_result and the like).
func endsInServerTool(m json.RawMessage) bool {
	if role(m) != "assistant" {
		return false
	}
	blocks, ok := body.Elements(field(m, "content"))
	if !ok || len(blocks) == 0 {
		return false
	}
	t := body.Label(blocks[len(blocks)-1], "type")
	return t == "server_tool_use" || strings.HasSuffix(t, "_tool_result") && t != "tool_result"
}

// toolResultIDs names the tool calls m's tool_result blocks answer.
func toolResultIDs(m json.RawMessage) map[string]bool {
	out := map[string]bool{}
	blocks, _ := body.Elements(field(m, "content"))
	for _, b := range blocks {
		if body.Label(b, "type") == "tool_result" {
			out[textOf(field(b, "tool_use_id"))] = true
		}
	}
	return out
}

// codex (OpenAI Responses). The API keeps no turn order of roles: a user or
// developer item may stand anywhere. What it refuses is a tool call the
// harness runs with no output item, and an output before its call or with
// none ("No tool call found for function call output"), so a note at the end
// of a request, after the outputs codex sent, is always sound.
func (codex) sound(items []json.RawMessage) error {
	if !openai.AllAnswered(items) {
		return errors.New("a tool call has no output")
	}
	called := map[string]bool{}
	for _, it := range items {
		t := body.Label(it, "type")
		id := textOf(field(it, "call_id"))
		switch {
		case strings.HasSuffix(t, "_call_output"):
			if id != "" && !called[id] {
				return errors.New("a tool output comes before its call, or has none")
			}
		case strings.HasSuffix(t, "_call") && id != "":
			called[id] = true
		}
	}
	return nil
}

// place: the end, after the outputs codex sent.
func (codex) place(items []json.RawMessage) int { return len(items) }

// fits: anywhere; the Responses API keeps no order of roles.
func (codex) fits(items []json.RawMessage, i int) bool { return i >= 0 && i <= len(items) }

func (codex) mend(items []json.RawMessage) []int { return inOrder(len(items)) }

// summarised: a compaction item, codex's own sign of one.
func (codex) summarised(req request, _ string) bool {
	for _, it := range req.msgs {
		if openai.IsCompaction(it) {
			return true
		}
	}
	return false
}

// OpenCode (Chat Completions). An assistant message's tool_calls are answered
// by role-tool messages right after it, one for each call, before any other
// message; a tool message answers a call of the assistant message before it.
func (chatCompletions) sound(msgs []json.RawMessage) error {
	open := map[string]bool{} // the calls of the last assistant message still unanswered
	for _, m := range msgs {
		switch role(m) {
		case "tool":
			id := textOf(field(m, "tool_call_id"))
			if !open[id] {
				return errors.New("a tool message answers no open tool call")
			}
			delete(open, id)
			continue
		}
		if len(open) > 0 {
			return errors.New("a tool call has no tool message right after it")
		}
		if role(m) == "assistant" && hasToolCalls(m) {
			ids, err := chatToolIDs(m)
			if err != nil {
				return errors.New("an assistant message's tool calls cannot be read")
			}
			for _, id := range ids {
				open[id] = true
			}
		}
	}
	return nil
}

// place: the end, after the tool messages OpenCode sent.
func (chatCompletions) place(msgs []json.RawMessage) int { return len(msgs) }

// fits: not between an assistant's tool calls and their tool messages.
func (chatCompletions) fits(msgs []json.RawMessage, i int) bool {
	if i < 0 || i > len(msgs) {
		return false
	}
	if i < len(msgs) && role(msgs[i]) == "tool" {
		return false
	}
	return i == 0 || !(role(msgs[i-1]) == "assistant" && hasToolCalls(msgs[i-1]))
}

func (chatCompletions) mend(msgs []json.RawMessage) []int { return inOrder(len(msgs)) }

// summarised: a user message stands where the person's message was, right
// after the system and developer messages, or the person's message is gone.
// OpenCode compacts to its summary, then the person's prompt again (review
// round 2, 2026-11-28); its summary's words carry no fixed mark (1.19.6,
// 2026-11-21).
func (chatCompletions) summarised(req request, prompt string) bool {
	if !req.prompted {
		return true
	}
	for _, m := range req.msgs {
		switch r := role(m); {
		case r == "system" || r == "developer":
			continue
		case r == "user":
			return !hasPrompt([]json.RawMessage{m}, prompt) && !isNote(m)
		}
		return false
	}
	return false
}
