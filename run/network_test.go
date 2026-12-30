package run

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

func TestSetEnv(t *testing.T) {
	got := setEnv([]string{"A=1", "HTTPS_PROXY=old", "B=2", "https_proxy=old"}, []string{"HTTPS_PROXY=new", "https_proxy=new"})
	if want := []string{"A=1", "B=2", "HTTPS_PROXY=new", "https_proxy=new"}; !slices.Equal(got, want) {
		t.Errorf("%v, want %v", got, want)
	}
}

// A turn the harness cannot run as it must is refused with why, before anything
// is stored: codex in the box, in a folder that holds AgentBus's own files.
func TestHarnessRefusesTurn(t *testing.T) {
	folder := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(),
		Protect: []string{filepath.Join(folder, "home", "token")},
		Wire: func(agent, baseURL string, _ Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Args: []string{"-c", "exit 0"}}, nil
		},
		Wall: func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) }})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.Start(Request{Harness: "codex", Folder: folder, Boxed: true, Prompt: "hi"})
	var r *Refusal
	if !errors.As(err, &r) || r.Status != 400 || !strings.Contains(r.Msg, "codex cannot run here") {
		t.Fatalf("Start: %v, want a 400 refusal", err)
	}
	if snap, _ := st.Snapshot(); len(snap.Sessions) != 0 {
		t.Errorf("%d sessions stored, want none", len(snap.Sessions))
	}
}

// agy cannot turn its own subagents off: its turn runs, and its turn.started
// says plainly that they stay on. claude's are off, and it records nothing.
func TestHarnessUnkeptSettingRecorded(t *testing.T) {
	for _, h := range []string{"agy", "claude"} {
		st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(t.TempDir()),
			Wire: func(agent, baseURL string, _ Access) (Launch, error) {
				return Launch{Path: "/bin/sh", Args: []string{"-c", "exit 0"}}, nil
			},
			// agy runs in a home of the session's in a wall.
			Homes: t.TempDir(),
			Wall:  func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) }})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := e.Start(Request{Harness: h, Folder: t.TempDir(), Boxed: true, Prompt: "hi"})
		if err != nil {
			t.Fatalf("%s: Start: %v", h, err)
		}
		turn.Ended()
		recs, err := st.After(0, store.Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		var unkept []string
		found := false
		for _, rec := range recs {
			if rec.Kind != event.TurnStarted {
				continue
			}
			var ev event.Event
			if err := json.Unmarshal(rec.Data, &ev); err != nil {
				t.Fatal(err)
			}
			found, unkept = true, ev.Unkept
		}
		want := []string(nil)
		if h == "agy" {
			want = []string{harness.AgySubagentsUnkept}
		}
		if !found || !slices.Equal(unkept, want) {
			t.Errorf("%s: turn.started found %v, unkept %q, want %q", h, found, unkept, want)
		}
	}
}
