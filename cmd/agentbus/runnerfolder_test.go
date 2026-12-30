package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/wall"
)

// The runner's folder is AGENTBUS_RUNNER_HOME, else XDG_DATA_HOME's
// agentbus-runner, else ~/.local/share/agentbus-runner. AGENTBUS_HOME,
// control's folder, never changes it.
func TestRunnerFolder(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"AGENTBUS_RUNNER_HOME": "/r", "AGENTBUS_HOME": "/a", "XDG_DATA_HOME": "/x", "HOME": "/h"}, "/r"},
		{map[string]string{"AGENTBUS_HOME": "/a", "XDG_DATA_HOME": "/x", "HOME": "/h"}, "/x/agentbus-runner"},
		{map[string]string{"AGENTBUS_HOME": "/a", "HOME": "/h"}, "/h/.local/share/agentbus-runner"},
	} {
		if got, err := runnerFolder(env(c.env)); err != nil || got != c.want {
			t.Errorf("%v: %q %v, want %q", c.env, got, err, c.want)
		}
	}
	for _, h := range []string{"~/agentbus-runner", "runner", "./r"} {
		got, err := runnerFolder(env(map[string]string{"AGENTBUS_RUNNER_HOME": h, "HOME": "/h"}))
		if got != "" || err == nil || !strings.HasPrefix(err.Error(), "AGENTBUS_RUNNER_HOME must be an absolute path, and "+strconv.Quote(h)) {
			t.Errorf("AGENTBUS_RUNNER_HOME=%s: %q %v, want a refusal", h, got, err)
		}
	}
}

// The tree: state/ and work/, copies and the two kinds of homes in work/,
// each a folder of its own.
func TestMakeWork(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	homes, err := makeWork(workOf(root))
	if err != nil {
		t.Fatal(err)
	}
	if homes != filepath.Join(root, "work", "homes", "sessions") {
		t.Fatalf("session homes at %s", homes)
	}
	for _, d := range []string{"work/copies", "work/caches", "work/homes/sessions", "work/homes/agents"} {
		if fi, err := os.Stat(filepath.Join(root, d)); err != nil || !fi.IsDir() {
			t.Errorf("%s: %v", d, err)
		}
	}
	if stateOf(root) != filepath.Join(root, "state") {
		t.Fatalf("state at %s", stateOf(root))
	}
	// A file where a folder goes stops it: no turn's home is ever a file.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "work", "homes"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "work", "homes", "sessions"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := makeWork(workOf(other)); err == nil {
		t.Fatal("a file at homes/sessions was taken for the folder")
	}
}

// A wall refused for a folder in one the wall hides says what to do, in
// fixed words; any other refusal keeps its own.
func TestWallErrorNamesAFolderInAHiddenOne(t *testing.T) {
	t.Parallel()
	if got := wallError(fmt.Errorf("built: %w", wall.ErrInData)).Error(); !strings.Contains(got, "set AGENTBUS_RUNNER_HOME to a folder outside AGENTBUS_HOME") {
		t.Errorf("a folder in a hidden one: %q", got)
	}
	if got := wallError(wall.ErrFiles).Error(); got != "its settings could not be written" {
		t.Errorf("a failed write: %q", got)
	}
}

