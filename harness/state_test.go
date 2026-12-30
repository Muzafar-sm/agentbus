package harness

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Each harness's State is its state and never its config, nor a folder
// whose files run later outside a wall: what a walled turn may write in the
// person's home. Every entry is relative and clean, and a pattern only in
// its last part, with "*" alone. State joins them to the home, each once.
func TestStateIsNeverConfig(t *testing.T) {
	never := []string{"settings.json", "config.toml", "auth.json", "AGENTS.md", "CLAUDE.md", "plugins", "hooks", "commands",
		"agents", "rules", "bin", "session-env", "shell-snapshots", ".claude.json", "antigravity-oauth-token", ".credentials.json"}
	for _, h := range All() {
		for _, rel := range stateRels(h) {
			if filepath.IsAbs(rel) || filepath.Clean(rel) != rel || strings.HasPrefix(rel, "..") {
				t.Errorf("%s: state %q is not a clean relative path", h.Info().Name, rel)
			}
			if strings.ContainsAny(filepath.Dir(rel), "*?[]") || strings.ContainsAny(filepath.Base(rel), "?[]") || strings.Trim(filepath.Base(rel), "*") == "" {
				t.Errorf("%s: state %q has a pattern the wall does not take", h.Info().Name, rel)
			}
			for _, part := range strings.Split(rel, "/") {
				if slices.Contains(never, part) {
					t.Errorf("%s: state %q names %s", h.Info().Name, rel, part)
				}
			}
			if rel == ".local/bin" || strings.HasPrefix(rel, ".local/bin/") {
				t.Errorf("%s: state %q is on PATH", h.Info().Name, rel)
			}
		}
	}
	got := State([]string{"HOME=/h"})
	for _, want := range []StatePath{{"/h", ".claude/sessions"}, {"/h", ".codex/logs_*.sqlite*"}} {
		if !slices.Contains(got, want) {
			t.Errorf("State lacks %v: %v", want, got)
		}
	}
	seen := map[StatePath]bool{}
	for _, p := range got {
		if seen[p] {
			t.Errorf("State lists %v twice", p)
		}
		seen[p] = true
	}
}

// stateRels is each of h's State as a path relative to the home when no
// variable is set: Default joined to each path.
func stateRels(h Harness) []string {
	var out []string
	for _, d := range h.Info().State {
		if filepath.IsAbs(d.Default) || filepath.Clean(d.Default) != d.Default || strings.HasPrefix(d.Default, "..") {
			out = append(out, d.Default)
		}
		for _, p := range d.Paths {
			out = append(out, filepath.Join(d.Default, p))
		}
	}
	return out
}

// A folder a variable moves keeps the harness's state wherever the
// variable puts it, as the turn's agent runs with it: CODEX_HOME,
// CLAUDE_CONFIG_DIR, XDG_DATA_HOME (found in review 2026-12-07,
// t_be441d7bc08a9c3d and t_45380dd238dd5747). What no variable moves stays
// in the home. Empty or relative, a variable moves nothing.
func TestStateFollowsItsVariable(t *testing.T) {
	got := State([]string{"HOME=/h", "CODEX_HOME=/cx", "CLAUDE_CONFIG_DIR=/cc", "XDG_DATA_HOME=/xd"})
	for _, want := range []StatePath{{"/cx", "logs_*.sqlite*"}, {"/cx", "installation_id"}, {"/cc", "sessions"},
		{"/h", ".local/state/claude"}, {"/h", "Library/Caches/claude-cli-nodejs"}} {
		if !slices.Contains(got, want) {
			t.Errorf("State lacks %v: %v", want, got)
		}
	}
	for _, p := range got {
		if p.Root == "/h" && (strings.HasPrefix(p.Rel, ".codex") || strings.HasPrefix(p.Rel, ".claude/") || strings.HasPrefix(p.Rel, ".local/share")) {
			t.Errorf("state %v is in the home, though its variable moves it", p)
		}
	}
	for _, v := range []string{"", "rel/dir"} {
		if got := State([]string{"HOME=/h", "CODEX_HOME=" + v}); !slices.Contains(got, StatePath{"/h", ".codex/installation_id"}) {
			t.Errorf("CODEX_HOME=%q moved codex's state: %v", v, got)
		}
	}
}

// Every state folder inside a harness's config folder names the variable
// that moves that folder (ConfigEnv): a folder that did not was left in the
// home when the person moved it (CODEX_HOME, found in review 2026-12-07).
func TestStateInTheConfigFolderNamesItsVariable(t *testing.T) {
	for _, h := range All() {
		i := h.Info()
		if i.ConfigEnv == "" || i.ConfigDir == "" {
			continue
		}
		for _, d := range i.State {
			if (d.Default == i.ConfigDir || strings.HasPrefix(d.Default, i.ConfigDir+"/")) && d.Env != i.ConfigEnv {
				t.Errorf("%s: state folder %s is in its config folder, which %s moves, and names %q", i.Name, d.Default, i.ConfigEnv, d.Env)
			}
		}
	}
}

