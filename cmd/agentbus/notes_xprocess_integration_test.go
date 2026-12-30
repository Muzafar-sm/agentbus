//go:build integration

package main

// A note for a running turn (queue/notes.go) across real processes: control
// keeps it, the runner, a process of its own, hears of it on a heartbeat, its
// gateway's own replay lays it out in the turn's model calls from the record
// (replay/notes.go), and the call's context.added reaches control's record,
// which marks the note delivered. One test per API format: Anthropic
// (claude), OpenAI responses (codex) and Chat Completions (opencode on
// OpenRouter). It holds every finding of the two reviews of 2026-11-28 (Codex,
// turns t_0ea0d0c0e651be05 and t_dc2bc7216610e2e2).
//
// Nothing of the fake agent's own report is read or printed: it holds the
// agent's environment, which carries credentials (first review, P1).

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

const (
	noteXFirst  = "your folder changed: a.go"
	noteXSecond = "your folder changed again: b.go"
	noteXMid    = "your folder changed while you worked: c.go"
)

// noteXCase is one API format: its harness, control's upstream variable, the
// fake agent's variables for its first call and for the calls after the
// wait, the bodies, the vendor's reply, and where a request holds its
// conversation.
type noteXCase struct {
	name, harness, upstreamVar string
	firstVar, afterVar         string
	// first is every turn's first call, @PROMPT@ its prompt. step1, step2
	// and compacted are turn 1's calls after the note: its tool loop, one
	// step and then two, and a call after the agent compacted.
	first, step1, step2, compacted string
	reply                          string
	conversation                   string
	note                           func(text string) string
	// afterSummary is where a note goes in compacted's conversation.
	afterSummary int
	// mark is in compacted's body only. again is a call after a second
	// compaction, a tool loop as long as compacted's conversation, so that a
	// note at compacted's end would fall between a tool call and its result
	// there; againSummary is its summary's place.
	mark         string
	again        string
	againSummary int
	// agent makes the saved agent the turn runs on; nil runs on the harness.
	agent func(x *xproc) string
}

