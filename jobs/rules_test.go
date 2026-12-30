package jobs

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/settings/settingstest"
)

// A turn's settings are taken once, when its attempt starts: control pins them
// on the attempt with their version and sends them with the turn's token. A start
// sent again after they changed gets the same ones.
func TestTurnSettingsPinnedAtStart(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), settings.DBFile)
	db, err := settings.OpenDB(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: db})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); db.Close() })
	r := enroll(t, srv, 1)
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, r.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 || taken.Attempt == nil {
		t.Fatalf("take: %d", code)
	}
	att := "/api/v0/runner/attempts/" + taken.Attempt.ID + "/start"
	var first AttemptStarted
	if code := send(t, srv, r.Token, "POST", att, AttemptCall{Number: 1}, &first); code != 200 || first.Settings == nil {
		t.Fatalf("start: %d %+v", code, first)
	}
	v := first.Settings.PermissionsVersion
	// The person changes the settings while the turn runs.
	settingstest.Set(t, path, `{"home_files":["~/.gitconfig"]}`)
	var again AttemptStarted
	if code := send(t, srv, r.Token, "POST", att, AttemptCall{Number: 1}, &again); code != 200 || again.Settings == nil {
		t.Fatalf("start again: %d", code)
	}
	if again.Settings.PermissionsVersion != v || len(again.Settings.Permissions.HomeFiles) != 0 {
		t.Errorf("a start sent again took newer settings: %s", again.Settings.PermissionsVersion)
	}
}

// startTwice takes a turn's attempt, starts it, runs edit, and starts it
// again, as a runner does when the first answer was lost.
func startTwice(t *testing.T, st settings.Store, edit func()) (first, again AttemptStarted) {
	t.Helper()
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: st})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close() })
	r := enroll(t, srv, 1)
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, r.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 || taken.Attempt == nil {
		t.Fatalf("take: %d", code)
	}
	att := "/api/v0/runner/attempts/" + taken.Attempt.ID + "/start"
	if code := send(t, srv, r.Token, "POST", att, AttemptCall{Number: 1}, &first); code != 200 || first.Settings == nil {
		t.Fatalf("start: %d %+v", code, first)
	}
	edit()
	if code := send(t, srv, r.Token, "POST", att, AttemptCall{Number: 1}, &again); code != 200 {
		t.Fatalf("start again: %d", code)
	}
	return first, again
}

// A start sent again after the permissions file was broken gets the rules the
// first start saved: the broken file stops new turns, not this one (review
// t_12c10ac1e9371bd9).
func TestStartAgainAfterBrokenPermissions(t *testing.T) {
	dir := t.TempDir()
	f := settings.NewFiles(dir)
	first, again := startTwice(t, f, func() {
		if err := os.WriteFile(filepath.Join(dir, settings.PolicyFile), []byte("this is [not toml"), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	if again.RulesRefused != nil || again.Settings == nil {
		t.Fatalf("a start sent again was refused: %+v", again.RulesRefused)
	}
	if again.Settings.PermissionsVersion != first.Settings.PermissionsVersion {
		t.Errorf("rules %s, want the saved %s", again.Settings.PermissionsVersion, first.Settings.PermissionsVersion)
	}
}

// A start sent again after the policy changed gets the whole snapshot the
// first start saved: the same policy and the same settings version (review
// t_12c10ac1e9371bd9).
func TestStartAgainKeepsTheWholeSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), settings.DBFile)
	db, err := settings.OpenDB(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	first, again := startTwice(t, db, func() {
		settingstest.Set(t, path, `{"home_files":["~/.gitconfig"]}`)
	})
	if again.Settings == nil {
		t.Fatalf("a start sent again was refused: %+v", again.RulesRefused)
	}
	a, b := *first.Settings, *again.Settings
	if b.SettingsVersion != a.SettingsVersion ||
		b.PermissionsVersion != a.PermissionsVersion {
		t.Errorf("a start sent again took newer settings:\n first %s %d\n again %s %d",
			a.PermissionsVersion, a.SettingsVersion, b.PermissionsVersion, b.SettingsVersion)
	}
}