// Only agy runs in the session's home in a wall, and links its login file
// there.
func TestOnlyAgyRunsInTheSessionsHome(t *testing.T) {
	for _, h := range All() {
		i := h.Info()
		if i.WallHome != (i.Name == "agy") {
			t.Errorf("%s: WallHome %v", i.Name, i.WallHome)
		}
		if want := map[string][]string{"agy": {".gemini/antigravity-cli/antigravity-oauth-token", ".gemini/antigravity-unified-session"}}[i.Name]; !slices.Equal(i.HomeLinks, want) {
			t.Errorf("%s links %v", i.Name, i.HomeLinks)
		}
	}
}

// Only agy keeps its macOS login in the Keychain alone (agy 1.5.29,
// 2026-12-11), so only its walled turns end when no item is found; Claude
// Code has a file fallback. A harness that says so names its items.
func TestOnlyAgyKeepsItsLoginInTheKeychainAlone(t *testing.T) {
	for _, h := range All() {
		i := h.Info()
		if i.KeychainOnly != (i.Name == "agy") {
			t.Errorf("%s: KeychainOnly %v", i.Name, i.KeychainOnly)
		}
		if i.KeychainOnly && len(i.Keychain) == 0 {
			t.Errorf("%s: KeychainOnly with no Keychain item named", i.Name)
		}
		// A file the tool needs before it looks in the Keychain reaches a
		// session's home only as a link to the person's (HomeLinks), so the
		// start check reads the person's state.
		for _, f := range i.KeychainNeeds {
			if !i.KeychainOnly || !slices.Contains(i.HomeLinks, f) {
				t.Errorf("%s: KeychainNeeds %s without KeychainOnly, or not in HomeLinks", i.Name, f)
			}
		}
	}
}

// Every root State gives is an anchor: HOME, or a variable's value as set,
// never a folder below HOME, so the wall checks every part below it for
// links, the default folder included (found in review 2026-12-07,
// t_e1c5c78e933fcc0e: a ~/.claude linked to a project was trusted as root).
func TestStateRootsAreAnchors(t *testing.T) {
	for _, p := range State([]string{"HOME=/h"}) {
		if p.Root != "/h" {
			t.Errorf("state %v is rooted below HOME", p)
		}
	}
	set := map[string]bool{"/h": true, "/cx": true, "/cc": true, "/xd": true}
	for _, p := range State([]string{"HOME=/h", "CODEX_HOME=/cx", "CLAUDE_CONFIG_DIR=/cc", "XDG_DATA_HOME=/xd"}) {
		if !set[p.Root] {
			t.Errorf("state %v is rooted at neither HOME nor a variable's value", p)
		}
	}
}

// What a codex or Claude outside the wall reads later as instructions or
// runs stays refused: codex's thread queue (it starts queued turns) and
// session rollouts (a resume trusts their instructions), found in review
// 2026-12-07, t_09c6b42ad3d72648; shell snapshots, plugins, Claude's MCP
// discovery state and codex's PATH aliases, seen refused in a live check
// the same day; codex's memories (put in its later prompts) and Claude's
// transcripts (a `claude --resume` outside the wall trusts them), his call
// the same day; codex's goals (put in continuation prompts) and state
// database (its rollout_path picks what a resume reads), found in review
// t_3bf32ff75429c2f0 and measured not needed (t_3528ceba0e936fdf); Claude's
// cache (it helps choose which memory loads, t_f660b85a280efe97; measured
// not needed, t_b77523122808e27c) and OpenCode's storage (a 1.x trusts its
// messages and permission rules; 2.1.1 never writes it).
func TestStateNeverHoldsWhatRunsOrInstructsLater(t *testing.T) {
	for _, p := range State([]string{"HOME=/h"}) {
		for _, never := range []string{".codex/queue_", ".codex/sessions", ".codex/memories_", ".codex/goals_", ".codex/state_", ".codex/shell_snapshots", ".codex/tmp",
			".claude/projects", ".claude/cache", ".claude/plugins", ".claude/shell-snapshots", ".claude/state",
			".local/share/opencode/storage"} {
			if strings.HasPrefix(p.Rel, never) {
				t.Errorf("state %v is a path that stays refused (%s)", p, never)
			}
		}
	}
}

