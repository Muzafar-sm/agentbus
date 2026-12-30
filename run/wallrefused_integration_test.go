//go:build integration

package run

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
)

// wallRefusals reads a turn's wall's refused writes as the runner does
// (cmd/agentbus wallRefused).
func wallRefusals(dir string) ([]WallRefusal, bool) {
	var out []WallRefusal
	list, incomplete := wall.Refusals(dir)
	for _, r := range list {
		out = append(out, WallRefusal{Path: r.Path, Operation: r.Operation, Process: r.Process, Count: r.Count})
	}
	return out, incomplete
}

// refusedOf is every wall.refused of the turn, in order.
func refusedOf(t *testing.T, st *store.Store, turn string) []event.Event {
	t.Helper()
	recs, err := st.After(0, store.Filter{Turn: turn}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		if r.Kind != event.WallRefused {
			continue
		}
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev)
	}
	return out
}

// A Claude turn's start-up refusals are expected (harness.Info.Expected):
// marked, one event per listed path with a count, and not counted toward
// the turn's 20, so an unknown refusal after them is recorded (found
// 2026-12-11: about 15 of each Claude turn's 20 went to them). 500
// xcrun_db-* writes are one event with a count. The launcher's file is
// read as the runner reads it (wall.Refusals).
func TestExpectedRefusalsLeaveRoomForTheRest(t *testing.T) {
	home := realTemp(t)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	const temp = "/private/var/folders/x8/abc123/T/"
	var lines []string
	deny := func(proc, path string) {
		lines = append(lines, fmt.Sprintf(`{"line":"%s(7) deny(1) file-write-create %s"}`, proc, path))
	}
	for i := range 25 {
		deny("2.1.341", fmt.Sprintf("%s/.claude/plugins/cache/m/p/.in_use/f%c", home, 'a'+rune(i)))
	}
	deny("2.1.341", home+"/.claude/projects/-x/abc.jsonl")
	deny("2.1.341", home+"/.claude.json.lock")
	deny("2.1.341", home+"/.claude.json.tmp.4182.1765432109876")
	deny("2.1.341", "/private/tmp/cc-socks-501")
	deny("zsh", home+"/.claude/shell-snapshots/snapshot-zsh-1.sh")
	for i := range 500 {
		deny("git", fmt.Sprintf("%sxcrun_db-%06X%c", temp, i*7919, 'a'+rune(i%26)))
	}
	deny("bash", home+"/Sites/project/notes.md")
	e, st := wallEngineEnv(t, "exit 0", func(w Wall, argv []string) ([]string, string, error) {
		if err := os.Mkdir(w.Dir, 0o700); err != nil {
			return nil, "", err
		}
		return argv, "s", os.WriteFile(filepath.Join(w.Dir, "refused"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	}, nil, func(c *Config) { c.WallRefused = wallRefusals })
	turn, err := e.Start(Request{Harness: "claude", Folder: realTemp(t), Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	turn.Ended()
	got := refusedOf(t, st, turn.ID)
	type seen struct {
		path            string
		expected        bool
		count, more     int
		textHas, notHas string
	}
	want := []seen{
		{path: home + "/.claude/plugins/cache/m/p/.in_use/fa", expected: true, count: 25, textHas: "on purpose"},
		{path: home + "/.claude/projects/-x/abc.jsonl", expected: true, textHas: "on purpose"},
		{path: home + "/.claude.json.lock", expected: true, count: 2, textHas: "config"},
		{path: "/private/tmp/cc-socks-501", expected: true, textHas: "socket"},
		{path: home + "/.claude/shell-snapshots/snapshot-zsh-1.sh", expected: true, textHas: "on purpose"},
		{path: temp + "xcrun_db-000000a", count: 500, textHas: "mktemp"},
		{path: home + "/Sites/project/notes.md", notHas: "on purpose"},
	}
	if len(got) != len(want) {
		t.Fatalf("wall.refused:\n%s\nwant %d events", show(got), len(want))
	}
	for i, w := range want {
		r := got[i].Refused
		if r == nil || r.Path != w.path || r.Expected != w.expected || r.Count != w.count || r.More != w.more ||
			!strings.Contains(got[i].Text, w.textHas) || (w.notHas != "" && strings.Contains(got[i].Text, w.notHas)) {
			t.Errorf("wall.refused %d: %+v %q, want %+v", i, r, got[i].Text, w)
		}
	}
}

func show(list []event.Event) string {
	var b strings.Builder
	for _, ev := range list {
		fmt.Fprintf(&b, "%+v %q\n", ev.Refused, ev.Text)
	}
	return b.String()
}

// needRealWall skips where srt cannot build a wall (inside another wall,
// as an agent's own Copy turn), and off macOS, where the wall records no
// refusal; AGENTBUS_WALL_REQUIRED=1 fails instead.
func needRealWall(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("the wall records refused writes on macOS only")
	}
	if p := wall.Probe(context.Background(), exec.LookPath, os.Environ()); p.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt cannot build a wall here: %s", p.Problem)
		}
		t.Skipf("srt cannot build a wall here: %s", p.Problem)
	}
}

// realSrtFamily is a real srt wall as the runner builds one, with what the
// runner adds that the other real-srt tests do not need: the refused
// writes read back (Config.WallRefused) and the machine's PATH
// (Config.WallPath). The test calls needRealWall first.
func realSrtFamily(t *testing.T, script string) (*Engine, *store.Store) {
	t.Helper()
	build, env := realSrt(t)
	return wallEngineEnv(t, script, build, env, func(c *Config) {
		c.WallRefused = wallRefusals
		c.WallPath = wall.MachinePath()
	})
}

// noRefusal fails on any wall.refused of the turn whose path holds one of
// parts.
func noRefusal(t *testing.T, st *store.Store, turn string, parts ...string) {
	t.Helper()
	for _, ev := range refusedOf(t, st, turn) {
		for _, p := range parts {
			if strings.Contains(ev.Refused.Path, p) {
				t.Errorf("the wall refused %s (%s, %s)", ev.Refused.Path, ev.Refused.Process, ev.Refused.Operation)
			}
		}
	}
}

// readIn is a file the turn left in folder, trimmed.
func readIn(folder, name string) string {
	b, _ := os.ReadFile(filepath.Join(folder, name))
	return strings.TrimSpace(string(b))
}

// The turn's temp variables, in a real wall (research 2026-12-11, families
// 5 and 6): a zsh here-document works (zsh writes it to $TMPPREFIX, not
// $TMPDIR: "can't create temp file for here document" before), and macOS
// tar of a file with an extended attribute exits 0 with no "extended
// attribute" line and leaves no file beside the temp folder (it joins
// $TMPDIR and tar.md.XXXXXX with no slash, so the turn's TMPDIR ends in
// one).
func TestRealSrtTempVariables(t *testing.T) {
	needRealWall(t)
	t.Setenv("HOME", realDir(t))
	script := `zsh -c 'cat <<END > heredoc
from a here-document
END' 2> heredoc-err; ` +
		`echo x > f; xattr -w com.agentbus.test yes f; tar -cf "$TMPDIR/a.tar" f 2> tar-err; echo $? > tar-code; echo done > done`
	e, st := realSrtFamily(t, script)
	folder, temp := realDir(t), realDir(t)
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if readIn(folder, "done") != "done" {
		t.Fatalf("the turn did not run to its end in the wall\n%s", turnRecord(t, st, turn.ID))
	}
	if got := readIn(folder, "heredoc"); got != "from a here-document" {
		t.Errorf("the here-document printed %q (%s)", got, readIn(folder, "heredoc-err"))
	}
	if code, errs := readIn(folder, "tar-code"), readIn(folder, "tar-err"); code != "0" || strings.Contains(errs, "extended attribute") {
		t.Errorf("tar exited %s: %s", code, errs)
	}
	beside, _ := filepath.Glob(filepath.Join(temp, turn.Session+"tar.md.*"))
	if len(beside) > 0 {
		t.Errorf("tar left files beside the turn's temp folder: %v", beside)
	}
	noRefusal(t, st, turn.ID, "/zsh", "tar.md.")
}

// Go's telemetry, in a real wall (family 4): go vet makes no refused write
// under Application Support/go and counts in the session's own cache
// (TEST_TELEMETRY_DIR). With the person's mode "off" it counts nothing,
// as outside the wall: the mode file is linked in.
func TestRealSrtGoTelemetry(t *testing.T) {
	needRealWall(t)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go on PATH")
	}
	for _, mode := range []string{"", "off"} {
		t.Run("mode "+map[string]string{"": "unset", "off": "off"}[mode], func(t *testing.T) {
			home := realDir(t)
			t.Setenv("HOME", home)
			if mode != "" {
				dir := filepath.Join(home, goTelemetryHome(runtime.GOOS))
				if err := os.MkdirAll(dir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "mode"), []byte(mode), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			script := `printf 'module m\n\ngo 1.21\n' > go.mod; printf 'package m\n\nfunc F() {}\n' > m.go; ` +
				`GOTOOLCHAIN=local '` + goBin + `' vet ./... > vet-out 2>&1; echo $? > vet-code; echo done > done`
			e, st := realSrtFamily(t, script)
			folder, cache := realDir(t), filepath.Join(realDir(t), "cache")
			turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			<-turn.Done()
			if readIn(folder, "done") != "done" {
				t.Fatalf("the turn did not run to its end in the wall\n%s", turnRecord(t, st, turn.ID))
			}
			if code := readIn(folder, "vet-code"); code != "0" {
				t.Errorf("go vet exited %s: %s", code, readIn(folder, "vet-out"))
			}
			noRefusal(t, st, turn.ID, "Application Support/go", ".config/go")
			counts, _ := filepath.Glob(filepath.Join(cache, "go-telemetry", "local", "*.count"))
			if mode == "" && len(counts) == 0 {
				t.Errorf("no count file in the session's cache %s", filepath.Join(cache, "go-telemetry", "local"))
			}
			if mode == "off" && len(counts) > 0 {
				t.Errorf("telemetry off, yet go counted in the session's cache: %v", counts)
			}
		})
	}
}

// The developer tools ahead of /usr/bin, in a real wall (family 3): with
// HOME changed, git --version runs the real git, not the xcrun shim, so it
// prints no "couldn't create cache file" and the wall refuses no xcrun_db
// in the system's temp folder.
func TestRealSrtDeveloperToolsOnPath(t *testing.T) {
	needRealWall(t)
	if len(wall.MachinePath()) == 0 {
		t.Skip("xcode-select names no developer tools folder")
	}
	// The runner finds srt, and srt finds Node, on the runner's own PATH at
	// each start, so their folders stay on the narrow PATH, after the
	// system folders.
	path := "/usr/bin:/bin:/usr/sbin:/sbin"
	for _, tool := range []string{"srt", "node"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		path += ":" + filepath.Dir(p)
	}
	t.Setenv("HOME", realDir(t))
	t.Setenv("PATH", path)
	e, st := realSrtFamily(t, `command -v git > which-git; git --version > git-out 2> git-err; echo done > done`)
	folder := realDir(t)
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if readIn(folder, "done") != "done" {
		t.Fatalf("the turn did not run to its end in the wall\n%s", turnRecord(t, st, turn.ID))
	}
	if which := readIn(folder, "which-git"); which != filepath.Join(wall.MachinePath()[0], "git") {
		t.Errorf("git is %s, want the developer tools' %s", which, filepath.Join(wall.MachinePath()[0], "git"))
	}
	if errs := readIn(folder, "git-err"); strings.Contains(errs, "cache file") || !strings.HasPrefix(readIn(folder, "git-out"), "git version") {
		t.Errorf("git --version: %q, stderr %q", readIn(folder, "git-out"), errs)
	}
	noRefusal(t, st, turn.ID, "xcrun_db")
}

// The xcrun shim run by its /usr/bin path, in a real wall: a shell profile
// that puts /usr/bin back ahead of the developer tools runs it, and with
// HOME changed it misses its cache. It keeps that cache in the session's
// own (xcrun_db), so the wall refuses no xcrun_db in the system's temp
// folder, while a write of the turn's own there is still refused and
// recorded (the record's largest noise, 1,266 of 1,659, 2026-12-21).
func TestRealSrtXcrunCacheInTheSessionCache(t *testing.T) {
	needRealWall(t)
	if _, err := os.Stat("/usr/bin/xcrun"); err != nil {
		t.Skip("no xcrun on this machine")
	}
	t.Setenv("HOME", realDir(t))
	script := `/usr/bin/git --version > git-out 2> git-err; ` +
		`touch "$(getconf DARWIN_USER_TEMP_DIR)agentbus-wall-probe" 2> /dev/null; echo done > done`
	e, st := realSrtFamily(t, script)
	folder, cache := realDir(t), filepath.Join(realDir(t), "cache")
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if readIn(folder, "done") != "done" {
		t.Fatalf("the turn did not run to its end in the wall\n%s", turnRecord(t, st, turn.ID))
	}
	if !strings.HasPrefix(readIn(folder, "git-out"), "git version") {
		t.Errorf("git --version: %q, stderr %q", readIn(folder, "git-out"), readIn(folder, "git-err"))
	}
	noRefusal(t, st, turn.ID, "xcrun_db")
	if _, err := os.Stat(filepath.Join(cache, "xcrun_db")); err != nil {
		t.Errorf("no xcrun cache in the session's cache, so xcrun_db did not reach the walled git: %v", err)
	}
	probe := false
	for _, ev := range refusedOf(t, st, turn.ID) {
		if strings.HasSuffix(ev.Refused.Path, "/agentbus-wall-probe") && !ev.Refused.Expected {
			probe = true
		}
	}
	if !probe {
		t.Errorf("the probe write to the system's temp folder was not recorded as refused:\n%s", show(refusedOf(t, st, turn.ID)))
	}
}
