package replay

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/settings"
)

func wantLeftOut(t *testing.T, what string, rw gateway.Rewrite, want event.ReplayChanged) {
	t.Helper()
	if rw.Refuse != nil || rw.Body == nil {
		t.Errorf("%s: refused or unchanged: %+v", what, rw.Events)
		return
	}
	var got event.ReplayChanged
	if rw.Changed != nil {
		got = *rw.Changed
		if got == (event.ReplayChanged{}) {
			t.Errorf("%s: an empty count, want none", what)
		}
	}
	if got != want {
		t.Errorf("%s: left out %+v, want %+v", what, got, want)
	}
}

// Each request says what replay left out of it: nothing with the betas, and
// from the request without them on, the same on every later one, though the
// turn's history was changed only once (#764).
func TestARequestSaysWhatReplayLeftOut(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	with := strings.Replace(earlierWith, `{"type":"tool_addition","tool":{"name":"mcp_x"}}]`, `{"type":"tool_addition","tool":{"name":"mcp_x"}}],"output_config":{"effort":"low"}`, 1)
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+with+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)
	wantLeftOut(t, "with the betas", r.Rewrite("s", "t2", []byte(t2Announcing), allBetas), event.ReplayChanged{})
	gone := event.ReplayChanged{AnnouncementsDropped: 2, EffortsDropped: 1, ThinkingDropped: 2} // the thinking after the announcement
	wantLeftOut(t, "without", r.Rewrite("s", "t2", []byte(t2Loop), noBetas), gone)
	wantLeftOut(t, "a later one with them", r.Rewrite("s", "t2", []byte(t2Announcing), allBetas), gone)
	other := strings.Replace(t2Loop, `"model":"claude-x"`, `"model":"claude-y"`, 1)
	gone.ThinkingDropped = 3 // each of the history's, not only those after a change
	wantLeftOut(t, "another model", New(src).Rewrite("s", "t2", []byte(other), allBetas), gone)
}

// The turn's own thinking goes when its history changed inside the turn, and
// is counted beside the history's.
func TestTheTurnsOwnThinkingIsCounted(t *testing.T) {
	own := func(req string) []byte {
		return []byte(strings.Replace(req, `{"role":"assistant","content":[`, `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"T1dO"},`, 1))
	}
	r := New(earlierToolsSource(t))
	wantLeftOut(t, "with the beta", r.Rewrite("s", "t2", own(t2Announcing), allBetas), event.ReplayChanged{})
	wantLeftOut(t, "without", r.Rewrite("s", "t2", own(t2Loop), noBetas), event.ReplayChanged{AnnouncementsDropped: 2, ThinkingDropped: 3})
}

// The standing context put back into a history that lacks it changes its first
// message, so all its thinking goes: every request of the turn says so.
func TestThinkingLeftOutForTheStandingContextIsCounted(t *testing.T) {
	bare := strings.Replace(earlierWith, reminder+`,`, "", 1)
	if bare == earlierWith {
		t.Fatal("the fixture has no standing context")
	}
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+bare+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)
	for _, what := range []string{"the first request", "the next"} {
		wantLeftOut(t, what, r.Rewrite("s", "t2", []byte(t2Loop), allBetas), event.ReplayChanged{ThinkingDropped: 3})
	}
}

