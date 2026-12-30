//go:build integration

package run

import (
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A failed turn during which the runner's cgroup counted a memory kill says
// so after its own reason; a turn that ended well says nothing. The counts
// are made up: nothing uses up memory.
func TestFailedTurnSaysMemoryKill(t *testing.T) {
	for _, c := range []struct {
		script, want string
		state        string
	}{
		{"exit 137", event.ExitError(137) + "; " + memoryNote(3, 4, true), store.TurnFailed},
		{"exit 0", "", store.TurnCompleted},
	} {
		st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), settings.PolicyFile)
		writePerm(t, path, "")
		var calls atomic.Int64
		script := c.script
		e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(),
			Settings: settings.NewFiles(filepath.Dir(path)), Homes: filepath.Join(t.TempDir(), "homes"),
			MemoryKills: func() (int64, bool) { return 2 + calls.Add(1), true }, // 3 before, 4 after
			Wire: func(string, string, Access) (Launch, error) {
				return Launch{Path: "/bin/sh", Args: []string{"-c", script}}, nil
			}})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := e.Start(Request{Harness: "agy", Folder: t.TempDir(), Prompt: "hi"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-turn.Done()
		list, err := st.Turns(store.TurnQuery{Limit: 2})
		if err != nil || len(list.Turns) != 1 {
			t.Fatalf("Turns: %d, %v", len(list.Turns), err)
		}
		if got := list.Turns[0]; got.Error != c.want || string(got.State) != c.state {
			t.Errorf("%s: state %q error %q, want %q %q", c.script, got.State, got.Error, c.state, c.want)
		}
		e.StopAll()
		st.Close()
	}
}
