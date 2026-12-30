//go:build integration

package wall

import (
	"bytes"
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

	"time"

	"github.com/staysup/agentbus/testwait"
)

// stubLib is a stand-in for srt's library: it records the settings it was
// initialized with and wraps the command line as it is, so the launcher
// itself runs: its arguments, its quoting, its exit codes (found in review
// 2026-11-28: no test ran launch.mjs, so a broken one passed the gate).
const stubLib = `import { writeFileSync } from 'node:fs'
export const SandboxManager = {
  async initialize(config) { writeFileSync(process.env.STUB_SEEN, JSON.stringify(config)) },
  async wrapWithSandbox(line) { return line },
  cleanupAfterCommand() {},
}
`

// node is Node.js on PATH. CI has it, and a gate there without it fails: the
// launcher is what every Copy turn starts through.
func node(t *testing.T) string {
	t.Helper()
	n, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is not on PATH: the launcher cannot be tested")
		}
		t.Skip("node is not on PATH")
	}
	return n
}

// The launcher hands srt's library the settings AgentBus wrote, runs the
// command srt wraps with each argument kept whole, prints nothing of its own
// on stdout, and exits with the command's code.
func TestLauncherRunsTheCommand(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(stubLib), 0o600); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir, Keep: []string{filepath.Join(dir, "mine")}},
		[]string{"/bin/sh", "-c", `printf '%s|' "$@"; echo own words >&2; exit 3`, "sh", "it's one", "$HOME", "a b"})
	if err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(dir, "seen.json")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+seen)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("the launcher exited %v, want the command's 3; stderr %q", err, errOut.String())
	}
	if out.String() != "it's one|$HOME|a b|" {
		t.Fatalf("the command saw %q, want each argument whole", out.String())
	}
	if errOut.String() != "own words\n" {
		t.Fatalf("stderr %q, want only the command's own words", errOut.String())
	}
	var config map[string]any
	b, err := os.ReadFile(seen)
	if err != nil || json.Unmarshal(b, &config) != nil {
		t.Fatalf("the library was not handed the settings: %v %s", err, b)
	}
	if fs, _ := config["filesystem"].(map[string]any); fs == nil || !strings.Contains(string(b), filepath.Join(dir, "mine")) {
		t.Fatalf("the library was handed %s", b)
	}
	if _, ok := config["network"].(map[string]any)["allowedDomains"]; ok {
		t.Fatalf("the library was handed allowedDomains: %s", b)
	}
}

// A library that cannot be loaded ends the launcher with exit 1 and one fixed
// line: no path, no error of Node's, and the command never runs (found in
// review 2026-11-28: the line quoted Node's error, which named paths).
func TestLauncherFailsWithFixedWords(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(dir, "ran")
	lib := filepath.Join(dir, "missing", "index.js")
	args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir},
		[]string{"/bin/sh", "-c", ": > " + ran})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = copyDir
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("the launcher exited %v, want 1", err)
	}
	if got := errOut.String(); got != "agentbus wall: srt could not start the wall\n" || out.Len() != 0 {
		t.Fatalf("the launcher said %q on stderr and %q on stdout, want one fixed line", got, out.String())
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the command ran without the wall")
	}
}

// What the wall itself prints before the command starts (a sandbox that
// could not start, a harness that is gone) never reaches stderr: its words
// can name paths, and stderr reaches the record. One fixed line is said
// instead (found in review 2026-11-28).
func TestLauncherHoldsBackTheWallsOwnWords(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, wrap := range map[string]string{
		// The sandbox prints and stops before it runs the shell.
		"the sandbox": "return 'echo \"sandbox-exec: /private/secret/profile failed\" >&2; exit 71'",
		// The shell starts, and the harness is not there.
		"the harness": "return line",
	} {
		lib := filepath.Join(dir, name+".js")
		stub := strings.Replace(stubLib, "async wrapWithSandbox(line) { return line }", "async wrapWithSandbox(line) { "+wrap+" }", 1)
		if err := os.WriteFile(lib, []byte(stub), 0o600); err != nil {
			t.Fatal(err)
		}
		args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall-"+strings.ReplaceAll(name, " ", "-")), Spec{Level: Copy, Dir: copyDir},
			[]string{filepath.Join(dir, "gone", "harness"), "hi"})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+filepath.Join(dir, "seen"))
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
		err = cmd.Run()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Fatalf("%s: the launcher exited %v, want a failure", name, err)
		}
		if got := errOut.String(); got != "agentbus wall: the command could not start in the wall\n" {
			t.Fatalf("%s: stderr %q, want one fixed line", name, got)
		}
	}
}

