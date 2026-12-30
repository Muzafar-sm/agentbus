package runner

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/queue"
)

// A note control sends is taken once, however many heartbeats send it
// again; a call that was not accepted gives it back, and the next call takes
// it again, with the same text.
func TestNoteTakenOnceAndGivenBack(t *testing.T) {
	at := &attempt{}
	n := queue.Note{ID: 3, Text: "your folder changed"}
	at.heardNotes([]queue.Note{n})
	at.heardNotes([]queue.Note{n})
	got := at.takeNotes(nil)
	if len(got) != 1 || got[0].Note != 3 || got[0].Text != notice.Of(notice.Note, n.Text) || got[0].Kind != event.AddedNote {
		t.Fatalf("took %+v", got)
	}
	at.heardNotes([]queue.Note{n})
	if again := at.takeNotes(nil); len(again) != 0 {
		t.Fatalf("a heartbeat's repeat was taken again: %+v", again)
	}
	at.returnNotes(got)
	back := at.takeNotes(nil)
	if len(back) != 1 || back[0] != got[0] {
		t.Fatalf("after a refused call took %+v, want %+v", back, got[0])
	}
	// A note given back twice, or one never taken, is not doubled.
	at.returnNotes(back)
	at.returnNotes(back)
	if twice := at.takeNotes(nil); len(twice) != 1 {
		t.Fatalf("took %d, want 1", len(twice))
	}
}

// A message's note names its sender in the text the agent gets and in the
// record's piece, keeps them when a refused call gives it back, and the
// turn's finish names the notes of control's it was given, not one given
// back and not one the runner gave itself.
func TestMessageNoteSenderAndFinish(t *testing.T) {
	at := &attempt{}
	person := queue.Note{ID: 4, Text: "also the docs", Message: "m_0000000000000004",
		From: &queue.By{Kind: queue.SenderPerson, KeyID: "key_0123456789abcdef", KeyName: "deploy script"}}
	agent := queue.Note{ID: 5, Text: "stop after tests", Message: "m_0000000000000005",
		From: &queue.By{Kind: queue.SenderAgent, Session: "s_c", Turn: "t_c", Agent: "a_coord"}}
	result := queue.Note{ID: 6, Text: "[AgentBus notice: result, from agent Reviewer]\n\nTurn: t_9", Message: "m_0000000000000006", From: &queue.By{Kind: queue.SenderAgentBus}}
	at.heardNotes([]queue.Note{person, agent, result})
	at.localNote("an update's answer")
	got := at.takeNotes(nil)
	if len(got) != 4 {
		t.Fatalf("took %+v", got)
	}
	want := []string{
		"[AgentBus notice: note, from AgentBus]\n\nA message from the person, sent to this session while you work (message m_0000000000000004).",
		"[AgentBus notice: note, from agent a_coord]\n\nA message from agent a_coord (session s_c, turn t_c), sent to this session while you work (message m_0000000000000005).",
		"[AgentBus notice: note, from AgentBus]\n\nA message from AgentBus, sent to this session while you work (message m_0000000000000006).",
	}
	for i, w := range want {
		g := got[i]
		if !strings.HasPrefix(g.Text, w) || !strings.HasSuffix(g.Text, "\n\n"+[]queue.Note{person, agent, result}[i].Text) {
			t.Errorf("note %d text %q, want it to start %q", i, g.Text, w)
		}
		if g.Message == "" || g.From == nil || g.Bytes != len(g.Text) {
			t.Errorf("note %d piece %+v", i, g)
		}
	}
	if got[1].From.Agent != "a_coord" || got[1].From.Kind != event.ByAgent {
		t.Errorf("agent's piece from %+v", got[1].From)
	}
	// The person's message names the key it was sent with.
	if got[0].From.KeyID != "key_0123456789abcdef" || got[0].From.KeyName != "deploy script" {
		t.Errorf("the person's piece from %+v, want its key", got[0].From)
	}
	at.returnNotes(got[1:2])
	back := at.takeNotes(nil)
	if len(back) != 1 || back[0].Text != got[1].Text || *back[0].From != *got[1].From {
		t.Fatalf("given back and taken again: %+v", back)
	}
	// 4 and the local note were accepted, 5 on its second call; 6 was given
	// back; nothing is named until a call is accepted.
	if ids := at.givenNotes(); len(ids) != 0 {
		t.Fatalf("finish names %v before any call was accepted", ids)
	}
	at.gaveNotes([]event.Added{got[0], got[3]})
	at.gaveNotes(back)
	at.returnNotes(got[2:3])
	if ids := at.givenNotes(); len(ids) != 2 || ids[0] != 4 || ids[1] != 5 {
		t.Fatalf("finish names %v, want [4 5]", ids)
	}
}

