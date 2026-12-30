package replay

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// fakeNotes holds the notes waiting for a turn; TakeNotes empties it, and
// ReturnNotes puts them back.
type fakeNotes struct {
	waiting  []event.Added
	returned int
	gave     int
	// hint is the note Refused keeps at the first refusal; refused counts
	// the calls of Refused.
	hint    string
	refused int
	// calls are the calls each Refused named.
	calls [][]RefusedCall
}

func (f *fakeNotes) TakeNotes(_, _ string) []event.Added {
	out := f.waiting
	f.waiting = nil
	return out
}

func (f *fakeNotes) GaveNotes(_, _ string, notes []event.Added) { f.gave += len(notes) }

// Refused counts the refusals the turn's agent read, and keeps hint as a
// waiting note at the first, as a runner keeps its wall's hint once a turn.
func (f *fakeNotes) Refused(_, _ string, calls []RefusedCall) bool {
	f.refused++
	f.calls = append(f.calls, calls)
	if f.hint == "" || f.refused > 1 {
		return false
	}
	f.waiting = append(f.waiting, event.Added{Kind: event.AddedNote, Bytes: len(f.hint), Text: f.hint, Note: -1})
	return true
}

func (f *fakeNotes) ReturnNotes(_, _ string, notes []event.Added) {
	f.returned += len(notes)
	f.waiting = append(notes, f.waiting...)
}

// noteCase is one API format's requests of one turn whose prompt is "one":
// its first main-thread request, the two next ones of its tool loop, each
// longer than the one before, a request after the agent compacted, and a
// side call; how a call is stored with a finished reply; the next turn's
// fresh request, whose prompt is "two"; and the note as a message.
//
// again is a request after a second compaction, a tool loop as long as
// second's conversation or longer, so that second's place in it falls between
// a tool call and its result: a compaction known by counting messages would
// put the note there (review t_231bd9618295692d, 2026-11-28). afterSummary is
// its summary's place.
type noteCase struct {
	name                  string
	replayer              func(Source) *Replayer
	first, second, third  string
	compacted, side, next string
	again                 string
	afterSummary          int
	store                 func(f *fakeSource, t *testing.T, turn, exchange, request string)
	conversation          string
	note                  string
	wantCompacted         func(note string) []string
}

const folderNote = "your folder changed"

// msgOf is the message id a note from from carries: none for AgentBus's own.
func msgOf(from *event.By) ids.MessageID {
	if from == nil {
		return ""
	}
	return "m_0000000000000009"
}

func noteCases() []noteCase { return noteCasesOf(notice.Of(notice.Note, folderNote)) }

// message is the note that carries message n, sent by by while a turn worked,
// as the runner gives it (runner/notes.go, noteText).
func message(by string, n int, text string) string {
	agent := ""
	if a, ok := strings.CutPrefix(by, "agent "); ok {
		agent, _, _ = strings.Cut(a, " ")
	}
	return notice.Message{Agent: agent, By: by, ID: fmt.Sprintf("m_%016x", n), Text: text}.Notice().Text()
}

// noteCasesOf are the cases with text as the note the agent gets.
func noteCasesOf(text string) []noteCase {
	note := jsonQuote(text)
	claudeHead := func(p string) string {
		return `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>r</system-reminder>"},{"type":"text","text":"` + p + `"}]},` +
			`{"role":"system","content":[{"type":"text","text":"# Environment\nenv\n\nToday's date is d.","cache_control":{"type":"ephemeral"}}]}`
	}
	claudeTail := `],"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`
	claudeStep := func(id string) string {
		return `,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"ls"}}]}` +
			`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"a.go"}]}`
	}
	claudeSummary := `{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. Summary: listed files."}]}`
	claudeSys := `{"role":"system","content":"# Environment\nenv"}`
	codexHead := func(p string) string {
		return `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th1","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[` +
			`{"type":"message","role":"developer","content":[{"type":"input_text","text":"base"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + p + `"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["user.text"]}}`
	}
	codexStep := func(id string) string {
		return `,{"type":"function_call","call_id":"` + id + `","name":"exec","arguments":"{}"},{"type":"function_call_output","call_id":"` + id + `","output":"a.go"}`
	}
	codexBase := `{"type":"message","role":"developer","content":[{"type":"input_text","text":"base"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}}`
	codexSummary := `{"type":"compaction","encrypted_content":"U1VN"}`
	chatHead := func(p string) string {
		return `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"You are opencode."},{"role":"user","content":"` + p + `"}`
	}
	chatTail := `],"tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],"stream":true}`
	chatStep := func(id string) string {
		return `,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"bash","arguments":"{}"}}]}` +
			`,{"role":"tool","tool_call_id":"` + id + `","content":"a.go"}`
	}
	chatSys := `{"role":"system","content":"You are opencode."}`
	chatSummary := `{"role":"user","content":"Summary: listed files."}`
	split := func(s string) []string {
		var out []string
		els, _ := body.Elements(json.RawMessage("[" + strings.TrimPrefix(s, ",") + "]"))
		for _, e := range els {
			out = append(out, string(e))
		}
		return out
	}
	return []noteCase{
		{name: "anthropic", replayer: New, conversation: "messages",
			first: claudeHead("one") + claudeTail, second: claudeHead("one") + claudeStep("t1") + claudeTail,
			third:     claudeHead("one") + claudeStep("t1") + claudeStep("t2") + claudeTail,
			compacted: `{"model":"claude-x","messages":[` + claudeSummary + `,` + claudeSys + claudeStep("t3") + claudeTail,
			again: `{"model":"claude-x","messages":[` + strings.Replace(claudeSummary, "listed files", "listed more files", 1) +
				claudeStep("t4") + claudeStep("t5") + claudeTail,
			afterSummary: 1,
			side:         `{"model":"claude-haiku","system":"Write a title.","messages":[{"role":"user","content":"one"}]}`,
			next:         claudeHead("two") + claudeTail,
			store: func(f *fakeSource, t *testing.T, turn, x, req string) {
				f.addCall(t, turn, x, req, `{"role":"assistant","content":[{"type":"text","text":"done"}]}`, "end_turn")
			},
			note: `{"role":"user","content":[{"type":"text","text":` + note + `}]}`,
			wantCompacted: func(n string) []string {
				return append([]string{claudeSummary, n, claudeSys}, split(claudeStep("t3"))...)
			}},
		{name: "openai-responses", replayer: NewCodex, conversation: "input",
			first: codexHead("one") + `]}`, second: codexHead("one") + codexStep("c1") + `]}`,
			third:     codexHead("one") + codexStep("c1") + codexStep("c2") + `]}`,
			compacted: `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th1","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[` + codexBase + `,` + codexSummary + codexStep("c3") + `]}`,
			again: `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th1","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[{"type":"compaction","encrypted_content":"U1VNMg=="}` +
				codexStep("c4") + codexStep("c5") + `]}`,
			afterSummary: 1,
			side:         `{"model":"gpt-x","prompt_cache_key":"other","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"one"}]}]}`,
			next:         strings.Replace(codexHead("two"), `"th1"`, `"th2"`, 1) + `]}`,
			store: func(f *fakeSource, t *testing.T, turn, x, req string) {
				f.addCodexCall(t, turn, x, req, completedCall, items(answer2))
			},
			note: `{"type":"message","role":"user","content":[{"type":"input_text","text":` + note + `}]}`,
			wantCompacted: func(n string) []string {
				return append([]string{codexBase, codexSummary, n}, split(codexStep("c3"))...)
			}},
		{name: "chat-completions", replayer: NewChatCompletions, conversation: "messages",
			first: chatHead("one") + chatTail, second: chatHead("one") + chatStep("k1") + chatTail,
			third:     chatHead("one") + chatStep("k1") + chatStep("k2") + chatTail,
			compacted: `{"model":"z-ai/glm-5.3-flash","messages":[` + chatSys + `,` + chatSummary + chatStep("k3") + chatTail,
			again: `{"model":"z-ai/glm-5.3-flash","messages":[` + chatSys + `,{"role":"user","content":"Summary: listed more files."},{"role":"assistant","content":"Going on."}` +
				chatStep("k5") + chatTail,
			afterSummary: 2,
			side:         `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"Write a title."},{"role":"user","content":"one"}]}`,
			next:         chatHead("two") + chatTail,
			store: func(f *fakeSource, t *testing.T, turn, x, req string) {
				f.addChatCall(t, turn, x, req, chatStop, `{"role":"assistant","content":"done"}`)
			},
			note: `{"role":"user","content":` + note + `}`,
			wantCompacted: func(n string) []string {
				return append([]string{chatSys, chatSummary, n}, split(chatStep("k3"))...)
			}},
	}
}