func noteXCases() []noteXCase {
	claudeHead := func(p string) string {
		return `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>r</system-reminder>"},{"type":"text","text":"` + p + `"}]},` +
			`{"role":"system","content":[{"type":"text","text":"# Environment\nenv\n\nToday's date is d.","cache_control":{"type":"ephemeral"}}]}`
	}
	claudeTail := `],"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`
	claudeStep := func(id string) string {
		return `,{"role":"assistant","content":[{"type":"tool_use","id":"` + id + `","name":"Bash","input":{"command":"ls"}}]}` +
			`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + id + `","content":"a.go"}]}`
	}
	// Every codex request of the agent's own line offers its tools (exec and
	// the rest), the requests after a compaction too: a request with none is
	// a side call, which never takes a note.
	codexHead := func(p string) string {
		return `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th-` + p + `","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[` +
			`{"type":"message","role":"developer","content":[{"type":"input_text","text":"base"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}},` +
			`{"type":"message","role":"user","content":[{"type":"input_text","text":"` + p + `"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["user.text"]}}`
	}
	codexStep := func(id string) string {
		return `,{"type":"function_call","call_id":"` + id + `","name":"exec","arguments":"{}"},{"type":"function_call_output","call_id":"` + id + `","output":"a.go"}`
	}
	chatHead := func(p string) string {
		return `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"You are opencode."},{"role":"user","content":"` + p + `"}`
	}
	chatTail := `],"tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],"stream":true,"stream_options":{"include_usage":true}}`
	chatStep := func(id string) string {
		return `,{"role":"assistant","content":null,"tool_calls":[{"id":"` + id + `","type":"function","function":{"name":"bash","arguments":"{}"}}]}` +
			`,{"role":"tool","tool_call_id":"` + id + `","content":"a.go"}`
	}
	return []noteXCase{
		{name: "anthropic", harness: "claude", upstreamVar: "AGENTBUS_TEST_UPSTREAM",
			firstVar: "ABTEST_FAKE_BODY", afterVar: "ABTEST_FAKE_CALL_AFTER",
			first: claudeHead("@PROMPT@") + claudeTail, step1: claudeHead("one") + claudeStep("t1") + claudeTail,
			step2: claudeHead("one") + claudeStep("t1") + claudeStep("t2") + claudeTail,
			compacted: `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. Summary: listed files."}]},` +
				`{"role":"system","content":"# Environment\nenv"}` + claudeStep("t3") + claudeTail,
			afterSummary: 1, reply: streamedReply, conversation: "messages",
			mark: "Summary: listed files.",
			again: `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"This session is being continued from a previous conversation. Summary: listed more files."}]}` +
				claudeStep("t4") + claudeStep("t5") + claudeTail,
			againSummary: 1,
			note: func(s string) string {
				return `{"role":"user","content":[{"type":"text","text":` + quoteJSON(notice.Of(notice.Note, s)) + `}]}`
			}},
		{name: "openai-responses", harness: "codex", upstreamVar: "AGENTBUS_TEST_CHATGPT_UPSTREAM",
			firstVar: "ABTEST_FAKE_CODEX_BODY", afterVar: "ABTEST_FAKE_CODEX_AFTER",
			first: codexHead("@PROMPT@") + "]}", step1: codexHead("one") + codexStep("c1") + "]}",
			step2: codexHead("one") + codexStep("c1") + codexStep("c2") + "]}",
			compacted: `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th-one","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[` +
				`{"type":"message","role":"developer","content":[{"type":"input_text","text":"base"}],"internal_chat_message_metadata_passthrough":{"content_item_kinds":["model.base_instructions"]}},` +
				`{"type":"compaction","encrypted_content":"U1VN"}` + codexStep("c3") + "]}",
			afterSummary: 2, reply: codexStream, conversation: "input",
			mark: `"U1VN"`,
			again: `{"model":"gpt-x","stream":true,"store":false,"prompt_cache_key":"th-one","tools":[{"type":"function","name":"exec","parameters":{"type":"object"}}],"input":[{"type":"compaction","encrypted_content":"U1VNMg=="}` +
				codexStep("c4") + codexStep("c5") + "]}",
			againSummary: 1,
			note: func(s string) string {
				return `{"type":"message","role":"user","content":[{"type":"input_text","text":` + quoteJSON(notice.Of(notice.Note, s)) + `}]}`
			}},
		{name: "chat-completions", harness: "opencode", upstreamVar: "AGENTBUS_TEST_OPENROUTER_UPSTREAM",
			firstVar: "ABTEST_FAKE_OPENCODE_BODY", afterVar: "ABTEST_FAKE_OPENCODE_AFTER",
			first: chatHead("@PROMPT@") + chatTail, step1: chatHead("one") + chatStep("k1") + chatTail,
			step2: chatHead("one") + chatStep("k1") + chatStep("k2") + chatTail,
			compacted: `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"You are opencode."},{"role":"user","content":"Summary: listed files."}` +
				chatStep("k3") + chatTail,
			afterSummary: 2, reply: opencodeStreamedReply, conversation: "messages",
			mark: "Summary: listed files.",
			again: `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"You are opencode."},{"role":"user","content":"Summary: listed more files."},{"role":"assistant","content":"Going on."}` +
				chatStep("k5") + chatTail,
			againSummary: 2,
			note:         func(s string) string { return `{"role":"user","content":` + quoteJSON(notice.Of(notice.Note, s)) + `}` },
			agent: func(x *xproc) string {
				code, b := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode",
					"access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"})
				var ag struct {
					ID string `json:"id"`
				}
				if code != http.StatusCreated || json.Unmarshal(b, &ag) != nil || ag.ID == "" {
					x.t.Fatalf("create the opencode agent: %d", code)
				}
				return ag.ID
			}},
	}
}

func quoteJSON(s string) string { b, _ := json.Marshal(s); return string(b) }

