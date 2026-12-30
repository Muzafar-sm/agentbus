package replay

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/store"
)

// A harness that compacts inside one turn is let through, and the next turn
// is built from the record, never from the harness's summary: the newest
// request from before the compaction whose reply asked for tools, those
// tools' results as "ran, in the record", then a note with the model's last
// words. One test per format (Claude Code's is
// TestCompactedTurnIsRebuiltFromTheRecord).

func TestCodexCompactedTurnIsRebuiltFromTheRecord(t *testing.T) {
	src := newSource()
	src.addTurn("t1", p1, "")
	call := `{"type":"function_call","id":"fc_1","call_id":"call_1","name":"shell","arguments":"{\"command\":\"ls\"}"}`
	r := NewCodex(src)
	src.through(t, r, "t1", "x0", t1Req(), func(b string) { src.addCodexCall(t, "t1", "x0", b, completedCall, items(call)) })
	compacted := codexReq(thread1, append(context("a", "read-only"), prompt("a", p1),
		`{"type":"compaction","encrypted_content":"Q09NUA=="}`)...)
	src.through(t, r, "t1", "x1", compacted, func(b string) { src.addCodexCall(t, "t1", "x1", b, completedCall, items(answer2)) })
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	if p, err := r.Base("s"); err != nil || p.Turn != "t1" || p.Failed != "" {
		t.Fatalf("base %+v %v", p, err)
	}
	src.addTurn("t2", p2, "t1")
	rw := r.Rewrite("s", "t2", []byte(codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...)), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	in := strings.Join(inputOf(t, rw.Body), "\n")
	if strings.Contains(in, `"compaction"`) || !strings.Contains(in, `"call_id":"call_1"`) ||
		!strings.Contains(in, compactedResult) || !strings.Contains(in, "compacted its context") || !strings.Contains(in, "kiwi") {
		t.Errorf("input:\n%s", in)
	}
	codexSession.paired(t, mustElements(t, field(rw.Body, "input")))
}

func TestChatCompletionsCompactedTurnIsRebuiltFromTheRecord(t *testing.T) {
	src := newSource()
	src.addTurn("t1", chatP1, "")
	r := NewChatCompletions(src)
	src.through(t, r, "t1", "x0", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)), func(b string) { src.addChatCall(t, "t1", "x0", b, chatTools, chatCall) })
	src.through(t, r, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser("summary of the turn so far")), func(b string) {
		src.addChatCall(t, "t1", "x1", b, chatStop, chatAns2)
	})
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	if p, err := r.Base("s"); err != nil || p.Turn != "t1" || p.Failed != "" {
		t.Fatalf("base %+v %v", p, err)
	}
	src.addTurn("t2", chatP2, "t1")
	rw := r.Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	msgs := messagesOf(t, rw.Body)
	all := strings.Join(msgs, "\n")
	if strings.Contains(all, "summary of the turn so far") || !strings.Contains(all, compactedResult) ||
		!strings.Contains(all, "compacted its context") || !strings.Contains(all, "kiwi") {
		t.Errorf("messages:\n%s", all)
	}
	chatSession.paired(t, mustElements(t, field(rw.Body, "messages")))
}

// A main request that is not in the fresh layout before any request of the
// turn carried the history is refused: sent on, the model would see a turn
// with no past.
func TestNotFreshBeforeTheHistoryIsRefused(t *testing.T) {
	_, r := twoTurns(t)
	noEnv := strings.ReplaceAll(t2First("which word?"), `# Environment\n`, `# Surroundings\n`)
	if rw := r.Rewrite("s", "t2", []byte(noEnv), allBetas); rw.Refuse == nil {
		t.Fatal("a first request in an unknown layout was not refused")
	}
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":"Summary: ..."},{"role":"system","content":"` + sys2 + `"}],` + top + `}`
	if rw := r.Rewrite("s", "t2", []byte(compacted), allBetas); rw.Refuse == nil {
		t.Errorf("a request not in the fresh layout went on before the history was carried: %+v", rw)
	}
}