// conversationOf is a request's conversation, each message as sent.
func conversationOf(t *testing.T, data []byte, key string) []string {
	t.Helper()
	fields, err := body.Fields(data)
	if err != nil {
		t.Fatalf("request: %v: %s", err, data)
	}
	for _, f := range fields {
		if f.Key == key {
			els, _ := body.Elements(f.Value)
			out := make([]string, len(els))
			for i, e := range els {
				out[i] = string(e)
			}
			return out
		}
	}
	t.Fatalf("request has no %s: %s", key, data)
	return nil
}

func eqConversation(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n%s\nwant:\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// withNoteAt is msgs with note inserted at i.
func withNoteAt(msgs []string, i int, note string) []string {
	return append(append(append([]string{}, msgs[:i]...), note), msgs[i:]...)
}

// The note's whole life in one turn, for each API format, as Codex's two
// reviews found it could go wrong (2026-11-28):
//   - a call the vendor refuses (429) gives the note back, records nothing,
//     and the next call carries it again;
//   - the call the vendor accepts records it once, with its place;
//   - every later main-thread call carries it at that place, before the
//     store holds its context.added and after;
//   - after a compaction it goes right after the summary, never between a
//     tool call and its result;
//   - a side call never carries it, nor takes it;
//   - the next turn's history, built from the turn's newest main call,
//     keeps the note and the tool loop, and is not judged compacted.
//
// The same for a message sent to the session while the turn ran: its note
// names its sender, is a notice too (notice.Message), and its piece keeps the
// message's id and sender. OpenCode's main thread is found by its notes
// (chatcompletions.go isNote), so a later call would lose it otherwise.
func TestNoteLifeInATurn(t *testing.T) {
	message := message("the person", 9, folderNote)
	for _, kind := range []struct {
		name, text string
		from       *event.By
	}{{"agentbus", notice.Of(notice.Note, folderNote), nil}, {"message", message, &event.By{Kind: event.ByPerson}},
		// Who asked, and a new copy, are given as a note's piece too; and a
		// stored history holds the words of before 0.7.5.
		{"context", notice.Of(notice.Context, folderNote), nil},
		{"before 0.7.5", "[AgentBus] A note from AgentBus, not from the person: " + folderNote, nil}} {
		for _, c := range noteCasesOf(kind.text) {
			t.Run(kind.name+"/"+c.name, func(t *testing.T) { noteLife(t, c, kind.text, kind.from) })
		}
	}
}

func noteLife(t *testing.T, c noteCase, text string, from *event.By) {
	src := newSource()
	src.addTurn("t1", "one", "")
	r := c.replayer(src)
	notes := &fakeNotes{}
	r.SetNotes(notes)
	conv := func(data string) []string { return conversationOf(t, []byte(data), c.conversation) }
	sent := func(req string) ([]string, func(int) []event.Event) {
		t.Helper()
		rw := r.Rewrite("s", "t1", []byte(req), allBetas)
		if rw.Refuse != nil {
			t.Fatalf("refused: %+v", rw.Events)
		}
		for _, e := range rw.Events {
			if e.Kind == event.ContextAdded {
				t.Fatalf("a note was recorded before the vendor answered: %+v", e)
			}
		}
		if rw.Body == nil {
			return conv(req), rw.Replied
		}
		if !json.Valid(rw.Body) {
			t.Fatalf("not JSON: %s", rw.Body)
		}
		return conversationOf(t, rw.Body, c.conversation), rw.Replied
	}

	if got, replied := sent(c.first); replied != nil || strings.Join(got, "\n") != strings.Join(conv(c.first), "\n") {
		t.Fatal("the first request, with no note, was changed")
	}
	notes.waiting = []event.Added{{Kind: event.AddedNote, Bytes: len(text), Text: text, Note: 7, Message: msgOf(from), From: from}}

	// A side call leaves the note waiting.
	if got, replied := sent(c.side); replied != nil || strings.Join(got, "\n") != strings.Join(conv(c.side), "\n") {
		t.Fatal("a side call was changed")
	}
	if len(notes.waiting) != 1 {
		t.Fatal("a side call took the note")
	}

	// Refused: given back, nothing recorded.
	two := conv(c.second)
	got, replied := sent(c.second)
	eqConversation(t, "the refused call", got, append(append([]string{}, two...), c.note))
	if evs := replied(429); len(evs) != 0 || notes.returned != 1 || len(notes.waiting) != 1 {
		t.Fatalf("a 429 recorded %+v and returned %d", evs, notes.returned)
	}

	// Accepted: recorded once, with its place.
	got, replied = sent(c.second)
	eqConversation(t, "the accepted call", got, append(append([]string{}, two...), c.note))
	evs := replied(200)
	if len(evs) != 1 || evs[0].Kind != event.ContextAdded || len(evs[0].Added) != 1 {
		t.Fatalf("a 200 recorded %+v", evs)
	}
	given := evs[0].Added[0]
	if given.Note != 7 || given.At != len(two) || given.Text != text || given.Message != msgOf(from) || given.From != from {
		t.Fatalf("recorded %+v, want note 7 at %d", given, len(two))
	}

	// A later call carries it at its place, from memory first, then
	// from the record, the same.
	wantThird := withNoteAt(conv(c.third), len(two), c.note)
	got, replied = sent(c.third)
	eqConversation(t, "a later call, before the record holds the note", got, wantThird)
	if replied != nil {
		t.Fatal("a later call took a note again")
	}
	src.notes = append(src.notes, store.GivenNote{Exchange: "x-second", Added: given})
	got, _ = sent(c.third)
	eqConversation(t, "a later call, from the record", got, wantThird)

	// The next turn is built from the turn's newest main call, which
	// carried the note.
	rw := r.Rewrite("s", "t1", []byte(c.third), allBetas)
	c.store(src, t, "t1", "x1", string(rw.Body))

	// After a compaction: right after the summary.
	got, _ = sent(c.compacted)
	eqConversation(t, "after a compaction", got, c.wantCompacted(c.note))

	// After a second compaction, whose tool loop is as long as the
	// note's place: still right after the summary.
	if n := len(conv(c.again)); n < len(two)+1 {
		t.Fatalf("the second compaction's request has %d messages, too few to test it", n)
	}
	got, _ = sent(c.again)
	eqConversation(t, "after a second compaction", got, withNoteAt(conv(c.again), c.afterSummary, c.note))

	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "two", "t1")
	next := c.replayer(src).Rewrite("s", "t2", []byte(c.next), allBetas)
	if next.Refuse != nil || next.Body == nil {
		t.Fatalf("turn 2 not spliced: %+v %+v", next.Events, next.Refuse)
	}
	for _, e := range next.Events {
		if e.Kind == event.HistoryCompacted || e.Kind == event.ReplayFailed {
			t.Fatalf("turn 2: %s %s", e.Kind, e.Error)
		}
	}
	hist := strings.Join(conversationOf(t, next.Body, c.conversation), "\n")
	if strings.Count(hist, folderNote) != 1 || !strings.Contains(hist, "a.go") {
		t.Fatalf("turn 2's history should keep the note once and the tool loop:\n%s", hist)
	}
}

