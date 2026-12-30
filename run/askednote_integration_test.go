//go:build integration

package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
)

// Who asked for a turn changes from turn to turn, so it goes after the
// history: a note for the turn's first model call (Request.Note), never the
// system prompt, where it changed the start of every request and the prompt
// cache read nothing of the conversation (usage report #457, 2026-12-14).
// For every harness own replay serves: claude and codex, whose instructions
// held it until now, and opencode, which had no place for it at all.
func TestAskedLineGoesAsANote(t *testing.T) {
	for _, h := range []string{"claude", "codex", "opencode"} {
		d := t.TempDir()
		var walls []Wall
		e, _ := toolsEngine(t, d, &walls)
		e.cfg.ReplayBase = func(string, string) (ReplayPlan, error) { return ReplayPlan{}, nil }
		var notes []string
		turn, err := e.Start(Request{Harness: h, Folder: realDir(t), Prompt: "review it", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames,
			Origin: &event.Origin{Kind: event.OriginAsked, Session: "s0000001", Turn: "t_asker"},
			Note:   func(text string) { notes = append(notes, text) }})
		if err != nil {
			t.Fatalf("%s: %v", h, err)
		}
		<-turn.Done()
		args, _ := os.ReadFile(filepath.Join(d, "args"))
		if strings.Contains(string(args), "Another agent asked") {
			t.Errorf("%s: who asked is in the agent's instructions:\n%s", h, args)
		}
		if len(notes) != 1 || !strings.HasPrefix(notes[0], "[AgentBus notice: context, from AgentBus]\n\nAnother agent asked for this work, from session s0000001, turn t_asker.") {
			t.Errorf("%s: notes %q, want who asked, once", h, notes)
		}
	}
}

// A turn in its asker's scratch is told that the files are before it. One in a
// scratch of its own is told that it started empty, and how to get that work.
func TestAskedLineInScratch(t *testing.T) {
	const own, asker = "s0000002", "s0000001"
	for scratch, want := range map[string]string{asker: "You work in the same scratch folder as that agent", own: "You work in a scratch folder of your own, which started empty."} {
		var walls []Wall
		e, _ := toolsEngine(t, t.TempDir(), &walls)
		e.cfg.ReplayBase = func(string, string) (ReplayPlan, error) { return ReplayPlan{}, nil }
		var notes []string
		turn, err := e.Start(Request{Harness: "claude", Folder: realDir(t), Scratch: scratch, NewSession: own, Prompt: "review it", Token: testTurnKey, APIURL: testAPIURL,
			Origin: &event.Origin{Kind: event.OriginAsked, Session: asker, Turn: "t_asker"},
			Note:   func(text string) { notes = append(notes, text) }})
		if err != nil {
			t.Fatal(err)
		}
		<-turn.Done()
		if len(notes) != 1 || !strings.Contains(notes[0], want) {
			t.Errorf("in the scratch of %s: notes %q, want %q", scratch, notes, want)
		}
	}
}

// Without own replay nothing carries a note: who asked stays in the
// instructions, as before.
func TestAskedLineStaysWithoutReplay(t *testing.T) {
	d := t.TempDir()
	var walls []Wall
	e, _ := toolsEngine(t, d, &walls)
	var notes []string
	turn, err := e.Start(Request{Harness: "claude", Folder: realDir(t), Prompt: "review it", Token: testTurnKey, APIURL: testAPIURL,
		Origin: &event.Origin{Kind: event.OriginAsked, Session: "s0000001", Turn: "t_asker"},
		Note:   func(text string) { notes = append(notes, text) }})
	if err != nil {
		t.Fatal(err)
	}
	<-turn.Done()
	args, _ := os.ReadFile(filepath.Join(d, "args"))
	if !strings.Contains(string(args), "Another agent asked for this work") || len(notes) != 0 {
		t.Errorf("notes %q, args:\n%s", notes, args)
	}
}
