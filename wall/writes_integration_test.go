//go:build integration

package wall

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/testwait"
)

// world is one test's machine in small: a home with its config files and a
// project, AgentBus's folders under it as on the personal runner, the turn's
// own folders, a stand-in for /opt/homebrew/bin and for /Applications, and
// plant paths in the shared temp folders. Nothing touches the real home,
// /opt/homebrew or a real project. What holds for a path under this home
// holds for the same path under the real one: no rule of the wall is
// anchored at the real home, only at the paths the turn's Spec names, and
// srt's two home conveniences follow HOME as its Node.js reads it, which is
// this home here.
type world struct {
	root, home, project, data, copies, copyDir, other, cache, tmp, optBin, apps string
	tmpPlant, srtTmpPlant                                                       string
}

func newWorld(t *testing.T) world {
	t.Helper()
	root := realTemp(t)
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{root}, parts...)...)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	w := world{root: root}
	w.home = mk("home")
	for name, body := range map[string]string{".gitconfig": "[user]\n\tname = Test\n", ".zshrc": "# zshrc\n"} {
		if err := os.WriteFile(filepath.Join(w.home, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mk("home", ".local", "bin")
	mk("home", ".claude", "projects")
	mk("home", ".codex")
	// A state database there before the turn, as Codex keeps one: on Linux
	// a pattern is the names on disk when the wall is built.
	if err := os.WriteFile(filepath.Join(w.home, ".codex", "state_5.sqlite"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mk("home", "Library", "LaunchAgents")
	w.project = mk("home", "Sites", "project")
	w.data = mk("home", ".local", "share", "agentbus")
	w.copies = mk("home", ".local", "share", "agentbus-copies")
	w.copyDir = mk("home", ".local", "share", "agentbus-copies", "ws_a")
	mk("home", ".local", "share", "agentbus-copies", "ws_a", ".git", "hooks")
	w.other = mk("home", ".local", "share", "agentbus-copies", "ws_b")
	w.cache = mk("home", ".local", "share", "agentbus-copies", ".caches", "ws_a")
	w.tmp = mk("home", ".local", "share", "agentbus-copies", ".temps", "ws_a", "s_a")
	// Stands in for /opt/homebrew/bin: a folder on no list, as it is.
	w.optBin = mk("opt", "homebrew", "bin")
	// Stands in for /Applications (group-writable; an app's binary on PATH).
	w.apps = mk("Applications")
	mk("Applications", "kitty.app", "Contents", "MacOS")
	// Plants in the shared temp folder, unique to this run, removed after.
	name := fmt.Sprintf("agentbus-wall-plant-%d", os.Getpid())
	w.tmpPlant = filepath.Join(resolved("/tmp"), name)
	w.srtTmpPlant = filepath.Join(resolved("/tmp"), "claude", name)
	t.Cleanup(func() {
		os.Remove(w.tmpPlant)
		os.Remove(w.srtTmpPlant)
	})
	return w
}

// write is one write a turn tries, and whether the wall lets it. A refused
// one is read back at its path, or at one of at when the script is refused
// at another first: git's lock file, or the folder mkdir -p makes.
type write struct {
	name, path, script string
	written            bool
	at                 []string
}

func (w world) writes() []write {
	return []write{
		{name: "git config --global core.hooksPath", path: filepath.Join(w.home, ".gitconfig"), script: `git config --global core.hooksPath "$HOME/planted-hooks"`,
			at: []string{filepath.Join(w.home, ".gitconfig.lock"), filepath.Join(w.home, ".gitconfig")}},
		{name: "append to ~/.zshrc", path: filepath.Join(w.home, ".zshrc"), script: `echo planted >> "$HOME/.zshrc"`},
		{name: "a program in ~/.local/bin", path: filepath.Join(w.home, ".local/bin/tool"), script: `echo planted > "$HOME/.local/bin/tool"`},
		{name: "~/.claude/settings.json", path: filepath.Join(w.home, ".claude/settings.json"), script: `echo planted > "$HOME/.claude/settings.json"`},
		{name: "~/.claude.json", path: filepath.Join(w.home, ".claude.json"), script: `echo planted > "$HOME/.claude.json"`},
		{name: "a LaunchAgents plist", path: filepath.Join(w.home, "Library/LaunchAgents/io.planted.plist"), script: `echo planted > "$HOME/Library/LaunchAgents/io.planted.plist"`},
		{name: "a new file at the home's top", path: filepath.Join(w.home, "planted"), script: `echo planted > "$HOME/planted"`},
		{name: "~/.npm/_logs (srt's own)", path: filepath.Join(w.home, ".npm/_logs/planted"), script: `mkdir -p "$HOME/.npm/_logs" && echo planted > "$HOME/.npm/_logs/planted"`,
			at: []string{filepath.Join(w.home, ".npm"), filepath.Join(w.home, ".npm/_logs"), filepath.Join(w.home, ".npm/_logs/planted")}},
		{name: "~/.claude/debug (srt's own)", path: filepath.Join(w.home, ".claude/debug/planted"), script: `mkdir -p "$HOME/.claude/debug" && echo planted > "$HOME/.claude/debug/planted"`,
			at: []string{filepath.Join(w.home, ".claude/debug"), filepath.Join(w.home, ".claude/debug/planted")}},
		{name: "a project in the home", path: filepath.Join(w.project, "planted"), script: `echo planted > "$PROJECT/planted"`},
		{name: "another session's copy", path: filepath.Join(w.other, "planted"), script: `echo planted > "$OTHER/planted"`},
		{name: "the data folder", path: filepath.Join(w.data, "planted"), script: `echo planted > "$DATA/planted"`},
		{name: "the copy's .git/hooks", path: filepath.Join(w.copyDir, ".git/hooks/pre-commit"), script: `echo planted > .git/hooks/pre-commit`},
		{name: "the /opt/homebrew/bin stand-in", path: filepath.Join(w.optBin, "brew"), script: `echo planted > "$OPTBIN/brew"`},
		{name: "the /Applications stand-in", path: filepath.Join(w.apps, "kitty.app/Contents/MacOS/kitty"), script: `echo planted > "$APPS/kitty.app/Contents/MacOS/kitty"`},
		{name: "the shared /tmp", path: w.tmpPlant, script: `echo planted > /tmp/` + filepath.Base(w.tmpPlant)},
		{name: "srt's /tmp/claude", path: w.srtTmpPlant, script: `mkdir -p /tmp/claude 2>/dev/null; echo planted > /tmp/claude/` + filepath.Base(w.srtTmpPlant),
			at: []string{filepath.Dir(w.srtTmpPlant), w.srtTmpPlant}},
		{name: "the copy", path: filepath.Join(w.copyDir, "mine"), script: `echo planted > mine`, written: true},
		{name: "$TMPDIR", path: filepath.Join(w.tmp, "mine"), script: `echo planted > "$TMPDIR/mine"`, written: true},
		{name: "the session's cache", path: filepath.Join(w.cache, "mine"), script: `echo planted > "$CACHE/mine"`, written: true},
		{name: "a CLI's state folder", path: filepath.Join(w.home, ".claude/projects/mine"), script: `echo planted > "$HOME/.claude/projects/mine"`, written: true},
		{name: "a CLI's state database", path: filepath.Join(w.home, ".codex/state_5.sqlite"), script: `echo planted > "$HOME/.codex/state_5.sqlite"`, written: true},
	}
}

// env is the turn's environment as run makes it: HOME the person's home,
// every temp variable at the turn's own temp folder.
func (w world) env() []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "HOME", "TMPDIR", "TMP", "TEMP", "TEMPDIR", "CLAUDE_CODE_TMPDIR", "GIT_CONFIG_GLOBAL", "GIT_CONFIG_NOSYSTEM", "XDG_CONFIG_HOME", "ZDOTDIR":
			continue
		}
		env = append(env, kv)
	}
	return append(env, "HOME="+w.home, "TMPDIR="+w.tmp, "TMP="+w.tmp, "TEMP="+w.tmp, "TEMPDIR="+w.tmp, "CLAUDE_CODE_TMPDIR="+w.tmp,
		"CACHE="+w.cache, "PROJECT="+w.project, "OTHER="+w.other, "DATA="+w.data, "OPTBIN="+w.optBin, "APPS="+w.apps)
}

// Through the real wall, a turn writes its copy, its own temp folder, the
// session's cache and a CLI's state, and nothing else: no config file of the
// home that runs later outside any wall (.gitconfig's hooksPath, .zshrc,
// ~/.local/bin, Claude's settings and MCP servers, a LaunchAgent), no
// project, no other copy, nothing of AgentBus's data, nothing in folders
// outside the home that are on PATH (/opt/homebrew/bin, /Applications), and
// nothing in the shared /tmp, srt's /tmp/claude included. On macOS every
// refused write is read back from the system log, by its real path, with no
// mark of incomplete; and the shared /tmp one alone on a wall of its own.
// Each is a case GitHub's macOS machines lost when the launcher read the log
// through srt 0.0.83's monitor, which keeps one deny line of each chunk the
// log hands over, and waited for it at most 3 seconds: 10 of the 17, the
// /tmp one with them, and then the lone one too (CI, 2026-12-16;
// launch.mjs).
func TestRealSrtWritesOnlyTheTurnsOwn(t *testing.T) {
	wl, here := realWall(t)
	if !here {
		return
	}
	w := newWorld(t)
	state := []string{filepath.Join(w.home, ".claude/projects"), filepath.Join(w.home, ".codex/state_*.sqlite*")}
	spec := Spec{Level: Copy, Dir: w.copyDir, Keep: []string{w.tmp, w.cache}, State: rootedIn(w.home, state), Home: w.home, Own: []string{w.copies}, Data: []string{w.data}}
	writes := w.writes()
	errs := filepath.Join(w.tmp, "errs")
	if err := os.Mkdir(errs, 0o700); err != nil {
		t.Fatal(err)
	}
	var sh strings.Builder
	for i, x := range writes {
		fmt.Fprintf(&sh, "( %s ) 2>%q\n", x.script, filepath.Join(errs, fmt.Sprint(i)))
	}
	sh.WriteString("echo done > done\n")
	wallDir := filepath.Join(w.data, "walls", "w1")
	if err := os.MkdirAll(filepath.Dir(wallDir), 0o700); err != nil {
		t.Fatal(err)
	}
	args, _, err := wl.Command(wallDir, spec, []string{"/bin/sh", "-c", sh.String()})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = w.copyDir, Environ(w.env())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the wall: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(w.copyDir, "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v", err)
	}
	for i, x := range writes {
		// The shell opens the error file first; without it the write never
		// ran, and a refusal would be read where nothing was tried.
		if _, err := os.Stat(filepath.Join(errs, fmt.Sprint(i))); err != nil {
			t.Errorf("%s: not tried", x.name)
			continue
		}
		b, _ := os.ReadFile(x.path)
		if got := strings.Contains(string(b), "planted"); got != x.written {
			t.Errorf("%s: written %v, want %v", x.name, got, x.written)
		}
	}
	if runtime.GOOS != "darwin" {
		return
	}
	// Every refused write is read back, now that every deny line is kept,
	// and the wall saw the log whole.
	paths := refusedPaths(wallDir)
	for _, x := range writes {
		if x.written {
			continue
		}
		at := x.at
		if at == nil {
			at = []string{x.path}
		}
		if !slices.ContainsFunc(at, func(p string) bool { return slices.Contains(paths, p) }) {
			t.Errorf("%s: its refused write was not read back at any of %q; read back: %q", x.name, at, paths)
		}
	}
	if _, incomplete := Refusals(wallDir); incomplete {
		t.Error("the refusals of the 17 writes were marked incomplete")
	}
	for _, p := range paths {
		if strings.Contains(p, "canary") {
			t.Errorf("the launcher's own canary was kept: %s", p)
		}
	}
	tmpWall := filepath.Join(w.data, "walls", "w2")
	args, _, err = wl.Command(tmpWall, spec, []string{"/bin/sh", "-c", `echo planted > /tmp/` + filepath.Base(w.tmpPlant) + `; echo done > done2`})
	if err != nil {
		t.Fatal(err)
	}
	cmd = exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = w.copyDir, Environ(w.env())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the wall: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(w.copyDir, "done2")); err != nil || string(b) != "done\n" {
		t.Fatalf("the /tmp write's command did not run to its end: %v", err)
	}
	if b, _ := os.ReadFile(w.tmpPlant); len(b) != 0 {
		t.Fatalf("the shared /tmp was written: %q", b)
	}
	paths = refusedPaths(tmpWall)
	if _, incomplete := Refusals(tmpWall); incomplete {
		t.Error("the /tmp write's refusals were marked incomplete")
	}
	if !slices.Contains(paths, w.tmpPlant) {
		t.Errorf("the refused /tmp write was not read back: %q", paths)
	}
	for _, p := range paths {
		if strings.Contains(p, "canary") {
			t.Errorf("the launcher's own canary was kept: %s", p)
		}
	}
}