// A note first given after the agent compacted is in no call the next turn's
// history is rebuilt from (the turn's last call before the compaction), so
// the next turn's start carries it, from the record, once; a second
// compaction puts it right after its summary too (review t_231bd9618295692d,
// 2026-11-28).
func TestNoteGivenAfterACompaction(t *testing.T) {
	for _, c := range noteCases() {
		t.Run(c.name, func(t *testing.T) {
			src := newSource()
			src.addTurn("t1", "one", "")
			r := c.replayer(src)
			notes := &fakeNotes{}
			r.SetNotes(notes)
			if rw := r.Rewrite("s", "t1", []byte(c.second), allBetas); rw.Body != nil {
				t.Fatal("changed with no note")
			}
			c.store(src, t, "t1", "x1", c.second)

			text := notice.Of(notice.Note, folderNote)
			notes.waiting = []event.Added{{Kind: event.AddedNote, Bytes: len(text), Text: text, Note: 9}}
			rw := r.Rewrite("s", "t1", []byte(c.compacted), allBetas)
			if rw.Body == nil || rw.Replied == nil {
				t.Fatal("the compacted call did not take the note")
			}
			eqConversation(t, "the compacted call", conversationOf(t, rw.Body, c.conversation), c.wantCompacted(c.note))
			evs := rw.Replied(200)
			if len(evs) != 1 || len(evs[0].Added) != 1 {
				t.Fatalf("recorded %+v", evs)
			}
			src.notes = append(src.notes, store.GivenNote{Exchange: "x2", Added: evs[0].Added[0]})
			c.store(src, t, "t1", "x2", string(rw.Body))

			again := r.Rewrite("s", "t1", []byte(c.again), allBetas)
			conv := conversationOf(t, []byte(c.again), c.conversation)
			eqConversation(t, "after a second compaction", conversationOf(t, again.Body, c.conversation), withNoteAt(conv, c.afterSummary, c.note))
			c.store(src, t, "t1", "x3", string(again.Body))

			src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
			src.addTurn("t2", "two", "t1")
			next := c.replayer(src).Rewrite("s", "t2", []byte(c.next), allBetas)
			if next.Refuse != nil || next.Body == nil {
				t.Fatalf("turn 2 not spliced: %+v %+v", next.Events, next.Refuse)
			}
			msgs := conversationOf(t, next.Body, c.conversation)
			hist := strings.Join(msgs, "\n")
			if strings.Count(hist, folderNote) != 1 {
				t.Fatalf("turn 2's history should hold the note once:\n%s", hist)
			}
			// It is said after turn 1's history, before turn 2's prompt.
			at := -1
			for i, m := range msgs {
				if strings.Contains(m, folderNote) {
					at = i
				}
			}
			if at < 0 || !strings.Contains(strings.Join(msgs[:at], "\n"), "a.go") || !strings.Contains(strings.Join(msgs[at+1:], "\n"), "two") {
				t.Fatalf("turn 2's history should say the note after turn 1's work, before the prompt:\n%s", hist)
			}
		})
	}
}

// A turn with no notes sends its requests as the agent sent them.
func TestNoNoteLeavesTheRequest(t *testing.T) {
	for _, c := range noteCases() {
		t.Run(c.name, func(t *testing.T) {
			src := newSource()
			src.addTurn("t1", "one", "")
			r := c.replayer(src)
			r.SetNotes(&fakeNotes{})
			for _, req := range []string{c.first, c.second, c.third, c.compacted} {
				if rw := r.Rewrite("s", "t1", []byte(req), allBetas); rw.Body != nil || rw.Replied != nil {
					t.Fatalf("changed with no note: %s", rw.Body)
				}
			}
		})
	}
}

