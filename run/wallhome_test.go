package run

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// wallHomeEngine is the personal runner (agentbus up) with homes for the
// sessions that need one, whose wall stops each turn once it is built and
// keeps it in got, after inspect (when set) has looked at it while the turn's
// folders are still there.
func wallHomeEngine(t *testing.T, got *Wall, inspect func(Wall)) (e *Engine, home, homes string) {
	t.Helper()
	home, data, copies := realTemp(t), realTemp(t), realTemp(t)
	t.Setenv("HOME", home)
	// A CLI's state is looked up here before HOME (harness.State): the
	// person's own folders must never change a test (#408).
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	homes = filepath.Join(copies, ".homes")
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err = New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Personal: true, Homes: homes, HomesMade: filepath.Join(data, "homes-made"),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Env: os.Environ()}, nil
		},
		Wall: func(w Wall, argv []string) ([]string, string, error) {
			*got = w
			lastArgv = argv
			if inspect != nil {
				inspect(w)
			}
			return nil, "", errWallSeen
		},
		WallFolders: func() ([]string, []string) { return []string{copies}, []string{data} },
		WallFiles:   filepath.Join(data, "walls"), Logf: func(string, ...any) {}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.StopAll)
	return e, home, homes
}

// lastArgv is the command wallHomeEngine's wall was last handed.
var lastArgv []string