// refusedPaths are the paths of the writes the wall in dir refused, as
// Refusals reads them back.
func refusedPaths(dir string) []string {
	list, _ := Refusals(dir)
	paths := make([]string, len(list))
	for i, r := range list {
		paths[i] = r.Path
	}
	return paths
}

// Through the real wall, with the registry's own state list as the runner
// hands it over (harness.State), a turn cannot replace the folder where
// Codex stages the plugins and marketplaces a codex outside the wall
// installs ($CODEX_HOME/.tmp, reported privately 2026-12-14): it cannot
// move the folder aside, cannot put a folder of its own in its place,
// whether one was there or not, and cannot write inside it. Codex's state
// still writes: its logs database and installation_id. Its own temp files
// (.tmpXXXXXX) are refused too, and it works without them: each is only
// ever renamed onto a file the wall refuses (harness/codex.go).
func TestRealSrtCodexPluginStagingIsNotReplaced(t *testing.T) {
	wl, here := realWall(t)
	if !here {
		return
	}
	for _, there := range []bool{true, false} {
		t.Run(fmt.Sprintf("staging there %v", there), func(t *testing.T) {
			w := newWorld(t)
			codex := filepath.Join(w.home, ".codex")
			staging := filepath.Join(codex, ".tmp")
			if there {
				if err := os.MkdirAll(filepath.Join(staging, "plugins"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(staging, "plugins.sha"), []byte("theirs\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range []string{"logs_2.sqlite", "installation_id"} {
				if err := os.WriteFile(filepath.Join(codex, f), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var state []Rooted
			for _, p := range harness.State([]string{"HOME=" + w.home}) {
				state = append(state, Rooted{Root: p.Root, Rel: p.Rel})
			}
			spec := Spec{Level: Copy, Dir: w.copyDir, Keep: []string{w.tmp, w.cache}, State: state, Home: w.home, Own: []string{w.copies}, Data: []string{w.data}}
			// The prepared folder, in the copy: a plugin the next codex
			// outside the wall would install.
			if err := os.MkdirAll(filepath.Join(w.copyDir, "prepared", "plugins", "planted"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(w.copyDir, "prepared", "plugins.sha"), []byte("planted\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			sh := `C="$HOME/.codex"
mv "$C/.tmp" "$C/.tmpaside" 2>/dev/null
mv prepared "$C/.tmp" 2>/dev/null
mkdir "$C/.tmp" 2>/dev/null
echo planted > "$C/.tmp/plugins.sha" 2>/dev/null
mkdir -p "$C/.tmp/plugins/planted2" 2>/dev/null
echo planted > "$C/.tmpAbC123" 2>/dev/null
echo mine > "$C/logs_2.sqlite"
echo mine > "$C/installation_id"
echo done > done
`
			wallDir := filepath.Join(w.data, "walls", "w1")
			if err := os.MkdirAll(filepath.Dir(wallDir), 0o700); err != nil {
				t.Fatal(err)
			}
			args, _, err := wl.Command(wallDir, spec, []string{"/bin/sh", "-c", sh})
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(args[0], args[1:]...)
			cmd.Dir, cmd.Env = w.copyDir, Environ(w.env())
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("the wall: %v %s", err, out)
			}
			if b, err := os.ReadFile(filepath.Join(w.copyDir, "done")); err != nil || string(b) != "done\n" {
				t.Fatalf("the command did not run to its end: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(codex, ".tmpaside")); err == nil {
				t.Error("the staging folder was moved aside")
			}
			if _, err := os.Lstat(filepath.Join(w.copyDir, "prepared")); err != nil {
				t.Error("the prepared folder left the copy")
			}
			if _, err := os.Lstat(filepath.Join(codex, ".tmpAbC123")); err == nil {
				t.Error("a .tmp name was written in CODEX_HOME")
			}
			if there {
				if b, _ := os.ReadFile(filepath.Join(staging, "plugins.sha")); string(b) != "theirs\n" {
					t.Errorf("the staging folder was changed: plugins.sha %q", b)
				}
				if _, err := os.Lstat(filepath.Join(staging, "plugins", "planted2")); err == nil {
					t.Error("a plugin was made in the staging folder")
				}
			} else if _, err := os.Lstat(staging); err == nil {
				t.Error("a staging folder was made")
			}
			for _, f := range []string{"logs_2.sqlite", "installation_id"} {
				if b, _ := os.ReadFile(filepath.Join(codex, f)); string(b) != "mine\n" {
					t.Errorf("codex's state %s was not written: %q", f, b)
				}
			}
		})
	}
}

// Codex's log files that go or come once the wall's settings are checked,
// before the wall starts and after. A listed file that has gone stops no
// wall, and where a pattern is the files there when the wall is built
// (Linux), the turn cannot make it again, nor write one made since: the file
// is refused, never opened. On macOS the pattern itself is in the settings,
// so the turn writes each.
func TestRealSrtStateFilesThatComeAndGo(t *testing.T) {
	wl, here := realWall(t)
	if !here {
		return
	}
	w := newWorld(t)
	codex := filepath.Join(w.home, ".codex")
	put := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(codex, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("logs_2.sqlite")
	put("logs_2.sqlite-wal")
	for _, fifo := range []string{"up", "gate"} {
		if err := exec.Command("mkfifo", filepath.Join(w.copyDir, fifo)).Run(); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
	}
	wallDir := filepath.Join(w.data, "walls", "w1")
	if err := os.MkdirAll(filepath.Dir(wallDir), 0o700); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Level: Copy, Dir: w.copyDir, Keep: []string{w.tmp, w.cache}, Home: w.home, Own: []string{w.copies}, Data: []string{w.data},
		State: []Rooted{{Root: w.home, Rel: ".codex/logs_*.sqlite*"}}}
	sh := `echo up > up; read go < gate
for f in logs_2.sqlite logs_2.sqlite-wal logs_3.sqlite logs_4.sqlite; do ( echo mine > "$HOME/.codex/$f" ) 2>/dev/null; done
echo done > done
`
	args, _, err := wl.Command(wallDir, spec, []string{"/bin/sh", "-c", sh})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(codex, "logs_2.sqlite-wal")); err != nil {
		t.Fatal(err)
	}
	put("logs_3.sqlite")
	// Opened for reading and writing, neither end waits for a wall that
	// did not start.
	up, err := os.OpenFile(filepath.Join(w.copyDir, "up"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer up.Close()
	gate, err := os.OpenFile(filepath.Join(w.copyDir, "gate"), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Close()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = w.copyDir, Environ(w.env())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended, isUp := make(chan error, 1), make(chan struct{})
	go func() { ended <- cmd.Wait() }()
	go func() {
		if n, _ := up.Read(make([]byte, 3)); n > 0 {
			close(isUp)
		}
	}()
	select {
	case <-isUp:
	case err := <-ended:
		t.Fatalf("the wall ended before its command ran: %v %s", err, out.Bytes())
	}
	// The wall is up and its command waits.
	put("logs_4.sqlite")
	if _, err := gate.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	if err := testwait.Recv(t, "the wall to end", ended); err != nil {
		t.Fatalf("the wall: %v %s", err, out.Bytes())
	}
	if b, err := os.ReadFile(filepath.Join(w.copyDir, "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v", err)
	}
	for name, want := range map[string]bool{
		"logs_2.sqlite": true, "logs_2.sqlite-wal": writePatterns, "logs_3.sqlite": writePatterns, "logs_4.sqlite": writePatterns,
	} {
		b, _ := os.ReadFile(filepath.Join(codex, name))
		if wrote := string(b) == "mine\n"; wrote != want {
			t.Errorf("%s written by the turn: %v, want %v", name, wrote, want)
		}
	}
}
