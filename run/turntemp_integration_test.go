//go:build integration

package run

import (
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/testwait"
)

// bindArg starts the test binary as a program that binds a Unix socket in
// its TMPDIR, as tmux, ssh-agent or a language server does, and says ok or
// why not.
const bindArg = "-agentbus-bind-socket"

// socketName is a socket name of the most bytes the promise leaves a turn
// (TurnTempMax): 103 less 40, 63 bytes, longer than tools use
// (tmux-501/default is 16 bytes, an ssh-agent's agent.<pid> about 27).
var socketName = strings.Repeat("s", 103-TurnTempMax)

// holdArg starts the test binary as a process that runs until its stdin
// closes: a turn's process a crashed runner left.
const holdArg = "-agentbus-hold"

func init() {
	if len(os.Args) > 1 && os.Args[1] == holdArg {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == bindArg {
		p := filepath.Join(os.Getenv("TMPDIR"), socketName)
		ln, err := net.Listen("unix", p)
		if err != nil {
			os.Stdout.WriteString("refused " + p + ": " + err.Error() + "\n")
			os.Exit(1)
		}
		ln.Close()
		os.Stdout.WriteString("ok " + p + "\n")
		os.Exit(0)
	}
}

// A walled turn's TMPDIR keeps the promise (TurnTempMax): at most 40
// bytes as the kernel names it, so a socket name of 63 bytes binds in it
// under macOS's limit. Before 2026-12-21 it was
// work/copies/.temps/ws_<16>/<16>, about 96 bytes, and every bind there
// failed. The test's root is its own, as long as the machine's
// (shortTestRoot).
//
// On a runner inside a turn (this test run by an agent) the root is in that
// turn's TMPDIR, so the turn's TMPDIR is that one plus NestedTempExtra
// (TurnTempRoot), and the promise holds only as far as the outer TMPDIR
// leaves room: the test checks the length, and binds only where the room
// is there, saying why where not.
func TestWalledTurnBindsASocketInItsTemp(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", realDir(t))
	folder := realDir(t)
	e, st := wallEngineEnv(t, `"`+self+`" `+bindArg+` > bound 2>&1; echo "$TMPDIR" > tmpdir`,
		func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) }, nil,
		func(c *Config) { c.TurnTempRoot = shortTestRoot(t) })
	turn, err := e.Start(Request{Harness: "claude", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	b, _ := os.ReadFile(filepath.Join(folder, "tmpdir"))
	tmp := realOf(strings.TrimSpace(string(b))) + "/"
	if tmp != realOf(turn.temp)+"/" {
		t.Fatalf("the turn's TMPDIR %s is not its own temp folder %s", tmp, turn.temp)
	}
	if outer := os.Getenv("TMPDIR"); os.Getenv("AGENTBUS_TURN") != "" && filepath.IsAbs(outer) {
		want := len(realOf(outer)+"/") + NestedTempExtra
		if len(tmp) != want {
			t.Errorf("inside a turn, the TMPDIR %s is %d bytes, want the outer TMPDIR's plus %d: %d", tmp, len(tmp), NestedTempExtra, want)
		}
		if room := 103 - len(tmp); room < len(socketName) {
			t.Skipf("inside a turn whose TMPDIR %s is %d bytes: its runner's turns have %d bytes left for a socket name, under the %d the promise gives", outer, len(outer), room, len(socketName))
		}
	} else if len(tmp) > TurnTempMax {
		t.Errorf("the TMPDIR %s is %d bytes, want at most %d", tmp, len(tmp), TurnTempMax)
	}
	bound, _ := os.ReadFile(filepath.Join(folder, "bound"))
	if !strings.HasPrefix(string(bound), "ok ") {
		t.Fatalf("the turn could not bind a socket of %d bytes in its TMPDIR of %d: %s\n%s", len(socketName), len(tmp), bound, turnRecord(t, st, turn.ID))
	}
}

// The runner's root and its own folder are short on a runner outside any
// turn: /tmp/ab-<uid>/<8 hex>, and a turn's folder 9 bytes more.
func TestTurnTempRootIsShort(t *testing.T) {
	none := func(string) string { return "" }
	root := TurnTempRoot(none)
	if want := "/tmp/ab-"; !strings.HasPrefix(root, want) || strings.Count(root, "/") != 2 {
		t.Fatalf("the root is %q, want /tmp/ab-<uid>", root)
	}
	// By the root's real path, as the runner names it (rootPathOf):
	// /private/tmp/ab-<uid> on macOS, which TurnTempMax counts.
	dir := TurnTempsFor(root, "/Users/someone/.local/share/agentbus-runner")
	if len(filepath.Base(dir)) != 8 || filepath.Dir(dir) != rootPathOf(root) {
		t.Fatalf("the runner's folder is %q, want %s/<8 hex>", dir, rootPathOf(root))
	}
	if dir != TurnTempsFor(root, "/Users/someone/.local/share/agentbus-runner/") || dir == TurnTempsFor(root, "/Users/someone/.local/share/agentbus") {
		t.Error("the runner's folder is not one per data folder")
	}
	// The same folder before the data folder is made and after, as a test
	// works it out and as the runner does (found 2026-12-21: a link above a
	// missing folder was not resolved).
	data := filepath.Join(t.TempDir(), "state")
	before := TurnTempsFor(root, data)
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if real, _ := filepath.EvalSymlinks(data); TurnTempsFor(root, data) != before || TurnTempsFor(root, real) != before {
		t.Error("the runner's folder differs before and after its data folder is made")
	}
	// Inside a turn: in that turn's TMPDIR.
	in := func(k string) string {
		return map[string]string{"AGENTBUS_TURN": "t_0123456789abcdef", "TMPDIR": "/tmp/ab-501/01234567/89abcdef/"}[k]
	}
	if got := TurnTempRoot(in); got != "/tmp/ab-501/01234567/89abcdef/ab" {
		t.Errorf("a runner inside a turn has root %q, want one in its TMPDIR", got)
	}
}

// Two walled turns at once each get a folder of their own, 0700, and each is
// gone once its turn ends.
func TestEachWalledTurnHasItsOwnTemp(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	release := filepath.Join(realDir(t), "release")
	e, st := wallEngine(t, `echo "$TMPDIR" > "tmpdir-$$"; : > "$TMPDIR/mine"; while [ ! -f "`+release+`" ]; do sleep 0.05; done`,
		func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) })
	a, err := e.Start(Request{Harness: "claude", Folder: realDir(t), Boxed: true, Prompt: "one"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	b, err := e.Start(Request{Harness: "claude", Folder: realDir(t), Boxed: true, Prompt: "two"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if a.temp == "" || a.temp == b.temp {
		t.Fatalf("two turns at once have temp folders %q and %q, want two of their own", a.temp, b.temp)
	}
	for _, turn := range []*Turn{a, b} {
		if fi, err := os.Lstat(turn.temp); err != nil || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
			t.Errorf("the turn's temp folder %s while it runs: %v %v, want a folder of 0700", turn.temp, fi, err)
		}
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-a.Done()
	<-b.Done()
	for _, turn := range []*Turn{a, b} {
		if _, err := os.Lstat(turn.temp); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("the turn's temp folder %s is left after it ended: %v\n%s", turn.temp, err, turnRecord(t, st, turn.ID))
		}
	}
	if left, _ := os.ReadDir(e.TurnTemps()); len(left) != 1 || left[0].Name() != ownerFile {
		t.Errorf("the runner's folder holds %v after its turns ended, want its owner file only", left)
	}
}

// A runner's start removes what a crash left in its own folder, and nothing
// in another runner's beside it. A runner's folder or root open to others
// is refused: no walled turn starts, and the runner's other turns do.
func TestTurnTempsAtStart(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	e, _ := wallEngine(t, `:`, func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) })
	cfg := e.cfg
	cfg.TurnTempOwner = t.TempDir()
	other := cfg
	other.TurnTempOwner = t.TempDir()
	o, err := New(other)
	if err != nil {
		t.Fatal(err)
	}
	m, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	mine, theirs := m.TurnTemps(), o.TurnTemps()
	if mine == "" || theirs == "" || mine == theirs {
		t.Fatalf("two runners' folders are %q and %q, want two of their own", mine, theirs)
	}
	for _, p := range []string{filepath.Join(mine, "0badc0de", "f"), filepath.Join(theirs, "0badc0de", "f")} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A read-only folder a turn left, as a module cache has, goes too.
	if err := os.Chmod(filepath.Join(mine, "0badc0de"), 0o500); err != nil {
		t.Fatal(err)
	}
	if _, err := New(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(mine, "0badc0de")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("what a crash left in the runner's own folder is still there: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(theirs, "0badc0de", "f")); err != nil {
		t.Errorf("another runner's turn's temp folder went: %v", err)
	}
	// Open to others: refused.
	if err := os.Chmod(mine, 0o755); err != nil {
		t.Fatal(err)
	}
	e2, err := New(cfg)
	if err != nil {
		t.Fatalf("New with a folder open to others: %v, want the runner to start", err)
	}
	_, err = e2.Start(Request{Harness: "claude", Folder: realDir(t), Boxed: true, Prompt: "hi"})
	var r *Refusal
	if !errors.As(err, &r) || r.Msg != noTemp {
		t.Errorf("a walled turn with its runner's folder open to others: %v, want %q", err, noTemp)
	}
}

// A runner's start clears a turn's temp folder only once no process of that
// turn is left: a process of a crashed runner's turn may still write its
// folder until the sweep stops it (review P1, 2026-12-21: the clear ran
// before the sweep, while such a process could still change the tree).
// Once the process is gone, the next clear takes it.
func TestTurnTempKeptWhileItsTurnRuns(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root, owner := testTurnTempRoot(t), t.TempDir()
	start := func() *Engine {
		e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, Logf: t.Logf}}
		if _, err := e.openTurnTemps(); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e := start()
	turn := "t_" + randomHex(8)
	tmp, err := asPath(e.newTurnTemp(turn))
	if err != nil {
		t.Fatal(err)
	}
	hold := exec.Command(self, holdArg)
	hold.Env = append(os.Environ(), proctag.Turn+"="+turn)
	stdin, err := hold.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stdin.Close(); _ = hold.Wait() })
	testwait.Until(t, "the held process is listed with its turn's tag", func() bool {
		ps, _ := proctag.List()
		for _, p := range ps {
			if p.Turn == turn {
				return true
			}
		}
		return false
	})
	again := start() // the runner restarted: its book of live turns is empty
	again.ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("the temp folder of a turn whose process still runs went at the runner's start: %v", err)
	}
	stdin.Close()
	_ = hold.Wait()
	again.ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the temp folder of a turn whose process ended is still there: %v", err)
	}
	if _, err := os.Lstat(tmp + turnSuffix); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its turn file is still there: %v", err)
	}
}

// A walled turn whose root is removed after its temp was made, before its
// tools folder, does not start (turnTempMade): nothing is made for it in
// the folder picked since.
func TestTurnRefusedWhenItsTempWentBeforeItsTools(t *testing.T) {
	d := t.TempDir()
	var walls []Wall
	e, _ := toolsEngine(t, d, &walls)
	turnTempMade = func() {
		_ = os.RemoveAll(e.cfg.TurnTempRoot)
		_, _ = e.openTurnTemps()
	}
	t.Cleanup(func() { turnTempMade = func() {} })
	req := Request{Harness: "agy", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, Boxed: true,
		Cache: filepath.Join(realDir(t), "cache")}
	if turn, err := e.Start(req); err == nil {
		<-turn.Done()
		t.Fatal("the turn started with its temp folder gone")
	}
	if ents, _ := os.ReadDir(e.TurnTemps()); len(ents) != 1 || ents[0].Name() != ownerFile {
		t.Errorf("the runner's folder picked since holds %v, want its owner file only", ents)
	}
}
