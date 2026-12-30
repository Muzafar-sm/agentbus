package replay

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
)

// The cache prefix, one rule for every format. A vendor's prompt cache hits
// only when the start of a request is the same as a request it cached:
// Anthropic's docs read a hit up to the cache_control point, over tools,
// then system, then messages, in that order; OpenAI and DeepSeek match a
// cached prefix of the whole prompt. So once something before a new turn has
// been sent, own replay never changes it: turn N+1's first request starts
// with turn N's last request, and whatever changes per turn goes after the
// history (usage report #457, 2026-12-14: "each turn writes the whole
// conversation to the cache again").
//
// The test reads each request in the order the vendor caches it: its tools,
// its system prompt's blocks, then its conversation. Two things are not
// compared, because they are no part of the text the model reads: where the
// cache_control marks stand, which moves every turn by design, and whether a
// message's text is one string or text blocks (Claude Code itself sends a
// system message as a list on a turn's first request and as a string after).

// cacheOrder is a request as the vendor reads its prefix: every tool, every
// system block, then every message or input item, each without cache_control
// and with text-only content as one string.
func cacheOrder(t *testing.T, raw []byte) []string {
	t.Helper()
	fields := mustFields(t, raw)
	get := func(k string) []json.RawMessage {
		for _, f := range fields {
			if f.Key == k {
				if els, ok := body.Elements(f.Value); ok {
					return els
				}
				return []json.RawMessage{f.Value}
			}
		}
		return nil
	}
	var out []string
	for _, k := range []string{"instructions", "tools", "functions", "system", "messages", "input"} {
		for _, el := range get(k) {
			out = append(out, k+": "+canonical(t, el))
		}
	}
	return out
}

// canonical is el without cache_control anywhere, and a content of text
// blocks only as one string.
func canonical(t *testing.T, el json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(el, &v); err != nil {
		t.Fatalf("not JSON: %s", el)
	}
	var walk func(any) any
	walk = func(x any) any {
		switch x := x.(type) {
		case map[string]any:
			delete(x, "cache_control")
			for k, e := range x {
				x[k] = walk(e)
			}
			if c, ok := x["content"].([]any); ok {
				var b strings.Builder
				all := true
				for _, e := range c {
					m, ok := e.(map[string]any)
					if !ok || m["type"] != "text" || len(m) != 2 {
						all = false
						break
					}
					s, _ := m["text"].(string)
					b.WriteString(s)
				}
				if all {
					x["content"] = b.String()
				}
			}
			return x
		case []any:
			for i, e := range x {
				x[i] = walk(e)
			}
		}
		return x
	}
	b, _ := json.Marshal(walk(v))
	return string(b)
}

// launch makes a format's session send what a new launch of its harness
// sends: Claude Code's billing header, whose suffix differs from one launch
// to the next (2026-11-06), first in its system prompt. The other formats
// have no such part, and their requests are as they were.
func launch(s session) session {
	if s.name != "claude" {
		return s
	}
	header := func(n int, b string) string {
		return strings.Replace(b, `"system":[`, fmt.Sprintf(`"system":[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.341.%03x; cc_entrypoint=sdk-cli;"},`, n*0x9b), 1)
	}
	first, loop := s.first, s.loop
	s.first = func(n int, p string) string { return header(n, first(n, p)) }
	s.loop = func(n int, p string) string { return header(n, loop(n, p)) }
	return s
}

// playBodies plays turns 1..n of s, each a first request and a tool loop's,
// with a budget nothing is shortened under, and returns each turn's two
// requests as the vendor got them.
//
// Each turn but the first is given a note at its start, as an asked turn is
// told who asked it (run.Request.Note): it goes after the history, and the
// record holds it as given, as a runner's turn does.
func playBodies(t *testing.T, s session, n int) (firsts, lasts [][]byte) {
	t.Helper()
	src := newSource()
	r := s.newR(src)
	r.SetBudget(func() float64 { return 0.9 })
	notes := &fakeNotes{}
	r.SetNotes(notes)
	firsts, lasts = make([][]byte, n+1), make([][]byte, n+1)
	for i := 1; i <= n; i++ {
		id, p := fmt.Sprintf("t%d", i), turnPrompt(i)
		from := ""
		if i > 1 {
			plan, err := r.Base("s")
			if err != nil {
				t.Fatalf("%s %s: base: %v", s.name, id, err)
			}
			from = plan.Turn
		}
		src.addTurn(id, p, from)
		if i > 1 {
			notes.waiting = []event.Added{waitingNote(-int64(i), fmt.Sprintf("Another agent asked for this work, from session s_%d, turn t_%d.", i, i))}
		}
		send := func(req string) []byte {
			rw := r.Rewrite("s", id, []byte(req), allBetas)
			if rw.Refuse != nil {
				t.Fatalf("%s %s: refused: %+v", s.name, id, rw.Events)
			}
			if rw.Replied != nil {
				for _, e := range rw.Replied(200) {
					for _, a := range e.Added {
						src.notes = append(src.notes, store.GivenNote{Exchange: "x-" + id, Added: a})
					}
				}
			}
			if rw.Body == nil {
				return []byte(req)
			}
			return rw.Body
		}
		firsts[i] = send(s.first(i, p))
		lasts[i] = send(s.loop(i, p))
		s.add(t, src, id, "x-"+id, string(lasts[i]), i)
		src.setEnd(id, store.TurnEnd{Closed: true, ExitCode: intp(0)})
	}
	return firsts, lasts
}

// For every format: turn N+1's first request starts with turn N's last
// request, element for element, from tools to the last message.
func TestNextTurnStartsWithTheLastRequest(t *testing.T) {
	for _, s := range []session{claudeSession, codexSession, chatSession} {
		s := launch(s)
		firsts, lasts := playBodies(t, s, 4)
		if !strings.Contains(string(firsts[4]), "turn t_4.") || !strings.Contains(string(firsts[4]), "turn t_2.") {
			t.Fatalf("%s: turn 4's first request lacks its own note or turn 2's: %s", s.name, firsts[4])
		}
		for i := 1; i < 4; i++ {
			last, next := cacheOrder(t, lasts[i]), cacheOrder(t, firsts[i+1])
			if len(next) < len(last) {
				t.Fatalf("%s: turn %d's first request is shorter than turn %d's last", s.name, i+1, i)
			}
			for k := range last {
				if last[k] != next[k] {
					t.Fatalf("%s: turn %d's first request differs from turn %d's last at element %d of %d:\n got %s\nwant %s",
						s.name, i+1, i, k, len(last), next[k], last[k])
				}
			}
		}
	}
}
