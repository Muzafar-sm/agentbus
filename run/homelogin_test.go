package run

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

// homeLoginEngine is an engine with agents' homes.
func homeLoginEngine(t *testing.T) *Engine {
	t.Helper()
	return &Engine{cfg: Config{HomesMade: filepath.Join(t.TempDir(), "homes-made"), AgentHomes: filepath.Join(t.TempDir(), "agents")}}
}

// personLogin makes a home hold the person's own codex login.
func personLogin(t *testing.T) string {
	t.Helper()
	real := t.TempDir()
	if err := os.MkdirAll(filepath.Join(real, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(real, ".codex", "auth.json"), []byte("PERSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	return real
}

// #852: a turn of an agent whose home is its own, on its tool's own login,
// runs on the home's login or does not start, for every harness: in a home
// that holds none (a new one) it is refused with the line that signs it in,
// naming the machine, and the tool's folder is there for the probe to report.
// Signed in, by the tool's file there or by the runner's record that its
// probe read it so, it runs with the switch and the login store at the home,
// even when the runner's environment named the person's. A turn on a key
// needs no login. The person's login is never reached: no link, no variable.
func TestAgentHomeRunsOnItsOwnLoginOrNotAtAll(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	for _, name := range []string{"claude", "codex", "agy"} {
		for _, tc := range []struct {
			name               string
			own, byFile, byRec bool
			runs               bool
		}{{"not signed in", true, false, false, false}, {"by file", true, true, false, true}, {"by record", true, false, true, true}, {"on a key", false, false, false, true}} {
			t.Run(name+" "+tc.name, func(t *testing.T) {
				real := personLogin(t)
				e := homeLoginEngine(t)
				e.cfg.RunnerName = func() string { return "build-box" }
				h, _ := harness.Get(name)
				i := h.Info()
				if tc.byFile {
					signIn(t, e, agent, i)
				}
				if tc.byRec {
					if _, why := e.homes().Make(agent); why != "" {
						t.Fatal(why)
					}
					if err := e.homes().MarkSignedIn(agent, name); err != nil {
						t.Fatal(err)
					}
				}
				set := e.setUpAgentHome(agent, h, []string{"HOME=" + real, "CLAUDE_SECURESTORAGE_CONFIG_DIR=/person/store"}, tc.own, nil)
				if set.why != "" || set.grantsWhy != "" {
					t.Fatalf("%s%s", set.why, set.grantsWhy)
				}
				dir := filepath.Join(e.cfg.AgentHomes, string(agent))
				if ents, _ := os.ReadDir(filepath.Join(dir, i.ConfigDir)); !tc.byFile && len(ents) != 0 {
					t.Errorf("the home's config folder holds %d entries, which no turn puts there", len(ents))
				}
				if b, _ := os.ReadFile(filepath.Join(real, ".codex", "auth.json")); string(b) != "PERSON" {
					t.Errorf("the person's login: %q", b)
				}
				if !tc.runs {
					if want := NotSignedInHome(i, "build-box", harness.HomeLoginLine(i, dir)); set.signInWhy != want || set.env != nil {
						t.Errorf("refused with %q, env %q; want %q and none", set.signInWhy, set.env, want)
					}
					if fi, err := os.Stat(filepath.Join(dir, i.ConfigDir)); err != nil || !fi.IsDir() {
						t.Errorf("the tool's folder in the new home, which the probe looks for: %v", err)
					}
					return
				}
				if set.signInWhy != "" || set.dir != dir {
					t.Fatalf("did not start: %q, dir %q", set.signInWhy, set.dir)
				}
				if i.ConfigEnv != "" && envValue(set.env, i.ConfigEnv) != filepath.Join(dir, i.ConfigDir) {
					t.Errorf("%s=%q, want the home's", i.ConfigEnv, envValue(set.env, i.ConfigEnv))
				}
				if v := envValue(set.env, "CLAUDE_SECURESTORAGE_CONFIG_DIR"); name == "claude" && tc.own && v != filepath.Join(dir, ".claude") {
					t.Errorf("CLAUDE_SECURESTORAGE_CONFIG_DIR=%q, want the home's", v)
				}
			})
		}
	}
}

// A link at the tool's login file in the home is no login of the home's own
// (HoldsOwnLogin): the turn and the probe remove it (UnlinkPerson), so the
// turn is refused with the line and nothing reads the person's login through
// it. The person's file stays.
func TestALinkToThePersonsLoginIsNoLoginOfTheHome(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	real := personLogin(t)
	e := homeLoginEngine(t)
	dir, why := e.homes().Make(agent)
	if why != "" {
		t.Fatal(why)
	}
	person, link := filepath.Join(real, ".codex", "auth.json"), filepath.Join(dir, ".codex", "auth.json")
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(person, link); err != nil {
		t.Fatal(err)
	}
	codex, _ := harness.Get("codex")
	if set := e.setUpAgentHome(agent, codex, []string{"HOME=" + real}, true, nil); set.signInWhy == "" {
		t.Errorf("a home with only a link to the person's login started: %+v", set)
	}
	if _, err := os.Lstat(link); err == nil {
		t.Error("the link is still in the agent's home")
	}
	if b, _ := os.ReadFile(person); string(b) != "PERSON" {
		t.Errorf("the person's login: %q", b)
	}
}

// Round 1, P1, and round 2, finding 1 (2026-12-21): a turn on its home's
// login has every credential source at the value AgentBus gives it, in its
// environment and, for claude, in the --settings it is started with,
// whatever the runner's environment held (harness.HomeLoginPins). The
// sources are named here as the vendors' docs name them, not read back
// from the harness's data.
func TestHomeLoginTurnSeesOnlyThePins(t *testing.T) {
	sources := map[string][]string{
		"claude": {"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE",
			"ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID", "CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "CLAUDE_CODE_USE_BEDROCK"},
		"codex": {"CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"},
		// agy 1.6.1, Linux VM, 2026-12-22: any SSH variable moves its token
		// storage, and HOME is its switch, so the folder variables go.
		"agy": {"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "GEMINI_API_KEY", "XDG_CONFIG_HOME", "XDG_DATA_HOME"},
	}
	for name, clear := range sources {
		h, _ := harness.Get(name)
		base := []string{"HOME=" + t.TempDir(), "ANTHROPIC_CONFIG_DIR=/person/.config/anthropic"}
		for _, k := range clear {
			base = append(base, k+"=inherited")
		}
		e := homeLoginEngine(t)
		signIn(t, e, "a_0123456789abcdef", h.Info())
		set := e.setUpAgentHome("a_0123456789abcdef", h, base, true, nil)
		if set.why != "" || set.signInWhy != "" {
			t.Fatalf("%s: %q %q", name, set.why, set.signInWhy)
		}
		for _, k := range clear {
			if v, ok := envSet(set.env, k); ok {
				t.Errorf("%s: the home-login turn got %s=%q", name, k, v)
			}
		}
		if name == "claude" {
			if v := envValue(set.env, "ANTHROPIC_CONFIG_DIR"); v != filepath.Join(set.dir, ".config", "anthropic") {
				t.Errorf("claude: ANTHROPIC_CONFIG_DIR=%q, want the home's profile folder", v)
			}
		}
		if name == "agy" && envValue(set.env, "HOME") != set.dir {
			t.Errorf("agy: HOME=%q, want the agent's home %q", envValue(set.env, "HOME"), set.dir)
		}
	}
}

// signIn makes agent's home hold info's login file, as the tool's own
// sign-in leaves it (harness.HomeLogin.Files), and returns the home.
func signIn(t *testing.T, e *Engine, agent ids.AgentID, info harness.Info) string {
	t.Helper()
	dir, why := e.homes().Make(agent)
	if why != "" {
		t.Fatal(why)
	}
	f := filepath.Join(dir, info.HomeLogin.Files[0])
	if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f, []byte("AGENT"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

// personAgyLinks makes real hold the person's agy login files and
// Keychains folder, and home hold a link to each, as a turn on the local
// login left them in an agy home before agy kept a login of its own.
func personAgyLinks(t *testing.T, real, home string) []string {
	t.Helper()
	agy, _ := harness.Get("agy")
	links := append(slices.Clone(agy.Info().HomeLinks), keychainsLink)
	for _, l := range links {
		for _, p := range []string{filepath.Join(real, l), filepath.Join(home, l)} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(real, l), []byte("PERSON"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(real, l), filepath.Join(home, l)); err != nil {
			t.Fatal(err)
		}
	}
	return links
}

// Finding 1 (2026-12-22): a home of a harness that keeps a login there
// holds no link to the person's login, on every turn, signed in there or
// not: an agy home that starts with all three links (the login
// file, the 1.6.1 marker, Library/Keychains) ends with none, each removal
// in the log, and the person's files as they were. A file of the home's
// own at such a name stays. No new link is made either.
func TestAgyAgentHomeLinksNothing(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	for _, signedIn := range []bool{true, false} {
		real := t.TempDir()
		e := homeLoginEngine(t)
		var logged []string
		e.cfg.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
		agy, _ := harness.Get("agy")
		dir, _ := e.homes().Make(agent)
		if signedIn {
			signIn(t, e, agent, agy.Info())
		}
		links := personAgyLinks(t, real, dir)
		set := e.setUpAgentHome(agent, agy, []string{"HOME=" + real, "SSH_TTY=/dev/pts/0"}, true, nil)
		if set.why != "" || (set.signInWhy == "") != signedIn || set.moved != signedIn {
			t.Fatalf("signed in %v: %q %q, moved %v", signedIn, set.why, set.signInWhy, set.moved)
		}
		for _, l := range links {
			if _, err := os.Lstat(filepath.Join(dir, l)); err == nil {
				t.Errorf("signed in %v: %s is in the agent's home", signedIn, l)
			}
			if b, err := os.ReadFile(filepath.Join(real, l)); err != nil || string(b) != "PERSON" {
				t.Errorf("signed in %v: the person's %s: %q %v", signedIn, l, b, err)
			}
			if !slices.Contains(logged, fmt.Sprintf("run.home_link_removed agent=%s harness=agy path=%q", agent, l)) {
				t.Errorf("signed in %v: no log line for %s: %q", signedIn, l, logged)
			}
		}
		if b, _ := os.ReadFile(filepath.Join(dir, agy.Info().HomeLogin.Files[0])); signedIn && string(b) != "AGENT" {
			t.Errorf("signed in %v: the home's own login: %q", signedIn, b)
		}
	}
}
