//go:build integration

package run

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/wall"
	"github.com/staysup/agentbus/wall/walltest"
)

// sessionStateScript is the stand-in opencode of the session state tests: it
// says where its two state variables point, then writes opencode.db where
// opencode 2.1.1 keeps it ($XDG_DATA_HOME/opencode, cli/src/database-path.ts),
// its lock folder ($XDG_STATE_HOME/opencode), and the person's own
// opencode.db, each write in a subshell of its own so a refused one does
// not end the script (copyWallScript says why).
const sessionStateScript = `echo "$XDG_DATA_HOME" > data-home; echo "$XDG_STATE_HOME" > state-home; ` +
	`( mkdir -p "$XDG_DATA_HOME/opencode" && : > "$XDG_DATA_HOME/opencode/opencode.db" ) 2>/dev/null; ` +
	`( mkdir -p "$XDG_STATE_HOME/opencode" && : > "$XDG_STATE_HOME/opencode/lock" ) 2>/dev/null; ` +
	`( : > "$PERSON_DB" ) 2>/dev/null; ` +
	`[ -f "$XDG_DATA_HOME/opencode/opencode.db" ] && [ -f "$XDG_STATE_HOME/opencode/lock" ] && echo yes > wrote; echo done > done`

// A walled opencode turn keeps its state in a folder of its session's own,
// in the turn's temp folder: XDG_DATA_HOME and XDG_STATE_HOME point there, the
// wall keeps that folder, and nothing of the person's opencode folders is on
// the wall's lists. The runner's own environment never changes, so its data
// folder ($XDG_DATA_HOME/agentbus when AGENTBUS_HOME is unset) is never
// read through the turn's folder.
func TestWalledOpenCodeStateIsTheSessions(t *testing.T) {
	home := realDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, ".local/share"))
	t.Setenv("XDG_STATE_HOME", "")
	personDB := filepath.Join(home, ".local/share/opencode/opencode.db")
	t.Setenv("PERSON_DB", personDB)
	var got Wall
	e, _ := wallEngine(t, sessionStateScript, func(w Wall, argv []string) ([]string, string, error) {
		got = w
		return argv, "s", os.Mkdir(w.Dir, 0o700)
	})
	folder := realDir(t)
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
		t.Fatalf("the turn did not run to its end: %v", err)
	}
	state := filepath.Join(turn.temp, "state", turn.Session+sessionStateSuffix)
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(folder, name))
		return strings.TrimSpace(string(b))
	}
	if d, s := read("data-home"), read("state-home"); d != filepath.Join(state, ".local/share") || s != filepath.Join(state, ".local/state") {
		t.Fatalf("XDG_DATA_HOME %q, XDG_STATE_HOME %q; want them in %s", d, s, state)
	}
	if !slices.Contains(got.Keep, state) {
		t.Errorf("the wall does not keep the session's state folder %s: %v", state, got.Keep)
	}
	for _, p := range got.State {
		if strings.Contains(p.Rel, "opencode") {
			t.Errorf("the person's opencode state %v is on the wall's list", p)
		}
	}
	if v := os.Getenv("XDG_DATA_HOME"); v != filepath.Join(home, ".local/share") {
		t.Errorf("the runner's own XDG_DATA_HOME changed to %q", v)
	}
	// Its state goes with the turn, in the turn's own temp folder.
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("the state folder %s is still there after the turn: %v", state, err)
	}
}

// With real srt: the session's own opencode.db and lock are written, the
// person's opencode.db is not.
func TestWalledOpenCodeStateRealSrt(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	if p := wall.Probe(context.Background(), exec.LookPath, os.Environ()); p.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt cannot build a wall here: %s", p.Problem)
		}
		t.Skipf("srt cannot build a wall here: %s", p.Problem)
	}
	home := realDir(t)
	t.Setenv("HOME", home)
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	personDB := filepath.Join(home, ".local/share/opencode/opencode.db")
	if err := os.MkdirAll(filepath.Dir(personDB), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PERSON_DB", personDB)
	e, st := realSrtEngine(t, sessionStateScript)
	folder := realDir(t)
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
		t.Fatalf("the turn did not run to its end in the wall: %v\n%s", err, turnRecord(t, st, turn.ID))
	}
	if _, err := os.Stat(filepath.Join(folder, "wrote")); err != nil {
		t.Errorf("the session's own opencode.db and lock were not written: %v", err)
	}
	if _, err := os.Stat(personDB); err == nil {
		t.Errorf("the person's opencode.db was written")
	}
}
