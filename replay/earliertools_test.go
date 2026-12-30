package replay

import (
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/store"
)

// An earlier process's tool_addition and tool_removal blocks in the replayed
// history, and a turn whose requests do not all carry the inline-tools beta
// (sameModel, #372).

// What a request says of its betas: Claude Code's usual ones, and none, as its
// last fallback call.
var (
	allBetas = gateway.Betas{InlineTools: true, TurnControl: true}
	noBetas  = gateway.Betas{}
)

const (
	// The earlier turn as it was sent: thinking before the first
	// announcement and after it, and a message of a tool_removal alone.
	earlierHead = `{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},` +
		`{"role":"system","content":"` + sys1 + `"},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"QkVGT1JF"},{"type":"text","text":"Going."}]},` +
		`{"role":"user","content":[{"type":"text","text":"go on"}]},`
	earlierWith = earlierHead +
		`{"role":"system","content":[{"type":"text","text":"connected"},{"type":"tool_addition","tool":{"name":"mcp_x"}}]},` +
		`{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"QUZURVI="},{"type":"text","text":"Still going."}]},` +
		`{"role":"user","content":[{"type":"text","text":"and on"}]},` +
		`{"role":"system","content":[{"type":"tool_removal","name":"mcp_x"}]}`
	historyWith = earlierWith + `,` + t1Reply
	// The same history without the blocks, nor the thinking after them.
	historyWithout = earlierHead +
		`{"role":"system","content":"connected"},` +
		`{"role":"assistant","content":[{"type":"text","text":"Still going."}]},` +
		`{"role":"user","content":[{"type":"text","text":"and on"}]},` +
		`{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]}`

	ownAnnouncement = `{"type":"tool_addition","tool":{"name":"mcp_y"}}`
)

// t2Announcing is turn 2's tool-loop request from a process that announces a
// tool in its first system message; t2AnnouncingLate, in a later one.
var (
	t2Announcing = strings.Replace(t2Loop, `{"role":"system","content":"`+sys2+`"}`,
		`{"role":"system","content":[{"type":"text","text":"`+sys2+`"},`+ownAnnouncement+`]}`, 1)
	t2AnnouncingLate = strings.Replace(t2Loop, `]}`+`],`+top, `]},{"role":"system","content":[`+ownAnnouncement+`]}],`+top, 1)
)

func earlierToolsSource(t *testing.T) *fakeSource {
	t.Helper()
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+earlierWith+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	return src
}

// historyOf is the history a request of turn 2 was sent with: every message
// in front of the turn's prompt. beta says the request carries the
// inline-tools beta.
func historyOf(t *testing.T, r *Replayer, req string, beta bool) string {
	t.Helper()
	rw := r.Rewrite("s", "t2", []byte(req), gateway.Betas{InlineTools: beta, TurnControl: true})
	if rw.Refuse != nil || rw.Body == nil {
		t.Errorf("refused or unchanged: %+v", rw.Events)
		return ""
	}
	hist, _, ok := strings.Cut(field2(t, rw.Body, "messages"), `,{"role":"user","content":"which word?"}`)
	if !ok {
		t.Errorf("no prompt in %s", rw.Body)
	}
	var msgs []json.RawMessage
	if err := json.Unmarshal([]byte(hist+"]"), &msgs); err != nil || len(msgs) != rw.Replayed {
		t.Errorf("replayed %d, sent %d messages of history (%v)", rw.Replayed, len(msgs), err)
	}
	return strings.TrimPrefix(hist, "[")
}

func wantHistory(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s\n got %s\nwant %s", what, got, want)
	}
}

// The order seen live on 2026-12-24 (Claude Code 2.1.355): eight requests
// carried the beta and were refused for another reason, and the ninth did not
// carry it. From the ninth on the blocks are out, also when a later request
// carries the beta again.
func TestEarlierToolsGoWhenALaterRequestHasNoBeta(t *testing.T) {
	r := New(earlierToolsSource(t))
	for range 8 {
		wantHistory(t, "a request with the beta", historyOf(t, r, t2Announcing, true), historyWith)
	}
	wantHistory(t, "the request without", historyOf(t, r, t2Loop, false), historyWithout)
	wantHistory(t, "a later one with it", historyOf(t, r, t2Announcing, true), historyWithout)
	wantHistory(t, "a later one without", historyOf(t, r, t2Loop, false), historyWithout)
}

