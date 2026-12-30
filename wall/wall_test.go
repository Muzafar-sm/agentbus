package wall

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
)

// This build builds the Copy wall and no other.
func TestBuildsCopyOnly(t *testing.T) {
	if !Builds(Copy) {
		t.Fatal("Builds(copy) is false")
	}
	for _, l := range []string{"read_only", "sandbox", ""} {
		if Builds(l) {
			t.Fatalf("Builds(%q)", l)
		}
	}
	if !strings.Contains(NotInstalled, Package+"@"+Version) {
		t.Fatalf("the install hint does not pin the version: %s", NotInstalled)
	}
}

// A Copy wall is an allow-list with no network filter: writes only to the
// copy and the turn's own folders, srt's own writes refused, reads anywhere
// but the hidden files, no allowedDomains (so srt sets no network rule),
// every Unix socket open.
func TestCopySettings(t *testing.T) {
	noMachine(t)
	dir := realTemp(t)
	copy, tmp := filepath.Join(dir, "copy"), filepath.Join(dir, "tmp")
	set, err := Spec{Level: Copy, Dir: copy, Keep: []string{tmp},
		Hide: []string{filepath.Join(dir, "login.json")}}.Settings()
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(set)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"allowPty":true,"filesystem":{"allowRead":[],"allowWrite":["` + copy + `","` + tmp + `"],"denyRead":["` + dir + `/login.json"],"denyWrite":["/tmp/claude","/private/tmp/claude"]},` +
		`"network":{"allowAllUnixSockets":true,"allowLocalBinding":true,"allowMachLookup":["com.apple.trustd.agent"],"deniedDomains":[]}}`
	if string(b) != want {
		t.Fatalf("settings:\n%s\nwant\n%s", b, want)
	}
	if strings.Contains(string(b), "allowedDomains") {
		t.Fatal("a Copy wall names allowedDomains, so srt would filter its network")
	}
}

// The settings srt gets hide AgentBus's data folder whole and never let it
// be written: the owner's token in it was readable from a Copy turn, whose
// network is open, and a file made there after the wall is built, such as
// open.html's sign-in code, must be covered too (found 2026-11-30, and in
// review).
func TestCopySettingsHideTheDataFolderWhole(t *testing.T) {
	root := realTemp(t)
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	for _, d := range []string{data, filepath.Join(copies, ".homes", "s_a")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	set, err := Spec{Level: Copy, Dir: filepath.Join(copies, "ws_a"), Keep: []string{filepath.Join(copies, ".homes", "s_a")},
		Own: []string{copies}, Data: []string{data}, Read: []string{filepath.Join(copies, ".bin")}}.Settings()
	if err != nil {
		t.Fatal(err)
	}
	fs := set["filesystem"].(map[string]any)
	if hidden := fs["denyRead"].([]string); !slices.Contains(hidden, data) {
		t.Fatalf("denyRead %q: the data folder, and its token, can be read", hidden)
	}
	if allowed := fs["allowWrite"].([]string); covered(data, allowed) {
		t.Fatalf("allowWrite %q: the data folder can be written", allowed)
	}
}

// Every folder of Data is hidden whole and never writable: the runner's own
// state folder and, on a laptop, control's data folder beside it. A turn
// folder in either refuses the wall.
func TestEveryDataFolderIsHiddenWhole(t *testing.T) {
	root := realTemp(t)
	state, control := filepath.Join(root, "agentbus-runner", "state"), filepath.Join(root, "agentbus")
	copies := filepath.Join(root, "agentbus-runner", "work", "copies")
	for _, d := range []string{state, control, filepath.Join(copies, "ws_a")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s := Spec{Level: Copy, Dir: filepath.Join(copies, "ws_a"), Own: []string{copies}, Data: []string{state, control}}
	set, err := s.Settings()
	if err != nil {
		t.Fatal(err)
	}
	fs := set["filesystem"].(map[string]any)
	for _, d := range []string{state, control} {
		if hidden := fs["denyRead"].([]string); !slices.Contains(hidden, d) {
			t.Errorf("denyRead %q: %s can be read", hidden, d)
		}
		if allowed := fs["allowWrite"].([]string); covered(d, allowed) {
			t.Errorf("allowWrite %q: %s can be written", allowed, d)
		}
		in := s
		in.Keep = []string{filepath.Join(d, "homes", "s_a")}
		if _, err := in.Settings(); !errors.Is(err, ErrInData) {
			t.Errorf("a home in %s: %v, want ErrInData", d, err)
		}
	}
}

// The work folder is hidden from a turn's reads whole, and only the turn's
// own copy, cache and home and the API client's folder (Read) are opened
// again: the other sessions' homes and copies and the copies' records are
// unreadable, and so is what is made there after the wall was built (a
// session opened later: reported privately 2026-12-17). Read opens reads
// only: the API client's folder is never written. The data folder is hidden
// whole.
func TestHiddenHidesOwnWholeAndOpensTheTurnsOwn(t *testing.T) {
	root := realTemp(t)
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	for _, p := range []string{"agentbus/subscriptions", "agentbus-copies/.bin", "agentbus-copies/.homes/s_a", "agentbus-copies/.homes/s_b",
		"agentbus-copies/ws_a", "agentbus-copies/.caches/ws_a", "agentbus-copies/.isolation/ws_a", "agentbus-copies/ws_b"} {
		if err := os.MkdirAll(filepath.Join(root, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"agentbus/token", "agentbus/subscriptions/claude.json", "agentbus-copies/.bin/agentbus-api"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	login := filepath.Join(realTemp(t), ".credentials.json")
	bin := filepath.Join(copies, ".bin")
	s := Spec{Dir: filepath.Join(copies, "ws_a"), Keep: []string{filepath.Join(copies, ".caches/ws_a"), filepath.Join(copies, ".homes/s_a")},
		Own: []string{copies}, Data: []string{data}, Read: []string{bin}, Hide: []string{login}}
	got, err := s.Hidden()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{login, data, copies}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("hidden:\n%q\nwant\n%q", got, want)
	}
	opened, err := s.Opened()
	if err != nil {
		t.Fatal(err)
	}
	wantOpen := []string{filepath.Join(copies, "ws_a"), filepath.Join(copies, ".caches/ws_a"), filepath.Join(copies, ".homes/s_a"), bin}
	slices.Sort(opened)
	slices.Sort(wantOpen)
	if !slices.Equal(opened, wantOpen) {
		t.Fatalf("opened:\n%q\nwant\n%q", opened, wantOpen)
	}
	// Made after the spec was read: hidden all the same.
	for _, later := range []string{".caches/ws_c", ".temps/ws_c/s_c", ".homes/s_c", "ws_c"} {
		if err := os.MkdirAll(filepath.Join(copies, later), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s.Level = Copy
	b, err := json.Marshal(mustSettings(t, s))
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(b, Protected{Ours: s.Own, Data: s.Data, Turn: append([]string{s.Dir}, s.Keep...), Read: s.Read}); err != nil {
		t.Fatalf("Check: %v", err)
	}
	for _, later := range []string{".caches/ws_c/agentbus-tools-1/f", ".temps/ws_c/s_c/f", ".homes/s_c/f", "ws_c/f", ".isolation/ws_a/f", ".homes/s_b/f"} {
		if readableIn(t, b, filepath.Join(copies, later)) {
			t.Errorf("%s is readable in the wall", later)
		}
	}
	for _, own := range []string{"ws_a/f", ".caches/ws_a/f", ".homes/s_a/f", ".bin/agentbus-api"} {
		if !readableIn(t, b, filepath.Join(copies, own)) {
			t.Errorf("%s, the turn's own, is not readable in the wall", own)
		}
	}
	allowed, err := s.Writable()
	if err != nil {
		t.Fatal(err)
	}
	if covered(bin, allowed) || covered(data, allowed) {
		t.Fatalf("the API client's folder or the data folder is writable: allowed %q", allowed)
	}
	// With no Own and no Data, only Hide is hidden.
	if got, err := (Spec{Dir: filepath.Join(copies, "ws_a"), Hide: []string{login}}).Hidden(); err != nil || !slices.Equal(got, []string{login}) {
		t.Fatalf("hidden with no own folder: %q %v", got, err)
	}
}

// A folder the turn uses in the data folder refuses the wall, by its path or
// through a link: the data folder is never carved, so a copy made there
// before 0.6.9, a home or the API client left there cannot be opened in it.
func TestATurnFolderInTheDataFolderRefusesTheWall(t *testing.T) {
	root := realTemp(t)
	data, copies := filepath.Join(root, "agentbus"), filepath.Join(root, "agentbus-copies")
	for _, d := range []string{filepath.Join(data, "sessions", "ws_a"), filepath.Join(copies, "ws_a")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(root, "home-link")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(copies, "ws_a")
	for name, s := range map[string]Spec{
		"a copy made before 0.6.9": {Dir: filepath.Join(data, "sessions", "ws_a")},
		"a home":                   {Dir: copyDir, Keep: []string{filepath.Join(data, "homes", "s_a")}},
		"the API client":           {Dir: copyDir, Read: []string{filepath.Join(data, "bin")}},
		"a home through a link":    {Dir: copyDir, Keep: []string{filepath.Join(link, "homes", "s_a")}},
		"the data folder itself":   {Dir: copyDir, Keep: []string{data}},
	} {
		s.Level, s.Own, s.Data = Copy, []string{copies}, []string{data}
		if _, err := s.Settings(); !errors.Is(err, ErrInData) {
			t.Errorf("%s: %v, want ErrInData", name, err)
		}
	}
}

// A link on the way to a kept folder in AgentBus's own folder refuses the
// wall: followed, it would open reads where it points (the session's cache
// replaced with a link to the store, or to a person's folder; found in
// review 2026-11-28).
func TestHiddenRefusesALinkOrAnUnreadableWay(t *testing.T) {
	data := realTemp(t)
	for _, p := range []string{"sessions/ws_a", "sessions/.caches", "blobs"} {
		if err := os.MkdirAll(filepath.Join(data, p), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	cache := filepath.Join(data, "sessions/.caches/ws_a")
	if err := os.Symlink(filepath.Join(data, "blobs"), cache); err != nil {
		t.Fatal(err)
	}
	s := Spec{Dir: filepath.Join(data, "sessions/ws_a"), Keep: []string{cache}, Own: []string{data}}
	if d, err := s.Hidden(); err == nil {
		t.Fatalf("a linked cache built a wall: %q", d)
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	if d, err := s.Hidden(); err != nil || !slices.Equal(d, []string{data}) {
		t.Fatalf("a cache not made yet: %q %v", d, err)
	}
	if o, err := s.Opened(); err != nil || slices.Contains(o, filepath.Join(data, "blobs")) {
		t.Fatalf("a cache not made yet opened: %q %v", o, err)
	}
}

func mustSettings(t *testing.T, s Spec) map[string]any {
	t.Helper()
	set, err := s.Settings()
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// readableIn says p can be read under the settings b, by Check's rule.
func readableIn(t *testing.T, b []byte, p string) bool {
	t.Helper()
	_, _, hidden, opened, _, _, err := exact(b)
	if err != nil {
		t.Fatal(err)
	}
	readable, err := readRule(hidden, opened)
	if err != nil {
		t.Fatal(err)
	}
	return readable(p)
}

// realTemp is a new temp folder, its links resolved as srt sees it.
func realTemp(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// The test binary is the wall's starter when started as one, as agentbus
// is (cmd/agentbus, main): the launcher's shell starts it inside the wall.
//
// Its walls are stand-ins with no bwrap, so by default they are built as on
// macOS, with no tools of srt's named (linuxTools); a test of the Linux
// shape turns it on (withTools), and a test of real srt sets it to this
// machine's own (platformTools).
func init() {
	if len(os.Args) > 1 && os.Args[1] == StartArg {
		Start(os.Args[2:])
	}
	linuxTools = false
}

// withTools builds walls as on Linux, with srt's own tools named, until the
// test ends.
func withTools(t *testing.T) {
	t.Helper()
	linuxTools = true
	t.Cleanup(func() { linuxTools = false })
}

// platformTools builds walls as this machine's real srt needs, until the
// test ends.
func platformTools(t *testing.T) {
	t.Helper()
	linuxTools = runtime.GOOS == "linux"
	t.Cleanup(func() { linuxTools = false })
}

// Find names srt's tools on Linux by absolute paths only: one that look
// finds by a relative path, or not at all, is the one fixed line, and the
// probe says it (found in review 2026-11-29, t_d30bb016c76d34ec).
func TestFindNamesToolsByAbsolutePaths(t *testing.T) {
	withTools(t)
	dir := realTemp(t)
	srt := filepath.Join(dir, "srt")
	for _, f := range []string{srt, filepath.Join(dir, "index.js")} {
		if err := os.WriteFile(f, nil, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	look := func(odd string, where string) func(string) (string, error) {
		return func(name string) (string, error) {
			switch {
			case name == Engine:
				return srt, nil
			case name == odd && where == "":
				return "", exec.ErrNotFound
			case name == odd:
				return where, nil
			}
			return filepath.Join("/abs/bin", name), nil
		}
	}
	w, err := Find(look("", ""))
	if err != nil || w.Tools == nil || *w.Tools != (Tools{Bwrap: "/abs/bin/bwrap", Socat: "/abs/bin/socat", Rg: "/abs/bin/rg"}) {
		t.Fatalf("Find: %+v %v", w, err)
	}
	for _, tc := range []struct{ name, where string }{
		{"bwrap", "./bwrap"}, {"bwrap", "bwrap"}, {"socat", ""}, {"rg", "bin/rg"},
	} {
		if _, err := Find(look(tc.name, tc.where)); err == nil || err.Error() != noStartLinux {
			t.Errorf("%s found at %q: %v, want %q", tc.name, tc.where, err, noStartLinux)
		}
	}
	// Off Linux no tool is looked for.
	linuxTools = false
	if w, err := Find(look("bwrap", "")); err != nil || w.Tools != nil {
		t.Errorf("Find off Linux: %+v %v", w, err)
	}
}

// The starter becomes the command by execve alone: the command's own path
// and arguments, its variables back as the person set them, and when execve
// refuses, nothing else is tried. It takes the runner's output first, and
// without it starts nothing and says nothing.
func TestStartIsExecveAlone(t *testing.T) {
	var calls [][]string
	var gotEnv []string
	refuse := func(err error) func(string, []string, []string) error {
		return func(path string, argv, env []string) error {
			calls = append(calls, append([]string{path}, argv...))
			gotEnv = env
			return err
		}
	}
	took := 0
	take := func() error { took++; return nil }
	// With no folder named, the starter changes into none.
	stay := func(dir string) bool { t.Errorf("the starter changed into %q, with none named", dir); return false }
	env := []string{"PATH=/usr/bin:/bin", "AGENTBUS_WALL_ENV_A=1", "AGENTBUS_WALL_ENV_NODE_OPTIONS=--require x.cjs"}
	if code := start([]string{"/somewhere/harness", "hi"}, env, take, stay, refuse(syscall.ENOEXEC)); code != 126 {
		t.Errorf("a file execve refuses: exit %d, want 126", code)
	}
	if code := start([]string{"/somewhere/gone"}, env, take, stay, refuse(syscall.ENOENT)); code != 127 {
		t.Errorf("a file that is not there: exit %d, want 127", code)
	}
	want := [][]string{{"/somewhere/harness", "/somewhere/harness", "hi"}, {"/somewhere/gone", "/somewhere/gone"}}
	if len(calls) != 2 || !slices.Equal(calls[0], want[0]) || !slices.Equal(calls[1], want[1]) || took != 2 {
		t.Errorf("execve was called with %q after %d takes, want once each: %q", calls, took, want)
	}
	if !slices.Equal(gotEnv, []string{"PATH=/usr/bin:/bin", "A=1", "NODE_OPTIONS=--require x.cjs"}) {
		t.Errorf("the command's environment %q", gotEnv)
	}
	calls = nil
	if code := start([]string{"no-such-agentbus-test-program"}, env, take, stay, refuse(nil)); code != 127 || len(calls) != 0 {
		t.Errorf("a name not on PATH: exit %d, execve calls %q", code, calls)
	}
	// Not handed the runner's output: nothing runs.
	if code := start([]string{"/bin/sh"}, env, func() error { return syscall.EBADF }, stay, refuse(nil)); code != 126 || len(calls) != 0 {
		t.Errorf("no output to take: exit %d, execve calls %q", code, calls)
	}
}

// The starter takes only descriptors handed to it through exec. Ones this
// process opened itself are close-on-exec, as Go's runtime poller is when it
// holds 3 and 4 before main: they are left as they were, and nothing is
// said. Handed ones go on the targets, and the status pipe gets its byte.
func TestMoveOutputTakesOnlyHanded(t *testing.T) {
	dir := t.TempDir()
	open := func(name string) *os.File {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	ino := func(fd int) uint64 {
		var st syscall.Stat_t
		if err := syscall.Fstat(fd, &st); err != nil {
			t.Fatalf("fd %d: %v", fd, err)
		}
		return uint64(st.Ino)
	}
	// Stand-ins for stdout and stderr, and the files a run would hand.
	stdout, stderr := open("stdout"), open("stderr")
	out, errOut := open("out"), open("err")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close(); w.Close() })

	// The process's own: open, but close-on-exec.
	own := []int{int(out.Fd()), int(errOut.Fd()), int(w.Fd())}
	was := []uint64{ino(int(stdout.Fd())), ino(int(stderr.Fd()))}
	if err := moveOutput(own[0], own[1], own[2], int(stdout.Fd()), int(stderr.Fd())); err == nil {
		t.Error("took descriptors this process opened itself")
	}
	if ino(int(stdout.Fd())) != was[0] || ino(int(stderr.Fd())) != was[1] {
		t.Error("stdout or stderr was replaced by a descriptor that was not handed")
	}
	for _, fd := range own {
		if !openFD(fd) {
			t.Errorf("fd %d, the process's own, was closed", fd)
		}
	}

	// Handed: what an exec leaves open, which is not close-on-exec.
	var handedFDs []int
	for _, fd := range own {
		d, err := syscall.Dup(fd)
		if err != nil {
			t.Fatal(err)
		}
		handedFDs = append(handedFDs, d)
	}
	if err := moveOutput(handedFDs[0], handedFDs[1], handedFDs[2], int(stdout.Fd()), int(stderr.Fd())); err != nil {
		t.Fatalf("handed descriptors were not taken: %v", err)
	}
	if ino(int(stdout.Fd())) != ino(own[0]) || ino(int(stderr.Fd())) != ino(own[1]) {
		t.Error("the handed output is not on stdout and stderr")
	}
	// The read ends only when every write end is closed: moveOutput closed
	// the handed one.
	w.Close()
	if b, _ := io.ReadAll(r); string(b) != "\x01" {
		t.Errorf("status pipe got %q, want one byte 1", b)
	}
}

func openFD(fd int) bool {
	var st syscall.Stat_t
	return syscall.Fstat(fd, &st) == nil
}

// The wall's own Node.js starts with a short fixed list of variables and no
// other by its own name, so nothing it reads makes it print; the command
// gets every variable back, beside what the wall set (found in review
// 2026-11-29, t_8e7ced2f1ed6cddd: NODE_DEBUG was left in).
func TestEnvironIsAnAllowList(t *testing.T) {
	env := []string{"PATH=/usr/bin", "HOME=/home/u", "TMPDIR=/t", "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=a.b",
		"NODE_OPTIONS=--require x.cjs", "NODE_DEBUG=esm", "BASH_ENV=/home/u/.env", "SRT_DEBUG=1", "A=1=2", "EMPTY=",
		"AGENTBUS_WALL_ENV_PLANTED=x", "novalue"}
	walled := Environ(env)
	for _, kv := range walled {
		name, _, _ := strings.Cut(kv, "=")
		if !nodeEnv[name] && !strings.HasPrefix(name, heldEnv) {
			t.Errorf("the wall's Node.js starts with %q", kv)
		}
		if strings.Contains(name, "SRT_DEBUG") {
			t.Errorf("SRT_DEBUG is kept: %q", kv)
		}
	}
	// Inside the wall srt set a variable of its own, changed one and added a
	// git setting; the shell set PWD.
	inside := append([]string{}, walled...)
	for i, kv := range inside {
		if kv == "TMPDIR="+ownTemp() {
			inside[i] = "TMPDIR=/t/srt"
		}
		if kv == "GIT_CONFIG_COUNT=1" {
			inside[i] = "GIT_CONFIG_COUNT=2"
		}
	}
	inside = append(inside, "SANDBOX_RUNTIME=1", "GIT_CONFIG_KEY_1=safe.directory")
	got := CommandEnv(inside)
	want := []string{"PATH=/usr/bin", "HOME=/home/u", "GIT_CONFIG_COUNT=2", "SANDBOX_RUNTIME=1", "GIT_CONFIG_KEY_1=safe.directory", "TMPDIR=/t",
		"GIT_CONFIG_KEY_0=a.b", "NODE_OPTIONS=--require x.cjs", "NODE_DEBUG=esm", "BASH_ENV=/home/u/.env", "A=1=2", "EMPTY=", "AGENTBUS_WALL_ENV_PLANTED=x"}
	if !slices.Equal(got, want) {
		t.Errorf("the command's environment:\n%q\nwant\n%q", got, want)
	}
}

// The wall's own Node.js, and srt in it, keep the runner's temp folder:
// srt binds its sockets there (srt-mux-<pid>-<n>.sock), and a turn's own
// temp folder, deep in the data folder, passed macOS's 104-byte socket path
// limit, so the wall did not start (found 2026-12-07, outside the wall).
// The turn's TMPDIR is held for its command, never Node's.
func TestEnvironKeepsTheRunnersTempForSrt(t *testing.T) {
	turn := "/Users/someone/.local/share/agentbus-copies/.temps/ws_35d36b31b0e6d9ca/41ee0b2f2d986678"
	walled := Environ([]string{"PATH=/usr/bin", "TMPDIR=" + turn, "CLAUDE_CODE_TMPDIR=" + turn})
	var node []string
	for _, kv := range walled {
		if strings.HasPrefix(kv, "TMPDIR=") {
			node = append(node, kv)
		}
	}
	if !slices.Equal(node, []string{"TMPDIR=" + os.TempDir()}) {
		t.Fatalf("the wall's Node.js TMPDIR %q, want the runner's own %q", node, os.TempDir())
	}
	if !slices.Contains(walled, heldEnv+"TMPDIR="+turn) {
		t.Errorf("the turn's TMPDIR is not held for its command: %q", walled)
	}
	// srt sets the command's TMPDIR from CLAUDE_CODE_TMPDIR, the turn's own.
	if !slices.Contains(walled, "CLAUDE_CODE_TMPDIR="+turn) {
		t.Errorf("CLAUDE_CODE_TMPDIR did not reach srt: %q", walled)
	}
	// Inside, srt on macOS sets TMPDIR to CLAUDE_CODE_TMPDIR, the turn's;
	// srt on Linux sets none in a Copy wall, which has no network rule, so
	// the Node.js's own is still there (found 2026-12-08 on the
	// agentbus-dev VM). Either way the command gets the turn's, once.
	for _, srt := range []struct{ name, inside string }{{"macOS", turn}, {"Linux", os.TempDir()}} {
		inside := append([]string{}, walled...)
		for i, kv := range inside {
			if kv == "TMPDIR="+os.TempDir() {
				inside[i] = "TMPDIR=" + srt.inside
			}
		}
		got := CommandEnv(inside)
		n := 0
		for _, kv := range got {
			if strings.HasPrefix(kv, "TMPDIR=") {
				n++
				if kv != "TMPDIR="+turn {
					t.Errorf("%s: the command's TMPDIR is %q, want the turn's", srt.name, kv)
				}
			}
		}
		if n != 1 {
			t.Errorf("%s: the command has %d TMPDIRs: %q", srt.name, n, got)
		}
	}
}

// A turn in the person's folder as it is gets no wall when AgentBus's own
// folders are inside that folder: the wall hides them, but the turn could
// still write there.
func TestNoWallOverAgentBussOwnFolders(t *testing.T) {
	home := t.TempDir()
	data, work := filepath.Join(home, "share", "agentbus"), filepath.Join(home, "work")
	for _, d := range []string{data, work, filepath.Join(work, "copy"), filepath.Join(home, "code")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		dir       string
		data, own []string
		want      error
	}{
		{home, []string{data}, nil, ErrOverOwn},
		{home, nil, []string{work}, ErrOverOwn},
		{filepath.Join(home, "code"), []string{data}, []string{work}, nil},
		{filepath.Join(work, "copy"), []string{data}, []string{work}, nil},
	} {
		if _, err := (Spec{Level: Copy, Dir: c.dir, Data: c.data, Own: c.own}).Settings(); !errors.Is(err, c.want) {
			t.Errorf("a turn in %s with data %q, own %q: %v, want %v", c.dir, c.data, c.own, err, c.want)
		}
	}
}