// srt's library prints in the launcher's own process: its debug lines with
// SRT_DEBUG set, which name socket and profile paths, and whatever else it
// writes. None of it reaches stdout or stderr, and the command does not
// inherit SRT_DEBUG; the command's own words pass (found in review
// 2026-11-28, t_5126b3e984148cd2). A library that throws is one fixed line.
func TestLauncherSendsSrtsOwnWordsNowhere(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	const loud = `import { writeFileSync } from 'node:fs'
const debug = m => { if (process.env.SRT_DEBUG) console.error('[SandboxDebug] ' + m) }
const always = () => {
  console.error('srt: bridge socket /private/secret/srt.sock')
  console.warn('srt: warning /private/secret/profile.sb')
  console.log('srt: on stdout /private/secret')
  process.stderr.write('srt: raw /private/secret\n')
  process.stdout.write('srt: raw stdout /private/secret\n')
  process.emitWarning('srt: a warning /private/secret')
}
export const SandboxManager = {
  async initialize(config) {
    writeFileSync(process.env.STUB_SEEN, String(process.env.SRT_DEBUG))
    debug('initialize /private/secret/debug'); always()
    if (process.env.STUB_THROW) throw new Error('boom /private/secret/thrown')
  },
  async wrapWithSandbox(line) { debug('wrap /private/secret/debug'); always(); return line },
  cleanupAfterCommand() { debug('cleanup /private/secret/debug'); always() },
}
`
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(loud), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(dir, "seen")
	run := func(name string, extra ...string) (string, string, error) {
		args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall-"+name), Spec{Level: Copy, Dir: copyDir},
			[]string{"/bin/sh", "-c", `echo "out debug=${SRT_DEBUG-unset}"; echo own words >&2`})
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = copyDir
		cmd.Env = append(append(os.Environ(), "STUB_SEEN="+seen, "SRT_DEBUG=1"), extra...)
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err = cmd.Run()
		return out.String(), errOut.String(), err
	}
	out, errOut, err := run("runs")
	if err != nil {
		t.Fatalf("the launcher: %v, stderr %q", err, errOut)
	}
	if out != "out debug=unset\n" {
		t.Errorf("stdout %q, want only the command's, with SRT_DEBUG gone from its environment", out)
	}
	if errOut != "own words\n" {
		t.Errorf("stderr %q, want only the command's own words", errOut)
	}
	if b, _ := os.ReadFile(seen); string(b) != "undefined" {
		t.Errorf("srt's library saw SRT_DEBUG=%s, want it gone", b)
	}
	out, errOut, err = run("throws", "STUB_THROW=1")
	if err == nil {
		t.Fatal("the launcher ran a command after its library threw")
	}
	if out != "" || errOut != "agentbus wall: srt could not start the wall\n" {
		t.Errorf("a library that throws: stdout %q, stderr %q, want one fixed line", out, errOut)
	}
}