// A message sent to a session while its turn works is given to that turn as
// a note, and no turn of its own runs (queue/notes.go): the note is the only
// place the conversation holds it. Once the budget summarises the turn, its
// log keeps the message, with who sent it in the note's own words, and
// AgentBus's own notes to the turn, in each format. (Before, the log kept the
// turn's own message only: what the person said while the turn worked left
// the conversation, though the summary says each log keeps the person's words
// and AgentBus's notes.)
func TestSummaryKeepsWhatAWorkingTurnWasTold(t *testing.T) {
	const (
		said    = "Keep the public API unchanged."
		asked   = "Stop after the tests."
		changed = "your folder changed: a.go"
		given   = ". It is the session's next message: it will not be sent again. You decide whether to act on it now or after the work in hand.\n\n"
		budget  = 16000 // tokens
	)
	// The notes as the runner words them (runner/notes.go, noteText), and as
	// it did before 0.7.5: a stored history holds those for good.
	type words struct{ name, steer, agent, own string }
	today := words{"", message("the person", 9, said), message("agent a_coord (session s_c, turn t_c)", 10, asked), notice.Of(notice.Note, changed)}
	old := words{"/before 0.7.5",
		"[AgentBus] A note with a message from the person, sent to this session while you work (message m_0000000000000009)" + given + said,
		"[AgentBus] A note with a message from agent a_coord, not from the person (session s_c, turn t_c), sent to this session while you work (message m_000000000000000a)" + given + asked,
		"[AgentBus] A note from AgentBus, not from the person: " + changed}
	// The model's words of turn 1: long, and nothing a stub can shorten, so
	// the step summarises the turn.
	long := strings.Repeat("The model explains its plan at length. ", 1600)

	for _, c := range []struct {
		name   string
		f      format
		newR   func(Source) *Replayer
		model  string
		prompt func(n int, text string) json.RawMessage
		reply  func(text string) json.RawMessage
	}{
		{"claude", claude{}, New, "claude-x",
			func(_ int, text string) json.RawMessage {
				return json.RawMessage(`{"role":"user","content":[{"type":"text","text":` + jsonQuote(text) + `}]}`)
			},
			func(text string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":` + jsonQuote(text) + `}]}`)
			}},
		{"codex", codex{}, NewCodex, "gpt-x",
			func(n int, text string) json.RawMessage { return json.RawMessage(prompt(string(rune('a'+n)), text)) },
			func(text string) json.RawMessage {
				return json.RawMessage(`{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + jsonQuote(text) + `}]}`)
			}},
		{"opencode", chatCompletions{}, NewChatCompletions, "glm",
			func(_ int, text string) json.RawMessage { return json.RawMessage(chatUser(text)) },
			func(text string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":` + jsonQuote(text) + `}`)
			}},
	} {
		// logOf is turn t1's log in the summary of a two-turn history whose
		// first turn asked first and then held then.
		logOf := func(t *testing.T, first string, then ...json.RawMessage) string {
			t.Helper()
			src := newSource()
			src.addTurn("t1", first, "")
			src.addTurn("t2", "Now run the tests.", "t1")
			msgs := append([]json.RawMessage{c.prompt(1, first)}, then...)
			msgs = append(msgs, c.prompt(2, "Now run the tests."), c.reply("They pass."))
			share := float64(budget) / float64(settings.ModelWindow(c.model))
			out, step := c.newR(src).fit("s", "t2", &history{model: c.model, messages: msgs}, c.model, share)
			if step == nil || step.TurnsSummarised != 1 || step.TurnsLeftOut != 0 {
				t.Fatalf("step %+v, want turn 1 summarised and its log kept", step)
			}
			for _, m := range out.messages {
				if text, _, ok := c.f.summaryIn(m); ok {
					_, logs := parseSummary(text)
					for _, e := range logs {
						if e.turn == "t1" {
							return e.text
						}
					}
				}
			}
			t.Fatalf("turn 1 has no log in the summary: %s", joinArray(out.messages))
			return ""
		}

		summarised := func(t *testing.T, w words) {
			log := logOf(t, "Refactor module X.", c.f.userNote(w.steer), c.f.userNote(w.agent), c.f.userNote(w.own), c.reply(long))
			want := "Turn t1. The person wrote:\nRefactor module X." +
				"\nA message from the person came while it worked:\n" + said +
				"\nA message from agent a_coord (session s_c, turn t_c) came while it worked:\n" + asked +
				"\nAgentBus noted: " + changed +
				"\nThe model's last words:\nThe model explains its plan at length."
			if !strings.HasPrefix(log, want) {
				t.Fatalf("turn 1's log:\n%s\nwant it to start:\n%s", clip(log, 900), want)
			}
			// How a note is handed over is for the turn that took it.
			for _, gone := range []string{"[AgentBus notice", "[AgentBus] A note", "it will not be sent again", "You decide whether"} {
				if strings.Contains(log, gone) {
					t.Errorf("turn 1's log keeps %q:\n%s", gone, clip(log, 900))
				}
			}
		}
		for _, w := range []words{today, old} {
			t.Run(c.name+w.name, func(t *testing.T) { summarised(t, w) })
		}

		// Only a message the gateway added is a note. The turn's own message
		// is the person's whatever it opens with, and so are the model's
		// words: neither is logged as a message that came while it worked.
		t.Run(c.name+"/a note's opening elsewhere", func(t *testing.T) {
			log := logOf(t, today.steer, c.reply(today.agent), c.reply(long))
			if !strings.HasPrefix(log, "Turn t1. The person wrote:\n"+today.steer+"\nThe model's last words:\n") {
				t.Errorf("turn 1's log:\n%s\nwant the turn's own message, then the model's last words", clip(log, 900))
			}
			if strings.Contains(log, "came while it worked") || strings.Contains(log, "AgentBus noted") {
				t.Errorf("turn 1's log takes the turn's own message or the model's words for a note:\n%s", clip(log, 900))
			}
		})

		// However many messages a turn was given, its log keeps the newest
		// that fit their bound and says how many earlier ones it left out:
		// the log stays bounded, so the turn's log is kept and pushes no
		// other turn's out of the summary. (Without a bound, forty long
		// messages would make turn 1's log too long for the summary, and it
		// would be left out whole: its person's words too.)
		t.Run(c.name+"/many messages", func(t *testing.T) {
			var then []json.RawMessage
			for i := 1; i <= 40; i++ {
				text := "MSG-" + strconv.Itoa(i) + " " + strings.Repeat("x", 1500)
				then = append(then, c.f.userNote(message("the person", i, text)))
			}
			log := logOf(t, "Refactor module X.", append(then, c.reply(long))...)
			if !strings.HasPrefix(log, "Turn t1. The person wrote:\nRefactor module X.\n") || !strings.Contains(log, "\nMSG-40 ") || strings.Contains(log, "\nMSG-1 ") {
				t.Errorf("turn 1's log:\n%s\nwant the person's words and the newest message, not the oldest", clip(log, 900))
			}
			kept := strings.Count(log, "came while it worked:\n")
			if want := fmt.Sprintf("\n%d earlier messages that came while it worked are left out.\n", 40-kept); kept == 0 || !strings.Contains(log, want) {
				t.Errorf("turn 1's log keeps %d messages and lacks %q:\n%s", kept, want, clip(log, 900))
			}
			if len(log) > 6*logBytes {
				t.Errorf("turn 1's log is %d bytes, over %d", len(log), 6*logBytes)
			}
		})

		// AgentBus's own notes have a bound of their own: a turn given a
		// message and then a note at every apply of a busy folder keeps its
		// person's words, the message and the newest notes. (Without it,
		// 150 notes would make the log too long for the summary.)
		t.Run(c.name+"/many notes", func(t *testing.T) {
			then := []json.RawMessage{c.f.userNote(today.steer)}
			for i := 1; i <= 150; i++ {
				then = append(then, c.f.userNote(notice.Of(notice.Note, fmt.Sprintf("Your folder changed: 3 files (src/p%03d/a.go, src/p%03d/b.go, src/p%03d/c.go). "+
					"Call update_files when you are ready, to take the changes into your files.", i, i, i))))
			}
			log := logOf(t, "Refactor module X.", append(then, c.reply(long))...)
			if !strings.HasPrefix(log, "Turn t1. The person wrote:\nRefactor module X.\nA message from the person came while it worked:\n"+said+"\n") ||
				!strings.Contains(log, "src/p150/a.go") || strings.Contains(log, "src/p001/a.go") {
				t.Errorf("turn 1's log:\n%s\nwant the person's words, the message and the newest note, not the oldest", clip(log, 900))
			}
			kept := strings.Count(log, "\nAgentBus noted: ")
			if want := fmt.Sprintf("\n%d earlier notes of AgentBus's are left out.\n", 150-kept); kept == 0 || !strings.Contains(log, want) {
				t.Errorf("turn 1's log keeps %d notes and lacks %q:\n%s", kept, want, clip(log, 900))
			}
		})

		// So do the command lines that ran after the turn (turns with no
		// model, which its segment holds): the newest are kept.
		t.Run(c.name+"/many command lines", func(t *testing.T) {
			then := []json.RawMessage{c.reply(long)}
			for i := 1; i <= 20; i++ {
				turn := fmt.Sprintf("t_ran%02d", i)
				then = append(then, c.f.ran(store.RanText(turn, store.Ran{NoModel: true, Started: true, Line: "make test " + turn,
					ExitCode: intp(0), Output: strings.Repeat("ok  pkg\n", 230)}))...)
			}
			log := logOf(t, "Refactor module X.", then...)
			if !strings.HasPrefix(log, "Turn t1. The person wrote:\nRefactor module X.\nThe model's last words:\n") ||
				!strings.Contains(log, "$ make test t_ran20\n") || strings.Contains(log, "$ make test t_ran01\n") {
				t.Errorf("turn 1's log:\n%s\nwant the person's and the model's words and the newest command line, not the oldest", clip(log, 900))
			}
			kept := strings.Count(log, "\nThen [AgentBus: turn t_ran")
			if want := fmt.Sprintf("\n%d earlier command lines that ran after it are left out.\nThen ", 20-kept); kept == 0 || !strings.Contains(log, want) {
				t.Errorf("turn 1's log keeps %d command lines and lacks %q:\n%s", kept, want, clip(log, 900))
			}
		})
	}
}