// A request that carries the beta and announces nothing, as a turn's first is
// before its connectors are up, keeps the history byte for byte: the API
// answered 169 such calls 200 (the record, 2026-12-04 to 12-24), and their
// history was in its cache. So does every later request of the turn,
// whatever it announces.
func TestEarlierToolsStayWithTheBetaWhateverIsAnnounced(t *testing.T) {
	if t2AnnouncingLate == t2Loop || t2Announcing == t2Loop {
		t.Fatal("the fixtures announce nothing")
	}
	r := New(earlierToolsSource(t))
	// The first request puts a breakpoint on the history's last message.
	firstWith := strings.Replace(historyWith, t1Reply, t1ReplyBP, 1)
	wantHistory(t, "the first request", historyOf(t, r, t2First("which word?"), true), firstWith)
	for _, req := range []string{t2Loop, t2AnnouncingLate, t2Announcing, t2Loop} {
		wantHistory(t, "a later request", historyOf(t, r, req, true), historyWith)
	}
}

// Without the beta the earlier blocks go, whatever the request announces: the
// header decides, not the messages. A later request with the beta sends the
// same history.
func TestEarlierToolsGoFromTheFirstRequestWithoutTheBeta(t *testing.T) {
	for _, first := range []string{t2Loop, t2Announcing} {
		r := New(earlierToolsSource(t))
		wantHistory(t, "the first request", historyOf(t, r, first, false), historyWithout)
		wantHistory(t, "a later one with the beta", historyOf(t, r, t2AnnouncingLate, true), historyWithout)
	}
}

// A tool_removal needs the beta as a tool_addition does: a history that holds
// a removal alone loses it too.
func TestAnEarlierToolRemovalAloneGoes(t *testing.T) {
	const (
		head    = `{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},{"role":"system","content":"` + sys1 + `"}`
		removal = `,{"role":"assistant","content":[{"type":"text","text":"Going."}]},{"role":"user","content":[{"type":"text","text":"go on"}]},{"role":"system","content":[{"type":"tool_removal","name":"mcp_x"}]}`
	)
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+head+removal+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)
	wantHistory(t, "with the beta", historyOf(t, r, t2Loop, true), head+removal+`,`+t1Reply)
	wantHistory(t, "without", historyOf(t, r, t2Loop, false), head+
		`,{"role":"assistant","content":[{"type":"text","text":"Going."}]},{"role":"user","content":[{"type":"text","text":"go on"}]}`+
		`,{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]}`)
}