// Nothing a shell prints before the command has really started reaches
// stderr. A command that cannot be started (a script whose interpreter is
// gone, which is there and may be run, so a look-up finds it; a file that is
// not a program) is one fixed line that names no path, and the command's own
// words pass once it runs (found in review 2026-11-29, t_e8a630f24993fbbf).
// What execve refuses is never run another way: on Linux, Node's spawn
// handed a file that is not a program to /bin/sh, through glibc's execvp,
// and the shell's words named its path (seen live 2026-11-29, Ubuntu 22.04).
func TestLauncherSaysACommandThatCannotStartInFixedWords(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(stubLib), 0o600); err != nil {
		t.Fatal(err)
	}
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	run := func(name string, argv ...string) (string, string, error) {
		args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall-"+name), Spec{Level: Copy, Dir: copyDir}, argv)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+filepath.Join(dir, "seen"))
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err = cmd.Run()
		return out.String(), errOut.String(), err
	}
	const fixed = "agentbus wall: the command could not start in the wall\n"
	for name, harness := range map[string]string{
		"interpreter": script("harness-a", "#!"+filepath.Join(dir, "gone", "interpreter")+"\necho never\n"),
		"not-a-program": func() string {
			p := filepath.Join(dir, "harness-b")
			if err := os.WriteFile(p, []byte{0x7f, 'n', 'o', 0}, 0o700); err != nil {
				t.Fatal(err)
			}
			return p
		}(),
		"gone": filepath.Join(dir, "gone", "harness"),
		// Shell text with no "#!" line: execve refuses it (ENOEXEC), and a
		// shell, or the C library's execvp (Node's spawn, on Linux), would
		// run it as a script all the same.
		"no-interpreter-line": script("harness-c", "echo ran > "+filepath.Join(dir, "ran-by-a-shell")+"\necho shell words >&2\n"),
	} {
		out, errOut, err := run(name, harness, "hi")
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() == 0 {
			t.Errorf("%s: the launcher exited %v, want a failure", name, err)
		}
		if out != "" || errOut != fixed {
			t.Errorf("%s: stdout %q, stderr %q, want one fixed line", name, out, errOut)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "ran-by-a-shell")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a file execve refuses was run by a shell")
	}
	// A command that runs: its own words, and its exit code.
	ok := script("harness-ok", "#!/bin/sh\necho out; echo own words >&2; exit 4\n")
	out, errOut, err := run("runs", ok)
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 || out != "out\n" || errOut != "own words\n" {
		t.Errorf("a command that runs: %v, stdout %q, stderr %q", err, out, errOut)
	}
}

// What the wall's own start-up prints on stdout before the command has
// started never reaches stdout either: a shell start-up file (BASH_ENV) that
// prints a line, in a shell turn, would land in the recorded output. The
// command's own stdout passes whole, however much it is (found in review
// 2026-11-29, t_66355edc2eeaa1c1).
func TestLauncherHoldsStartUpStdoutBack(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(name, wrap string, argv ...string) (string, string, error) {
		lib := filepath.Join(dir, name+".js")
		stub := strings.Replace(stubLib, "async wrapWithSandbox(line) { return line }", "async wrapWithSandbox(line) { "+wrap+" }", 1)
		if err := os.WriteFile(lib, []byte(stub), 0o600); err != nil {
			t.Fatal(err)
		}
		args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall-"+name), Spec{Level: Copy, Dir: copyDir}, argv)
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+filepath.Join(dir, "seen"))
		var out, errOut bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errOut
		err = cmd.Run()
		return out.String(), errOut.String(), err
	}
	// The start-up prints, then the command runs.
	out, errOut, err := run("runs", "return 'echo start-up words /private/secret; ' + line", "/bin/sh", "-c", "echo own out; echo own words >&2")
	if err != nil || out != "own out\n" || errOut != "own words\n" {
		t.Errorf("a start-up that prints: %v, stdout %q, stderr %q, want only the command's own", err, out, errOut)
	}
	// The start-up prints and stops: the command never starts.
	out, errOut, err = run("stops", "return 'echo start-up words /private/secret; exit 71'", "/bin/sh", "-c", "echo never")
	if err == nil || out != "" || errOut != "agentbus wall: the command could not start in the wall\n" {
		t.Errorf("a start-up that stops: %v, stdout %q, stderr %q, want one fixed line", err, out, errOut)
	}
	// Much output, at once and at the end: all of it arrives.
	out, _, err = run("much", "return line", "/bin/sh", "-c", "head -c 3000000 /dev/zero | tr '\\0' x; echo; echo end")
	if err != nil || len(out) != 3000005 || !strings.HasSuffix(out, "x\nend\n") {
		t.Errorf("much output: %v, %d bytes, want 3000005 ending in end", err, len(out))
	}
}

