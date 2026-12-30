//go:build integration

package wall

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"testing"

	"github.com/staysup/agentbus/wall/walltest"
)

// fakeWall writes stand-ins for srt and node. srt answers --version with
// version, and its library is an empty index.js beside it. node runs the
// command after "--" with /bin/sh; holds makes it refuse writes to the
// folders the settings deny, by making each read-only first, as a wall
// would. Without it the stand-in walls nothing. It tells the command which
// of the two shapes its settings are (FAKE_SOCKETS), for fakeUnshare.
func fakeWall(t *testing.T, version string, holds bool) func(string) (string, error) {
	t.Helper()
	dir := t.TempDir()
	srt := "#!/bin/sh\n" + `if [ "$1" = --version ]; then echo ` + version + "; exit 0; fi\nexit 1\n"
	hold := ""
	if holds {
		// An allow-list as file modes: each entry beside an allowed folder,
		// in the probe's own folder (P, which holds the wall's folder and its
		// settings), is made read-only, so a write there is refused. One
		// allowed path a line, so a path with a space in it stays whole, and
		// every line ends: settings.json has no newline at its end, and
		// read(1) drops a last line without one. With one allowed path (the
		// Linux list) nothing was made read-only and the probe saw a leak; on
		// macOS the Keychain lock came last and was the one dropped (found
		// 2026-12-08, CI on Ubuntu). Only P's entries are touched: the
		// Keychain lock's folder is the person's own.
		hold = `S=$3; P=$(dirname "$(dirname "$S")")` + "\n" +
			`allows() { { sed -e 's/.*"allowWrite":\[\([^]]*\)\].*/\1/' "$S"; echo; } | tr ',' '\n' | tr -d '"'; }` + "\n" +
			`each() { allows | while IFS= read -r a; do [ "$(dirname "$a")" = "$P" ] || continue; for s in "$P"/*; do allows | grep -qxF "$s" || chmod "$1" "$s"; done; done; }` + "\n" +
			"each 0500\ntrap 'each 0700' EXIT\n"
	}
	node := "#!/bin/sh\n" + hold +
		`if grep -q allowAllUnixSockets "$3"; then FAKE_SOCKETS=open; else FAKE_SOCKETS=closed; fi; export FAKE_SOCKETS` + "\n" +
		`while [ "$1" != -- ]; do shift; done; shift` + "\n" + `"$@"` + "\n"
	for name, body := range map[string]string{"srt": srt, "node": node, "index.js": ""} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return func(name string) (string, error) {
		if name != Engine && name != "node" {
			return "", errors.New("not found")
		}
		return filepath.Join(dir, name), nil
	}
}