// Turn 3 is built from turn 2 as it was sent, without the blocks: they do not
// come back with the beta, and the thinking turn 2 made after that history
// stays, byte for byte.
func TestATurnAfterOneWithoutTheEarlierTools(t *testing.T) {
	const reply = `{"role":"assistant","content":[{"type":"thinking","thinking":"","signature":"VDJUSElOSw=="},{"type":"text","text":"kiwi"}]}`
	src := earlierToolsSource(t)
	sent := New(src).Rewrite("s", "t2", []byte(t2Loop), noBetas)
	src.addCall(t, "t2", "x-2", string(sent.Body), reply, "end_turn")
	src.addTurn("t3", "and again?", "t2")
	third := New(src).Rewrite("s", "t3", []byte(strings.Replace(t2Loop, "which word?", "and again?", 1)), allBetas)
	if third.Refuse != nil || third.Body == nil {
		t.Fatalf("refused or unchanged: %+v", third.Events)
	}
	got, _, _ := strings.Cut(field2(t, third.Body, "messages"), `,{"role":"user","content":"and again?"}`)
	wantHistory(t, "turn 3", strings.TrimPrefix(got, "["), historyWithout+
		`,{"role":"user","content":"which word?"},{"role":"system","content":"`+cut2+`"},`+
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{},"caller":{"type":"direct"}}]},`+
		`{"role":"user","content":[{"tool_use_id":"toolu_2","type":"tool_result","content":"x","is_error":false}]},`+reply)
}

// The thinking the turn itself made after the history with the blocks goes
// with them, and stays out.
func TestTheTurnsOwnThinkingGoesWithTheEarlierTools(t *testing.T) {
	const own = `{"type":"thinking","thinking":"","signature":"T1dO"}`
	r := New(earlierToolsSource(t))
	with := func(req string) string {
		return strings.Replace(req, `{"role":"assistant","content":[`, `{"role":"assistant","content":[`+own+`,`, 1)
	}
	for i, tc := range []struct {
		req        string
		beta, kept bool
	}{{with(t2Announcing), true, true}, {with(t2Loop), false, false}, {with(t2Announcing), true, false}} {
		rw := r.Rewrite("s", "t2", []byte(tc.req), gateway.Betas{InlineTools: tc.beta, TurnControl: true})
		if rw.Refuse != nil || strings.Contains(string(rw.Body), own) != tc.kept {
			t.Errorf("request %d: the turn's own thinking kept is not %v: %s", i+1, tc.kept, rw.Body)
		}
	}
}

// A request to another model is otherModel's, and changes nothing for the
// turn's requests to the model that made the history.
func TestAnotherModelsRequestLeavesTheEarlierTools(t *testing.T) {
	r := New(earlierToolsSource(t))
	wantHistory(t, "before", historyOf(t, r, t2Announcing, true), historyWith)
	other := historyOf(t, r, strings.Replace(t2Loop, `"model":"claude-x"`, `"model":"claude-y"`, 1), false)
	if strings.Contains(other, "mcp_x") || strings.Contains(other, `"thinking"`) {
		t.Errorf("another model was sent %s", other)
	}
	wantHistory(t, "after", historyOf(t, r, t2Announcing, true), historyWith)
}

// The blocks go after the budget's fit: its step stays, is recorded once, and
// the history is only smaller.
func TestEarlierToolsGoFromAFittedHistory(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	long := strings.Replace(earlierWith, `{"role":"user","content":[{"type":"text","text":"and on"}]}`,
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_9","name":"Bash","input":{}}]},`+
			`{"role":"user","content":[{"tool_use_id":"toolu_9","type":"tool_result","content":"`+strings.Repeat("word ", 4000)+`"}]}`, 1)
	src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+long+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
	src.addTurn("t2", "which word?", "t1")
	r := New(src)
	r.SetBudget(func() float64 { return 0.002 })
	size := func() (n int) {
		for _, m := range r.fits[[2]string{"s", "t2"}].messages {
			n += approxTokens(m)
		}
		return n
	}
	first := r.Rewrite("s", "t2", []byte(t2Announcing), allBetas)
	if len(first.Events) == 0 || first.Events[0].Kind != event.HistoryShortened || !strings.Contains(string(first.Body), "mcp_x") {
		t.Fatalf("the first request took no step, or lost the blocks: %+v", first.Events)
	}
	before := size()
	second := r.Rewrite("s", "t2", []byte(t2Loop), noBetas)
	for _, e := range second.Events {
		if e.Kind == event.HistoryShortened {
			t.Error("the step was recorded again")
		}
	}
	if s := string(second.Body); second.Refuse != nil || strings.Contains(s, "mcp_x") || strings.Contains(s, strings.Repeat("word ", 100)) {
		t.Errorf("the blocks or the shortened result are in the second request")
	}
	if after := size(); after >= before || after > first.Events[0].History.BudgetTokens {
		t.Errorf("%d tokens after, %d before, budget %d", after, before, first.Events[0].History.BudgetTokens)
	}
}

// slowSource holds the first read of turn 1's calls until release closes.
type slowSource struct {
	*fakeSource
	reads            atomic.Int32
	reading, release chan struct{}
}

func (s *slowSource) TurnCalls(session, turn string) ([]store.Call, error) {
	if turn == "t1" && s.reads.Add(1) == 1 {
		close(s.reading)
		<-s.release
	}
	return s.fakeSource.TurnCalls(session, turn)
}

// Two requests at once: one with the beta is still building the history when
// one without has taken the blocks out. The first never puts them
// back.
func TestEarlierToolsStayOutOfARequestAtTheSameTime(t *testing.T) {
	src := &slowSource{fakeSource: earlierToolsSource(t), reading: make(chan struct{}), release: make(chan struct{})}
	r := New(src)
	slow := make(chan string)
	go func() { slow <- historyOf(t, r, t2Announcing, true) }()
	<-src.reading
	wantHistory(t, "the request without the beta", historyOf(t, r, t2Loop, false), historyWithout)
	close(src.release)
	wantHistory(t, "the one that was still building", <-slow, historyWithout)
	wantHistory(t, "a later one with the beta", historyOf(t, r, t2Announcing, true), historyWithout)
}

// Many at once, for the race detector: a request without the beta never
// carries the blocks, one with it carries either whole history, and after
// them the blocks are out.
func TestEarlierToolsWithManyRequestsAtOnce(t *testing.T) {
	r := New(earlierToolsSource(t))
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			if i%2 == 0 {
				wantHistory(t, "one without the beta", historyOf(t, r, t2Loop, false), historyWithout)
			} else if got := historyOf(t, r, t2Announcing, true); got != historyWith && got != historyWithout {
				t.Errorf("one with the beta sent %s", got)
			}
		})
	}
	wg.Wait()
	wantHistory(t, "a later one with the beta", historyOf(t, r, t2Announcing, true), historyWithout)
}