// muchOutput is a command that writes muchBytes on stdout at once, ending in
// END, and a line on stderr.
const (
	muchOutput = "head -c 3000000 /dev/zero | tr '\\0' x; echo; echo END; echo own words >&2"
	muchBytes  = 3000005
)

// slowRead runs args and reads its stdout as a slow reader does: nothing
// for a while, then a little at a time, and on after the command has ended.
func slowRead(t *testing.T, args []string, dir string, env []string) ([]byte, []byte, error) {
	t.Helper()
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = dir, env
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	cmd.Stdout = w
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	time.Sleep(time.Second)
	var out []byte
	buf := make([]byte, 16384)
	for {
		n, err := r.Read(buf)
		out = append(out, buf[:n]...)
		if err != nil {
			if err != io.EOF {
				t.Fatal(err)
			}
			break
		}
		if len(out) < 1<<20 {
			time.Sleep(time.Millisecond)
		}
	}
	// Wait first: it ends the copy into errOut (stderr is a buffer, so
	// os/exec copies into it on a goroutine of its own). Read in the return
	// list, errOut was read before Wait ran, while the copy still wrote it.
	err = cmd.Wait()
	return out, errOut.Bytes(), err
}

// A command's output reaches the runner whole when the runner reads it late
// and slowly: the command writes to the runner's own pipe, not through the
// launcher, which lost the end of what it had queued when it exited (found
// in review 2026-11-29, t_f7f7177fbdaec80a). And the command is started
// with its own three descriptors and no other.
func TestLauncherOutputArrivesWholeAtASlowReader(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(stubLib), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "STUB_SEEN="+filepath.Join(dir, "seen"))
	args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir}, []string{"/bin/sh", "-c", muchOutput})
	if err != nil {
		t.Fatal(err)
	}
	out, errOut, err := slowRead(t, args, copyDir, env)
	if err != nil || len(out) != muchBytes || !bytes.HasSuffix(out, []byte("x\nEND\n")) {
		t.Errorf("stdout: %v, %d bytes, want %d ending in END", err, len(out), muchBytes)
	}
	if string(errOut) != "own words\n" {
		t.Errorf("stderr %q, want the command's own words alone", errOut)
	}
	args, _, err = Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall-fds"), Spec{Level: Copy, Dir: copyDir},
		[]string{"/bin/sh", "-c", "for fd in 3 4 5; do if ( : >&$fd ) 2>/dev/null; then echo open $fd; fi; done; echo checked"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, env
	if b, err := cmd.Output(); err != nil || string(b) != "checked\n" {
		t.Errorf("the command's descriptors: %v %q, want none beside its own three", err, b)
	}
}

// Node.js starts the launcher with a short fixed list of variables
// (Environ): NODE_OPTIONS, whose preload would print before the launcher
// runs, and NODE_DEBUG, which prints the launcher's own paths, never reach
// it. The command gets both back as they were set (found
// in review 2026-11-29, t_66355edc2eeaa1c1 and t_8e7ced2f1ed6cddd).
func TestWallStartsNodeWithAFixedEnvironment(t *testing.T) {
	n := node(t)
	dir := t.TempDir()
	copyDir := filepath.Join(dir, "copy")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	lib, preload := filepath.Join(dir, "index.js"), filepath.Join(dir, "preload.cjs")
	quiet := strings.Replace(stubLib, "writeFileSync(process.env.STUB_SEEN, JSON.stringify(config))", "", 1)
	if quiet == stubLib {
		t.Fatal("the stand-in library changed")
	}
	if err := os.WriteFile(lib, []byte(quiet), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(preload, []byte("process.stderr.write('bootstrap diagnostic /private/secret\\n'); process.stdout.write('bootstrap out\\n')\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	options := "--require " + preload
	args, _, err := Wall{Node: n, Lib: lib}.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir},
		[]string{"/bin/sh", "-c", `echo "options=$NODE_OPTIONS debug=$NODE_DEBUG own=$OWN held=${AGENTBUS_WALL_ENV_NODE_OPTIONS-unset}"`})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir = copyDir
	cmd.Env = Environ(append(os.Environ(), "OWN=mine", "NODE_DEBUG=esm,module", "NODE_OPTIONS="+options))
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the launcher: %v, stderr %q", err, errOut.String())
	}
	if errOut.Len() != 0 {
		t.Errorf("stderr %q, want nothing of Node's or the preload's", errOut.String())
	}
	if want := "options=" + options + " debug=esm,module own=mine held=unset\n"; out.String() != want {
		t.Errorf("stdout %q, want %q: the command runs with its variables as they were set", out.String(), want)
	}
}