// Every other cause says what happened, never that the settings could not be
// written, which it said of a wall the check refused (#506). An error with no
// words of its own says only that the wall was not built: its text can name
// a path.
func TestWallErrorSaysWhatHappened(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		err  error
		want string
	}{
		{wall.ErrUnprotected, "the check of its settings refused them: it could not show"},
		{wall.ErrPattern, "the check of its settings refused them: a path in them"},
		{wall.ErrOverOwn, "holds AgentBus's own folders"},
		{wall.ErrWay, "a folder on the way"},
		{errors.New("open /Users/someone/x: denied"), "it could not be built"},
	} {
		got := wallError(fmt.Errorf("built in /Users/someone: %w", c.err)).Error()
		if !strings.Contains(got, c.want) || strings.Contains(got, "could not be written") || strings.Contains(got, "/Users") {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

// up over a data folder 0.7.0's built-in runner used, while the runner's
// own folder has no machine id yet, refuses to start and prints the lines
// that move 0.7.0's machine id and sign-in there. Run as printed, by a
// shell, they move both, and up no longer refuses; nor over a data folder
// that never held them. 0.7.0's built-in runner kept folders.json and
// runner.json at the top of up's data folder (0.7.0's
// cmd/agentbus/builtin.go: "It shares up's data folder").
func TestUpRefusesOverA070RunnersMachineID(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "my data")
	root := filepath.Join(t.TempDir(), "agentbus runner")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	writeRunnerFiles(t, home, conOld, time.Now())
	env := func(k string) string {
		switch k {
		case "AGENTBUS_HOME":
			return home
		case runnerHomeEnv:
			return root
		}
		return ""
	}
	var b bytes.Buffer
	if code := run([]string{"up"}, env, &b, &b); code != 1 {
		t.Fatalf("up: exit %d, %s", code, b.String())
	}
	if !strings.Contains(b.String(), "from AgentBus 0.7.0") {
		t.Fatalf("up's refusal: %s", b.String())
	}
	if _, err := os.Stat(root); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refused up made the runner's folder: %v", err)
	}
	// Each printed line, run by a shell, moves the files.
	refuse, _ := v070Left(home, root)
	var lines []string
	for _, l := range strings.Split(refuse, "\n") {
		if strings.HasPrefix(l, "  ") {
			lines = append(lines, strings.TrimSpace(l))
		}
	}
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "mv -n ") {
		t.Fatalf("the lines to run: %q", lines)
	}
	if out, err := exec.Command("/bin/sh", "-c", strings.Join(lines, " && ")).CombinedOutput(); err != nil {
		t.Fatalf("the printed lines: %v %s", err, out)
	}
	for _, f := range []string{"folders.json", runnerState} {
		if _, err := os.Stat(filepath.Join(stateOf(root), f)); err != nil {
			t.Errorf("%s not moved: %v", f, err)
		}
	}
	if refuse, note := v070Left(home, root); refuse != "" || note != "" {
		t.Fatalf("after the move: %q %q", refuse, note)
	}
	if refuse, note := v070Left(t.TempDir(), filepath.Join(t.TempDir(), "r")); refuse != "" || note != "" {
		t.Fatalf("a data folder with no 0.7.0 runner: %q %q", refuse, note)
	}
}

// Both sets of runner files present, 0.7.0's in up's data folder and the
// new layout's in the runner's state folder, as on a machine that already
// ran a build after 0.7.0 (his Mac on 2026-12-20). up never prints a line
// that moves a file then, and never changes either set. It starts, saying
// 0.7.0's are left behind, only when both name one machine and one sign-in:
// the same machine id (or none left in up's folder), and the same sign-in by
// its runner id (or none left in up's folder). A file's date decides
// nothing. Else it refuses and names both, for the person to choose.
func TestUpWithBothSetsOfRunnerFiles(t *testing.T) {
	t.Parallel()
	const runA, runB = "run_aaaaaaaaaaaaaaaa", "run_bbbbbbbbbbbbbbbb"
	then := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	later := then.Add(27 * 24 * time.Hour)
	type set struct {
		machine string // "": no folders.json; "?": one that cannot be read
		signIn  string // "": no runner.json; "?": one that cannot be read
		signed  time.Time
	}
	for _, c := range []struct {
		name    string
		old, nu set
		starts  bool
	}{
		{"same machine, same sign-in", set{conOld, runA, then}, set{conOld, runA, later}, true},
		{"same machine, same sign-in, the runner's folder's older", set{conOld, runA, later}, set{conOld, runA, then}, true},
		{"same machine, no sign-in left in up's folder", set{conOld, "", then}, set{conOld, runA, then}, true},
		{"only a sign-in left in up's folder, the same", set{"", runA, then}, set{conOld, runA, then}, true},
		{"same machine, another sign-in, the runner's folder's newer", set{conOld, runA, then}, set{conOld, runB, later}, false},
		{"same machine, another sign-in, the runner's folder's older", set{conOld, runA, later}, set{conOld, runB, then}, false},
		{"another machine, same sign-in", set{conOld, runA, then}, set{conNew, runA, then}, false},
		{"same machine, no sign-in in the runner's folder", set{conOld, runA, then}, set{conOld, "", then}, false},
		{"same machine, a sign-in in the runner's folder that cannot be read", set{conOld, runA, then}, set{conOld, "?", then}, false},
		{"a machine id in up's folder that cannot be read", set{"?", runA, then}, set{conOld, runA, then}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			home, root := t.TempDir(), filepath.Join(t.TempDir(), "r")
			if err := os.MkdirAll(stateOf(root), 0o700); err != nil {
				t.Fatal(err)
			}
			for dir, st := range map[string]set{home: c.old, stateOf(root): c.nu} {
				writeRunnerFilesAs(t, dir, st.machine, st.signIn, st.signed)
				if st.machine == "" {
					os.Remove(filepath.Join(dir, "folders.json"))
				}
				if st.signIn == "" {
					os.Remove(filepath.Join(dir, runnerState))
				}
			}
			before := snapshotFiles(t, home, stateOf(root))
			refuse, note := v070Left(home, root)
			if got := snapshotFiles(t, home, stateOf(root)); got != before {
				t.Fatalf("the files changed:\n%s\nwant\n%s", got, before)
			}
			if strings.Contains(refuse+note, "mv ") {
				t.Fatalf("a line that moves a file: %s%s", refuse, note)
			}
			if strings.Contains(refuse+note, "not a token") {
				t.Fatalf("a sign-in's token in the words: %s%s", refuse, note)
			}
			if c.starts {
				if refuse != "" || !strings.Contains(note, "you may remove them by hand") {
					t.Fatalf("refuse %q, note %q; want a start that names the leftovers", refuse, note)
				}
				return
			}
			if note != "" || !strings.Contains(refuse, "not one machine and one sign-in") ||
				!strings.Contains(refuse, "prints no line that would") || !strings.Contains(refuse, "Choose one set") {
				t.Fatalf("refuse %q, note %q; want a refusal naming both sets", refuse, note)
			}
		})
	}
}