// conversationX is a request body's conversation, each message as sent.
func conversationX(t *testing.T, data, key string) []string {
	t.Helper()
	fields, err := body.Fields([]byte(data))
	if err != nil {
		t.Fatalf("a request is not JSON: %v", err)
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
	t.Fatalf("a request has no %s", key)
	return nil
}

func withNoteAtX(msgs []string, i int, note string) []string {
	return append(append(append([]string{}, msgs[:i]...), note), msgs[i:]...)
}

// noteEvents are the context.added events of a session that give a note,
// from control's record.
func (x *xproc) noteEvents(session string) []event.Event {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions/" + session + "/events")
	if code != 200 {
		x.t.Fatalf("GET events: %d", code)
	}
	var page struct {
		Events []event.Event `json:"events"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("events: %v", err)
	}
	var out []event.Event
	for _, e := range page.Events {
		if len(event.NotesGiven(e)) > 0 {
			out = append(out, e)
		}
	}
	return out
}

// addNote attaches text to turn as control's own plumbing does: no route
// adds a note. It writes control's queue while control is stopped
// (whileStopped), never beside a running control: a second writer of
// jobs.db can be refused at once (SQLITE_BUSY_SNAPSHOT, 3dd2155). A running
// turn hears the note once control is back; until then its calls carry
// none.
func (x *xproc) addNote(turn, text string) queue.Note {
	x.t.Helper()
	var n queue.Note
	x.whileStopped(func() {
		db, err := sql.Open("sqlite", filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			x.t.Fatal(err)
		}
		defer db.Close()
		res, err := db.Exec(`INSERT INTO notes(team, session, turn, text, created) SELECT team, session, turn, ?, ? FROM jobs WHERE turn = ?`, text, time.Now().UnixNano(), turn)
		if err != nil {
			x.t.Fatal(err)
		}
		n.Text = text
		if n.ID, err = res.LastInsertId(); err != nil {
			x.t.Fatal(err)
		}
	})
	return n
}

// undeliveredNotes counts session's notes control has not marked delivered,
// read from its queue read-only while it runs. Every note here is one
// addNote attached (no message's), so not delivered is all a pending one is.
func (x *xproc) undeliveredNotes(session string) int {
	x.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		x.t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes WHERE session = ? AND delivered IS NULL`, session).Scan(&n); err != nil {
		x.t.Fatalf("read control's notes: %v", err)
	}
	return n
}

// callStatus is the status control's record holds for a call of turn.
func (x *xproc) callStatus(turn, exchange string) int {
	x.t.Helper()
	code, b := x.get("/api/v0/turns/" + turn + "/calls?limit=500")
	var page struct {
		Calls []struct {
			Exchange string `json:"exchange"`
			Status   int    `json:"status"`
		} `json:"calls"`
	}
	if code != 200 || json.Unmarshal(b, &page) != nil {
		x.t.Fatalf("GET the turn's calls: %d", code)
	}
	for _, c := range page.Calls {
		if c.Exchange == exchange {
			return c.Status
		}
	}
	return 0
}

// xCall is one model call the fake vendor got, and its answer.
type xCall struct {
	body   string
	status int
}

// A note's life across processes, for each API format:
//   - the first call that carries it is refused (429): it is not delivered,
//     and the next call carries it again (second review, P2 1);
//   - the call the vendor accepts records it once, on control, with that
//     call's exchange and its place, and control marks it delivered;
//   - every later call of the turn carries it at that place, as the tool loop
//     grows (second review, P2 2), and after a compaction right after the
//     summary, never between a tool call and its result (first review, P2 4);
//   - the next turn's history, built from the turn's last call before the
//     compaction, keeps it, and the next turn is not refused (first review,
//     P1 2; second review, P2 2);
//   - a note attached once the turn has ended reaches the next turn's first
//     call, whatever its harness's instructions (first review, P2 3).
func TestXProcNoteLife(t *testing.T) {
	t.Parallel()
	for _, c := range noteXCases() {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gate, stop := filepath.Join(dir, "go"), filepath.Join(dir, "stop")
			var mu sync.Mutex
			var calls []xCall
			refused := false
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || len(b) == 0 {
					return
				}
				mu.Lock()
				defer mu.Unlock()
				carries := strings.Contains(string(b), noteXFirst)
				if carries && !refused {
					refused = true
					calls = append(calls, xCall{string(b), 429})
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(429)
					io.WriteString(w, `{"error":{"type":"rate_limit_error","message":"slow down"}}`)
					return
				}
				calls = append(calls, xCall{string(b), 200})
				if carries {
					os.WriteFile(stop, []byte("seen"), 0o600)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, c.reply)
			}))
			t.Cleanup(upstream.Close)
			seen := func() []xCall {
				mu.Lock()
				defer mu.Unlock()
				return append([]xCall{}, calls...)
			}

			after := "[" + c.step1 + "," + c.step2 + "," + c.compacted + "]"
			x := startServerEnv(t, []string{c.upstreamVar + "=" + upstream.URL}, c.harness)
			x.setModelKey("openrouter", testORKey)
			x.setAgentEnv(c.firstVar+"="+c.first, "ABTEST_FAKE_WAIT="+gate,
				c.afterVar+"="+after, "ABTEST_FAKE_AFTER_UNTIL="+stop, "ABTEST_FAKE_AFTER_PROMPT=one")
			x.addRunner("far", t.TempDir())
			fs := x.folders()
			agent := c.harness
			if c.agent != nil {
				agent = c.agent(x)
			}
			code, st := x.startTurnX(map[string]any{"agent": agent, "folder_ref": fs[0].Ref,
				"machine": fs[0].Machine, "prompt": "one"})
			if code/100 != 2 || st.Session == "" || st.Turn == "" {
				t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
			}
			waitFor(t, "the turn's first call", func() bool { return len(seen()) >= 1 })

			// Control attaches the note: internal plumbing, no route.
			n1 := x.addNote(st.Turn, noteXFirst)
			if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "turn 1 ended", func() bool { return x.turnState(st.Turn) == "completed" })

			// The calls before the runner heard of the note do not carry it;
			// every call from the refused one on carries it at its place.
			note := c.note(noteXFirst)
			one := conversationX(t, c.step1, c.conversation)
			want := map[string][]string{
				c.step1:     append(append([]string{}, one...), note),
				c.step2:     withNoteAtX(conversationX(t, c.step2, c.conversation), len(one), note),
				c.compacted: withNoteAtX(conversationX(t, c.compacted, c.conversation), c.afterSummary, note),
			}
			all := seen()
			if strings.Contains(all[0].body, noteXFirst) {
				t.Fatal("the call before the note carried it")
			}
			from := 1
			for from < len(all) && !strings.Contains(all[from].body, noteXFirst) {
				if all[from].body != c.step1 {
					t.Fatalf("call %d is not the tool loop's first step", from)
				}
				from++
			}
			all = all[from-1:]
			stages := map[string]int{}
			for i, cl := range all[1:] {
				got := conversationX(t, cl.body, c.conversation)
				matched := false
				for agentBody, w := range want {
					if strings.Join(got, "\n") == strings.Join(w, "\n") {
						stages[agentBody]++
						matched = true
					}
				}
				if !matched {
					t.Fatalf("call %d does not carry the note at its place:\n%s", i+from, strings.Join(got, "\n"))
				}
			}
			if all[1].status != 429 || stages[c.step1] < 2 || stages[c.step2] != 1 || stages[c.compacted] != 1 {
				t.Fatalf("calls by stage %v, the first after the note answered %d: want a refused call, then the accepted one, then one of each later",
					stages, all[1].status)
			}

			// Control's record: one context.added, of the accepted call, with
			// its place; the call's kept request holds the note; delivered.
			var evs []event.Event
			waitFor(t, "the note's context.added on control", func() bool {
				evs = x.noteEvents(st.Session)
				return len(evs) > 0
			})
			if len(evs) != 1 || evs[0].Exchange == "" || evs[0].Turn != st.Turn {
				t.Fatalf("%d note events, want one of a call of turn 1", len(evs))
			}
			if a := evs[0].Added; len(a) != 1 || a[0].Note != n1.ID || a[0].At != len(one) || a[0].Text != notice.Of(notice.Note, noteXFirst) {
				t.Fatalf("added %+v, want note %d at %d", a, n1.ID, len(one))
			}
			if s := x.callStatus(st.Turn, evs[0].Exchange); s != 200 {
				t.Fatalf("the note was recorded on a call answered %d, not the accepted one", s)
			}
			code, call := x.get("/api/v0/turns/" + st.Turn + "/calls/" + evs[0].Exchange)
			if code != 200 || !strings.Contains(string(call), noteXFirst) {
				t.Fatalf("GET the accepted call: %d, holds the note %v", code, strings.Contains(string(call), noteXFirst))
			}
			waitFor(t, "the note marked delivered", func() bool {
				return x.undeliveredNotes(st.Session) == 0
			})

			// A note attached after the turn ended waits for the next turn.
			n2 := x.addNote(st.Turn, noteXSecond)
			before := len(seen())
			code, st2 := x.startTurnX(map[string]any{"session": st.Session, "agent": agent, "prompt": "two"})
			if code/100 != 2 || st2.Turn == "" {
				t.Fatalf("turn 2: %d %+v", code, st2)
			}
			waitFor(t, "turn 2 ended", func() bool { return x.turnState(st2.Turn) == "completed" })
			two := seen()[before:]
			if len(two) != 1 || two[0].status != 200 {
				t.Fatalf("turn 2 made %d calls, want one accepted", len(two))
			}
			conv := conversationX(t, two[0].body, c.conversation)
			hist := strings.Join(conv, "\n")
			// The new note is the last message but Claude Code's trailing
			// system message, which a user message may not follow
			// (replay/order.go).
			last := len(conv) - 1
			for last > 0 && strings.HasPrefix(conv[last], `{"role":"system"`) {
				last--
			}
			if strings.Count(hist, noteXFirst) != 1 || !strings.Contains(hist, "a.go") || conv[last] != c.note(noteXSecond) {
				t.Fatalf("turn 2's call should hold turn 1's history with its note once, then the new note last:\n%s", hist)
			}
			waitFor(t, "the second note's context.added on control", func() bool {
				evs = x.noteEvents(st.Session)
				return len(evs) == 2
			})
			if evs[1].Turn != st2.Turn || evs[1].Exchange == "" || event.NotesGiven(evs[1])[0] != n2.ID {
				t.Fatalf("the second note event %+v, want one of turn 2's call", evs[1].Added)
			}
			waitFor(t, "the second note marked delivered", func() bool {
				return x.undeliveredNotes(st.Session) == 0
			})
		})
	}
}