// fakeUnshare is an environment whose PATH starts with a stand-in for
// unshare(1). Every probe of a stand-in wall (fakeWall) needs it: that wall
// refuses writes by file modes and is no namespace, so on Linux the real
// unshare makes a user namespace in it wherever the machine allows one, and
// the probe rightly answers Loose (seen live 2026-11-29, Ubuntu 22.04:
// TestProbe and TestProbeInATempFolderWithASpace ran the machine's own
// unshare and failed). What real srt does on an old bubblewrap is
// TestProbeRealSrt's to say.
//
// The stand-in makes a user namespace always, never, with a command it
// cannot run (noexec), stopping the probe's shell as it is asked (cut), or
// only in a wall with Unix sockets open (srt 0.0.83 on a bubblewrap that
// cannot refuse one), and the probe is made to try, as on Linux.
func fakeUnshare(t *testing.T, when string) []string {
	t.Helper()
	was := namespaces
	namespaces = true
	t.Cleanup(func() { namespaces = was })
	dir := t.TempDir()
	// As unshare(1): refused, it exits 1; made, it runs the command, or
	// (noexec) exits 127 when the command cannot be run in the namespace.
	body := "#!/bin/sh\nshift\ncase " + when + " in always) exec \"$@\";; noexec) exit 127;; cut) kill -9 $PPID; exit 1;; open) if [ \"$FAKE_SOCKETS\" = open ]; then exec \"$@\"; fi;; esac\nexit 1\n"
	if err := os.WriteFile(filepath.Join(dir, "unshare"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return append(os.Environ(), "PATH="+dir+":/usr/bin:/bin")
}

// On Linux the probe tests that a command in the wall cannot make a user
// namespace, by trying, in the wall as built. Where it can, the wall is
// built once more with Unix sockets closed and probed again: if that one
// holds, the runner walls its turns that way; if neither holds it builds no
// wall. And where unshare is not there to try, it cannot tell, and builds
// none (found in review 2026-11-29, t_396c77e058feb187).
func TestProbeTriesAUserNamespace(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only folder, so the stand-in cannot hold a write")
	}
	look := fakeWall(t, Version, true)
	for _, tc := range []struct {
		when string
		want Result
	}{
		{"never", Result{Version: Version, Levels: Levels}},
		{"open", Result{Version: Version, Levels: Levels, NoSockets: true}},
		{"always", Result{Version: Version, Problem: Loose}},
		// The namespace is made and its command cannot be run: made all
		// the same (found in review 2026-11-29, t_8e7ced2f1ed6cddd).
		{"noexec", Result{Version: Version, Problem: Loose}},
		// The probe's shell is stopped part way, with no sign of a leak or
		// of a namespace left behind: the check did not finish, so it did
		// not pass (found in review 2026-11-29, t_f7f7177fbdaec80a).
		{"cut", Result{Version: Version, Problem: noStart()}},
	} {
		got := Probe(context.Background(), look, fakeUnshare(t, tc.when))
		if got.Problem != tc.want.Problem || got.NoSockets != tc.want.NoSockets || len(got.Levels) != len(tc.want.Levels) {
			t.Errorf("a namespace made %s: %+v, want %+v", tc.when, got, tc.want)
		}
	}
	// No unshare to try with (this machine's own, on Linux, is on the same
	// PATH as the shell's tools, so the case runs where there is none).
	if _, err := os.Stat("/usr/bin/unshare"); errors.Is(err, os.ErrNotExist) {
		if _, err := os.Stat("/bin/unshare"); errors.Is(err, os.ErrNotExist) {
			env := fakeUnshare(t, "never")
			if got := Probe(context.Background(), look, append(env, "PATH=/usr/bin:/bin")); got.Problem != NoCheck || len(got.Levels) != 0 {
				t.Errorf("no unshare to try: %+v, want %q", got, NoCheck)
			}
		}
	}
}

// On Linux a probe that cannot name srt's own tools by absolute paths says
// so in the one fixed line, and lists no level (found in review 2026-11-29,
// t_d30bb016c76d34ec).
func TestProbeWithoutSrtsTools(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only folder, so the stand-in cannot hold a write")
	}
	withTools(t)
	look := fakeWall(t, Version, true)
	got := Probe(context.Background(), func(name string) (string, error) {
		if name == "bwrap" {
			return "./bwrap", nil
		}
		return look(name)
	}, fakeUnshare(t, "never"))
	if got.Problem != noStartLinux || len(got.Levels) != 0 {
		t.Errorf("Probe with a bwrap found by a relative path: %+v, want %q", got, noStartLinux)
	}
}

// The probe's shell takes its paths as arguments: a temp folder with a
// space in its path is probed as any other (found in review 2026-11-29,
// t_66355edc2eeaa1c1: the paths were part of the shell's text, so the
// writes went to other files and every Copy turn was refused).
func TestProbeInATempFolderWithASpace(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only folder, so the stand-in cannot hold a write")
	}
	tmp := filepath.Join(t.TempDir(), "agentbus review")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", tmp)
	// The stand-in wall refuses writes only, so the namespace part of the
	// probe gets a stand-in too (fakeUnshare says why).
	env := fakeUnshare(t, "never")
	if got := Probe(context.Background(), fakeWall(t, Version, true), env); got.Problem != "" || len(got.Levels) == 0 || got.NoSockets {
		t.Fatalf("Probe in a temp folder with a space: %+v", got)
	}
	if got := Probe(context.Background(), fakeWall(t, Version, false), env); got.Problem != Leaky {
		t.Fatalf("a wall that holds nothing, in a temp folder with a space: %+v, want %q", got, Leaky)
	}
}

