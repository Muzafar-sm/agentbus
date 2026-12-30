//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	engine "github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// The engine's rule for a session's next turn when the vendor's resume
// cannot carry on (no resume id), with the earlier turns holding nothing to
// show as text (a run with no turn.started, as a terminal's):
//
//   - a session AgentBus did not make (Request.Made false) ends the turn
//     with the fixed reason, before anything runs;
//   - so does one with a resume id, when the turn runs in the box and its agent
//     keeps no session there: the vendor's session cannot be carried on;
//   - a shell turn there still runs: it takes no history;
//   - a session AgentBus made takes the turn, and its turn.started says no
//     continuity, never transcript with no text (it said transcript before).
func TestNextTurnWithNoResumeIDAndNoText(t *testing.T) {
	t.Parallel()
	u := turnSuffix(t)
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	home, launch, folder, data := realTemp(t), realTemp(t), realTemp(t), realTemp(t)
	environ := []string{"PATH=/usr/bin:/bin", "HOME=" + home, launchDirEnv + "=" + launch}
	getenv := func(k string) string { return "" }
	st, err := store.Open(filepath.Join(realTemp(t), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng, err := engine.New(engine.Config{Store: st, BaseURL: "http://127.0.0.1:8787", ToolsFiles: t.TempDir(), TurnTempRoot: t.TempDir() + "/ab", TurnTempOwner: "test",
		Wire:     runWire(getenv, func() []string { return environ }, func(string) (string, error) { return self, nil }, nil),
		Settings: settings.NewFiles(data), Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	code := 0
	now := time.Now().UTC()
	for _, ev := range []event.Event{
		{ID: "evt_1", Kind: event.RunStarted, Time: now, Session: "s1", Hold: "hold_1", Harness: "claude", Folder: folder},
		{ID: "evt_2", Kind: event.RunEnded, Time: now, Session: "s1", Hold: "hold_1", ExitCode: &code},
		{ID: "evt_3", Kind: event.RunStarted, Time: now, Session: "s2", Hold: "hold_2", Harness: "claude", Folder: folder},
		{ID: "evt_4", Kind: event.RunEnded, Time: now, Session: "s2", Hold: "hold_2", ExitCode: &code},
	} {
		if _, _, err := st.Append(ev); err != nil {
			t.Fatal(err)
		}
	}

	_, err = eng.Start(engine.Request{Session: "s1", Turn: "t_term" + u, Harness: "claude", Prompt: "hi"})
	var rf *engine.Refusal
	if !errors.As(err, &rf) || !strings.Contains(rf.Msg, "started from a terminal, not by AgentBus") {
		t.Fatalf("a turn of a session AgentBus did not make, with no resume id: %v, want the reason", err)
	}

	for i, name := range []string{"claude", "opencode"} {
		s, hold := fmt.Sprintf("s_box%d", i), fmt.Sprintf("hold_box%d", i)
		for _, ev := range []event.Event{
			{ID: "evt_a" + s, Kind: event.RunStarted, Time: now, Session: s, Hold: hold, Harness: name, Folder: folder},
			{ID: "evt_b" + s, Kind: event.RunEnded, Time: now, Session: s, Hold: hold, ExitCode: &code, ResumeID: "0b5b9a7e-1111-4222-8333-444455556666"},
		} {
			if _, _, err := st.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		_, err := eng.Start(engine.Request{Session: s, Turn: "t_box" + name + u, Harness: name, Prompt: "hi", Boxed: true})
		if !errors.As(err, &rf) || !strings.Contains(rf.Msg, "cannot be continued in the box") {
			t.Fatalf("a boxed %s turn of a session begun in a terminal: %v, want the reason", name, err)
		}
	}

	sh, err := eng.Start(engine.Request{Session: "s1", Turn: "t_sh" + u, Harness: "shell", Access: "none", Prompt: "true"})
	if err != nil {
		t.Fatalf("a shell turn of a session AgentBus did not make: %v", err)
	}
	sh.Ended()

	started := func(session, turn string) event.Event {
		t.Helper()
		tn, err := eng.Start(engine.Request{Session: session, Turn: turn, Made: true, Harness: "claude", Prompt: "hi"})
		if err != nil {
			t.Fatalf("a turn of a session AgentBus made, with no resume id: %v", err)
		}
		<-tn.Done()
		recs, err := st.After(0, store.Filter{Turn: turn}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			var ev event.Event
			if json.Unmarshal(r.Data, &ev) == nil && ev.Kind == event.TurnStarted {
				return ev
			}
		}
		t.Fatalf("turn %s has no turn.started", turn)
		return event.Event{}
	}
	// Nothing to show: no continuity, and no context.
	if ev := started("s2", "t_none"+u); ev.Continuity != "" || ev.Context != "" {
		t.Fatalf("a made session's turn with nothing to show: continuity %q, context %q, want neither", ev.Continuity, ev.Context)
	}
	// After the shell line: it is shown, as text.
	if ev := started("s1", "t_after"+u); ev.Continuity != engine.ByTranscript || !strings.Contains(ev.Context, "true") {
		t.Fatalf("a made session's turn after a shell line: continuity %q, context %q", ev.Continuity, ev.Context)
	}
}
