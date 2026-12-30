package replay

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
)

// Preserved thinking (Anthropic, read 2026-11-29). Claude Fable 5.2, Mythos
// 5.2, Mythos 5.1, Fable 5.1, Opus 5.5, Sonnet 5.5 and Haiku 5.5 check each
// thinking block a request sends back against what came before it when the
// model made it. "A prefix check fails if `system`, `tools`, or an earlier
// message changed after Claude produced a block." Fable 5.2 and both Mythos
// models answer 400 ("Invalid `signature` in `thinking` block. The block is
// bound to a different conversation."); the others may.
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/prefix-checks
//
// "A change makes only the thinking that already follows it invalid. The
// thinking before it and the thinking Claude produces afterward stay valid."
// "If your code clears, shortens, or re-encodes something it already sent,
// the thinking after it becomes invalid." "Leave out the oldest blocks, the
// newest, or all of them, but none in between."
// https://platform.claude.com/docs/en/build-with-claude/preserved-thinking/change-tools-or-instructions
//
// A history step (budget.go) shortens messages the model already saw, so
// every signed block after the first changed message must be left out. These
// tests play sessions and check each request with a model of that rule.

// thinkingAt is one thinking block of a request, with what the prefix check
// compares: a digest of the messages before it and of the blocks before it in
// its own message, and the thinking block before it.
type thinkingAt struct{ key, before, prev string }

// isThinkingBlock says b holds the model's signed reasoning.
func isThinkingBlock(b json.RawMessage) bool {
	t := body.Label(b, "type")
	return t == "thinking" || t == "redacted_thinking"
}

// thinkingKey names a thinking block: its signature, or its data when it is
// redacted. Every block in these tests has a key of its own.
func thinkingKey(b json.RawMessage) string {
	if k := textOf(field(b, "signature")); k != "" {
		return k
	}
	return textOf(field(b, "data"))
}

// thinkingIn lists the thinking blocks of msgs in order.
func thinkingIn(t *testing.T, msgs []json.RawMessage) []thinkingAt {
	t.Helper()
	var out []thinkingAt
	done := sha256.New() // the messages before it, as one chained digest
	prev := ""
	for _, m := range msgs {
		blocks, _ := body.Elements(field(m, "content"))
		inside := sha256.New()
		for _, b := range blocks {
			sb, err := stripBlock(b)
			if err != nil {
				t.Fatal(err)
			}
			if isThinkingBlock(b) {
				k := thinkingKey(b)
				out = append(out, thinkingAt{k, fmt.Sprintf("%x|%s|%x", done.Sum(nil), role(m), inside.Sum(nil)), prev})
				prev = k
			}
			inside.Write(sb)
			inside.Write([]byte{0})
		}
		done.Write([]byte(stripped(t, m)))
		done.Write([]byte{0})
	}
	return out
}

// thinkingKeys is the set of keys of the thinking blocks of msgs.
func thinkingKeys(t *testing.T, msgs []json.RawMessage) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, b := range thinkingIn(t, msgs) {
		out[b.key] = true
	}
	return out
}

// prefixCheck is the documented check, as a model: it learns what each
// thinking block followed when the model made it, and fails a request that
// sends a block after anything else, or after another thinking block.
type prefixCheck struct {
	t    *testing.T
	made map[string]thinkingAt
}

// newPrefixCheck is a check that has seen no request yet.
func newPrefixCheck(t *testing.T) *prefixCheck {
	return &prefixCheck{t: t, made: map[string]thinkingAt{}}
}

// learn records the blocks of msgs that no earlier request held: the model
// made them after the messages in front of them.
func (c *prefixCheck) learn(msgs []json.RawMessage) {
	c.t.Helper()
	for _, b := range thinkingIn(c.t, msgs) {
		if _, ok := c.made[b.key]; !ok {
			c.made[b.key] = b
		}
	}
}

// verify fails t for each thinking block of msgs, a request, that follows
// something other than what it followed when it was made.
func (c *prefixCheck) verify(what string, msgs []json.RawMessage) {
	c.t.Helper()
	for _, b := range thinkingIn(c.t, msgs) {
		was, ok := c.made[b.key]
		switch {
		case !ok:
			c.t.Errorf("%s: thinking block %s was never made", what, b.key)
		case b.before != was.before:
			c.t.Errorf("%s: thinking block %s follows messages that changed after the model made it: the prefix check fails", what, b.key)
		case b.prev != was.prev:
			c.t.Errorf("%s: thinking block %s follows thinking block %q, the model made it after %q: a block between was left out", what, b.key, b.prev, was.prev)
		}
	}
}