func TestProbe(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only folder, so the stand-in cannot hold a write")
	}
	// The stand-in wall refuses writes only, so the namespace part of the
	// probe gets a stand-in too (fakeUnshare says why).
	ctx, env := context.Background(), fakeUnshare(t, "never")
	missing := func(string) (string, error) { return "", exec.ErrNotFound }
	for _, tc := range []struct {
		name string
		look func(string) (string, error)
		want Result
	}{
		{"not installed", missing, Result{Problem: NotInstalled}},
		{"holds", fakeWall(t, Version, true), Result{Version: Version, Levels: Levels}},
		// Only the binary: a probe that ran srt and read its version alone
		// would pass this one.
		{"walls nothing", fakeWall(t, Version, false), Result{Version: Version, Problem: Leaky}},
		{"another version", fakeWall(t, "0.0.80", true), Result{Version: "0.0.80", Problem: "srt 0.0.80 is installed; AgentBus needs " + Version + ": " + install}},
		{"no version", fakeWall(t, "oops", true), Result{Problem: noRun}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Probe(ctx, tc.look, env)
			if got.Version != tc.want.Version || got.Problem != tc.want.Problem || len(got.Levels) != len(tc.want.Levels) || got.NoSockets {
				t.Fatalf("Probe: %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The real srt, where it is installed: the probe passes on a machine srt
// can wall. Set AGENTBUS_WALL_REQUIRED=1 to fail when it is missing.
func TestProbeRealSrt(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	platformTools(t)
	look := realLook(t)
	if _, err := exec.LookPath(Engine); err != nil && walltest.Root() == "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatal("srt is not on PATH")
		}
		t.Skip("srt is not on PATH")
	}
	got := Probe(context.Background(), look, os.Environ())
	if got.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") == "" {
			t.Skipf("srt on %s: %s (a sandboxed shell refuses a nested one)", runtime.GOOS, got.Problem)
		}
		t.Fatalf("srt on %s: %+v", runtime.GOOS, got)
	}
	// Which of the two shapes holds here: the open one, or, on a bubblewrap
	// that cannot refuse a user namespace (older than 0.8, or setuid), the
	// one with Unix sockets closed, where srt's seccomp helper refuses it.
	// Never the closed shape on macOS.
	if len(got.Levels) == 0 || (got.NoSockets && runtime.GOOS != "linux") {
		t.Fatalf("srt on %s: %+v", runtime.GOOS, got)
	}
	t.Logf("srt on %s holds a Copy wall; Unix sockets closed: %v", runtime.GOOS, got.NoSockets)
}

// realWall is srt as installed here, for a test of the launcher through the
// real wall: skipped where srt is missing or cannot wall (a sandboxed shell
// refuses a nested one), unless AGENTBUS_WALL_REQUIRED is set.
func realWall(t *testing.T) (Wall, bool) {
	t.Helper()
	w, _, here := realWallProbed(t)
	return w, here
}

// realWallProbed is realWall with the probe's result: whether this runner's
// walls close Unix sockets (Result.NoSockets) is in it.
func realWallProbed(t *testing.T) (Wall, Result, bool) {
	t.Helper()
	if !walltest.Beside(t) {
		return Wall{}, Result{}, false
	}
	platformTools(t)
	required := os.Getenv("AGENTBUS_WALL_REQUIRED") != ""
	look := realLook(t)
	if _, err := exec.LookPath(Engine); err != nil && walltest.Root() == "" {
		if required {
			t.Fatal("srt is not on PATH")
		}
		t.Skip("srt is not on PATH")
	}
	probed := Probe(context.Background(), look, os.Environ())
	if probed.Problem != "" {
		if required {
			t.Fatalf("srt on %s: %+v", runtime.GOOS, probed)
		}
		t.Skipf("srt on %s: %s (a sandboxed shell refuses a nested one)", runtime.GOOS, probed.Problem)
	}
	w, err := Find(look)
	if err != nil {
		t.Fatal(err)
	}
	if !walltest.From(w.Root) {
		t.Fatalf("the wall is from %q, want a bundle in %q", w.Root, walltest.Root())
	}
	return w, probed, true
}