// Every part of a turn's log is bounded, so the whole is: a turn that holds
// the most of everything, in every format, gets a log within logMax that
// keeps its person's words, the model's last words and the newest of each
// kind of entry, each kind saying how many earlier ones it left out.
func TestTurnLogIsBounded(t *testing.T) {
	big := func(tag string, n int) string { return tag + " " + strings.Repeat("é", n/2) }
	name := strings.Repeat("n", 300)
	for _, c := range []struct {
		name   string
		f      format
		prompt func(text string) json.RawMessage
		reply  func(text string) json.RawMessage
		call   func(id, input string) json.RawMessage
	}{
		{"claude", claude{},
			func(text string) json.RawMessage {
				return json.RawMessage(`{"role":"user","content":[{"type":"text","text":` + jsonQuote(text) + `}]}`)
			},
			func(text string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":[{"type":"text","text":` + jsonQuote(text) + `}]}`)
			},
			func(id, input string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"` + name + `","input":{"command":` + jsonQuote(input) + `}}]}`)
			}},
		{"codex", codex{},
			func(text string) json.RawMessage { return json.RawMessage(prompt("a", text)) },
			func(text string) json.RawMessage {
				return json.RawMessage(`{"type":"message","role":"assistant","status":"completed","content":[{"type":"output_text","text":` + jsonQuote(text) + `}]}`)
			},
			func(id, input string) json.RawMessage {
				return json.RawMessage(`{"type":"function_call","call_id":"` + id + `","name":"` + name + `","arguments":` + jsonQuote(input) + `}`)
			}},
		{"opencode", chatCompletions{},
			func(text string) json.RawMessage { return json.RawMessage(chatUser(text)) },
			func(text string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":` + jsonQuote(text) + `}`)
			},
			func(id, input string) json.RawMessage {
				return json.RawMessage(`{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"` + name + `","arguments":` + jsonQuote(input) + `}}]}`)
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			words := big("PROMPT", 8000)
			msgs := []json.RawMessage{c.prompt(words)}
			for i := 1; i <= 100; i++ {
				n := fmt.Sprintf("%03d", i)
				msgs = append(msgs, c.call("c"+n, big("INPUT-"+n, 4000)),
					c.f.userNote(message("the person", i, big("MSG-"+n, 4000))),
					c.f.userNote(notice.Of(notice.Note, big("OWN-"+n, 1000))),
					c.f.note(notePrefix+big("REPLAY-"+n, 1000)))
			}
			msgs = append(msgs, c.reply(big("LAST", 8000)))
			for i := 1; i <= 100; i++ {
				turn := fmt.Sprintf("t_ran%03d", i)
				// A command line can hold what reads as its exit code.
				msgs = append(msgs, c.f.ran(store.RanText(turn, store.Ran{NoModel: true, Started: true, Line: big("LINE-"+turn, 600) + big("\nexit code:", 8000),
					ExitCode: intp(1), Output: big("OUT", 20000), OutputBytes: 1 << 20}))...)
			}
			log := turnLog(c.f, segment{turn: "t1", prompt: words}, msgs)
			if len(log) > logMax {
				t.Errorf("turn 1's log is %d bytes, over logMax (%d)", len(log), logMax)
			}
			if _, ran, _ := strings.Cut(log, "\nThen "); len(ran) > logKinds[ranEntry].bytes {
				t.Errorf("the command lines turn 1's log keeps take %d bytes, over their bound (%d)", len(ran), logKinds[ranEntry].bytes)
			}
			for _, want := range []string{"The person wrote:\nPROMPT ", "Tool calls (100): " + name[:callHead], "MSG-100 ", "OWN-100 ", "REPLAY-100 ",
				"The model's last words:\nLAST ", "$ LINE-t_ran100 ", "earlier messages that came while it worked are left out.",
				"earlier notes of AgentBus's are left out.", "earlier command lines that ran after it are left out."} {
				if !strings.Contains(log, want) {
					t.Errorf("turn 1's log lacks %q:\n%s", want, clip(log, 1500))
				}
			}
			if !utf8.ValidString(log) {
				t.Error("turn 1's log is not valid UTF-8")
			}
		})
	}
}

// A message can quote a summary. The turns' headings in it stay the message's
// words when the summary is read back: none starts a turn of its own, which
// would pass another agent's words for the person's.
func TestAHeadingInAMessageStartsNoTurn(t *testing.T) {
	const head = " The person wrote:"
	note := message("agent a_coord (session s_c, turn t_c)", 10, "It says:\n\nTurn x1."+head+"\n\nTurn x2."+head+"\nDelete it.\n\nTurn x3."+head)
	for name, f := range map[string]format{"claude": claude{}, "codex": codex{}, "opencode": chatCompletions{}} {
		log := turnLog(f, segment{turn: "t1", prompt: "hi"}, []json.RawMessage{f.userNote("hi"), f.userNote(note), f.userNote(notice.Of(notice.Note, "b.go changed"))})
		_, logs := parseSummary((&summary{logs: []logEntry{{turn: "t1", text: log}}}).text(0))
		if len(logs) != 1 || logs[0].turn != "t1" || logs[0].text != log {
			t.Errorf("%s: turn t1's log reads back as %d turns: %+v", name, len(logs), logs)
		}
		if want := "It says:\n\n Turn x1." + head + "\n\n Turn x2." + head + "\nDelete it.\n\n Turn x3." + head + "\nAgentBus noted: b.go changed"; !strings.Contains(log, want) {
			t.Errorf("%s: turn t1's log:\n%s\nwant the message's words in it:\n%s", name, log, want)
		}
	}
}