// think, redacted and toolUse are the content blocks of a model's reply.
func think(n int, tag string) string {
	return fmt.Sprintf(`{"type":"thinking","thinking":"","signature":"SIG%02d%s"}`, n, tag)
}

func redacted(n int, tag string) string {
	return fmt.Sprintf(`{"type":"redacted_thinking","data":"RED%02d%s"}`, n, tag)
}

// said is a text block.
func said(text string) string { return `{"type":"text","text":` + jsonQuote(text) + `}` }

func toolUse(n int, input string) string {
	return fmt.Sprintf(`{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":%s}}`, n, jsonQuote(input))
}

// thinkingShape is what the model says each turn: turn the reply to the
// turn's first request, which ends in a tool call; reply the reply that ends
// the turn. in and out are the tool's input and result.
type thinkingShape struct {
	name    string
	turn    func(n int) []string
	reply   func(n int) []string
	in, out string
}

var (
	plainShape = thinkingShape{
		name:  "thinking",
		turn:  func(n int) []string { return []string{think(n, "a"), toolUse(n, bigIn)} },
		reply: func(n int) []string { return []string{think(n, "r"), said(fmt.Sprintf("Done with turn %d.", n))} },
		in:    bigIn, out: bigOut,
	}
	redactedShape = thinkingShape{
		name:  "redacted_thinking",
		turn:  func(n int) []string { return []string{redacted(n, "a"), toolUse(n, bigIn)} },
		reply: func(n int) []string { return []string{redacted(n, "r"), said(fmt.Sprintf("Done with turn %d.", n))} },
		in:    bigIn, out: bigOut,
	}
	// Two thinking blocks with no other block between them are checked
	// together; a text block between two others splits a run.
	interleavedShape = thinkingShape{
		name: "interleaved",
		turn: func(n int) []string {
			return []string{think(n, "a"), think(n, "b"), said("let me look"), toolUse(n, bigIn)}
		},
		reply: func(n int) []string {
			return []string{think(n, "c"), said("first"), redacted(n, "d"), said(fmt.Sprintf("Done with turn %d.", n))}
		},
		in: bigIn, out: bigOut,
	}
	thinkingOnlyShape = thinkingShape{
		name:  "thinking only reply",
		turn:  func(n int) []string { return []string{think(n, "a"), toolUse(n, bigIn)} },
		reply: func(n int) []string { return []string{think(n, "r")} },
		in:    bigIn, out: bigOut,
	}
	resultsOnlyShape = thinkingShape{
		name:  "results only",
		turn:  func(n int) []string { return []string{think(n, "a"), toolUse(n, "ls")} },
		reply: func(n int) []string { return []string{think(n, "r"), said(fmt.Sprintf("Done with turn %d.", n))} },
		in:    "ls", out: bigOut,
	}
	inputsOnlyShape = thinkingShape{
		name:  "inputs only",
		turn:  func(n int) []string { return []string{think(n, "a"), toolUse(n, bigIn)} },
		reply: func(n int) []string { return []string{think(n, "r"), said(fmt.Sprintf("Done with turn %d.", n))} },
		in:    bigIn, out: "ok",
	}
)

// modelFor is the model turn n asks for.
type modelFor func(n int) string

// sameModel is every turn on the one model m.
func sameModel(m string) modelFor { return func(int) string { return m } }

const fable = "claude-fable-5-2"