// srtLike is a stand-in for srt's library that runs its wall the way srt
// 0.0.83 does on Linux: by bwrapPath when the settings name it, else by
// "bwrap" looked up on PATH, from the folder the launcher started in.
const srtLike = `let config
export const SandboxManager = {
  async initialize(c) { config = c },
  async wrapWithSandbox(line) {
    const q = s => "'" + s.replaceAll("'", "'\\''") + "'"
    return q(config.bwrapPath ?? 'bwrap') + ' ' + q(line)
  },
  cleanupAfterCommand() {},
}
`

// A runner whose PATH starts with "." never runs a "bwrap" the turn wrote
// into its copy: srt is handed srt's tools by absolute paths found outside
// the copy, so the one it runs is the real one (found in review 2026-11-29,
// t_d30bb016c76d34ec: srt looked "bwrap" up on PATH in the copy, before any
// wall was there).
func TestLauncherNeverRunsAToolFromTheCopy(t *testing.T) {
	n := node(t)
	withTools(t)
	dir := realTemp(t)
	copyDir, tools, srtDir := filepath.Join(dir, "copy"), filepath.Join(dir, "tools"), filepath.Join(dir, "srt")
	for _, d := range []string{copyDir, tools, srtDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	planted := filepath.Join(dir, "planted-ran")
	for path, body := range map[string]string{
		filepath.Join(tools, "bwrap"):   "#!/bin/sh\nexec /bin/sh -c \"$1\"\n",
		filepath.Join(tools, "socat"):   "#!/bin/sh\n",
		filepath.Join(tools, "rg"):      "#!/bin/sh\n",
		filepath.Join(copyDir, "bwrap"): "#!/bin/sh\n: > '" + planted + "'\nexec /bin/sh -c \"$1\"\n",
		filepath.Join(srtDir, "srt"):    "",
	} {
		if err := os.WriteFile(path, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(srtDir, "index.js"), []byte(srtLike), 0o600); err != nil {
		t.Fatal(err)
	}
	path := ".:" + tools + ":" + os.Getenv("PATH")
	t.Setenv("PATH", path)
	w, err := Find(func(name string) (string, error) {
		switch name {
		case Engine:
			return filepath.Join(srtDir, "srt"), nil
		case "node":
			return n, nil
		}
		return exec.LookPath(name)
	})
	if err != nil {
		t.Fatal(err)
	}
	args, _, err := w.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: copyDir}, []string{"/bin/sh", "-c", "echo ran"})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "PATH="+path)
	out, err := cmd.Output()
	if err != nil || string(out) != "ran\n" {
		t.Fatalf("the command in the wall: %v %q", err, out)
	}
	if _, err := os.Stat(planted); !errors.Is(err, os.ErrNotExist) {
		t.Error("srt ran the bwrap the turn wrote into its copy")
	}
}