// A note first given after the agent compacted, across processes, for each
// API format (review t_231bd9618295692d, 2026-11-28):
//   - every compacted call carries each note right after its summary, also
//     after a second compaction whose tool loop is as long as the first
//     compacted call, where a place known by counting messages falls
//     between a tool call and its result;
//   - the next turn's history is rebuilt from turn 1's last call before the
//     compaction, which did not carry the later note, so the next turn's
//     start carries it, from the record, once, after turn 1's work.
func TestXProcNoteAfterACompaction(t *testing.T) {
	t.Parallel()
	for _, c := range noteXCases() {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gate, stop, mid := filepath.Join(dir, "go"), filepath.Join(dir, "stop"), filepath.Join(dir, "mid")
			compacted := make(chan struct{})
			var once sync.Once
			var mu sync.Mutex
			var calls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || len(b) == 0 {
					return
				}
				mu.Lock()
				calls = append(calls, string(b))
				mu.Unlock()
				switch {
				case strings.Contains(string(b), noteXMid):
					os.WriteFile(mid, []byte("seen"), 0o600)
				case strings.Contains(string(b), c.mark):
					once.Do(func() { close(compacted) })
				case strings.Contains(string(b), noteXFirst):
					os.WriteFile(stop, []byte("seen"), 0o600)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, c.reply)
			}))
			t.Cleanup(upstream.Close)
			seen := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return append([]string{}, calls...)
			}

			after := "[" + c.step1 + "," + c.compacted + "," + c.again + "]"
			x := startServerEnv(t, []string{c.upstreamVar + "=" + upstream.URL}, c.harness)
			x.setModelKey("openrouter", testORKey)
			x.setAgentEnv(c.firstVar+"="+c.first, "ABTEST_FAKE_WAIT="+gate,
				c.afterVar+"="+after, "ABTEST_FAKE_AFTER_UNTIL="+stop, "ABTEST_FAKE_AFTER_HOLD=1="+mid,
				"ABTEST_FAKE_AFTER_PROMPT=one")
			x.addRunner("far", t.TempDir())
			fs := x.folders()
			agent := c.harness
			if c.agent != nil {
				agent = c.agent(x)
			}
			code, st := x.startTurnX(map[string]any{"agent": agent, "folder_ref": fs[0].Ref,
				"machine": fs[0].Machine, "prompt": "one"})
			if code/100 != 2 || st.Turn == "" {
				t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
			}
			waitFor(t, "the turn's first call", func() bool { return len(seen()) >= 1 })
			x.addNote(st.Turn, noteXFirst)
			if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			testwait.Recv(t, "the agent to compact", compacted)
			// The agent repeats its compacted call until one carries this
			// note (ABTEST_FAKE_AFTER_HOLD). Those made while control is
			// away for it are compacted calls without it, as before.
			n2 := x.addNote(st.Turn, noteXMid)
			waitFor(t, "turn 1 ended", func() bool { return x.turnState(st.Turn) == "completed" })

			// Every compacted call: the notes right after its summary.
			first, later := c.note(noteXFirst), c.note(noteXMid)
			comp := conversationX(t, c.compacted, c.conversation)
			again := conversationX(t, c.again, c.conversation)
			both := func(msgs []string, at int) []string {
				return append(append(append([]string{}, msgs[:at]...), first, later), msgs[at:]...)
			}
			carried, agains := 0, 0
			for i, b := range seen() {
				got := strings.Join(conversationX(t, b, c.conversation), "\n")
				switch {
				case strings.Contains(b, c.mark) && strings.Contains(b, noteXMid):
					carried++
					if want := strings.Join(both(comp, c.afterSummary), "\n"); got != want {
						t.Fatalf("call %d, compacted:\n%s\nwant:\n%s", i, got, want)
					}
				case strings.Contains(b, c.mark):
					if want := strings.Join(withNoteAtX(comp, c.afterSummary, first), "\n"); got != want {
						t.Fatalf("call %d, compacted:\n%s\nwant:\n%s", i, got, want)
					}
				case strings.Contains(b, "listed more files") || strings.Contains(b, "U1VNMg=="):
					agains++
					if want := strings.Join(both(again, c.againSummary), "\n"); got != want {
						t.Fatalf("call %d, after a second compaction:\n%s\nwant:\n%s", i, got, want)
					}
				}
			}
			if carried < 1 || agains != 1 {
				t.Fatalf("%d compacted calls carried the later note and %d came after a second compaction, want at least 1 and 1", carried, agains)
			}
			var evs []event.Event
			waitFor(t, "both notes on control", func() bool {
				evs = x.noteEvents(st.Session)
				return len(evs) == 2
			})
			if a := evs[1].Added; a[0].Note != n2.ID || a[0].At != c.afterSummary {
				t.Fatalf("the later note was recorded %+v, want at %d", a, c.afterSummary)
			}

			// Turn 2 hears both notes once, the later one after turn 1's work.
			before := len(seen())
			code, st2 := x.startTurnX(map[string]any{"session": st.Session, "agent": agent, "prompt": "two"})
			if code/100 != 2 || st2.Turn == "" {
				t.Fatalf("turn 2: %d %+v", code, st2)
			}
			waitFor(t, "turn 2 ended", func() bool { return x.turnState(st2.Turn) == "completed" })
			two := seen()[before:]
			if len(two) != 1 {
				t.Fatalf("turn 2 made %d calls, want 1", len(two))
			}
			conv := conversationX(t, two[0], c.conversation)
			hist := strings.Join(conv, "\n")
			at := -1
			for i, m := range conv {
				if strings.Contains(m, noteXMid) {
					at = i
				}
			}
			if strings.Count(hist, noteXFirst) != 1 || strings.Count(hist, noteXMid) != 1 || at < 0 ||
				!strings.Contains(strings.Join(conv[:at], "\n"), "a.go") || !strings.Contains(conv[len(conv)-1], "two") {
				t.Fatalf("turn 2's call should hold both notes once, the later one after turn 1's work:\n%s", hist)
			}
			waitFor(t, "both notes delivered", func() bool {
				return x.undeliveredNotes(st.Session) == 0
			})
		})
	}
}