// A full memo drops only closed turns: a running turn that carried the
// history keeps its fitted bytes and still has a compaction let through.
func TestFullMemoKeepsOpenTurnsHistory(t *testing.T) {
	src, r := twoTurns(t)
	first := r.Rewrite("s", "t2", []byte(t2First("which word?")), allBetas)
	if first.Body == nil {
		t.Fatal("the main thread's first request was not spliced")
	}
	for i := 0; i < memoMax; i++ {
		id := "c" + strings.Repeat("x", i%7) + string(rune('a'+i%26)) + string(rune('a'+i/26))
		src.turns[id] = fakeTurn{prompt: "p", closed: true}
		r.mu.Lock()
		r.carried[[2]string{"s", id}] = true
		r.fits[[2]string{"s", id}] = &history{}
		r.mu.Unlock()
	}
	src.addTurn("t3", "and again?", "t1")
	if rw := r.Rewrite("s", "t3", []byte(t2First("and again?")), allBetas); rw.Body == nil {
		t.Fatalf("t3's first request: %+v", rw)
	}
	r.mu.Lock()
	_, fitted := r.fits[[2]string{"s", "t2"}]
	nf, nc := len(r.fits), len(r.carried)
	r.mu.Unlock()
	if !fitted || nf != 2 || nc != 2 {
		t.Errorf("t2 fitted %v; %d fits and %d carried left, want only the open turns", fitted, nf, nc)
	}
	compacted := `{"model":"claude-x","messages":[{"role":"user","content":"Summary: ..."},{"role":"system","content":"` + sys2 + `"}],` + top + `}`
	passedCompacted(t, r.Rewrite("s", "t2", []byte(compacted), allBetas))
}

// Codex compacts inside a replayed turn, whose fresh thread id differs from
// the session's. The turn's requests, the compacted ones too, are recorded
// under the session's one thread id, so the next turn sees the compaction
// and the turn's final answer (review t_9f7ff3c2866b0f64: the compacted
// requests kept the fresh id, were read as another thread, and the final
// answer was lost).
func TestCodexCompactionInAReplayedTurn(t *testing.T) {
	src, r := codexTwoTurns(t)
	ctx := context("b", "read-only")
	call := `{"type":"function_call","id":"fc_2","call_id":"call_2","name":"shell","arguments":"{\"command\":\"ls\"}"}`
	first := r.Rewrite("s", "t2", []byte(codexReq(thread2, append(ctx, prompt("b", p2))...)), allBetas)
	if first.Body == nil {
		t.Fatalf("not spliced: %+v", first.Events)
	}
	src.addCodexCall(t, "t2", "y0", string(first.Body), completedCall, items(call))
	compacted := codexReq(thread2, append(ctx, prompt("b", p2), `{"type":"compaction","encrypted_content":"Q09NUA=="}`)...)
	src.through(t, r, "t2", "y1", compacted, func(b string) { src.addCodexCall(t, "t2", "y1", b, completedCall, items(answer2)) })
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(0)})

	if p, err := r.Base("s"); err != nil || p.Turn != "t2" {
		t.Fatalf("base %+v %v", p, err)
	}
	src.addTurn("t3", p3, "t2")
	next := r.Rewrite("s", "t3", []byte(codexReq(thread3, append(context("c", "read-only"), prompt("c", p3))...)), allBetas)
	if next.Body == nil {
		t.Fatalf("t3 not spliced: %+v", next.Events)
	}
	in := strings.Join(inputOf(t, next.Body), "\n")
	if !strings.Contains(in, "compacted its context") || !strings.Contains(in, compactedResult) ||
		!strings.Contains(in, `last words in the turn were:\nkiwi`) {
		t.Errorf("t3's input lost t2's compaction or final answer:\n%s", in)
	}
}

// A call the vendor refused is never the base of a compacted turn's history,
// for codex and OpenCode as for Claude Code (TestRefusedCallIsNoBase): the
// history is built from the accepted call before it, here one with no kept
// reply, so only the vendor's answer tells the two apart.
func TestCodexRefusedCallIsNoBase(t *testing.T) {
	src := newSource()
	src.addTurn("t1", p1, "")
	src.addCodexCall(t, "t1", "x0", t1Req(), store.Call{Responded: true, Status: 200, Stop: "incomplete"}, "")
	refused := codexReq(thread1, append(context("a", "read-only"), prompt("a", p1),
		`{"type":"message","role":"user","content":[{"type":"input_text","text":"REFUSED-MARK"}]}`)...)
	src.addCodexCall(t, "t1", "x1", refused, store.Call{Responded: true, Status: 400}, "")
	compacted := codexReq(thread1, append(context("a", "read-only"), prompt("a", p1),
		`{"type":"compaction","encrypted_content":"Q09NUA=="}`)...)
	src.addCodexCall(t, "t1", "x2", compacted, completedCall, items(answer2))
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", p2, "t1")
	rw := NewCodex(src).Rewrite("s", "t2", []byte(codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...)), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	in := strings.Join(inputOf(t, rw.Body), "\n")
	if strings.Contains(in, "REFUSED-MARK") || !strings.Contains(in, p1) {
		t.Errorf("the history should be built from the accepted call:\n%s", in)
	}
}