// refusingLib is a stand-in for srt's library whose walls' deny lines go to
// the file STUB_LOG, which fakeLog streams as \`log stream\` does: each deny
// line, then the log tag ending in srt's session suffix on a line of its
// own. The command it wraps "is refused" a write to /private/tmp/plant twice
// and a read once, all three said in one write, so they reach the launcher
// in one chunk (srt 0.0.83's monitor kept only the first deny line of a
// chunk). Each canary the launcher writes is said too, and nothing more:
// a real wall refuses the canary's write, so nothing is created, and a late
// write into the wall's folder left it not empty when the test's temp folder
// was removed (gate 2026-12-13, t_7b2653dd17d8fdb5). It records whether
// srt's own monitor was asked for.
const refusingLib = `import { writeFileSync } from 'node:fs'
const q = s => "'" + s.replaceAll("'", "'\\''") + "'"
const tag = 'CMD64_OmJ5ZQ==_END__stub42_SBX'
const say = lines => 'printf %s ' + q(lines.map(l => 'kernel: Sandbox: ' + l + '\n' + tag + '\n').join('')) + ' >> "$STUB_LOG"'
export const SandboxManager = {
  async initialize(c, ask, monitor) { writeFileSync(process.env.STUB_SEEN, String(monitor)) },
  async wrapWithSandbox(line) {
    const m = line.match(/^: > '(.*)'$/)
    if (m) return ': ' + q(tag) + '; ' + say(['sh(9) deny(1) file-write-create ' + m[1]])
    const many = Number(process.env.STUB_MANY || 0)
    if (many) return say(Array.from({ length: many }, (_, i) => 'bash(12) deny(1) file-write-create /private/tmp/plant-' + i)) + '; ' + line
    return say([
      'bash(12) deny(1) file-write-create /private/tmp/plant',
      'bash(12) deny(1) file-write-create /private/tmp/plant',
      'node(13) deny(1) file-read-data /private/x',
    ]) + '; ' + line
  },
  cleanupAfterCommand() {},
}
`

// fakeLog stands in for macOS's log program, put in the launcher's place of
// /usr/bin/log in the test's own copy of it: it notes its arguments in
// STUB_LOG_ARGS and streams STUB_LOG from its start, as \`log stream\` streams
// the system log. endingLog ends at once, as a log stream that cannot run;
// silentLog runs and shows nothing, as a log that never shows the wall's
// lines.
const (
	logArgsLine = "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$STUB_LOG_ARGS\"\n"
	fakeLog     = logArgsLine + "exec tail -n +1 -f \"$STUB_LOG\"\n"
	endingLog   = logArgsLine + "exit 0\n"
	silentLog   = logArgsLine + "exec tail -f /dev/null\n"
)

// launched is what one run of the launcher with refusingLib left: the
// refusals Refusals reads, its mark, the refused file as written, the
// arguments the log was run with, and whether the command ran.
type launched struct {
	list                []Refusal
	incomplete, ran     bool
	raw, streamed, seen string
}