// sessionEvents are a session's events in control's record.
func (x *xproc) sessionEvents(session string) []event.Event {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions/" + session + "/events")
	var page struct {
		Events []event.Event `json:"events"`
	}
	if code != 200 || json.Unmarshal(b, &page) != nil {
		x.t.Fatalf("GET events: %d", code)
	}
	return page.Events
}

// A note meets Claude Code's trailing role-system message, across processes
// (2026-12-14: 94 calls refused with "role system must precede an assistant
// message or end the array", Claude Code 2.1.333 and 2.1.341). The runner's
// gateway puts the note before the system message, the vendor gets a body
// with no system message followed by a user message, and control's record
// says the call was changed: model.responded's edited names the notes, and
// on the next turn, replayed, the history too.
func TestXProcNoteBeforeATrailingSystemMessage(t *testing.T) {
	t.Parallel()
	const note = "the run_command result"
	head := func(p string) string {
		return `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>r</system-reminder>"},{"type":"text","text":"` + p + `"}]},` +
			`{"role":"system","content":[{"type":"text","text":"# Environment\nenv\n\nToday's date is d.","cache_control":{"type":"ephemeral"}}]}`
	}
	tail := `],"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`
	step := head("one") + `,{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"ls"}}]}` +
		`,{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"a.go"}]}` +
		`,{"role":"system","content":[{"type":"text","text":"# Environment update\nThe folder changed."}]}` + tail

	dir := t.TempDir()
	gate, stop := filepath.Join(dir, "go"), filepath.Join(dir, "stop")
	var mu sync.Mutex
	var calls []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || len(b) == 0 {
			return
		}
		mu.Lock()
		calls = append(calls, string(b))
		mu.Unlock()
		if strings.Contains(string(b), note) {
			os.WriteFile(stop, []byte("seen"), 0o600)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, streamedReply)
	}))
	t.Cleanup(upstream.Close)
	seen := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string{}, calls...)
	}

	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + upstream.URL}, "claude")
	x.setAgentEnv("ABTEST_FAKE_BODY="+head("@PROMPT@")+tail, "ABTEST_FAKE_WAIT="+gate,
		"ABTEST_FAKE_CALL_AFTER=["+step+"]", "ABTEST_FAKE_AFTER_UNTIL="+stop, "ABTEST_FAKE_AFTER_PROMPT=one")
	x.addRunner("far", t.TempDir())
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "one"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	waitFor(t, "the turn's first call", func() bool { return len(seen()) >= 1 })
	x.addNote(st.Turn, note)
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "turn 1 ended", func() bool { return x.turnState(st.Turn) == "completed" })

	systemThenUser := func(conv []string) bool {
		for i := 0; i+1 < len(conv); i++ {
			if strings.HasPrefix(conv[i], `{"role":"system"`) && strings.HasPrefix(conv[i+1], `{"role":"user"`) {
				return true
			}
		}
		return false
	}
	carried := 0
	for i, b := range seen() {
		conv := conversationX(t, b, "messages")
		if systemThenUser(conv) {
			t.Fatalf("call %d has a system message followed by a user message:\n%s", i, strings.Join(conv, "\n"))
		}
		if strings.Contains(b, note) {
			carried++
			n := len(conv)
			if !strings.Contains(conv[n-2], note) || !strings.Contains(conv[n-1], "Environment update") {
				t.Fatalf("call %d: the note should stand right before the trailing system message:\n%s", i, strings.Join(conv, "\n"))
			}
		}
	}
	if carried == 0 {
		t.Fatal("no call carried the note")
	}
	var evs []event.Event
	waitFor(t, "the note's context.added on control", func() bool {
		evs = x.noteEvents(st.Session)
		return len(evs) == 1
	})
	edited := func(exchange string) []string {
		for _, e := range x.sessionEvents(st.Session) {
			if e.Kind == event.ModelResponded && e.Exchange == exchange {
				return e.Edited
			}
		}
		return nil
	}
	if got := edited(evs[0].Exchange); strings.Join(got, ",") != "notes" {
		t.Fatalf("the call that carried the note: model.responded edited %v, want [notes]", got)
	}

	// Turn 2 is replayed: its call carries turn 1's history, and its
	// model.responded says so.
	before := len(seen())
	code, st2 := x.startTurnX(map[string]any{"session": st.Session, "agent": "claude", "prompt": "two"})
	if code/100 != 2 || st2.Turn == "" {
		t.Fatalf("turn 2: %d %+v", code, st2)
	}
	waitFor(t, "turn 2 ended", func() bool { return x.turnState(st2.Turn) == "completed" })
	two := seen()[before:]
	if len(two) != 1 || !strings.Contains(two[0], note) || systemThenUser(conversationX(t, two[0], "messages")) {
		t.Fatalf("turn 2 made %d calls; its call should carry turn 1's history, its note before the system message", len(two))
	}
	var hist []string
	waitFor(t, "turn 2's model.responded on control", func() bool {
		for _, e := range x.sessionEvents(st.Session) {
			if e.Kind == event.ModelResponded && e.Turn == st2.Turn {
				hist = e.Edited
				return true
			}
		}
		return false
	})
	if strings.Join(hist, ",") != "history" {
		t.Fatalf("turn 2's model.responded edited %v, want [history]", hist)
	}
}