// thinkingSession is Claude Code's session with a thinking block in what the
// model says, each of them with a key of its own.
func thinkingSession(sh thinkingShape, model modelFor) session {
	s := claudeSession
	s.model = fable
	s.first = func(n int, p string) string { return strings.ReplaceAll(t2First(p), "claude-x", model(n)) }
	s.loop = func(n int, p string) string {
		return `{"model":"` + model(n) + `","messages":[` +
			`{"role":"user","content":[` + reminder + `,{"type":"text","text":` + jsonQuote(p) + `}]},` +
			`{"role":"system","content":"` + sys2 + `"},` +
			`{"role":"assistant","content":[` + strings.Join(sh.turn(n), ",") + `]},` +
			fmt.Sprintf(`{"role":"user","content":[{"tool_use_id":"toolu_%d","type":"tool_result","content":%s,"is_error":false}]}`, n, jsonQuote(sh.out)) +
			`],` + top + `,"stream":true}`
	}
	s.add = func(t *testing.T, src *fakeSource, turn, x, req string, n int) {
		src.addCall(t, turn, x, req, `{"role":"assistant","content":[`+strings.Join(sh.reply(n), ",")+`]}`, "end_turn")
	}
	return s
}

// playThinking plays n turns on a budget and checks every request against
// the prefix check as it goes: a turn's own first request, then the thinking
// it made, then its tool loop request.
func playThinking(t *testing.T, s session, sh thinkingShape, n, budget int) []played {
	t.Helper()
	ps := s.run(t, n, budget)
	chk := newPrefixCheck(t)
	turn := func(i int, loop []json.RawMessage) {
		chk.learn(loop)
		chk.verify(fmt.Sprintf("%s t%d loop request", sh.name, i), loop)
		chk.learn(append(append([]json.RawMessage{}, loop...),
			json.RawMessage(`{"role":"assistant","content":[`+strings.Join(sh.reply(i), ",")+`]}`)))
	}
	turn(1, mustElements(t, field([]byte(s.loop(1, turnPrompt(1))), s.key)))
	for i := 2; i <= n; i++ {
		chk.verify(fmt.Sprintf("%s t%d first request", sh.name, i), ps[i].first)
		turn(i, ps[i].loop)
	}
	return ps
}

// stepTurns lists the turns that took a history step.
func stepTurns(ps []played) []int {
	var out []int
	for i, p := range ps {
		for _, e := range p.events {
			if e.Kind == event.HistoryShortened {
				out = append(out, i)
			}
		}
	}
	return out
}

// stepOf is the history step a played turn took, or nil.
func stepOf(p played) *event.HistoryStep {
	for _, e := range p.events {
		if e.Kind == event.HistoryShortened {
			return e.History
		}
	}
	return nil
}

// keepsWhatItMade asserts that each turn that took no step carries every
// thinking block the turn before it sent: nothing is left out without a
// change before it.
func keepsWhatItMade(t *testing.T, name string, ps []played) {
	t.Helper()
	for i := 3; i < len(ps); i++ {
		if stepOf(ps[i]) != nil {
			continue
		}
		have := thinkingKeys(t, ps[i].first)
		for k := range thinkingKeys(t, ps[i-1].loop) {
			if !have[k] {
				t.Errorf("%s t%d: no step, but thinking block %s of the turn before is gone", name, i, k)
			}
		}
	}
}

// A step shortens messages the model already saw, and the signed thinking
// after them goes, in every shape a model's words take. The turn after a step
// that takes none keeps the thinking made after the step.
func TestThinkingAfterAStepIsLeftOut(t *testing.T) {
	for _, sh := range []thinkingShape{plainShape, redactedShape, interleavedShape, thinkingOnlyShape} {
		t.Run(sh.name, func(t *testing.T) {
			s := thinkingSession(sh, sameModel(fable))
			ps := playThinking(t, s, sh, 16, 12000)
			steps := stepTurns(ps)
			if len(steps) < 2 {
				t.Fatalf("%d steps, want at least 2", len(steps))
			}
			keepsWhatItMade(t, sh.name, ps)
			// A turn after a step takes none and holds what the step turn made.
			after := steps[0] + 1
			if stepOf(ps[after]) != nil {
				t.Fatalf("t%d took a step, want the first step's next turn to take none", after)
			}
			var made string
			for k := range thinkingKeys(t, ps[steps[0]].loop) {
				if strings.HasPrefix(k, fmt.Sprintf("SIG%02d", steps[0])) || strings.HasPrefix(k, fmt.Sprintf("RED%02d", steps[0])) {
					made = k
				}
			}
			if made == "" {
				t.Fatalf("the step turn t%d made no thinking", steps[0])
			}
			if !thinkingKeys(t, ps[after].first)[made] {
				t.Errorf("t%d: thinking block %s, made after the step at t%d, was left out", after, made, steps[0])
			}
			// A reply left with nothing is a note, not a gap: the API
			// refuses a system message right before a user message.
			for i := 2; i < len(ps); i++ {
				for _, req := range [][]json.RawMessage{ps[i].first, ps[i].loop} {
					for j := 0; j+1 < len(req); j++ {
						if role(req[j]) == "system" && role(req[j+1]) == "user" {
							t.Fatalf("t%d: message %d is a system message right before a user message", i, j)
						}
					}
				}
			}
			// Whichever note stands in for it: this one, or the one for an
			// empty reply when that is in the history too.
			if sh.name == thinkingOnlyShape.name && !strings.Contains(string(joinArray(ps[steps[0]].first)), notePrefix) {
				t.Errorf("t%d: the reply that held only reasoning is not a note", steps[0])
			}
		})
	}
}