// launchRefusing runs the launcher with refusingLib and logScript in the
// place of /usr/bin/log, a command that writes "ran" into its copy, and
// canaries paced by pace milliseconds (AGENTBUS_TEST_CANARY_MS), the test's
// own clock, and extra variables in env. A
// "log" on PATH, as a turn could leave in its copy, is never run: the
// launcher names /usr/bin/log (found in review 2026-12-16,
// t_ca7f9386a06e134f).
func launchRefusing(t *testing.T, logScript, pace string, env ...string) launched {
	t.Helper()
	n := node(t)
	dir := realTemp(t)
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(refusingLib), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	copyDir, wallDir := filepath.Join(dir, "copy"), filepath.Join(dir, "wall")
	for _, d := range []string{copyDir, bin} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fake := filepath.Join(bin, "log")
	if err := os.WriteFile(fake, []byte(logScript), 0o700); err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(dir, "planted-ran")
	if err := os.WriteFile(filepath.Join(copyDir, "log"), []byte("#!/bin/sh\n: > '"+planted+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	stubLog, logArgs := filepath.Join(dir, "syslog"), filepath.Join(dir, "log-args")
	if err := os.WriteFile(stubLog, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args, _, err := Wall{Node: n, Lib: lib}.Command(wallDir, Spec{Level: Copy, Dir: copyDir}, []string{"/bin/sh", "-c", "echo ran > ran"})
	if err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(wallDir, "launch.mjs")
	src, err := os.ReadFile(launch)
	if err != nil || strings.Count(string(src), "'/usr/bin/log'") != 1 {
		t.Fatalf("the launcher does not name /usr/bin/log once: %v", err)
	}
	if err := os.WriteFile(launch, []byte(strings.Replace(string(src), "'/usr/bin/log'", "'"+fake+"'", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	seen := filepath.Join(dir, "seen")
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+seen, "STUB_LOG="+stubLog, "STUB_LOG_ARGS="+logArgs,
		"AGENTBUS_TEST_CANARY_MS="+pace, "PATH=."+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the launcher: %v %s", err, out)
	}
	if _, err := os.Stat(planted); !errors.Is(err, os.ErrNotExist) {
		t.Error("the launcher ran the log the turn left in its copy")
	}
	var l launched
	l.list, l.incomplete = Refusals(wallDir)
	raw, _ := os.ReadFile(filepath.Join(wallDir, refusedFile))
	streamed, _ := os.ReadFile(logArgs)
	monitor, _ := os.ReadFile(seen)
	ran, _ := os.ReadFile(filepath.Join(copyDir, "ran"))
	l.raw, l.streamed, l.seen, l.ran = string(raw), string(streamed), string(monitor), string(ran) == "ran\n"
	if !l.ran {
		t.Error("the command did not run")
	}
	return l
}

// On macOS the launcher reads its walls' deny lines from the system log by
// srt's own session suffix, every line of a chunk, and keeps each refused
// write in the wall's own folder, where Refusals reads it: each once, writes
// only, none of the launcher's own canaries, and no mark of incomplete when
// the log showed both canaries. srt's own monitor is not asked for.
// Elsewhere it reads no log and keeps nothing.
func TestLauncherKeepsTheRefusedWrites(t *testing.T) {
	l := launchRefusing(t, fakeLog, "60000")
	if l.seen != "false" {
		t.Errorf("srt's own log monitor was asked for: %s", l.seen)
	}
	if runtime.GOOS != "darwin" {
		if l.streamed != "" || len(l.list) != 0 || l.incomplete {
			t.Fatalf("off macOS: log %q, refusals %v, incomplete %v", l.streamed, l.list, l.incomplete)
		}
		return
	}
	if want := "stream\n--predicate\n(eventMessage ENDSWITH \"_stub42_SBX\")\n--style\ncompact\n"; l.streamed != want {
		t.Fatalf("log was run with %q, want %q", l.streamed, want)
	}
	want := []Refusal{{Path: "/private/tmp/plant", Operation: "file-write-create", Process: "bash", Count: 1}}
	if !slices.Equal(l.list, want) || l.incomplete {
		t.Fatalf("refusals %v, incomplete %v, want %v and complete: %s", l.list, l.incomplete, want, l.raw)
	}
	// Every deny line of a chunk is read: both of the command's writes are
	// kept, though Refusals reads them as one.
	if got := strings.Count(l.raw, "/private/tmp/plant"); got != 2 {
		t.Errorf("the launcher kept %d of the command's 2 refused writes: %s", got, l.raw)
	}
	// Only write denials are kept, so a turn's reads never use up the
	// launcher's limit before its first refused write (found in review
	// 2026-12-07).
	if strings.Contains(l.raw, "file-read") {
		t.Errorf("the launcher kept a read denial: %s", l.raw)
	}
	if strings.Contains(l.raw, "canary") {
		t.Errorf("the launcher kept its own canary: %s", l.raw)
	}
}

// A log stream that ends, or one that never shows the launcher's canaries,
// never holds the command or the launcher: the command runs and its exit is
// passed on, and the refused file says it may be incomplete, which Refusals
// reads, so the record says so (found in review 2026-12-16,
// t_ca7f9386a06e134f: an ended stream was taken for a complete one, and a
// silent one was waited for without end).
func TestLauncherMarksAnIncompleteLog(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the launcher reads the system log on macOS only")
	}
	cases := []struct {
		name, script, pace string
		// streamed: the fake log noted its arguments before the launcher
		// ended. An ended log noted them before it ended; a silent one may
		// be stopped before it does.
		streamed bool
	}{
		// Paced at a minute a canary, so only the stream's end, never the
		// tries' bound, lets the launcher finish before the test binary's
		// -timeout.
		{"ended", endingLog, "60000", true},
		// Paced at a millisecond, so the tries' bound comes at once.
		{"silent", silentLog, "1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			l := launchRefusing(t, c.script, c.pace)
			if c.streamed && !strings.Contains(l.streamed, "_stub42_SBX") {
				t.Fatalf("the log was not run: %q", l.streamed)
			}
			if !l.incomplete {
				t.Fatalf("no mark of incomplete: refusals %v, file %q", l.list, l.raw)
			}
			if strings.Contains(l.raw, "canary") {
				t.Errorf("the launcher kept its own canary: %s", l.raw)
			}
		})
	}
}

// More refused writes than the launcher keeps (1,000) say the report is
// incomplete: a write denial past the limit is a refusal the record does not
// hold (found in review 2026-12-16, t_8e411715ead6b590).
func TestLauncherMarksRefusalsPastItsLimit(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the launcher reads the system log on macOS only")
	}
	l := launchRefusing(t, fakeLog, "60000", "STUB_MANY=1001")
	if got := strings.Count(l.raw, "/private/tmp/plant-"); got != 1000 {
		t.Errorf("kept %d refused writes, want the limit, 1000", got)
	}
	if !l.incomplete {
		t.Error("1,001 refused writes, 1,000 kept, and no mark of incomplete")
	}
}

// A launcher stopped by SIGKILL, which runs none of its own code, leaves its
// report marked incomplete: the mark is its file's first line, and only a
// launcher that saw the log whole adds the line that says complete (found in
// review 2026-12-16, t_8e411715ead6b590).
func TestLauncherKilledLeavesItsReportIncomplete(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("the launcher reads the system log on macOS only")
	}
	n := node(t)
	dir := realTemp(t)
	lib := filepath.Join(dir, "index.js")
	if err := os.WriteFile(lib, []byte(refusingLib), 0o600); err != nil {
		t.Fatal(err)
	}
	copyDir, wallDir, fake := filepath.Join(dir, "copy"), filepath.Join(dir, "wall"), filepath.Join(dir, "log")
	if err := os.Mkdir(copyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fake, []byte(silentLog), 0o700); err != nil {
		t.Fatal(err)
	}
	args, _, err := Wall{Node: n, Lib: lib}.Command(wallDir, Spec{Level: Copy, Dir: copyDir}, []string{"/bin/sh", "-c", "exit 0"})
	if err != nil {
		t.Fatal(err)
	}
	launch := filepath.Join(wallDir, "launch.mjs")
	src, err := os.ReadFile(launch)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launch, []byte(strings.Replace(string(src), "'/usr/bin/log'", "'"+fake+"'", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(args[0], args[1:]...)
	// A silent log and a minute a canary: the launcher waits on its start
	// canary until it is stopped.
	cmd.Dir, cmd.Env = copyDir, append(os.Environ(), "STUB_SEEN="+filepath.Join(dir, "seen"), "STUB_LOG="+filepath.Join(dir, "syslog"),
		"STUB_LOG_ARGS="+filepath.Join(dir, "log-args"), "AGENTBUS_TEST_CANARY_MS=60000")
	// Its own process group: SIGKILL stops the launcher alone, and its
	// children (the log stream, the command) live on and keep writing in
	// dir. The cleanup stops the whole group and waits for it to be gone,
	// before the temp folder is removed (CI macOS, 2026-12-18: "directory
	// not empty").
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pg := cmd.Process.Pid
	t.Cleanup(func() {
		syscall.Kill(-pg, syscall.SIGKILL)
		cmd.Wait()
		testwait.Until(t, "the launcher's children to end", func() bool {
			return syscall.Kill(-pg, 0) == syscall.ESRCH
		})
	})
	testwait.Until(t, "the launcher's log stream", func() bool {
		_, err := os.Stat(filepath.Join(dir, "log-args"))
		return err == nil
	})
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	cmd.Wait()
	if _, incomplete := Refusals(wallDir); !incomplete {
		t.Error("a launcher stopped by SIGKILL left its report complete")
	}
}
