package gateway

import (
	"encoding/json"
	"io"
	"net/url"
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/event"
)

// streamGuard builds the guard of a streamed Anthropic reply, so a test feeds
// it frames one by one, as the reply arrives.
func streamGuard(t *testing.T) *guardBody {
	t.Helper()
	g := New(&url.URL{}, anthropic.Adapter{}, &event.Memory{})
	return g.guardReply(&exchange{id: "x1", session: "s1", turn: "t_1", replaced: replacedHere},
		io.NopCloser(strings.NewReader("")), func(error) {}).(*guardBody)
}

// toolUse feeds one streamed tool_use block at index 1: its
// content_block_start with start as its input, an input_json_delta for each of
// deltas, then its content_block_stop.
func toolUse(t *testing.T, b *guardBody, name string, start any, deltas ...string) {
	t.Helper()
	frame := func(v map[string]any) {
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		b.frame([]byte("event: " + v["type"].(string) + "\ndata: " + string(j) + "\n\n"))
	}
	frame(map[string]any{"type": "content_block_start", "index": 1,
		"content_block": map[string]any{"type": "tool_use", "id": "toolu_1", "name": name, "input": start}})
	for _, d := range deltas {
		frame(map[string]any{"type": "content_block_delta", "index": 1,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": d}})
	}
	frame(map[string]any{"type": "content_block_stop", "index": 1})
}

// A streamed tool_use may carry its input in its input_json_delta frames, whole
// in its content_block_start, or in both. The guard reads every input present,
// so a call in a replaced mode is refused whichever one the client runs; a
// plain call still runs. adapter/anthropic's Build keeps a start input the same
// way (TestBuildKeepsStartInputWhenDeltaEmpty).
func TestStreamedInputInBlockStart(t *testing.T) {
	bg := map[string]any{"command": "make", "run_in_background": true}
	whole, _ := json.Marshal(bg)
	for _, tc := range []struct {
		name    string
		start   any
		deltas  []string
		refused bool
	}{
		{"in deltas", map[string]any{}, []string{string(whole)}, true},
		{"in content_block_start", bg, nil, true},
		{"in content_block_start, with an empty delta", bg, []string{"{}"}, true},
		{"in content_block_start, with a plain delta", bg, []string{`{"command":"ls"}`}, true},
		{"a plain call", map[string]any{"command": "ls build"}, nil, false},
	} {
		b := streamGuard(t)
		toolUse(t, b, "Bash", tc.start, tc.deltas...)
		if _, ok := b.refused["1"]; ok != tc.refused {
			t.Errorf("%s: refused %v, want %v", tc.name, ok, tc.refused)
		}
	}
}