// Only a change leaves thinking out, and only what follows it. A step that
// shortens tool results only changes the first of them, in turn 1's user
// message: the thinking in turn 1's assistant message comes before it and
// stays, and every later block goes, the newest turns' too, since the run
// must be unbroken.
func TestThinkingBeforeTheChangeStays(t *testing.T) {
	s := thinkingSession(resultsOnlyShape, sameModel(fable))
	ps := playThinking(t, s, resultsOnlyShape, 24, 40000)
	steps := stepTurns(ps)
	if len(steps) == 0 {
		t.Fatal("no step")
	}
	i := steps[0]
	if st := stepOf(ps[i]); st.ResultsShortened == 0 || st.InputsShortened != 0 || st.TurnsSummarised != 0 {
		t.Fatalf("step %+v, want results only", st)
	}
	have := thinkingKeys(t, ps[i].first)
	if !have["SIG01a"] {
		t.Errorf("t%d: turn 1's thinking comes before the first change and was left out: %v", i, have)
	}
	if have["SIG01r"] {
		t.Errorf("t%d: turn 1's reply comes after the changed result and its thinking stayed", i)
	}
	for k := 2; k < i; k++ {
		if have[fmt.Sprintf("SIG%02da", k)] || have[fmt.Sprintf("SIG%02dr", k)] {
			t.Errorf("t%d: turn %d's thinking comes after the first change and stayed", i, k)
		}
	}
}

// A step that changes only a tool call's input changes an assistant message:
// the thinking in that message goes with the later blocks (the docs count a
// change in a message's own text before a block, and which block of the
// message moved is not worth telling).
func TestThinkingOfTheChangedAssistantMessageGoes(t *testing.T) {
	s := thinkingSession(inputsOnlyShape, sameModel(fable))
	ps := playThinking(t, s, inputsOnlyShape, 24, 20000)
	steps := stepTurns(ps)
	if len(steps) == 0 {
		t.Fatal("no step")
	}
	i := steps[0]
	if st := stepOf(ps[i]); st.InputsShortened == 0 || st.ResultsShortened != 0 || st.TurnsSummarised != 0 {
		t.Fatalf("step %+v, want inputs only", st)
	}
	for _, k := range []string{"SIG01a", "SIG01r"} {
		if thinkingKeys(t, ps[i].first)[k] {
			t.Errorf("t%d: %s is in the message the step changed and stayed", i, k)
		}
	}
}

// A step on the only earlier turn, and a summary that takes every turn: the
// turns made after hold their own thinking, nothing of the summarised turns.
func TestThinkingWhenTheStepTakesTheNewestOrEveryTurn(t *testing.T) {
	s := thinkingSession(plainShape, sameModel(fable))
	ps := playThinking(t, s, plainShape, 3, 2500)
	st := stepOf(ps[2])
	if st == nil || !st.NewestShortened || st.ResultsShortened != 1 || st.InputsShortened != 0 {
		t.Fatalf("t2 step %+v, want the newest turn's result shortened", st)
	}
	// Its result is the first change: the thinking before it, in turn 1's
	// assistant message, stays; the reply's goes.
	if k := thinkingKeys(t, ps[2].first); len(k) != 1 || !k["SIG01a"] {
		t.Errorf("t2: thinking %v, want only SIG01a, which comes before the changed result", k)
	}

	ps = playThinking(t, s, plainShape, 8, 600)
	summarised := false
	for i := 2; i < len(ps); i++ {
		st := stepOf(ps[i])
		if st == nil {
			t.Fatalf("t%d: no step on a budget of 600 tokens", i)
		}
		summarised = summarised || st.TurnsSummarised > 0
		if k := thinkingKeys(t, ps[i].first); len(k) != 0 {
			t.Errorf("t%d: every earlier turn was changed, thinking left: %v", i, k)
		}
	}
	if !summarised {
		t.Fatal("no step took a turn into the summary")
	}
}