func TestChatCompletionsRefusedCallIsNoBase(t *testing.T) {
	src := newSource()
	src.addTurn("t1", chatP1, "")
	src.addChatCall(t, "t1", "x0", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)), store.Call{Responded: true, Status: 200}, "")
	src.addChatCall(t, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1), chatUser("REFUSED-MARK")),
		store.Call{Responded: true, Status: 400}, "")
	src.addChatCall(t, "t1", "x2", chatReq("glm", chatSysMsg(chatSys), chatUser("summary of the turn so far")), chatStop, chatAns2)
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	src.addTurn("t2", chatP2, "t1")
	rw := NewChatCompletions(src).Rewrite("s", "t2", []byte(chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2))), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	all := strings.Join(messagesOf(t, rw.Body), "\n")
	if strings.Contains(all, "REFUSED-MARK") || !strings.Contains(all, chatP1) {
		t.Errorf("the history should be built from the accepted call:\n%s", all)
	}
}

// A refused call after an accepted compacted one: the history is the
// compacted turn's, built from the record, never "not acted on"
// (CodeRabbit, 2026-12-14: the accepted compacted call was passed over with
// the refused one, and the turn's work was lost).
func TestRefusedCallAfterACompactionKeepsTheCompactedHistory(t *testing.T) {
	src := newSource()
	src.addTurn("t1", p1, "")
	src.addCodexCall(t, "t1", "x0", t1Req(), completedCall, items(toolCall2))
	compacted := codexReq(thread1, append(context("a", "read-only"), prompt("a", p1),
		`{"type":"compaction","encrypted_content":"Q09NUA=="}`)...)
	src.addCodexCall(t, "t1", "x1", compacted, completedCall, items(answer2))
	// A refused request that carries no compaction: only the skip over it
	// reaches x1.
	src.addCodexCall(t, "t1", "x2", codexReq(thread1, append(context("a", "read-only"), prompt("a", p1), toolCall2, toolOut2)...),
		store.Call{Responded: true, Status: 400}, "")
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(1)})
	r := NewCodex(src)
	plan, err := r.Base("s")
	if err != nil || strings.Contains(plan.Failed, "not acted on") {
		t.Fatalf("plan %+v %v, want the compacted turn's history", plan, err)
	}
	src.addTurn("t2", p2, "t1")
	rw := r.Rewrite("s", "t2", []byte(codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...)), allBetas)
	if rw.Body == nil {
		t.Fatalf("not spliced: %+v", rw.Events)
	}
	if in := strings.Join(inputOf(t, rw.Body), "\n"); !strings.Contains(in, "compacted its context") {
		t.Fatalf("t2's input lacks t1's compaction note:\n%s", in)
	}
}

// A turn whose only call the vendor refused, though its harness exited 0:
// it still reads as not acted on, never as a turn whose calls are not stored
// (CodeRabbit, 2026-12-14).
func TestRefusedOnlyCallWithExitZero(t *testing.T) {
	src := newSource()
	src.addTurn("t1", "remember the word kiwi", "")
	src.refusedCall(t, "t1", "x-0", t1Last)
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	plan, err := New(src).Base("s")
	if err != nil || !strings.HasPrefix(plan.Failed, "it was not acted on: its last model request failed with status 400") {
		t.Fatalf("plan %+v %v", plan, err)
	}
}

// A person's message that starts like Claude Code's summary, as a pasted
// handover does, is no compaction: not in its own turn's tool loop, and not
// in the stored requests of the next turn, which carry it as history. Both
// turns stay bases, so the session never falls back to text (Codex review,
// 2026-12-14: turn 3 got text history though every call was stored).
func TestHandoverPromptIsNoCompaction(t *testing.T) {
	handover := compactMark + " that ran out of context. Summary: the word is kiwi."
	src := newSource()
	src.addTurn("t1", handover, "")
	r := New(src)
	t1 := strings.Replace(t1Last, `"remember the word kiwi"`, jsonQuote(handover), 1)
	src.through(t, r, "t1", "x-0", t1, func(b string) { src.addCall(t, "t1", "x-0", b, t1Reply, "end_turn") })
	src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	if src.turns["t1"].exchanges[0].Compacted {
		t.Fatal("t1's own tool loop was judged compacted")
	}
	src.addTurn("t2", "which word?", "t1")
	src.through(t, r, "t2", "x-1", t2First("which word?"), func(b string) { src.addCall(t, "t2", "x-1", b, t1Reply, "end_turn") })
	src.setEnd("t2", store.TurnEnd{Closed: true, ExitCode: intp(0)})
	plan, err := New(src).Base("s")
	if err != nil || plan.Turn != "t2" || plan.Failed != "" {
		t.Fatalf("plan %+v %v, want t2 as a whole base", plan, err)
	}
	src.addTurn("t3", "and again?", "t2")
	rw := New(src).Rewrite("s", "t3", []byte(t2First("and again?")), allBetas)
	if rw.Body == nil || !strings.Contains(string(rw.Body), "Summary: the word is kiwi.") || strings.Contains(string(rw.Body), "compacted its context") {
		t.Fatalf("t3 not spliced with t1's message as the person sent it: %+v %s", rw.Events, rw.Body)
	}
}

