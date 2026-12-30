package replay

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/store"
)

// A turn that ran no model (a shell turn: a person's "!" line, or a
// run_command) is part of the session's history: the next model turn's
// requests carry its line, exit code and the end of its output, after the
// turn before it, in each format.

// addRan stores a turn that ran no model after the newest turn: line, exit
// code 3, and out as its output.
func (f *fakeSource) addRan(id, line, out string) {
	f.addTurn(id, line, "")
	f.setEnd(id, store.TurnEnd{Closed: true, ExitCode: intp(3)})
	ft := f.turns[id]
	ft.ran = store.Ran{NoModel: true, Started: true, Line: line, ExitCode: intp(3), Output: out, OutputBytes: int64(len(out))}
	f.turns[id] = ft
}

// longOutput is more than store.RanCut, with a head that must be cut and a
// tail that must stay.
var longOutput = "HEAD-GOES\n" + strings.Repeat("x", store.RanCut) + "\nTAIL-STAYS\n"

// ranShown checks text is a shell turn's whole entry: the line, the exit
// code, the output's tail and not its head, and the note naming the turn.
func ranShown(t *testing.T, text string) {
	t.Helper()
	for _, want := range []string{"$ go test ./...", "exit code: 3", "TAIL-STAYS",
		"GET /api/v0/turns/t_sh", "of " + itoa(len(longOutput)) + " bytes"} {
		if !strings.Contains(text, want) {
			t.Fatalf("entry lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "HEAD-GOES") {
		t.Fatalf("the output's head is not cut:\n%s", text)
	}
}

// blockText is the text of a Claude message's text blocks.
func blockText(t *testing.T, m json.RawMessage) string {
	t.Helper()
	var v struct {
		Content []struct{ Type, Text string }
	}
	if err := json.Unmarshal(m, &v); err != nil {
		t.Fatalf("not a message of blocks: %s", m)
	}
	var b strings.Builder
	for _, c := range v.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func TestRanTurnInClaudeHistory(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addRan("t_sh", "go test ./...", longOutput)
	r := New(src)
	plan, msgs := replayTurn(t, src, r, "t2", "what failed?", okReply, "end_turn", 200)
	if plan.Turn != "t_sh" || plan.Failed != "" {
		t.Fatalf("plan %+v, want t_sh", plan)
	}
	m1 := mustElements(t, field([]byte(t1Last), "messages"))
	n := len(m1)
	checkPrefix(t, "t2 after t1", m1, msgs, n)
	if got := stripped(t, msgs[n]); got != t1Reply {
		t.Fatalf("t1's reply %s", got)
	}
	// A user message with the entry, then AgentBus's note as the assistant,
	// then the new prompt.
	if role(msgs[n+1]) != "user" || role(msgs[n+2]) != "assistant" || role(msgs[n+3]) != "user" {
		t.Fatalf("roles %s %s %s, want user assistant user", role(msgs[n+1]), role(msgs[n+2]), role(msgs[n+3]))
	}
	ranShown(t, blockText(t, msgs[n+1]))
	if note := blockText(t, msgs[n+2]); !strings.HasPrefix(note, notePrefix) {
		t.Fatalf("the assistant message is not AgentBus's note: %s", note)
	}
	if !hasPrompt(msgs[n+3:n+4], "what failed?") {
		t.Fatalf("the new prompt does not follow: %s", msgs[n+3])
	}
	// The turn after carries it once, from t2's own request.
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	_, m3 := replayTurn(t, src, r, "t3", "go on", okReply, "end_turn", 200)
	if c := countIn(m3, "TAIL-STAYS"); c != 1 {
		t.Fatalf("the entry is %d times in t3, want once", c)
	}
}

func TestRanTurnInCodexHistory(t *testing.T) {
	src, _ := codexTwoTurns(t)
	// codexTwoTurns adds t2; the shell turn comes in its place.
	delete(src.turns, "t2")
	src.order = src.order[1:]
	src.addRan("t_sh", "go test ./...", longOutput)
	r := NewCodex(src)
	plan, err := r.Base("s")
	if err != nil || plan.Turn != "t_sh" {
		t.Fatalf("plan %+v %v, want t_sh", plan, err)
	}
	src.addTurn("t2", p2, plan.Turn)
	rw := r.Rewrite("s", "t2", []byte(codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...)), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	in := inputOf(t, rw.Body)
	head := append(context("a", "read-only"), prompt("a", p1), reasoning1, answer1)
	eqItems(t, "t1's history first", in[:len(head)], head)
	entry := json.RawMessage(in[len(head)])
	if role(entry) != "user" {
		t.Fatalf("the entry is not a user message: %s", entry)
	}
	text, _ := openai.PromptText(entry)
	ranShown(t, text)
	eqItems(t, "the prompt last", in[len(head)+1:], []string{prompt("b", p2)})
}

func TestRanTurnInChatCompletionsHistory(t *testing.T) {
	src, _ := chatTwoTurns(t)
	delete(src.turns, "t2")
	src.order = src.order[1:]
	src.addRan("t_sh", "go test ./...", longOutput)
	r := NewChatCompletions(src)
	plan, err := r.Base("s")
	if err != nil || plan.Turn != "t_sh" {
		t.Fatalf("plan %+v %v, want t_sh", plan, err)
	}
	src.addTurn("t2", chatP2, plan.Turn)
	rw := r.Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	got := messagesOf(t, rw.Body)
	head := []string{chatSysMsg(chatSys), chatUser(chatP1), chatAsst}
	eqItems(t, "t1's history first", got[:len(head)], head)
	var m struct{ Role, Content string }
	if err := json.Unmarshal([]byte(got[len(head)]), &m); err != nil || m.Role != "user" {
		t.Fatalf("the entry is not a user message: %s", got[len(head)])
	}
	ranShown(t, m.Content)
	eqItems(t, "the prompt last", got[len(head)+1:], []string{chatUser(chatP2)})
}

// A turn that ran no model and ran no line (no exit code: it never started)
// has nothing to add: the history is the turn before it, unchanged.
func TestRanTurnWithNothingToAdd(t *testing.T) {
	src, _ := chatTwoTurns(t)
	delete(src.turns, "t2")
	src.order = src.order[1:]
	src.addTurn("t_x", "some-program", "")
	ft := src.turns["t_x"]
	ft.ran = store.Ran{NoModel: true, Line: "some-program"}
	ft.end = store.TurnEnd{Closed: true, Error: "it could not start"}
	src.turns["t_x"] = ft
	r := NewChatCompletions(src)
	src.addTurn("t2", chatP2, "t_x")
	rw := r.Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	eqItems(t, "messages", messagesOf(t, rw.Body), []string{chatSysMsg(chatSys), chatUser(chatP1), chatAsst, chatUser(chatP2)})
}

// WhatIf has no row for a turn that ran no model, and the turn after it
// carries in each arm what the record carried: the turn before it, then
// the entry.
func TestWhatIfFoldsRanTurn(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addRan("t_sh", "go test ./...", longOutput)
	r := New(src)
	replayTurn(t, src, r, "t2", "what failed?", okReply, "end_turn", 200)
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	got, err := New(src).WhatIf("s", 0.5)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Turn != "t1" || got[1].Turn != "t2" {
		t.Fatalf("rows %+v, want t1 and t2", got)
	}
	w := got[1]
	if w.Problem != "" || w.From != "t_sh" {
		t.Fatalf("t2: %+v", w)
	}
	if w.Off.Messages != w.Real.Messages || w.Off.Tokens != w.Real.Tokens {
		t.Errorf("off %+v, the record carried %+v", w.Off, w.Real)
	}
	if !w.Real.ContextKept || !w.Off.ContextKept || w.ContextTokens == 0 {
		t.Errorf("the chain's standing context: %d tokens, kept %v %v", w.ContextTokens, w.Real.ContextKept, w.Off.ContextKept)
	}
}

// A model turn that did not finish, then a turn that ran no model: the next
// model turn still recovers from the one that did not finish.
func TestRanTurnKeepsTheFailedTurn(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.addCall(t, "t1", "x-1", t1Last, t1Reply, "end_turn")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", "fix the parser", "t1")
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	src.addRan("t_sh", "git status", "clean\n")
	src.addRan("t_sh2", "ls", "a.txt\n")
	plan, err := New(src).Base("s")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Turn != "t_sh2" || plan.FailedTurn != "t2" || !strings.HasPrefix(plan.Failed, "it was not acted on") {
		t.Fatalf("plan %+v, want t_sh2 recovering from t2", plan)
	}
}

// A turn that ran no model stays in the history once the budget summarises
// the turns around it: the summary keeps its line, its exit code and its
// output's end, in each format, until a step leaves its log out with the
// oldest. (Before, the summary kept only the model's words, so the entry
// left the history and AgentBus's note after it pointed at nothing.)
func TestRanTurnKeptBySummary(t *testing.T) {
	for _, s := range []session{claudeSession, codexSession, chatSession} {
		s.ranAfter = 2
		ps := s.run(t, 16, 12000)
		summarised := 0
		for i := 3; i < len(ps); i++ {
			all := string(joinArray(ps[i].first))
			text := ""
			for _, m := range ps[i].first {
				if strings.Contains(string(m), "Earlier turns of this session") {
					text = summaryOf(t, s, m)
				}
			}
			left, logs := parseSummary(text)
			gone := left.n > 0 && (left.oldest == "t1" || left.oldest == "t2") && (left.newest != "t1")
			if gone {
				continue // t2's log, with the entry, was left out with the oldest
			}
			inSummary := false
			for _, e := range logs {
				if e.turn == "t2" {
					inSummary = true
					for _, want := range []string{"$ go test ./...", "exit code: 3", "TAIL-STAYS", "GET /api/v0/turns/t_sh"} {
						if !strings.Contains(e.text, want) {
							t.Fatalf("%s t%d: t2's log lacks %q:\n%s", s.name, i, want, e.text)
						}
					}
					if strings.Contains(e.text, ranSeen) {
						t.Fatalf("%s t%d: t2's log keeps the note that points at the entry:\n%s", s.name, i, e.text)
					}
				}
			}
			if inSummary {
				summarised++
				continue
			}
			if !strings.Contains(all, "$ go test ./...") || !strings.Contains(all, "exit code: 3") {
				t.Fatalf("%s t%d: the request carries no entry for t_sh, and no summary holds it", s.name, i)
			}
		}
		if summarised == 0 {
			t.Fatalf("%s: no request had t2 in the summary", s.name)
		}
	}
}

// IsRanText knows every entry RanText writes, and nothing else that opens
// like AgentBus's text.
func TestIsRanText(t *testing.T) {
	r := store.Ran{NoModel: true, Started: true, Line: "ls", Output: "a\n", OutputBytes: 2}
	if !store.IsRanText(store.RanText("t_sh", r)) {
		t.Fatal("RanText's own entry is not known")
	}
	for _, s := range []string{"", "ls", notePrefix + ranSeen, summaryMark,
		"[AgentBus: turn t_x was stopped.]", "x [AgentBus: turn t_sh of this session ran a command line in its folder, with no model. ]"} {
		if store.IsRanText(s) {
			t.Errorf("%q is taken for an entry", s)
		}
	}
}

// A summary's log of a long entry keeps its exit code whatever the length
// of its line and output, and the line's start and the output's end.
func TestRanLogKeepsTheExitCode(t *testing.T) {
	line := "echo LINE-START " + strings.Repeat("y", 1600)
	r := store.Ran{NoModel: true, Started: true, Line: line, ExitCode: intp(7), Output: longOutput, OutputBytes: int64(len(longOutput))}
	got := ranLog(store.RanText("t_sh", r))
	for _, want := range []string{"exit code: 7", "LINE-START", "TAIL-STAYS", "end of turn t_sh's", "of this session ran a command line"} {
		if !strings.Contains(got, want) {
			t.Fatalf("the log lacks %q:\n%s", want, got)
		}
	}
	if len(got) > logBytes+200 {
		t.Fatalf("the log is %d bytes, over %d", len(got), logBytes)
	}
}

// A model turn whose history is lost, then turns whose history is built on
// it: turns that ran no model, or one that failed before it called the
// model. Base names the lost turn, the one its reason names, never the
// newest turn (Codex reviews, 2026-12-14, two rounds), in each format.
func TestLostHistoryNamesItsTurn(t *testing.T) {
	after := map[string]func(*fakeSource){
		"command turns": func(src *fakeSource) {
			src.addRan("t_sh", "git status", "clean\n")
			src.addRan("t_sh2", "ls", "a.txt\n")
		},
		"a turn never acted on": func(src *fakeSource) {
			src.addTurn("t2", "do it", "t1")
			src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(1)})
		},
	}
	for name, newR := range map[string]func(Source) *Replayer{"claude": New, "codex": NewCodex, "opencode": NewChatCompletions} {
		for then, add := range after {
			src := newSource()
			src.addTurn("t1", "remember the word kiwi", "")
			ft := src.turns["t1"]
			ft.incomplete = true
			src.turns["t1"] = ft
			src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
			add(src)
			_, err := newR(src).Base("s")
			nb, ok := errors.AsType[*NoBase](err)
			if !ok || nb.Turn != "t1" || !strings.Contains(nb.Why, "turn t1 ") || !errors.Is(err, ErrUnusable) {
				t.Errorf("%s, then %s: base error %v (%+v), want t1 named as unusable", name, then, err, nb)
			}
		}
	}
}