// When the budget's step comes in the same turn as the standing context, the
// thinking of the turns it summarised is not counted: history.shortened tells
// of those. What is left is the thinking of the turns it kept.
func TestTheStandingContextAndTheBudgetInOneTurn(t *testing.T) {
	const last = 6 // the first turn with the standing context
	play := func(budget int) (dropped, summarised int) {
		s := claudeStandingSession(nil)
		s.model = fable
		s.add = thinkingSession(plainShape, sameModel(fable)).add
		share := 0.9
		s.budgetOf = func() float64 { return share }
		for _, f := range []*func(int, string) string{&s.first, &s.loop} {
			g := *f
			*f = func(n int, p string) string {
				req := strings.ReplaceAll(g(n, p), "claude-x", fable)
				if n < last {
					return strings.Replace(req, freshReminder+",", "", 1)
				}
				share = float64(budget) / float64(settings.ModelWindow(fable))
				return req
			}
		}
		loop := s.loop
		s.loop = func(n int, p string) string {
			return strings.Replace(loop(n, p), `"content":[{"type":"tool_use"`, `"content":[`+think(n, "a")+`,{"type":"tool_use"`, 1)
		}
		ps := s.run(t, last, budget)
		if !strings.Contains(string(joinArray(ps[last].first)), "A later process's copy.") {
			t.Fatal("the standing context was not put back")
		}
		for i := 2; i < last; i++ {
			if ps[i].changed != nil || stepOf(ps[i]) != nil {
				t.Fatalf("t%d changed its history: %+v, %+v", i, ps[i].changed, stepOf(ps[i]))
			}
		}
		if c := ps[last].changed; c != nil {
			dropped = c.ThinkingDropped
		}
		if step := stepOf(ps[last]); step != nil {
			summarised = step.TurnsSummarised
		}
		return dropped, summarised
	}
	all, none := play(1000000)
	if none != 0 || all == 0 || all%(last-1) != 0 {
		t.Fatalf("with room for all: %d dropped, %d turns summarised", all, none)
	}
	each := all / (last - 1)
	for _, c := range []struct {
		budget int
		some   bool
	}{{6000, true}, {1, false}} {
		got, n := play(c.budget)
		if n == 0 || (n < last-1) != c.some {
			t.Errorf("budget %d: %d turns summarised, not the case under test", c.budget, n)
		}
		if want := each * (last - 1 - n); got != want {
			t.Errorf("budget %d, %d turns summarised: %d thinking dropped, want %d", c.budget, n, got, want)
		}
	}
}

// A reference to a tool this turn does not offer is counted, made text or
// left out beside one that still loads.
func TestReferencesLeftOutAreCounted(t *testing.T) {
	ref := func(n string) string { return `{"type":"tool_reference","tool_name":"` + n + `"}` }
	msgs := []json.RawMessage{
		json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","content":[` + ref("gone") + `,` + ref("here") + `]}]}`),
		json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"b","content":[` + ref("gone") + `]}]}`),
		json.RawMessage(`{"role":"user","content":[{"type":"text","text":"they say \"tool_reference\" and \"thinking\""}]}`),
	}
	after, err := unreferenced(msgs, map[string]bool{"here": true})
	if err != nil {
		t.Fatal(err)
	}
	if got := missingFrom(tally(after), tally(msgs)); got == nil || *got != (event.ReplayChanged{ReferencesDropped: 2}) {
		t.Errorf("left out %+v, want 2 references", got)
	}
}

// Codex's reasoning items and a chat message's reasoning fields go for another
// model, and are counted as thinking.
func TestReasoningOfTheOtherFormatsIsCounted(t *testing.T) {
	for name, c := range map[string]struct {
		f    format
		msgs []json.RawMessage
	}{
		"codex": {codex{}, []json.RawMessage{json.RawMessage(`{"type":"reasoning","encrypted_content":"x","summary":[]}`),
			json.RawMessage(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}`)}},
		"chat": {chatCompletions{}, []json.RawMessage{json.RawMessage(`{"role":"assistant","content":"hi","reasoning":"r","reasoning_details":[]}`),
			json.RawMessage(`{"role":"user","content":"go"}`)}},
	} {
		after, err := c.f.otherModel(c.msgs)
		if err != nil {
			t.Fatal(err)
		}
		if got := missingFrom(tally(after), tally(c.msgs)); got == nil || *got != (event.ReplayChanged{ThinkingDropped: 1}) {
			t.Errorf("%s: left out %+v, want 1 thinking", name, got)
		}
	}
}

// What tally costs on a long history: it runs on the history once a turn, and
// on each request as built.
func BenchmarkTally(b *testing.B) {
	var msgs []json.RawMessage
	n := 0
	out, _ := json.Marshal(strings.Repeat("a line of output\n", 200))
	for range 500 {
		msgs = append(msgs, json.RawMessage(`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"`+strings.Repeat("QUZU", 200)+`"},{"type":"tool_use","id":"t","name":"Bash","input":{}}]}`),
			json.RawMessage(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":`+string(out)+`}]}`))
	}
	for _, m := range msgs {
		n += len(m)
	}
	b.SetBytes(int64(n))
	for b.Loop() {
		if tally(msgs).ThinkingDropped != 500 {
			b.Fatal("miscounted")
		}
	}
}
