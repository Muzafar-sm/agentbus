package replay

// What own replay leaves out of a request, as counts (event.ReplayChanged).
// It is told by one comparison, of what splice was given with what it built,
// so every step that leaves something out is counted, whichever it is.

import (
	"bytes"
	"encoding/json"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
)

// tallied are the names one of which stands in every message that holds
// something tally counts: any other message is not read.
var tallied = [][]byte{[]byte(`"tool_reference"`), []byte(`"tool_addition"`), []byte(`"tool_removal"`),
	[]byte(`"output_config"`), []byte(`thinking"`), []byte(`"reasoning`)}

// tally counts, in msgs, what own replay may leave out, in the three formats:
// Claude Code's content blocks and output_config, codex's reasoning items,
// and the reasoning fields of a chat completions message (one a message).
func tally(msgs []json.RawMessage) event.ReplayChanged {
	var n event.ReplayChanged
	var walk func(blocks []json.RawMessage)
	walk = func(blocks []json.RawMessage) {
		for _, b := range blocks {
			switch t := body.Label(b, "type"); {
			case t == "tool_reference":
				n.ReferencesDropped++
			case toolChanges[t]:
				n.AnnouncementsDropped++
			case thinkingBlocks[t]:
				n.ThinkingDropped++
			case t == "tool_result" && bytes.Contains(b, tallied[0]):
				if inner, ok := body.Elements(field(b, "content")); ok {
					walk(inner)
				}
			}
		}
	}
	for _, m := range msgs {
		found := false
		for _, name := range tallied {
			found = found || bytes.Contains(m, name)
		}
		if !found {
			continue
		}
		fields, err := body.Fields(m)
		if err != nil {
			continue
		}
		reasoned := body.Label(m, "type") == "reasoning"
		for _, f := range fields {
			switch {
			case f.Key == "output_config" && role(m) == "system":
				n.EffortsDropped++
			case f.Key == "content":
				if blocks, ok := body.Elements(f.Value); ok {
					walk(blocks)
				}
			case chatReasoning[f.Key] && role(m) == "assistant":
				reasoned = true
			}
		}
		if reasoned {
			n.ThinkingDropped++
		}
	}
	return n
}

// plus is a and b, count by count.
func plus(a, b event.ReplayChanged) event.ReplayChanged {
	more := b.Counts()
	for i, c := range a.Counts() {
		*c.N += *more[i].N
	}
	return a
}

// missingFrom is what of given is not in built, nil when nothing is missing.
func missingFrom(built event.ReplayChanged, given ...event.ReplayChanged) *event.ReplayChanged {
	var out event.ReplayChanged
	for _, g := range given {
		out = plus(out, g)
	}
	have := built.Counts()
	for i, c := range out.Counts() {
		*c.N = max(0, *c.N-*have[i].N)
	}
	if out == (event.ReplayChanged{}) {
		return nil
	}
	return &out
}