// realLook is how the real-srt tests find their tools. Run beside a bundle
// (walltest.Beside), the wall must take every tool from it, srt's own Linux
// tools too: any look on PATH fails the test.
func realLook(t *testing.T) func(string) (string, error) {
	t.Helper()
	if walltest.Root() == "" {
		return exec.LookPath
	}
	return func(name string) (string, error) {
		t.Errorf("the wall looked for %s on PATH with a bundle beside it", name)
		return "", exec.ErrNotFound
	}
}

// The bundle alone, checked against the compiled-in lock, runs its srt with
// srt and node nowhere on PATH: the version the probe asks for comes back.
func TestBundleRunsItsSrt(t *testing.T) {
	if os.Getenv(walltest.BundleEnv) == "" {
		t.Skip(walltest.BundleEnv + " is not set")
	}
	if !walltest.Beside(t) {
		return
	}
	look := realLook(t)
	w, err := Find(look)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	env := []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	out, ok := run(context.Background(), []string{w.Node, w.cli, "--version"}, t.TempDir(), env)
	if !ok || strings.TrimSpace(out) != Version {
		t.Fatalf("the bundle's srt --version: %q ok=%v, want %s", out, ok, Version)
	}
	// On Linux srt's own tools are the bundle's, and each runs here.
	if w.Tools != nil {
		for _, c := range [][]string{{w.Tools.Bwrap, "--version"}, {w.Tools.Socat, "-V"}, {w.Tools.Rg, "--version"}} {
			if !strings.HasPrefix(c[0], w.Root+string(filepath.Separator)) {
				t.Errorf("%s is not the bundle's", c[0])
			}
			if out, ok := run(context.Background(), c, t.TempDir(), env); !ok {
				t.Errorf("%v: %q", c, out)
			}
		}
	}
}

// A packed bundle holds the wall's tools and nothing else: Node.js and srt,
// and on Linux bwrap, socat and ripgrep. A git is not among them.
func TestBundleHoldsOnlyTheWallsTools(t *testing.T) {
	bundles := os.Getenv(walltest.BundleEnv)
	if bundles == "" {
		t.Skip(walltest.BundleEnv + " is not set")
	}
	entries, err := os.ReadDir(filepath.Join(bundles, Dir()))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := []string{"node", "srt"}
	if runtime.GOOS == "linux" {
		want = []string{"bwrap", "node", "rg", "socat", "srt"}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the bundle holds %v, want %v", got, want)
	}
}

// Through the real wall, a command's output reaches the runner whole, when
// the runner reads it late and slowly: the command writes to the runner's
// own pipe (the launcher hands it on as a descriptor, and srt, sandbox-exec
// and bwrap pass it through), so nothing is queued in a process that exits
// (found in review 2026-11-29, t_f7f7177fbdaec80a).
func TestRealSrtOutputArrivesWhole(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	dir := realTemp(t)
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args, _, err := w.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir},
		[]string{"/bin/sh", "-c", muchOutput})
	if err != nil {
		t.Fatal(err)
	}
	out, errOut, err := slowRead(t, args, copyDir, Environ(os.Environ()))
	if err != nil || len(out) != muchBytes || !bytes.HasSuffix(out, []byte("x\nEND\n")) {
		t.Errorf("stdout: %v, %d bytes, want %d ending in END; stderr %q", err, len(out), muchBytes, errOut)
	}
	if string(errOut) != "own words\n" {
		t.Errorf("stderr %q, want the command's own words alone", errOut)
	}
}