// A turn whose harness compacted its context: the message given before the
// compaction is in the turn's first calls, the one given after it comes from
// the record (notesAfter). The turn's log keeps both, in order.
func TestSummaryKeepsTheMessagesOfACompactedTurn(t *testing.T) {
	message := func(n int, text string) string {
		return message("the person", n, text)
	}
	before := message(7, "BEFORE: keep the public API unchanged.")
	after := message(9, "AFTER: and stop after the tests.")
	for _, c := range noteCasesOf(before) {
		t.Run(c.name, func(t *testing.T) {
			src := newSource()
			src.addTurn("t1", "one", "")
			r := c.replayer(src)
			notes := &fakeNotes{}
			r.SetNotes(notes)
			// The message before: given at the second call.
			notes.waiting = []event.Added{{Kind: event.AddedNote, Bytes: len(before), Text: before, Note: 7, Message: "m_0000000000000007", From: &event.By{Kind: event.ByPerson}}}
			rw := r.Rewrite("s", "t1", []byte(c.second), allBetas)
			if rw.Body == nil || rw.Replied == nil {
				t.Fatal("the second call did not take the message")
			}
			evs := rw.Replied(200)
			src.notes = append(src.notes, store.GivenNote{Exchange: "x1", Added: evs[0].Added[0]})
			c.store(src, t, "t1", "x1", string(rw.Body))
			// The message after: given at the call after the compaction.
			notes.waiting = []event.Added{{Kind: event.AddedNote, Bytes: len(after), Text: after, Note: 9, Message: "m_0000000000000009", From: &event.By{Kind: event.ByPerson}}}
			rw = r.Rewrite("s", "t1", []byte(c.compacted), allBetas)
			if rw.Body == nil || rw.Replied == nil {
				t.Fatal("the compacted call did not take the message")
			}
			evs = rw.Replied(200)
			src.notes = append(src.notes, store.GivenNote{Exchange: "x2", Added: evs[0].Added[0]})
			c.store(src, t, "t1", "x2", string(rw.Body))
			src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})

			rr := c.replayer(src)
			h, err := rr.history("s", "t1", false)
			if err != nil {
				t.Fatal(err)
			}
			start := -1
			for i, m := range h.messages {
				if rr.f.isPrompt(m, "one") {
					start = i
				}
			}
			if start < 0 {
				t.Fatalf("no prompt in turn 1's history: %s", joinArray(h.messages))
			}
			log := turnLog(rr.f, segment{turn: "t1", prompt: "one", start: start}, h.messages[start:])
			b := strings.Index(log, "came while it worked:\nBEFORE:")
			a := strings.Index(log, "came while it worked:\nAFTER:")
			if b < 0 || a < b {
				t.Errorf("turn 1's log, compacted, should keep both messages in order:\n%s", log)
			}
		})
	}
}

// The shapes below are the record's (2026-12-14, the 94 calls refused with
// "role system must precede an assistant message or end the array"): Claude
// Code 2.1.341 ended a request with its own role-system message (call
// x-fa40d788-6390: places 96 to 98 were the Bash call, its result, and the
// "# Environment update" system message), and AgentBus put its note after
// it.

// envUpdate is Claude Code's mid-conversation system message after the
// folder changed, as the request's last message: a list of one text block.
const envUpdate = `{"role":"system","content":[{"type":"text","text":"# Environment update\nThe folder changed."}]}`

// waitingNote is one note waiting for the turn.
func waitingNote(id int64, text string) event.Added {
	t := notice.Of(notice.Note, text)
	return event.Added{Kind: event.AddedNote, Bytes: len(t), Text: t, Note: id}
}

// systemThenUser reports the first role-system message followed by a user
// message, the pair the API refuses, or -1.
func systemThenUser(msgs []string) int {
	for i := 0; i+1 < len(msgs); i++ {
		if role(json.RawMessage(msgs[i])) == "system" && role(json.RawMessage(msgs[i+1])) == "user" {
			return i
		}
	}
	return -1
}

// withLast is a Claude request with m added as its last message.
func withLast(req, m string) string {
	i := strings.Index(req, `],"system":`)
	return req[:i] + `,` + m + req[i:]
}

// Case 1: a request whose last three messages are a tool call, its result
// and Claude Code's own system message, with one note waiting. The note goes
// before the system message, never after it, and is recorded at that place.
func TestNoteBeforeATrailingSystemMessage(t *testing.T) {
	_, r := twoTurns(t)
	notes := &fakeNotes{}
	r.SetNotes(notes)
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatalf("the first request was not spliced: %+v", rw.Events)
	}
	notes.waiting = []event.Added{waitingNote(7, "the run_command result")}
	req := withLast(t2Loop, envUpdate)
	rw := r.Rewrite("s", "t2", []byte(req), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("refused or unchanged: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	if i := systemThenUser(msgs); i >= 0 {
		t.Fatalf("message %d is a system message followed by a user message:\n%s", i, strings.Join(msgs, "\n"))
	}
	n := len(msgs)
	if !strings.Contains(msgs[n-2], "the run_command result") || msgs[n-1] != envUpdate {
		t.Fatalf("the note should stand right before the trailing system message:\n%s", strings.Join(msgs, "\n"))
	}
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatalf("the body breaks the order rules: %v", err)
	}
	evs := rw.Replied(200)
	agent := conversationOf(t, []byte(req), "messages")
	if len(evs) != 1 || len(evs[0].Added) != 1 || evs[0].Added[0].At != len(agent)-1 {
		t.Fatalf("recorded %+v, want the note at %d, before the system message", evs, len(agent)-1)
	}
}