// Each beta takes out only what it covers (#763): an output_config on a
// message goes without per-turn control ("400 messages.60.output_config: Extra
// inputs are not permitted"), tool changes without inline-tools. The thinking
// after the first message that changed goes, and nothing before it. A message
// left with no content goes whole, whichever way it was empty: the API refuses
// an empty system message.
func TestEachBetaTakesOutOnlyWhatItCovers(t *testing.T) {
	const (
		cfg    = `,"output_config":{"effort":"high"}`
		user   = `{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},`
		goOn   = `{"role":"user","content":[{"type":"text","text":"go on"}]},`
		think  = `{"type":"thinking","thinking":"","signature":"QkVGT1JF"},`
		say    = `{"type":"text","text":"Going."}]},`
		a      = `{"role":"assistant","content":[`
		addX   = `{"type":"tool_addition","tool":{"name":"mcp_x"}}`
		noted  = `{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]}`
		setTxt = `{"role":"system","content":"` + sys1 + `"` + cfg + `},`
		tools  = `{"role":"system","content":[` + addX + `]},`
		plain  = `{"role":"system","content":"` + sys1 + `"},`
	)
	src := func(earlier string) *Replayer {
		s := newSource()
		s.addTurn("t1", "remember the word kiwi", "")
		s.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+strings.TrimSuffix(earlier, ",")+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
		s.addTurn("t2", "which word?", "t1")
		return New(s)
	}
	onlyControl, onlyInline := gateway.Betas{TurnControl: true}, gateway.Betas{InlineTools: true}
	both := user + setTxt + a + think + say + goOn + tools + a + think + say + goOn
	for name, tc := range map[string]struct {
		earlier, want string
		betas         gateway.Betas
	}{
		"both":                {both, both + t1Reply, allBetas},
		"no inline tools":     {both, user + setTxt + a + think + say + goOn + a + say + goOn + noted, onlyControl},
		"no per-turn control": {both, user + plain + a + say + goOn + tools + a + say + goOn + noted, onlyInline},
		"neither":             {both, user + plain + a + say + goOn + a + say + goOn + noted, noBetas},
		"a message of settings alone, empty list": {user + `{"role":"system","content":[]` + cfg + `},` + a + say + goOn,
			user + a + say + goOn + noted, onlyInline},
		"empty string": {user + `{"role":"system","content":""` + cfg + `},` + a + say + goOn,
			user + a + say + goOn + noted, onlyInline},
		"no content": {user + `{"role":"system"` + cfg + `},` + a + say + goOn,
			user + a + say + goOn + noted, onlyInline},
		"tool changes and settings alone": {user + `{"role":"system","content":[` + addX + `]` + cfg + `},` + a + say + goOn,
			user + a + say + goOn + noted, onlyControl},
		"an empty text beside a tool change": {user + `{"role":"system","content":[{"type":"text","text":""},` + addX + `]},` + a + say + goOn,
			user + a + say + goOn + noted, onlyControl},
	} {
		t.Run(name, func(t *testing.T) {
			rw := src(tc.earlier).Rewrite("s", "t2", []byte(t2Loop), tc.betas)
			if rw.Refuse != nil || rw.Body == nil {
				t.Fatalf("refused or unchanged: %+v", rw.Events)
			}
			got, _, _ := strings.Cut(field2(t, rw.Body, "messages"), `,{"role":"user","content":"which word?"}`)
			wantHistory(t, "history", strings.TrimPrefix(got, "["), tc.want)
		})
	}
}