const (
	conOld = "con_0123456789abcdef"
	conNew = "con_fedcba9876543210"
)

// writeRunnerFiles writes, in dir, a folders.json naming machine and a
// runner.json written at signed, as a runner leaves them.
func writeRunnerFiles(t *testing.T, dir, machine string, signed time.Time) {
	t.Helper()
	writeRunnerFilesAs(t, dir, machine, "run_0123456789abcdef", signed)
}

// writeRunnerFilesAs is writeRunnerFiles with the sign-in's runner id.
// A machine or runnerID of "?" writes a file that cannot be read as one.
func writeRunnerFilesAs(t *testing.T, dir, machine, runnerID string, signed time.Time) {
	t.Helper()
	ids, sign := `{"machine":"`+machine+`","folders":{}}`, `{"runner":"`+runnerID+`","token":"not a token"}`
	if machine == "?" {
		ids = "not json"
	}
	if runnerID == "?" {
		sign = "not json"
	}
	if err := os.WriteFile(filepath.Join(dir, "folders.json"), []byte(ids), 0o600); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, runnerState)
	if err := os.WriteFile(p, []byte(sign), 0o600); err != nil {
		t.Fatal(err)
	}
	if !signed.IsZero() {
		if err := os.Chtimes(p, signed, signed); err != nil {
			t.Fatal(err)
		}
	}
}

// snapshotFiles is every file in dirs, its name, content and time.
func snapshotFiles(t *testing.T, dirs ...string) string {
	t.Helper()
	out := ""
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			b, _ := os.ReadFile(p)
			fi, _ := os.Lstat(p)
			out += fmt.Sprintf("%s %q %s\n", p, b, fi.ModTime())
		}
	}
	return out
}

// Review t_d3a1b29c5ab37f18 P2: an older, replaced sign-in copied into the
// runner's folder today, with a fresh date, beside the same machine id. The
// valid sign-in is 0.7.0's, in up's data folder. up must not start and call
// that one a leftover: it refuses, with no line that moves a file.
func TestUpRefusesAReplacedSignInCopiedIn(t *testing.T) {
	t.Parallel()
	home, root := t.TempDir(), filepath.Join(t.TempDir(), "r")
	then := time.Date(2026, 11, 23, 9, 0, 0, 0, time.UTC)
	writeRunnerFilesAs(t, home, conOld, "run_aaaaaaaaaaaaaaaa", then)
	if err := os.MkdirAll(stateOf(root), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRunnerFilesAs(t, stateOf(root), conOld, "run_bbbbbbbbbbbbbbbb", then.Add(27*24*time.Hour))
	before := snapshotFiles(t, home, stateOf(root))
	refuse, note := v070Left(home, root)
	if got := snapshotFiles(t, home, stateOf(root)); got != before {
		t.Fatalf("the files changed:\n%s\nwant\n%s", got, before)
	}
	if note != "" || refuse == "" || strings.Contains(refuse, "mv ") {
		t.Fatalf("refuse %q, note %q; want a refusal with no line that moves a file", refuse, note)
	}
}
