//go:build integration

package run

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A turn records on its turn.started the history budget it starts under, from
// the same settings as its rules: control's for a job's turn, the engine's own
// read otherwise. Only a turn whose history own replay builds records one: a
// harness that continues by the vendor's resume, or an engine without own
// replay, records none, so no view draws a budget that never applied.
func TestTurnRecordsItsHistoryBudget(t *testing.T) {
	newEngine := func(t *testing.T, replay bool) (*Engine, *store.Store) {
		st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		cfg := Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(t.TempDir()),
			Wire: func(agent, baseURL string, _ Access) (Launch, error) {
				return Launch{Path: "/bin/sh", Args: []string{"-c", "exit 0"}}, nil
			},
			// agy runs in a home of the session's in a wall.
			Homes: t.TempDir(),
			Wall:  func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) }}
		if replay {
			cfg.ReplayBase = func(string, string) (ReplayPlan, error) { return ReplayPlan{}, nil }
		}
		e, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		return e, st
	}
	budgetOf := func(t *testing.T, st *store.Store) (float64, bool) {
		t.Helper()
		recs, err := st.After(0, store.Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range recs {
			if rec.Kind != event.TurnStarted {
				continue
			}
			var ev event.Event
			if err := json.Unmarshal(rec.Data, &ev); err != nil {
				t.Fatal(err)
			}
			var raw map[string]json.RawMessage
			if err := json.Unmarshal(rec.Data, &raw); err != nil {
				t.Fatal(err)
			}
			_, has := raw["history_budget"]
			return ev.HistoryBudget, has
		}
		t.Fatal("no turn.started")
		return 0, false
	}
	ctl := &settings.RunnerSettings{Permissions: settings.DefaultPolicy(), PermissionsVersion: "v-control", Budget: 0.3}

	for _, c := range []struct {
		name    string
		harness string
		replay  bool
		ctl     *settings.RunnerSettings
		want    float64 // 0: none recorded
	}{
		{"control's budget", "claude", true, ctl, 0.3},
		{"the engine's own read", "codex", true, nil, settings.DefaultHistoryBudget},
		{"opencode", "opencode", true, ctl, 0.3},
		{"no replay format", "agy", true, ctl, 0},
		{"no own replay", "claude", false, ctl, 0},
	} {
		e, st := newEngine(t, c.replay)
		turn, err := e.Start(Request{Harness: c.harness, Folder: t.TempDir(), Boxed: true, Prompt: "hi", Settings: c.ctl})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		turn.Ended()
		got, has := budgetOf(t, st)
		if got != c.want || has != (c.want > 0) {
			t.Errorf("%s: turn.started history_budget %v (present %v), want %v", c.name, got, has, c.want)
		}
	}
}