// heldFormat holds the first removal for a request with the betas held until
// release closes: that request has read the turn's history and stored nothing.
type heldFormat struct {
	format
	held             gateway.Betas
	once             sync.Once
	reading, release chan struct{}
}

func (f *heldFormat) withoutRefused(msgs []json.RawMessage, betas gateway.Betas) ([]json.RawMessage, error) {
	if betas == f.held {
		f.once.Do(func() { close(f.reading); <-f.release })
	}
	return f.format.withoutRefused(msgs, betas)
}

// Two requests at once that lack different betas: both take something out of
// the same history, and the later store does not bring back what the other
// took out, whichever is later.
func TestTwoRequestsLackingDifferentBetasBothTakeOut(t *testing.T) {
	const (
		user  = `{"role":"user","content":[` + reminder + `,{"type":"text","text":"remember the word kiwi"}]},`
		set   = `{"role":"system","content":"` + sys1 + `","output_config":{"effort":"high"}},`
		plain = `{"role":"system","content":"` + sys1 + `"},`
		going = `{"role":"assistant","content":[{"type":"text","text":"Going."}]},{"role":"user","content":[{"type":"text","text":"go on"}]}`
		tools = `,{"role":"system","content":[{"type":"tool_addition","tool":{"name":"mcp_x"}}]}`
		reply = `,{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi."}]}`
	)
	noInline, noControl := gateway.Betas{TurnControl: true}, gateway.Betas{InlineTools: true}
	for name, tc := range map[string]struct{ later, sooner gateway.Betas }{
		"no inline tools stores last":     {noInline, noControl},
		"no per-turn control stores last": {noControl, noInline},
	} {
		t.Run(name, func(t *testing.T) {
			src := newSource()
			src.addTurn("t1", "remember the word kiwi", "")
			src.addCall(t, "t1", "x-1", `{"model":"claude-x","messages":[`+user+set+going+tools+`],`+top+`,"stream":true}`, t1Reply, "end_turn")
			src.addTurn("t2", "which word?", "t1")
			r := New(src)
			f := &heldFormat{format: r.f, held: tc.later, reading: make(chan struct{}), release: make(chan struct{})}
			r.f = f
			send := func(b gateway.Betas) string {
				rw := r.Rewrite("s", "t2", []byte(t2Loop), b)
				if rw.Refuse != nil || rw.Body == nil {
					t.Errorf("refused or unchanged: %+v", rw.Events)
					return ""
				}
				hist, _, _ := strings.Cut(field2(t, rw.Body, "messages"), `,{"role":"user","content":"which word?"}`)
				return strings.TrimPrefix(hist, "[")
			}
			later := make(chan string)
			go func() { later <- send(tc.later) }()
			<-f.reading
			send(tc.sooner)
			close(f.release)
			want := user + plain + going + reply
			wantHistory(t, "the one that stored last", <-later, want)
			wantHistory(t, "a later one with both betas", send(allBetas), want)
		})
	}
}