// Steps on consecutive turns: each drops from its own change, what is out
// stays out, and the check holds at every turn.
func TestThinkingAcrossConsecutiveSteps(t *testing.T) {
	s := thinkingSession(plainShape, sameModel(fable))
	ps := playThinking(t, s, plainShape, 10, 5000)
	run, best := 0, 0
	for i := 2; i < len(ps); i++ {
		if stepOf(ps[i]) != nil {
			run++
			best = max(best, run)
		} else {
			run = 0
		}
	}
	if best < 3 {
		t.Fatalf("%d steps in a row, want at least 3", best)
	}
}

// Under the budget nothing is changed and nothing is left out.
func TestThinkingStaysWhenThereIsNoStep(t *testing.T) {
	s := thinkingSession(plainShape, sameModel(fable))
	ps := playThinking(t, s, plainShape, 5, 1000000)
	if len(stepTurns(ps)) != 0 {
		t.Fatal("a step under the budget")
	}
	have := thinkingKeys(t, ps[5].first)
	for k := 1; k < 5; k++ {
		for _, tag := range []string{"a", "r"} {
			if key := fmt.Sprintf("SIG%02d%s", k, tag); !have[key] {
				t.Errorf("t5: %s was left out under the budget", key)
			}
		}
	}
}

// A request to another model than the history's gets none of it (otherModel,
// which already did), whatever the step did; the turn that goes back holds.
func TestThinkingAcrossAModelSwitchAfterAStep(t *testing.T) {
	s := thinkingSession(plainShape, func(n int) string {
		if n == 8 {
			return "claude-sonnet-5-5"
		}
		return fable
	})
	ps := playThinking(t, s, plainShape, 10, 12000)
	if len(stepTurns(ps)) == 0 {
		t.Fatal("no step")
	}
	for k := range thinkingKeys(t, ps[8].first) {
		t.Errorf("t8 (another model): thinking block %s was sent", k)
	}
}

// Claude Code's standing context put back into a history that lacks it
// (withStanding) edits the first message, before every thinking block.
func TestThinkingAfterTheStandingContextIsPutBack(t *testing.T) {
	s := claudeStandingSession(nil)
	base := thinkingSession(plainShape, sameModel(fable))
	s.model = fable
	s.paired = base.paired
	s.add = base.add
	for _, f := range []*func(int, string) string{&s.first, &s.loop} {
		g := *f
		*f = func(n int, p string) string { return strings.ReplaceAll(g(n, p), "claude-x", fable) }
	}
	loop := s.loop
	s.loop = func(n int, p string) string {
		return strings.Replace(loop(n, p), `"content":[{"type":"tool_use"`, `"content":[`+think(n, "a")+`,{"type":"tool_use"`, 1)
	}
	ps := playThinking(t, s, plainShape, 4, 1000000)
	if len(stepTurns(ps)) != 0 {
		t.Fatal("a step: the budget should not matter here")
	}
	if !strings.Contains(string(ps[2].first[0]), "A later process's copy.") {
		t.Fatal("the context was not put back, so this is not the case under test")
	}
}