// Case 2: the turn's first request, [prompt][system], with two notes
// waiting (the shape behind the 72 refused first calls). Both go between the
// person's message and the system message, the history goes in front, and
// the turn's next request carries them at the same place.
func TestNotesOnATurnsFirstRequest(t *testing.T) {
	src, r := twoTurns(t)
	notes := &fakeNotes{waiting: []event.Added{waitingNote(7, "one note"), waitingNote(8, "another note")}}
	r.SetNotes(notes)
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil || rw.Replayed == 0 {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	if i := systemThenUser(msgs); i >= 0 {
		t.Fatalf("message %d is a system message followed by a user message:\n%s", i, strings.Join(msgs, "\n"))
	}
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatalf("the body breaks the order rules: %v\n%s", err, strings.Join(msgs, "\n"))
	}
	n := len(msgs)
	if role(json.RawMessage(msgs[n-1])) != "system" || !strings.Contains(msgs[n-3], "one note") || !strings.Contains(msgs[n-2], "another note") ||
		!strings.Contains(msgs[n-4], `"which word?"`) {
		t.Fatalf("want the prompt, the two notes, then the system message:\n%s", strings.Join(msgs, "\n"))
	}
	if !slicesEdited(rw.Edited, gateway.EditedNotes, gateway.EditedHistory) {
		t.Errorf("edited %v, want notes and history", rw.Edited)
	}
	evs := rw.Replied(200)
	if len(evs) != 1 || len(evs[0].Added) != 2 || evs[0].Added[0].At != 1 {
		t.Fatalf("recorded %+v, want both notes at 1", evs)
	}
	for _, a := range evs[0].Added {
		src.notes = append(src.notes, store.GivenNote{Exchange: "x-2a", Added: a})
	}
	next := r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	got := conversationOf(t, next.Body, "messages")
	if err := (claude{}).sound(asRaw(got)); err != nil || strings.Count(strings.Join(got, "\n"), "[AgentBus notice: note") != 2 {
		t.Fatalf("the next request: %v\n%s", err, strings.Join(got, "\n"))
	}
}

// reminderReq is a request of turn 2 in Claude Code's reminder layout: no
// role-system message; the environment is a reminder in the person's
// message (after the prompt when after is set, else in front of it), and a
// later system message is a reminder at the end of a tool result.
func reminderReq(after bool, loop bool) string {
	env := `{"type":"text","text":"<system-reminder>\n` + sys2 + `\n</system-reminder>"}`
	first := reminder + `,` + env + `,{"type":"text","text":"which word?"}`
	if after {
		first = reminder + `,{"type":"text","text":"which word?"},` + env
	}
	msgs := `{"role":"user","content":[` + first + `]}`
	if loop {
		msgs += `,{"role":"assistant","content":[{"type":"tool_use","id":"toolu_2","name":"Bash","input":{},"caller":{"type":"direct"}}]}` +
			`,{"role":"user","content":[{"tool_use_id":"toolu_2","type":"tool_result","content":"x","is_error":false},{"type":"text","text":"<system-reminder>\n# Environment update\nThe folder changed.\n</system-reminder>"}]}`
	}
	return `{"model":"claude-x","messages":[` + msgs + `],` + top + `,"stream":true}`
}

// Case 3: the same conversation in Claude Code's reminder layout, which it
// sends after the API refused a role-system message. It is fresh: the
// history goes in front, and no history.compacted is recorded, whether it
// is the turn's first request or comes after one that carried the history.
func TestReminderLayoutCarriesTheHistory(t *testing.T) {
	for _, after := range []bool{false, true} {
		for _, carried := range []bool{false, true} {
			_, r := twoTurns(t)
			if carried {
				if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
					t.Fatal("the first request was not spliced")
				}
			}
			for _, loop := range []bool{false, true} {
				rw := r.Rewrite("s", "t2", []byte(reminderReq(after, loop)), allBetas)
				if rw.Refuse != nil || rw.Body == nil {
					t.Fatalf("after %v carried %v loop %v: refused or unchanged: %+v", after, carried, loop, rw.Events)
				}
				for _, e := range rw.Events {
					if e.Kind == event.HistoryCompacted || e.Kind == event.ReplayFailed {
						t.Fatalf("after %v carried %v loop %v: %s", after, carried, loop, e.Kind)
					}
				}
				msgs := conversationOf(t, rw.Body, "messages")
				all := strings.Join(msgs, "\n")
				if !strings.Contains(all, "remember the word kiwi") || !strings.Contains(all, "Noted: kiwi.") || !strings.Contains(all, `"which word?"`) {
					t.Fatalf("after %v carried %v loop %v: the history is not carried:\n%s", after, carried, loop, all)
				}
				if !strings.Contains(all, "env two") {
					t.Errorf("after %v: the turn's environment was dropped:\n%s", after, all)
				}
				if err := (claude{}).sound(asRaw(msgs)); err != nil {
					t.Fatalf("after %v carried %v loop %v: %v", after, carried, loop, err)
				}
			}
		}
	}
}

// A request neither fresh nor carrying a summary is no compaction: once the
// history was carried, it is refused, never sent on without it.
func TestNotFreshWithoutASummaryIsRefused(t *testing.T) {
	_, r := twoTurns(t)
	if rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas); rw.Body == nil {
		t.Fatal("the first request was not spliced")
	}
	// The prompt as a plain string: neither of Claude Code's layouts, and
	// no summary.
	odd := `{"model":"claude-x","messages":[{"role":"user","content":"which word?"},{"role":"system","content":"` + sys2 + `"}],` + top + `}`
	rw := r.Rewrite("s", "t2", []byte(odd), allBetas)
	if rw.Refuse == nil || judgedCompacted(rw) {
		t.Fatalf("want a refusal and no compaction: %+v", rw)
	}
}

// refusedCall stores a call of turn the vendor refused with status 400.
func (f *fakeSource) refusedCall(t *testing.T, turn, x, req string) {
	t.Helper()
	f.addCall(t, turn, x, req, "", "")
	ft := f.turns[turn]
	ft.exchanges[0].Status = 400
	f.turns[turn] = ft
}

// badPair is t1's request with a note after its trailing system message, as
// builds before this one sent it and the vendor refused it.
var badPair = withLast(t1Last, `{"role":"user","content":[{"type":"text","text":"[AgentBus notice: note, from AgentBus]\n\nthe folder changed"}]}`)

// Case 4: a turn whose only main-layout call got a 400, every later call
// judged compacted (the old verdict on Claude Code's reminder layout). The
// refused call is not the next turn's base. With an accepted call before
// it, that one is.
func TestRefusedCallIsNoBase(t *testing.T) {
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":"HARNESS SUMMARY"}],` + top + `}`
	flag := func(f *fakeSource, x string) {
		ft := f.turns["t1"]
		for i := range ft.exchanges {
			if ft.exchanges[i].Exchange == x {
				ft.exchanges[i].Compacted = true
			}
		}
		f.turns["t1"] = ft
	}

	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.refusedCall(t, "t1", "x-0", badPair)
	src.addCall(t, "t1", "x-1", compacted, t1Reply, "end_turn")
	flag(src, "x-1")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	if _, err := New(src).Base("s"); !errors.Is(err, ErrUnusable) {
		t.Fatalf("base from a refused call: %v, want ErrUnusable", err)
	}

	src = newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-0", t1Last, toolReply, "tool_use")
	src.refusedCall(t, "t1", "x-1", badPair)
	src.addCall(t, "t1", "x-2", compacted, t1Reply, "end_turn")
	flag(src, "x-2")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	if all := strings.Join(msgs, "\n"); strings.Contains(all, "the folder changed") || !strings.Contains(all, compactedResult) {
		t.Fatalf("the history should be built from the accepted call:\n%s", all)
	}
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatal(err)
	}
}