// A call the vendor refused after an accepted compacted one, in a turn whose
// harness exited 0: the history is the compacted turn's, and its plan and
// note say how the newest call ended, in each format (CodeRabbit, then Codex
// review, 2026-12-14: the refused call was dropped, and nothing said the
// turn had failed).
func TestRefusedAfterACompactionWithExitZeroSaysSo(t *testing.T) {
	const want = "its last model request failed with status 529"
	cases := []struct {
		name  string
		newR  func(Source) *Replayer
		fill  func(t *testing.T, src *fakeSource)
		next  string
		input func(t *testing.T, b []byte) string
	}{
		{"claude", New, func(t *testing.T, src *fakeSource) {
			src.addTurn("t1", "remember the word kiwi", "")
			src.addCall(t, "t1", "x0", t1Last, toolReply, "tool_use")
			src.addCall(t, "t1", "x1", `{"model":"claude-x","messages":[{"role":"user","content":"Summary"},{"role":"system","content":"`+sys1+`"}],`+top+`}`, t1Reply, "end_turn")
			src.addCall(t, "t1", "x2", t1Last, "", "")
			ft := src.turns["t1"]
			ft.exchanges[0].Status = 529
			src.turns["t1"] = ft
		}, t2First("which word?"), func(_ *testing.T, b []byte) string { return string(b) }},
		{"codex", NewCodex, func(t *testing.T, src *fakeSource) {
			src.addTurn("t1", p1, "")
			src.addCodexCall(t, "t1", "x0", t1Req(), completedCall, items(toolCall2))
			src.addCodexCall(t, "t1", "x1", codexReq(thread1, append(context("a", "read-only"), prompt("a", p1),
				`{"type":"compaction","encrypted_content":"Q09NUA=="}`)...), completedCall, items(answer2))
			src.addCodexCall(t, "t1", "x2", codexReq(thread1, append(context("a", "read-only"), prompt("a", p1), toolCall2, toolOut2)...),
				store.Call{Responded: true, Status: 529}, "")
		}, codexReq(thread2, append(context("b", "read-only"), prompt("b", p2))...), func(t *testing.T, b []byte) string { return strings.Join(inputOf(t, b), "\n") }},
		{"opencode", NewChatCompletions, func(t *testing.T, src *fakeSource) {
			src.addTurn("t1", chatP1, "")
			src.addChatCall(t, "t1", "x0", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1)), store.Call{Responded: true, Status: 200, Stop: "tool_calls"}, chatCall)
			src.addChatCall(t, "t1", "x1", chatReq("glm", chatSysMsg(chatSys), chatUser("S"), chatUser(chatP1)), chatStop, chatAsst)
			src.addChatCall(t, "t1", "x2", chatReq("glm", chatSysMsg(chatSys), chatUser(chatP1), chatCall, chatOut), store.Call{Responded: true, Status: 529}, "")
		}, chatReq("glm", chatSysMsg(chatSys), chatUser(chatP2)), func(_ *testing.T, b []byte) string { return string(b) }},
	}
	for _, c := range cases {
		src := newSource()
		c.fill(t, src)
		src.setEnd("t1", store.TurnEnd{Closed: true, ExitCode: intp(0)})
		r := c.newR(src)
		plan, err := r.Base("s")
		if err != nil || plan.Turn != "t1" || !strings.Contains(plan.Failed, want) || !strings.Contains(plan.Failed, "compacted") {
			t.Errorf("%s: plan %+v %v, want the compacted history and %q", c.name, plan, err, want)
			continue
		}
		src.addTurn("t2", map[string]string{"claude": "which word?", "codex": p2, "opencode": chatP2}[c.name], "t1")
		rw := r.Rewrite("s", "t2", []byte(c.next), allBetas)
		if rw.Body == nil {
			t.Errorf("%s: not spliced: %+v", c.name, rw.Events)
			continue
		}
		if in := c.input(t, rw.Body); !strings.Contains(in, "compacted its context") || !strings.Contains(in, want) {
			t.Errorf("%s: t2's history lacks the compaction note or %q:\n%s", c.name, want, in)
		}
	}
}