// A tool_reference in a history tool_result for a tool this turn does not
// offer becomes text (unreferenced), an edit of an earlier message.
func TestThinkingAfterAnUnreferencedTool(t *testing.T) {
	s := thinkingSession(plainShape, sameModel(fable))
	s.loop = func(n int, p string) string {
		return `{"model":"` + fable + `","messages":[` +
			`{"role":"user","content":[` + reminder + `,{"type":"text","text":` + jsonQuote(p) + `}]},` +
			`{"role":"system","content":"` + sys2 + `"},` +
			`{"role":"assistant","content":[` + think(n, "a") + fmt.Sprintf(`,{"type":"tool_use","id":"toolu_s%d","name":"ToolSearch","input":{"query":"x"}}]},`, n) +
			fmt.Sprintf(`{"role":"user","content":[{"tool_use_id":"toolu_s%d","type":"tool_result","content":[{"type":"tool_reference","tool_name":"mcp__gone"}]}]},`, n) +
			`{"role":"assistant","content":[` + think(n, "b") + `,` + toolUse(n, "ls") + `]},` +
			fmt.Sprintf(`{"role":"user","content":[{"tool_use_id":"toolu_%d","type":"tool_result","content":"ok","is_error":false}]}`, n) +
			`],` + top + `,"stream":true}`
	}
	ps := playThinking(t, s, plainShape, 3, 1000000)
	if !strings.Contains(string(joinArray(ps[2].first)), "was loaded in an earlier turn") {
		t.Fatal("the reference was not made text, so this is not the case under test")
	}
}

// Each agent's session goes on through history steps, with a shell turn (a
// "!" line) between two of its turns, as a change to how history is built
// needs (AGENTS.md). On Claude every request passes the prefix check, and a
// turn that takes no step keeps the thinking made before it. Codex's
// reasoning items and OpenCode's reasoning fields stay as the vendor sent
// them: OpenAI documents that the API drops a reasoning item after a changed
// prefix, not that the request fails
// (developers.openai.com/api/docs/guides/reasoning, read 2026-11-29), and the
// Chat Completions format has no such rule.
func TestReasoningThroughStepsInEachAgent(t *testing.T) {
	codexReasoning := func(n int) string {
		return fmt.Sprintf(`{"type":"reasoning","id":"rs_%d","summary":[],"encrypted_content":"ENC%02d"}`, n, n)
	}
	codex := codexSession
	codexLoop := codex.loop
	codex.loop = func(n int, p string) string {
		return strings.Replace(codexLoop(n, p), `{"type":"function_call"`, codexReasoning(n)+`,{"type":"function_call"`, 1)
	}
	chatReasoning := func(n int) string { return fmt.Sprintf(`"reasoning_content":"ENC%02d"`, n) }
	chat := chatSession
	chatLoop := chat.loop
	chat.loop = func(n int, p string) string {
		return strings.Replace(chatLoop(n, p), `"role":"assistant","content":"","tool_calls"`,
			`"role":"assistant","content":"",`+chatReasoning(n)+`,"tool_calls"`, 1)
	}
	for _, tc := range []struct {
		s session
		// kept is turn n's reasoning as the turn after it must carry it;
		// nil for Claude, which the prefix check holds instead.
		kept func(n int) string
	}{
		{thinkingSession(plainShape, sameModel(fable)), nil},
		{codex, codexReasoning},
		{chat, chatReasoning},
	} {
		t.Run(tc.s.name, func(t *testing.T) {
			tc.s.ranAfter = 6
			var ps []played
			if tc.kept == nil {
				ps = playThinking(t, tc.s, plainShape, 16, 12000)
				keepsWhatItMade(t, tc.s.name, ps)
			} else {
				ps = tc.s.run(t, 16, 12000)
				for i := 2; i < len(ps); i++ {
					if !strings.Contains(string(joinArray(ps[i].first)), tc.kept(i-1)) {
						t.Errorf("t%d: the reasoning of the turn before is not as the vendor sent it", i)
					}
				}
			}
			if len(stepTurns(ps)) < 2 {
				t.Fatal("fewer than 2 steps")
			}
			if !strings.Contains(string(joinArray(ps[7].first)), "$ go test ./...") {
				t.Fatal("t7 does not carry the shell turn, so this is not the case under test")
			}
		})
	}
}