func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// agy runs in the session's own home in a wall, on its own login too: its
// HOME is that home, the wall keeps it whole, and the person's login file is
// linked into it, never copied, so the person's file stays the one copy and
// the wall refuses a write through the link (the person's home is on no
// list). claude, on its own login, runs in the person's home, which the wall
// never keeps.
func TestAgyRunsInTheSessionsHomeInAWall(t *testing.T) {
	var got Wall
	var linkedTo, keychainsTo, markerTo string
	var linkErr, keychainsErr, markerErr error
	e, home, homes := wallHomeEngine(t, &got, func(w Wall) {
		linkedTo, linkErr = os.Readlink(filepath.Join(w.Home, ".gemini/antigravity-cli/antigravity-oauth-token"))
		keychainsTo, keychainsErr = os.Readlink(filepath.Join(w.Home, "Library/Keychains"))
		markerTo, markerErr = os.Readlink(filepath.Join(w.Home, ".gemini/antigravity-unified-session"))
	})
	// agy 1.6.1's empty marker, without which it never looks in the
	// Keychain (harness.Info.KeychainNeeds): linked like the login file.
	marker := filepath.Join(home, ".gemini/antigravity-unified-session")
	login := filepath.Join(home, ".gemini/antigravity-cli/antigravity-oauth-token")
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	keychains := filepath.Join(home, "Library/Keychains")
	if err := os.MkdirAll(keychains, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := e.Start(Request{Harness: "agy", Folder: realTemp(t), Boxed: true, Prompt: "hi", OwnLogin: true})
	if err == nil || got.Level == "" {
		t.Fatalf("no wall was built: %v", err)
	}
	if markerErr != nil || markerTo != marker {
		t.Fatalf("agy's marker in the session's home: %q %v, want a link to %s", markerTo, markerErr, marker)
	}
	sessionHome := got.Home
	if filepath.Dir(sessionHome) != homes || !slices.Contains(got.Keep, sessionHome) || slices.Contains(got.Keep, home) {
		t.Fatalf("agy's wall: HOME %s, keep %v; want the session's home in %s kept, the person's home not", sessionHome, got.Keep, homes)
	}
	if linkErr != nil || linkedTo != login {
		t.Fatalf("the login in the session's home: %q %v, want a link to %s", linkedTo, linkErr, login)
	}
	if b, err := os.ReadFile(login); err != nil || string(b) != "token" {
		t.Fatalf("the person's login file changed: %q %v", b, err)
	}
	// On macOS the session's home links the person's Keychains folder,
	// whatever the harness, so a login in the Keychain is found with HOME
	// moved; off macOS there is none to link.
	if runtime.GOOS == "darwin" && (keychainsErr != nil || keychainsTo != keychains) {
		t.Fatalf("the Keychains folder in the session's home: %q %v, want a link to %s", keychainsTo, keychainsErr, keychains)
	}
	if runtime.GOOS != "darwin" && keychainsErr == nil {
		t.Fatalf("the session's home links %s off macOS", keychainsTo)
	}

	// claude on its own login: the person's home, never kept.
	got = Wall{}
	_, err = e.Start(Request{Harness: "claude", Folder: realTemp(t), Boxed: true, Prompt: "hi", OwnLogin: true})
	if err == nil || got.Level == "" {
		t.Fatalf("no wall was built for claude: %v", err)
	}
	if got.Home != home || slices.Contains(got.Keep, home) || !slices.Equal(got.State, harness.State([]string{"HOME=" + home})) {
		t.Fatalf("claude's wall: HOME %s, keep %v, state %v; want the person's home, not kept, and every CLI's state", got.Home, got.Keep, got.State)
	}
	// A Direct agy turn runs in the person's home, as before.
	if !h(t, "agy").Info().WallHome {
		t.Fatal("agy does not say it runs in the session's home in a wall")
	}
}

func h(t *testing.T, name string) harness.Harness {
	t.Helper()
	x, ok := harness.Get(name)
	if !ok {
		t.Fatalf("no harness %s", name)
	}
	return x
}

// linkHome never follows a link a turn left in the session's home out of
// it: a .gemini that points at a project gets no link put into the project.
// A link already right is kept; a file a turn put at the name goes.
func TestLinkHomeStaysInTheHome(t *testing.T) {
	realHome, sessionHome, project := realTemp(t), realTemp(t), realTemp(t)
	rel := ".gemini/antigravity-cli/antigravity-oauth-token"
	login := filepath.Join(realHome, rel)
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte("token"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(project, filepath.Join(sessionHome, ".gemini")); err != nil {
		t.Fatal(err)
	}
	if err := linkHome(sessionHome, realHome, []string{rel}); err == nil {
		t.Error("a link out of the session's home was followed")
	}
	if entries, _ := os.ReadDir(project); len(entries) != 0 {
		t.Fatalf("the project got %v", entries)
	}
	os.Remove(filepath.Join(sessionHome, ".gemini"))
	// A file a turn put where the link goes.
	if err := os.MkdirAll(filepath.Join(sessionHome, filepath.Dir(rel)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sessionHome, rel), []byte("planted"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := linkHome(sessionHome, realHome, []string{rel}); err != nil {
			t.Fatal(err)
		}
		if to, err := os.Readlink(filepath.Join(sessionHome, rel)); err != nil || to != login {
			t.Fatalf("the link: %q %v", to, err)
		}
	}
	// A login the person does not have is not linked.
	if err := linkHome(sessionHome, realHome, []string{".nothing/here"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(sessionHome, ".nothing")); err == nil {
		t.Error("a link to a missing login was made")
	}
}

// A walled agy turn on its own login whose login is not in the Keychain, as
// seen from the session's home, ends at once with a sentence that says what
// to do: no wall is built, so agy never waits on its sign-in prompt. So does
// one whose item is found but whose person's home has no agy 1.6.1 marker
// (harness.Info.KeychainNeeds): without it agy never asks the Keychain (turn
// t_7bcf8a7e5630d8bc, 2026-12-20). An item found with the marker, or a check
// with no clear answer (as off macOS), lets it start. The check is asked
// with the session's home, for agy's item only (harness.Info.Keychain), and
// never for claude, whose login has a file fallback.
func TestWalledOwnLoginWithNoKeychainItemEndsAtOnce(t *testing.T) {
	type asked struct{ home, item string }
	for _, c := range []struct {
		name         string
		found, known bool
		marker       bool
		starts       bool
	}{
		{"no item", false, true, true, false},
		{"item found", true, true, true, true},
		{"item found, no marker", true, true, false, false},
		{"no clear answer", false, false, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got Wall
			e, home, homes := wallHomeEngine(t, &got, nil)
			if c.marker {
				m := filepath.Join(home, ".gemini/antigravity-unified-session")
				if err := os.MkdirAll(filepath.Dir(m), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(m, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var calls []asked
			e.cfg.KeychainHas = func(home, item string) (bool, bool) {
				calls = append(calls, asked{home, item})
				return c.found, c.known
			}
			_, err := e.Start(Request{Harness: "agy", Folder: realTemp(t), Boxed: true, Prompt: "hi", OwnLogin: true})
			if len(calls) != 1 || filepath.Dir(calls[0].home) != homes || calls[0].item != "gemini" {
				t.Fatalf("the Keychain was asked %v, want once, for gemini, from a session's home in %s", calls, homes)
			}
			if c.starts {
				if got.Level == "" {
					t.Fatalf("the turn did not start: %v", err)
				}
				return
			}
			var r *Refusal
			if got.Level != "" || !errors.As(err, &r) {
				t.Fatalf("the turn started (wall %q), err %v", got.Level, err)
			}
			want := "Antigravity isn't logged in on this machine, so the turn did not start. " +
				"Run `agy` on this machine, or give this agent a key."
			if r.Msg != want || r.Status != http.StatusBadRequest {
				t.Fatalf("refused %d %q, want 400 %q", r.Status, r.Msg, want)
			}
			// The home made for the turn that did not start goes again.
			if entries, _ := os.ReadDir(homes); len(entries) != 0 {
				t.Errorf("the session's home was kept: %v", entries)
			}

			// claude on its own login: not asked.
			calls = nil
			_, _ = e.Start(Request{Harness: "claude", Folder: realTemp(t), Boxed: true, Prompt: "hi", OwnLogin: true})
			if len(calls) != 0 {
				t.Errorf("the Keychain was asked for claude: %v", calls)
			}
		})
	}
}