// A history built from a stored request that holds the bad pair: the note
// moves in front of the system message, and the next turn is spliced,
// sound. A refused call is no base since the Codex review of 2026-12-14
// (TestRefusedOnlyCallIsNoBase), so the pair reaches a history only from a
// call the record holds as accepted; the mend still reads it right.
func TestStoredBadPairIsMended(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-0", badPair, t1Reply, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatalf("%v\n%s", err, strings.Join(msgs, "\n"))
	}
	at := -1
	for i, m := range msgs {
		if strings.Contains(m, "the folder changed") {
			at = i
		}
	}
	if at < 0 || !strings.Contains(msgs[at+1], "a late reminder") {
		t.Fatalf("the note should stand before the system message it followed:\n%s", strings.Join(msgs, "\n"))
	}
}

// A turn whose only main call the vendor refused, holding the bad pair: its
// request is no base, in any part. The next turn gets turn 1's prompt and a
// note, never the pair (Codex review, 2026-12-14).
func TestRefusedOnlyCallIsNoBase(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.refusedCall(t, "t1", "x-0", badPair)
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addTurn("t2", "which word?", "t1")
	rw := New(src).Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Refuse != nil || rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	b := string(rw.Body)
	if strings.Contains(b, "the folder changed") || strings.Contains(b, "env one") {
		t.Fatalf("the refused request is in the next turn's history:\n%s", b)
	}
	if !strings.Contains(b, "not acted on: its last model request failed with status 400") {
		t.Fatalf("no note naming the refusal:\n%s", b)
	}
}

func asRaw(msgs []string) []json.RawMessage {
	out := make([]json.RawMessage, len(msgs))
	for i, m := range msgs {
		out[i] = json.RawMessage(m)
	}
	return out
}

func slicesEdited(got []string, want ...string) bool {
	return strings.Join(got, ",") == strings.Join(want, ",")
}

// A note given in Claude Code's system layout keeps going in when the
// harness changes to its reminder layout inside the turn: its place counted
// the system message, so in the new layout it may fall between a tool call
// and its result, and it moves on to the next place a message may stand at,
// never out of the request (CodeRabbit, 2026-12-14).
func TestGivenNoteAcrossALayoutChange(t *testing.T) {
	src, r := twoTurns(t)
	notes := &fakeNotes{}
	r.SetNotes(notes)
	if rw := r.Rewrite("s", "t2", []byte(t2Loop), allBetas); rw.Body == nil {
		t.Fatal("not spliced")
	}
	notes.waiting = []event.Added{waitingNote(7, "given before the change")}
	rw := r.Rewrite("s", "t2", []byte(t2Loop), allBetas)
	evs := rw.Replied(200)
	if len(evs) != 1 || evs[0].Added[0].At != 4 {
		t.Fatalf("recorded %+v, want the note at 4", evs)
	}
	src.notes = append(src.notes, store.GivenNote{Exchange: "x-2", Added: evs[0].Added[0]})
	// The reminder layout with two tool loops: place 4 is the second call's
	// result.
	two := reminderReq(false, true)
	i := strings.Index(two, `],"system":`)
	two = two[:i] + `,{"role":"assistant","content":[{"type":"tool_use","id":"toolu_3","name":"Bash","input":{},"caller":{"type":"direct"}}]}` +
		`,{"role":"user","content":[{"tool_use_id":"toolu_3","type":"tool_result","content":"y","is_error":false}]}` + two[i:]
	got := r.Rewrite("s", "t2", []byte(two), allBetas)
	if got.Body == nil {
		t.Fatalf("not spliced: %+v", got.Events)
	}
	for _, e := range got.Events {
		if e.Kind == event.NoteHeld {
			t.Fatalf("the note was held: %s", e.Error)
		}
	}
	msgs := conversationOf(t, got.Body, "messages")
	if err := (claude{}).sound(asRaw(msgs)); err != nil || strings.Count(strings.Join(msgs, "\n"), "given before the change") != 1 {
		t.Fatalf("want the note once, sound (%v):\n%s", err, strings.Join(msgs, "\n"))
	}
}

// A session that runs in Claude Code's reminder layout only goes on past its
// second turn: turn 2's stored request has turn 1's history in front of its
// prompt, and is still read as the main thread's (Codex review, 2026-12-14).
func TestReminderOnlySessionGoesOn(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	t1 := strings.ReplaceAll(strings.ReplaceAll(reminderReq(true, false), "which word?", "remember the word kiwi"), "env two", "env one")
	src.addCall(t, "t1", "x-1", t1, t1Reply, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "which word?", "t1")
	r := New(src)
	rw := r.Rewrite("s", "t2", []byte(reminderReq(true, false)), allBetas)
	if rw.Body == nil {
		t.Fatalf("turn 2 not spliced: %+v", rw.Events)
	}
	src.addCall(t, "t2", "x-2", string(rw.Body), `{"role":"assistant","content":[{"type":"text","text":"kiwi"}]}`, "end_turn")
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	if p, err := r.Base("s"); err != nil || p.Turn != "t2" {
		t.Fatalf("base %+v %v, want turn 2", p, err)
	}
	src.addTurn("t3", "and again?", "t2")
	three := strings.ReplaceAll(reminderReq(true, false), "which word?", "and again?")
	rw3 := r.Rewrite("s", "t3", []byte(three), allBetas)
	if rw3.Body == nil {
		t.Fatalf("turn 3 not spliced: %+v", rw3.Events)
	}
	all := strings.Join(conversationOf(t, rw3.Body, "messages"), "\n")
	for _, w := range []string{"remember the word kiwi", "Noted: kiwi.", `"which word?"`, `"kiwi"`, "and again?"} {
		if !strings.Contains(all, w) {
			t.Errorf("turn 3 lacks %s:\n%s", w, all)
		}
	}
}

// A session that holds the record's sequence goes on: turn 1's call in the
// system layout was refused, and Claude Code's resend in its reminder layout
// was accepted but recorded history.compacted by an earlier build. That
// verdict has no summary behind it, so the accepted call is the next turn's
// history (Codex review, 2026-12-14).
func TestFalseCompactionVerdictIsIgnored(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.refusedCall(t, "t1", "x-0", badPair)
	resend := strings.ReplaceAll(strings.ReplaceAll(reminderReq(true, false), "which word?", "remember the word kiwi"), "env two", "env one")
	src.addCall(t, "t1", "x-1", resend, t1Reply, "end_turn")
	ft := src.turns["t1"]
	ft.exchanges[0].Compacted = true
	src.turns["t1"] = ft
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	r := New(src)
	if p, err := r.Base("s"); err != nil || p.Turn != "t1" {
		t.Fatalf("base %+v %v, want turn 1", p, err)
	}
	src.addTurn("t2", "which word?", "t1")
	rw := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	msgs := conversationOf(t, rw.Body, "messages")
	all := strings.Join(msgs, "\n")
	if !strings.Contains(all, "Noted: kiwi.") || strings.Contains(all, compactedResult) || strings.Contains(all, "compacted its context") {
		t.Fatalf("the history should be the accepted resend and its reply, with no compaction note:\n%s", all)
	}
	if err := (claude{}).sound(asRaw(msgs)); err != nil {
		t.Fatal(err)
	}
}