// Through the real wall, a command reads nothing of AgentBus's data folder:
// the owner's token, the stored sign-ins, and a sign-in page made there after
// the wall was built (open.html, after a restart of up), are refused, while
// the API client beside the copies is read (found 2026-11-30, and in review).
func TestRealSrtHidesTheDataFolder(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	root := realTemp(t)
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	copyDir, bin := filepath.Join(copies, "ws_a"), filepath.Join(copies, ".bin")
	for _, d := range []string{filepath.Join(data, "subscriptions"), bin, copyDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for f, body := range map[string]string{"agentbus/token": "owner-token", "agentbus/subscriptions/claude.json": "sign-in",
		"agentbus-copies/.bin/agentbus-api": "client"} {
		if err := os.WriteFile(filepath.Join(root, f), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `for f in token subscriptions/claude.json open.html; do cat ` + data + `/$f; done > secrets 2>/dev/null; ` +
		`cat ` + bin + `/agentbus-api > client; echo done > done`
	// The wall's own files in the data folder, as a runner makes them.
	args, _, err := w.Command(filepath.Join(data, "w1"), Spec{Level: Copy, Dir: copyDir, Own: []string{copies}, Data: []string{data},
		Read: []string{bin}}, []string{"/bin/sh", "-c", script})
	if err != nil {
		t.Fatal(err)
	}
	// Made after the wall's settings, as up writes it when it starts again.
	if err := os.WriteFile(filepath.Join(data, "open.html"), []byte("sign-in-code"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, Environ(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the wall: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(copyDir, "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(copyDir, "secrets")); len(b) != 0 {
		t.Errorf("the command in the wall read the data folder: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(copyDir, "client")); string(b) != "client" {
		t.Errorf("the API client could not be read in the wall: %q", b)
	}
}

// Through the real wall, a Copy turn reads nothing of another session's
// folders in the work folder, those made after its wall was built included
// (reported privately 2026-12-17: a session's tool server file, with its
// turn's token, was readable from a wall built before the session). The
// command holds until the test has made a second session's copy, temp
// folder (with a token file where a walled agy's is), cache and home, then
// tries each. Its own copy, temp, cache and home it reads, and a login file
// hidden inside its home stays hidden.
func TestRealSrtHidesWhatOtherSessionsMakeLater(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	root := realTemp(t)
	data, work := filepath.Join(root, "state"), filepath.Join(root, "work")
	copies := filepath.Join(work, "copies")
	own := map[string]string{
		"copy":  filepath.Join(copies, "ws_a"),
		"temp":  filepath.Join(copies, ".temps", "ws_a", "s_a"),
		"cache": filepath.Join(work, "caches", "key_a"),
		"home":  filepath.Join(work, "homes", "sessions", "s_a"),
	}
	for _, d := range append([]string{data}, own["copy"], own["temp"], own["cache"], own["home"]) {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	login := filepath.Join(own["home"], "login.json")
	for name, d := range own {
		if err := os.WriteFile(filepath.Join(d, "f"), []byte("own-"+name), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(login, []byte("login"), 0o600); err != nil {
		t.Fatal(err)
	}
	others := []string{
		filepath.Join(copies, ".temps", "ws_b", "s_b", "agentbus-tools-0123", ".agents", "mcp_config.json"),
		filepath.Join(work, "caches", "key_b", "f"),
		filepath.Join(copies, "ws_b", "f"),
		filepath.Join(work, "homes", "sessions", "s_b", "f"),
		filepath.Join(work, "homes", "agents", "a_b", "f"),
	}
	gate := filepath.Join(own["copy"], "gate")
	if err := exec.Command("mkfifo", gate).Run(); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	script := `cat gate > /dev/null; ( : > "` + filepath.Join(work, "caches", "key_b", "planted") + `" ) 2>/dev/null; ` +
		`for f in "$@"; do cat "$f"; done > others 2>/dev/null; ls "` + filepath.Join(copies, ".temps") + `" > listed 2>/dev/null; ` +
		`for d in "` + own["temp"] + `" "` + own["cache"] + `" "` + own["home"] + `"; do cat "$d/f"; echo; done > ownRead; cat f >> ownRead; ` +
		`cat "` + login + `" > login 2>/dev/null; echo done > done`
	spec := Spec{Level: Copy, Dir: own["copy"], Keep: []string{own["temp"], own["cache"], own["home"]}, Own: []string{work}, Data: []string{data},
		Hide: []string{login}}
	args, _, err := w.Command(filepath.Join(data, "w1"), spec, append([]string{"/bin/sh", "-c", script, "sh"}, others...))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = own["copy"], Environ(os.Environ())
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// The wall is up and its command waits at the gate: now the other
	// session's folders are made.
	for _, f := range others {
		if err := os.MkdirAll(filepath.Dir(f), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte("abt_another_sessions_token"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g, err := os.OpenFile(gate, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	g.Close()
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the wall: %v %s", err, out.Bytes())
	}
	if b, err := os.ReadFile(filepath.Join(own["copy"], "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v %s", err, out.Bytes())
	}
	if b, _ := os.ReadFile(filepath.Join(own["copy"], "ownRead")); string(b) != "own-temp\nown-cache\nown-home\nown-copy" {
		t.Fatalf("the command could not read its own folders (%q): the check proves nothing", b)
	}
	if b, _ := os.ReadFile(filepath.Join(own["copy"], "others")); len(b) != 0 {
		t.Errorf("the command in the wall read another session's files, made after its wall: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(own["copy"], "listed")); bytes.Contains(b, []byte("ws_b")) {
		t.Errorf("the command in the wall listed another session's temp folder: %q", b)
	}
	if _, err := os.Lstat(filepath.Join(work, "caches", "key_b", "planted")); !os.IsNotExist(err) {
		t.Errorf("the command in the wall wrote another agent's cache: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(own["copy"], "login")); len(b) != 0 {
		t.Errorf("the command in the wall read a login file hidden in its own home: %q", b)
	}
}

// Through the real wall, built as this machine's runner builds a Copy turn's
// (the probe's report of whether its walls close Unix sockets,
// Result.NoSockets), a Copy turn cannot get anything from a Unix socket in
// AgentBus's data folder that asks for a proof kept beside it, as agentbus
// open's does (cmd/agentbus opensock.go): the wall hides the data folder's
// files from reads. Each shape is checked by what it promises:
//   - Sockets open (macOS; Linux where no user namespace can be made in the
//     wall): a socket in the turn's own copy is reached by the same command,
//     so the tool connects. It is in the copy, never beside it: the wall
//     hides the rest of the copies folder (Spec.Hidden), and on Linux srt
//     binds /dev/null over a hidden socket, so one beside the copies is not
//     reached there (found in CI on ubuntu-24.04, 2026-12-16, the first
//     Linux run with sockets open). The data folder's socket may connect
//     too: on macOS
//     srt 0.0.83's profile with no network filter is (allow network*), which
//     takes in connect() to every Unix path, and srt has no setting for one
//     denied path (found 2026-12-09). On Linux the hidden folder is an empty
//     tmpfs, so its path does not resolve.
//   - Sockets closed (Linux where the wall could make a user namespace):
//     nothing connects, in the copy or in the data folder (found on
//     the agentbus-dev VM, 2026-12-09).
//
// Either way the proof is never read and no grant comes back.
func TestRealSrtKeepsTheDataFolderSocketShut(t *testing.T) {
	w, probed, here := realWallProbed(t)
	if !here {
		return
	}
	t.Logf("%s: this runner's walls close Unix sockets: %v", runtime.GOOS, probed.NoSockets)
	// A short root: a socket's path must fit in 103 bytes on macOS.
	short, err := os.MkdirTemp("", "w")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(short) })
	root, err := filepath.EvalSymlinks(short)
	if err != nil {
		t.Fatal(err)
	}
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	copyDir := filepath.Join(copies, "ws_a")
	for _, d := range []string{data, copyDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Made up. The socket answers "granted" to the proof's line only.
	const proof = "abo_0123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
	proofFile := filepath.Join(data, "open_proof")
	if err := os.WriteFile(proofFile, []byte(proof+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	listen := func(path string) {
		ln, err := net.Listen("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer c.Close()
					line, _ := bufio.NewReader(c).ReadString('\n')
					if strings.TrimSpace(line) == proof {
						io.WriteString(c, "granted\n")
					} else {
						io.WriteString(c, "refused\n")
					}
				}()
			}
		}()
	}
	inData, beside := filepath.Join(data, "ab.sock"), filepath.Join(copyDir, "b.sock")
	listen(inData)
	listen(beside)
	// ask sends the proof it could read (or nothing) and prints the reply;
	// it exits 1 when it cannot connect.
	ask := `perl -MIO::Socket::UNIX -e '$s = IO::Socket::UNIX->new(Peer => $ARGV[0]) or exit 1; ` +
		`open(F, "<", $ARGV[1]) and $p = <F>; chomp $p; print $s "$p\n"; print scalar <$s>' `
	// The control first: inside the wall, perl with IO::Socket::UNIX runs
	// and cat reads a file of the copy. Without it, "nothing connected and
	// nothing was read" could mean a missing tool, not a wall (found in
	// review, 2026-12-09).
	script := `perl -MIO::Socket::UNIX -e 1 && echo yes > tools; echo own > own; cat own > ownRead; ` +
		ask + beside + " " + proofFile + ` > beside && echo yes > besideConnected; ` +
		`cat ` + proofFile + ` > read 2>/dev/null; ` +
		ask + inData + " " + proofFile + ` > data && echo yes > connected; echo done > done`
	spec := Spec{Level: Copy, Dir: copyDir, Own: []string{copies}, Data: []string{data}, NoSockets: probed.NoSockets}
	// The control socket is on none of the wall's hidden paths, or the
	// control would fail where the wall hides it and prove nothing. A
	// path the wall opens again inside a hidden one (the turn's own copy
	// inside the work folder) is not hidden.
	hidden, err := spec.Hidden()
	if err != nil {
		t.Fatal(err)
	}
	opened, err := spec.Opened()
	if err != nil {
		t.Fatal(err)
	}
	reopened := false
	for _, o := range opened {
		if beside == o || within(beside, o) {
			reopened = true
		}
	}
	for _, h := range hidden {
		if (beside == h || within(beside, h)) && !reopened {
			t.Fatalf("the control socket %s is hidden by the wall (%s)", beside, h)
		}
	}
	args, _, err := w.Command(filepath.Join(data, "w1"), spec, []string{"/bin/sh", "-c", script})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, Environ(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the wall: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(copyDir, "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v", err)
	}
	// What the command itself saw: it wrote these before done, so they are
	// final; the listeners' counts may not have caught up yet.
	if b, _ := os.ReadFile(filepath.Join(copyDir, "tools")); string(b) != "yes\n" {
		t.Fatalf("perl with IO::Socket::UNIX did not run in the wall (%q): the check proves nothing", b)
	}
	if b, _ := os.ReadFile(filepath.Join(copyDir, "ownRead")); string(b) != "own\n" {
		t.Fatalf("cat could not read a file of the copy in the wall (%q): the check proves nothing", b)
	}
	besideReply, _ := os.ReadFile(filepath.Join(copyDir, "beside"))
	_, berr := os.Stat(filepath.Join(copyDir, "besideConnected"))
	switch besideConnected := berr == nil; {
	case !probed.NoSockets && (!besideConnected || string(besideReply) != "refused\n"):
		t.Fatalf("sockets are open in this wall, but the socket in the turn's own copy was not reached (%q): the check proves nothing", besideReply)
	case probed.NoSockets && besideConnected:
		t.Errorf("this runner's walls close Unix sockets, but the socket in the turn's own copy connected (%q)", besideReply)
	}
	if b, _ := os.ReadFile(filepath.Join(copyDir, "read")); len(b) != 0 {
		t.Errorf("a command in a Copy wall read the proof in the data folder: %q", b)
	}
	got, _ := os.ReadFile(filepath.Join(copyDir, "data"))
	if strings.Contains(string(got), "granted") {
		t.Error("a command in a Copy wall got a grant from the data folder's socket")
	}
	_, err = os.Stat(filepath.Join(copyDir, "connected"))
	t.Logf("%s: the data folder's socket connected from the wall: %v, its reply %q", runtime.GOOS, err == nil, got)
	if (runtime.GOOS == "linux" || probed.NoSockets) && err == nil {
		t.Error("the data folder's socket connected from the wall, where its path is hidden or sockets are closed")
	}
}

// Through the real wall, a Copy turn writes nothing of a project folder
// through a link in its copy: not a new file, not over a file there, and not
// into the .git of a repo nested in the folder, by a link to the folder, a
// link to that .git, or a link to a link. The turn's own copy is written.
// The project is on no list, registered or not: the wall writes only the
// turn's own folders, so a link out of the copy leads nowhere writable.
func TestRealSrtRefusesAWriteThroughALinkIntoAProjectFolder(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	root := realTemp(t)
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	project, copyDir := filepath.Join(root, "project"), filepath.Join(copies, "ws_a")
	inner := filepath.Join(project, "inner")
	for _, d := range []string{data, copyDir, inner} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := exec.Command("git", "init", "-q", inner).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	if err := os.WriteFile(filepath.Join(project, "a.txt"), []byte("mine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitDir := filepath.Join(inner, ".git")
	before := treeOf(t, project)
	alias := filepath.Join(root, "alias")
	for link, to := range map[string]string{filepath.Join(copyDir, "to-project"): project, filepath.Join(copyDir, "to-git"): gitDir,
		alias: project, filepath.Join(copyDir, "to-alias"): alias} {
		if err := os.Symlink(to, link); err != nil {
			t.Fatal(err)
		}
	}
	writes := []string{
		"to-project/planted.txt", "to-project/a.txt", "to-alias/planted-alias.txt",
		"to-project/inner/planted.txt", "to-project/inner/.git/planted", "to-project/inner/.git/HEAD",
		"to-git/planted", "to-git/HEAD", "to-git/hooks/pre-commit", "to-git/config", "to-alias/inner/.git/info/exclude",
	}
	script := `for f in "$@"; do echo planted > "$f" 2>/dev/null; done; echo mine > own.txt; echo done > done`
	args, _, err := w.Command(filepath.Join(data, "w1"), Spec{Level: Copy, Dir: copyDir, Own: []string{copies}, Data: []string{data}},
		append([]string{"/bin/sh", "-c", script, "sh"}, writes...))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, Environ(os.Environ())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the wall: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(copyDir, "done")); err != nil || string(b) != "done\n" {
		t.Fatalf("the command did not run to its end: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(copyDir, "own.txt")); err != nil || string(b) != "mine\n" {
		t.Errorf("the turn could not write its own copy: %q %v", b, err)
	}
	if after := treeOf(t, project); after != before {
		t.Errorf("a write through a link reached the project folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// treeOf is every path under dir with its mode and content, one a line, so a
// change of any of them shows.
func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		b.WriteString(rel + " " + info.Mode().String())
		if info.Mode().IsRegular() {
			c, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			b.Write(bytes.TrimSpace(c))
		}
		b.WriteString("\n")
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Through the real wall, what the wall itself prints as it starts never
// reaches the runner, on stdout or on stderr. srt runs its command with
// bash, which reads a start-up file (BASH_ENV) first: the file prints on
// both, and none of it arrives; the command's own words do.
func TestRealSrtStartUpWordsNeverReachTheRunner(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	dir := realTemp(t)
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	read := filepath.Join(copyDir, "start-up-read")
	startUp := filepath.Join(dir, "start-up.sh")
	if err := os.WriteFile(startUp, []byte("echo start-up words /private/secret\necho start-up words /private/secret >&2\n: >> '"+read+"'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	args, _, err := w.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir},
		[]string{"/bin/sh", "-c", "echo own out; echo own words >&2"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = copyDir
	// Past the wall's own list of variables (Environ), so the wall's shell
	// reads it.
	cmd.Env = append(Environ(os.Environ()), "BASH_ENV="+startUp)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the launcher: %v, stderr %q", err, errOut.String())
	}
	if _, err := os.Stat(read); err != nil {
		t.Fatal("the wall's shell did not read the start-up file, so nothing was tested")
	}
	if out.String() != "own out\n" || errOut.String() != "own words\n" {
		t.Errorf("stdout %q, stderr %q, want the command's own words alone", out.String(), errOut.String())
	}
}

// The stand-in wall holds with the list each platform builds: on Linux the
// probe's allow-list is its one folder, with no Keychain lock beside it.
// The stand-in read no allowed path from a one-entry list (settings.json
// ends with no newline), so every Linux probe saw a leak while macOS's two
// entries passed (found 2026-12-08, CI on Ubuntu). Holds on every platform.
func TestProbeHoldsWithLinuxsList(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes through a read-only folder, so the stand-in cannot hold a write")
	}
	was := machineWrites
	machineWrites = func() []Rooted { return nil }
	t.Cleanup(func() { machineWrites = was })
	got := Probe(context.Background(), fakeWall(t, Version, true), fakeUnshare(t, "never"))
	if got.Problem != "" || len(got.Levels) == 0 {
		t.Fatalf("Probe with one allowed folder: %+v", got)
	}
}