// A message's note reads back (notice.ReadMessage) as who sent it, in the
// note's own words, and the message's text, whoever sent it. A note of
// AgentBus's own is not a message's.
func TestMessageNoteReadsBack(t *testing.T) {
	for _, c := range []struct {
		n   queue.Note
		who string
	}{
		{queue.Note{Text: "also the docs\n\nand the tests", Message: "m_0000000000000004", From: &queue.By{Kind: queue.SenderPerson}},
			"the person"},
		{queue.Note{Text: "stop after tests", Message: "m_0000000000000005", From: &queue.By{Kind: queue.SenderAgent, Session: "s_c", Turn: "t_c", Agent: "a_coord"}},
			"agent a_coord (session s_c, turn t_c)"},
		{queue.Note{Text: "stop", Message: "m_0000000000000007", From: &queue.By{Kind: queue.SenderAgent}},
			"another agent"},
		{queue.Note{Text: "[AgentBus notice: result, from agent Reviewer]\n\nTurn: t_9", Message: "m_0000000000000006", From: &queue.By{Kind: queue.SenderAgentBus}},
			"AgentBus"},
	} {
		n, _ := notice.Read(noteText(c.n))
		who, text, ok := notice.ReadMessage(n)
		if !ok || who != c.who || text != c.n.Text {
			t.Errorf("the note of a message from %s reads back as %q, %q, %v; want its sender and its text", c.who, who, text, ok)
		}
	}
	own, _ := notice.Read(noteText(queue.Note{Text: "your folder changed"}))
	if who, text, ok := notice.ReadMessage(own); ok {
		t.Errorf("a note of AgentBus's own reads back as a message's: %q, %q", who, text)
	}
}

// A message's note is given only once control holds its claim: a refused
// one is dropped (its message was cancelled, or runs as a turn), and when
// control cannot be asked every message note waits for a later call.
// AgentBus's own notes need no claim (Codex review t_fce357b6dda49306, P2:
// a cancelled message cached by a heartbeat still reached the model).
func TestMessageNoteClaimedFirst(t *testing.T) {
	at := &attempt{}
	own := queue.Note{ID: 1, Text: "your folder changed"}
	held := queue.Note{ID: 2, Text: "held", Message: "m_0000000000000002", From: &queue.By{Kind: queue.SenderPerson}}
	refused := queue.Note{ID: 3, Text: "cancelled", Message: "m_0000000000000003", From: &queue.By{Kind: queue.SenderPerson}}
	at.heardNotes([]queue.Note{own, held, refused})
	var asked []int64
	down := func(ids []int64) ([]int64, error) { asked = ids; return nil, errClaim }
	got := at.takeNotes(down)
	if len(got) != 1 || got[0].Note != 1 || len(asked) != 2 {
		t.Fatalf("with control away took %+v, asked %v; want only AgentBus's own, and a claim of 2 and 3", got, asked)
	}
	up := func(ids []int64) ([]int64, error) { return []int64{2}, nil }
	got = at.takeNotes(up)
	if len(got) != 1 || got[0].Note != 2 {
		t.Fatalf("took %+v, want only the held note", got)
	}
	at.heardNotes([]queue.Note{refused})
	at.mu.Lock()
	n := len(at.notes)
	at.mu.Unlock()
	if n != 1 {
		t.Fatalf("a heartbeat's repeat of the refused note: %d kept", n)
	}
	if again := at.takeNotes(func([]int64) ([]int64, error) { return nil, nil }); len(again) != 0 {
		t.Fatalf("a refused note was given: %+v", again)
	}
}

// A message note heard while a claim is asked is not in that claim: it waits
// for the next call's claim, never dropped as refused (CodeRabbit).
func TestNoteHeardDuringAClaimWaits(t *testing.T) {
	at := &attempt{}
	a := queue.Note{ID: 2, Text: "a", Message: "m_0000000000000002", From: &queue.By{Kind: queue.SenderPerson}}
	b := queue.Note{ID: 3, Text: "b", Message: "m_0000000000000003", From: &queue.By{Kind: queue.SenderPerson}}
	at.heardNotes([]queue.Note{a})
	got := at.takeNotes(func(ids []int64) ([]int64, error) {
		at.heardNotes([]queue.Note{b})
		return ids, nil
	})
	if len(got) != 1 || got[0].Note != 2 {
		t.Fatalf("took %+v, want only a", got)
	}
	if next := at.takeNotes(func(ids []int64) ([]int64, error) { return ids, nil }); len(next) != 1 || next[0].Note != 3 {
		t.Fatalf("the next call took %+v, want b", next)
	}
}

// A piece of a turn's context goes to the turn's first call as the notice it
// is already (run.contextText): it is never put inside a second one.
func TestContextNoteIsOneNotice(t *testing.T) {
	text := notice.Of(notice.Context, "Another agent asked for this work.")
	if got := noteText(queue.Note{Text: text}); got != text {
		t.Errorf("given as %q", got)
	}
	// Any other text is a note, a notice of another kind too: replay looks for
	// a note where one was given.
	result := notice.Of(notice.Result, "Turn: t_9")
	if got := noteText(queue.Note{Text: result}); got != notice.Of(notice.Note, result) {
		t.Errorf("a result given as a note: %q", got)
	}
}