// OpenCode's state goes to a folder of the session's own in a wall, through
// the two variables opencode 2.1.1 reads (packages/util/src/global-roots.ts):
// XDG_DATA_HOME, which holds opencode/opencode.db, log, repos and its
// snapshots, and XDG_STATE_HOME, which holds its locks. Nothing of the
// person's ~/.local/share/opencode or ~/.local/state/opencode is on the
// allow-list, so their opencode.db, which their own opencode trusts (its
// permission rules and any login it imported), is never written.
func TestOpenCodeStateIsTheSessions(t *testing.T) {
	h, ok := Get("opencode")
	if !ok {
		t.Fatal("no opencode")
	}
	got := SessionStateEnv(h.Info(), "/s/sess.state")
	want := []string{"XDG_DATA_HOME=/s/sess.state/.local/share", "XDG_STATE_HOME=/s/sess.state/.local/state"}
	if !slices.Equal(got, want) {
		t.Fatalf("opencode's session state env %q, want %q", got, want)
	}
	// opencode's own layout below them: its data folder is $XDG_DATA_HOME/
	// opencode, its database opencode.db there (cli/src/database-path.ts).
	if db := filepath.Join(strings.TrimPrefix(got[0], "XDG_DATA_HOME="), "opencode", "opencode.db"); db != "/s/sess.state/.local/share/opencode/opencode.db" {
		t.Fatalf("opencode.db would be at %s", db)
	}
	for _, env := range [][]string{{"HOME=/h"}, {"HOME=/h", "XDG_DATA_HOME=/xd", "XDG_STATE_HOME=/xs"}} {
		for _, p := range State(env) {
			if strings.Contains(p.Rel, "opencode") || p.Root == "/xd" || p.Root == "/xs" {
				t.Errorf("the person's opencode state %v is on the allow-list", p)
			}
		}
	}
}

// A Session folder holds no login or config, and has a variable to move it:
// it is never the harness's config folder or under it, and each has an Env.
func TestSessionStateIsNeverLoginOrConfig(t *testing.T) {
	for _, h := range All() {
		i := h.Info()
		for _, d := range i.State {
			if !d.Session {
				continue
			}
			if d.Env == "" {
				t.Errorf("%s: session state folder %s has no variable", i.Name, d.Default)
			}
			if d.Env == i.ConfigEnv || d.Env == "XDG_CONFIG_HOME" || d.Env == "HOME" ||
				(i.ConfigDir != "" && (d.Default == i.ConfigDir || strings.HasPrefix(i.ConfigDir, d.Default+"/") && d.Default == ".config")) {
				t.Errorf("%s: session state folder %s (%s) is its config", i.Name, d.Default, d.Env)
			}
		}
	}
}

// A turn of a harness in its agent's own home writes none of the person's
// config folder for that harness: StateOutside drops its State in the folder
// its ConfigEnv moves, and keeps every other harness's.
func TestStateOutsideDropsOnlyTheHarnessOwnConfigState(t *testing.T) {
	env := []string{"HOME=/h"}
	claude, _ := Get("claude")
	all, out := State(env), StateOutside(env, claude.Info())
	for _, p := range all {
		inClaude := p.Root == "/h" && strings.HasPrefix(p.Rel, ".claude/")
		if slices.Contains(out, p) == inClaude {
			t.Errorf("%+v: kept %v", p, !inClaude)
		}
	}
	if !slices.ContainsFunc(out, func(p StatePath) bool { return strings.HasPrefix(p.Rel, ".codex/") }) {
		t.Error("codex's state was dropped for a claude turn")
	}
	agy, _ := Get("agy")
	if got := StateOutside(env, agy.Info()); !slices.Equal(got, all) {
		t.Errorf("a harness with no config variable: %v", got)
	}
}

// What a harness cannot start without is made for it before a walled turn
// (StateDir.Make): codex's installation_id and thread-writer-locks, which a
// walled codex 0.164.0 and 0.179.0 failed at start without on Linux, where
// the wall allows only what is there (t_456a96ac89f07f19, 2026-12-20). The
// made entries follow CODEX_HOME as State does.
func TestStateMadeHasWhatCodexNeedsToStart(t *testing.T) {
	for _, c := range []struct {
		env  []string
		want []StatePath
	}{
		{[]string{"HOME=/h"}, []StatePath{{Root: "/h", Rel: ".codex/installation_id"}, {Root: "/h", Rel: ".codex/thread-writer-locks/"}}},
		{[]string{"HOME=/h", "CODEX_HOME=/cx"}, []StatePath{{Root: "/cx", Rel: "installation_id"}, {Root: "/cx", Rel: "thread-writer-locks/"}}},
	} {
		got := StateMade(c.env)
		for _, w := range c.want {
			if !slices.Contains(got, w) {
				t.Errorf("StateMade(%q) lacks %v: %v", c.env, w, got)
			}
		}
	}
}

// Each made entry is a path of its own folder's State, a plain name, never
// a pattern: the runner makes nothing the wall does not allow, and a name
// made for one schema would be wrong for the next.
func TestStateMadeIsState(t *testing.T) {
	for _, h := range All() {
		for _, d := range h.Info().State {
			for _, m := range d.Make {
				rel := strings.TrimSuffix(m, "/")
				if strings.Contains(rel, "*") || !filepath.IsLocal(rel) || !slices.Contains(d.Paths, rel) {
					t.Errorf("%s: Make %q is not a plain path of its State", h.Info().Name, m)
				}
				if d.Session {
					t.Errorf("%s: Make %q is in a session's own state folder, which the turn writes whole", h.Info().Name, m)
				}
			}
		}
	}
}