// A turn's own replies were made after the history its earlier requests sent.
// When a later request of the turn sends another history, because a tool the
// history's ToolSearch loaded is offered again or no longer, or because the
// model changed, they follow a prefix that is gone: the turn's own thinking is
// left out from that request to the end of the turn ("Once a block is out,
// keep it out", change-tools-or-instructions, read 2026-12-05). The thinking
// in the history after the reference is judged against the history as the
// model saw it, as before: valid again once the reference is back.
func TestThinkingWhenTheHistoryChangesInATurn(t *testing.T) {
	const (
		env      = `# Environment\nenv\n\nToday's date is d.`
		ref      = `{"type":"tool_reference","tool_name":"mcp__example__read"}`
		bare     = `[{"name":"Bash","input_schema":{}},{"name":"ToolSearch","input_schema":{}}]`
		loaded   = `[{"name":"Bash","input_schema":{}},{"name":"ToolSearch","input_schema":{}},{"name":"mcp__example__read","input_schema":{},"defer_loading":true}]`
		oldReply = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"OLD"},{"type":"text","text":"I read the earlier tool result."}]}`
	)
	type request struct {
		offered bool   // the tool the history's reference names is among the request's tools
		model   string // "" is the history's model
		want    []string
	}
	for _, tc := range []struct {
		name string
		reqs []request
	}{
		{"the tool is offered every time", []request{{true, "", []string{"OLD"}}, {true, "", []string{"OLD", "CUR0"}}, {true, "", []string{"OLD", "CUR0", "CUR1"}}}},
		{"the tool is missing every time", []request{{false, "", nil}, {false, "", []string{"CUR0"}}, {false, "", []string{"CUR0", "CUR1"}}}},
		{"the tool comes back", []request{{false, "", nil}, {true, "", []string{"OLD"}}}},
		{"the tool goes", []request{{true, "", []string{"OLD"}}, {false, "", nil}}},
		{"the tool comes back and goes again", []request{{false, "", nil}, {true, "", []string{"OLD"}}, {false, "", nil}}},
		{"the tool goes and comes back", []request{{true, "", []string{"OLD"}}, {false, "", nil}, {true, "", []string{"OLD"}}}},
		{"the tool comes back and stays", []request{{false, "", nil}, {true, "", []string{"OLD"}}, {true, "", []string{"OLD"}}}},
		{"the model changes", []request{{true, "", []string{"OLD"}}, {true, "claude-y", nil}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := func(offered bool) string {
				if offered {
					return loaded
				}
				return bare
			}
			src := newSource()
			src.addTurn("t1", "read", "")
			earlier := `{"model":"claude-x","messages":[` +
				`{"role":"user","content":[{"type":"text","text":"read"}]},` +
				`{"role":"system","content":"` + env + `"},` +
				`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_search","name":"ToolSearch","input":{}}]},` +
				`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_search","content":[` + ref + `]}]}],` +
				`"tools":` + loaded + `,"stream":true}`
			src.addCall(t, "t1", "x1", earlier, oldReply, "end_turn")
			src.addTurn("t2", "continue", "t1")
			chk := newPrefixCheck(t)
			chk.learn(append(mustElements(t, field([]byte(earlier), "messages")), json.RawMessage(oldReply)))
			r := New(src)
			var own []string // the turn's replies and their results, as Claude Code sends them back
			for i, q := range tc.reqs {
				model := "claude-x"
				if q.model != "" {
					model = q.model
				}
				what := fmt.Sprintf("request %d", i+1)
				rw := r.Rewrite("s", "t2", []byte(`{"model":"`+model+`","messages":[`+
					`{"role":"user","content":[{"type":"text","text":"continue"}]},`+
					`{"role":"system","content":"`+env+`"}`+strings.Join(append([]string{""}, own...), ",")+
					`],"tools":`+tools(q.offered)+`,"stream":true}`), allBetas)
				if rw.Refuse != nil || rw.Body == nil {
					t.Fatalf("%s: refused or not replayed: %+v", what, rw.Events)
				}
				msgs := mustElements(t, field(rw.Body, "messages"))
				chk.verify(what, msgs)
				var got []string
				for _, b := range thinkingIn(t, msgs) {
					got = append(got, b.key)
				}
				if fmt.Sprint(got) != fmt.Sprint(q.want) {
					t.Errorf("%s: thinking sent %v, want %v", what, got, q.want)
				}
				reply := fmt.Sprintf(`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"CUR%d"},{"type":"text","text":"step %d"},{"type":"tool_use","id":"toolu_%d","name":"Bash","input":{"command":"pwd"}}]}`, i, i, i)
				chk.learn(append(append([]json.RawMessage{}, msgs...), json.RawMessage(reply)))
				own = append(own, reply, fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_%d","content":"folder"}]}`, i))
			}
		})
	}
}
