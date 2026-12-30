package run

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/homefiles"
	"github.com/staysup/agentbus/ids"
)

// An agent's home is made once, with its record, and used by every later
// turn; a folder there without the runner's record is never used and never
// removed (DESIGN_packages 16.12 test 9).
func TestAgentHomeIsMadeOnceAndAPlantedOneIsLeft(t *testing.T) {
	state, work := t.TempDir(), t.TempDir()
	e := &Engine{cfg: Config{HomesMade: filepath.Join(state, "homes-made"), AgentHomes: filepath.Join(work, "agents")}}
	dir, why := e.makeAgentHome("a_0123456789abcdef")
	if why != "" || dir != filepath.Join(work, "agents", "a_0123456789abcdef") {
		t.Fatalf("first: %q %q", dir, why)
	}
	if err := os.WriteFile(filepath.Join(dir, "kept"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if again, why := e.makeAgentHome("a_0123456789abcdef"); why != "" || again != dir {
		t.Fatalf("again: %q %q", again, why)
	}
	if _, err := os.Stat(filepath.Join(dir, "kept")); err != nil {
		t.Errorf("the home was made again: %v", err)
	}
	planted := filepath.Join(work, "agents", "a_fedcba9876543210")
	if err := os.MkdirAll(planted, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, why := e.makeAgentHome("a_fedcba9876543210"); why != agentHomeGone {
		t.Errorf("a planted folder: %q", why)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("the planted folder was removed: %v", err)
	}
	// A link in the home's place, with a record, is not a home either.
	link := ids.AgentID("a_1111111111111111")
	if err := os.WriteFile(e.agentHomeRecord(link), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(work, "agents", string(link))); err != nil {
		t.Fatal(err)
	}
	if _, why := e.makeAgentHome(link); why != agentHomeGone {
		t.Errorf("a link in the home's place: %q", why)
	}
	// A runner with no agents' homes refuses.
	if _, why := (&Engine{}).makeAgentHome("a_0123456789abcdef"); why != noAgentHomes {
		t.Errorf("no agents' homes: %q", why)
	}
}

// Each harness is pointed at the agent's home by its own switch, as data:
// claude by CLAUDE_CONFIG_DIR, codex by CODEX_HOME, and a harness with no
// variable (agy) by HOME. HOME stays for the first two. The home gets nothing
// of the person's: no login variable and no link (#852).
func TestInAgentHomeUsesEachHarnessSwitch(t *testing.T) {
	real := t.TempDir()
	base := []string{"HOME=" + real, "XDG_CONFIG_HOME=" + real + "/.config", "CLAUDE_CONFIG_DIR=" + real + "/.claude"}
	for _, name := range []string{"claude", "codex", "agy"} {
		h, _ := harness.Get(name)
		home := t.TempDir()
		env, moved, err := inAgentHome(home, h, base)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if moved != (name == "agy") {
			t.Errorf("%s: HOME moved %v", name, moved)
		}
		want := real
		if name == "agy" {
			want = home
		}
		if v := envValue(env, "HOME"); v != want {
			t.Errorf("%s: HOME %q, want %q", name, v, want)
		}
		i := h.Info()
		if i.ConfigEnv != "" && envValue(env, i.ConfigEnv) != filepath.Join(home, i.ConfigDir) {
			t.Errorf("%s: %s %q", name, i.ConfigEnv, envValue(env, i.ConfigEnv))
		}
		if v, ok := envSet(env, "CLAUDE_SECURESTORAGE_CONFIG_DIR"); ok {
			t.Errorf("%s: CLAUDE_SECURESTORAGE_CONFIG_DIR=%q, which reaches the person's login", name, v)
		}
		ents, _ := os.ReadDir(home)
		if i.ConfigEnv == "" && len(ents) != 0 {
			t.Errorf("%s: the home holds %d entries, want none", name, len(ents))
		}
		if i.ConfigEnv != "" {
			if len(ents) != 1 || ents[0].Name() != i.ConfigDir || !ents[0].IsDir() {
				t.Errorf("%s: the home holds %v, want its config folder alone", name, ents)
			}
			if in, _ := os.ReadDir(filepath.Join(home, i.ConfigDir)); len(in) != 0 {
				t.Errorf("%s: its config folder holds %d entries, want none", name, len(in))
			}
		}
	}
}

// A link the agent left in its home never leads the runner out of it.
func TestInAgentHomeFollowsNoLinkOut(t *testing.T) {
	home, elsewhere := t.TempDir(), t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(home, ".codex")); err != nil {
		t.Fatal(err)
	}
	codex, _ := harness.Get("codex")
	if _, _, err := inAgentHome(home, codex, nil); err == nil {
		t.Error("a .codex link out of the home was followed")
	}
	if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
		t.Errorf("the runner wrote %d entries out of the home", len(ents))
	}
}

// home_files never fill a harness's config folder in an agent's home, at
// any depth: a granted parent folder (~/.config/) copies its other files and
// leaves out what is in a config folder (.config/opencode/), and so is a
// file named inside one (found in review 2026-12-17).
func TestAgentHomeGrantsLeaveOutConfigAtEveryDepth(t *testing.T) {
	user, home := t.TempDir(), t.TempDir()
	for f, c := range map[string]string{".config/opencode/opencode.json": "{}", ".config/gh/hosts.yml": "gh", ".claude/settings.json": "{}",
		".gitconfig": "git"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(user, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(user, f), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	grants := []string{"~/.config/", "~/.claude/settings.json", "~/.gitconfig"}
	// On a disk that ignores case, ~/.CONFIG is the same folder.
	if _, err := os.Stat(filepath.Join(user, ".CONFIG", "opencode", "opencode.json")); err == nil {
		grants = append(grants, "~/.CONFIG/", "~/.CLAUDE/settings.json")
	}
	err := homefiles.CopyGrantsOutside(home, filepath.Join(t.TempDir(), "record"), user,
		grants, func(string) string { return "" }, harness.InConfig)
	if err != nil {
		t.Fatal(err)
	}
	for f, want := range map[string]bool{".config/gh/hosts.yml": true, ".gitconfig": true, ".config/opencode/opencode.json": false, ".claude/settings.json": false,
		".CONFIG/opencode/opencode.json": false, ".CLAUDE/settings.json": false} {
		if _, err := os.Lstat(filepath.Join(home, f)); (err == nil) != want {
			t.Errorf("%s in the agent's home: %v, want %v", f, err == nil, want)
		}
	}
}

// A grant left out of an agent's home by its name is never looked up: one
// not on this runner (~/.claude/settings.json for an agy agent) does not
// stop the turn (found in review 2026-12-17).
func TestAgentHomeLeftOutGrantNeedNotExist(t *testing.T) {
	user, home := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(user, ".gitconfig"), []byte("git"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := homefiles.CopyGrantsOutside(home, filepath.Join(t.TempDir(), "record"), user,
		[]string{"~/.claude/settings.json", "~/.gitconfig"}, func(string) string { return "" }, harness.InConfig)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".gitconfig")); err != nil {
		t.Errorf("the other grant: %v", err)
	}
}

// Two first turns of one agent at once, from two sessions, both get its one
// home: neither sees the other's half-made home as planted (found in review
// 2026-12-17: 8 of 32 refused as planted). Half of them are on the tool's own
// login, which the new home does not hold: they are refused with its line.
// Each round starts every goroutine at once behind a closed channel; no clock.
func TestFirstTurnsAtOnceShareTheAgentHome(t *testing.T) {
	real := t.TempDir()
	codex, _ := harness.Get("codex")
	e := &Engine{cfg: Config{HomesMade: filepath.Join(t.TempDir(), "homes-made"), AgentHomes: filepath.Join(t.TempDir(), "agents"), UserHome: real}}
	const rounds, n = 50, 32
	for r := range rounds {
		agent := ids.AgentID(fmt.Sprintf("a_%016x", r))
		start := make(chan struct{})
		var wg sync.WaitGroup
		sets := make([]agentHomeSet, n)
		for i := range n {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				sets[i] = e.setUpAgentHome(agent, codex, []string{"HOME=" + real}, i%2 == 0, nil)
			}()
		}
		close(start)
		wg.Wait()
		for i, s := range sets {
			own := i%2 == 0
			if s.why != "" || s.grantsWhy != "" || (s.signInWhy != "") != own || !own && s.dir != filepath.Join(e.cfg.AgentHomes, string(agent)) {
				t.Fatalf("round %d, turn %d: %+v", r, i, s)
			}
		}
	}
}

// envSet is k's value in env and whether it is there.
func envSet(env []string, k string) (string, bool) {
	for _, kv := range env {
		if len(kv) > len(k) && kv[:len(k)+1] == k+"=" {
			return kv[len(k)+1:], true
		}
	}
	return "", false
}
