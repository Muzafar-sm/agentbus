//go:build integration

package run

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A walled turn's note is built from the list its wall enforces
// (Config.WallWritable, given the wall the turn runs in) and its wall's report
// of what it refused (Config.WallRefused, read from that wall's own folder),
// the same for every harness. A refusal the report does not hold yet brings
// the general note: each writable path, the turn's own $TMPDIR as the
// turn's environment holds it, and where its own processes are listed (case
// 2 of 12-15: a refused ps). A write the report holds is named, with the
// one way round it: a /tmp write the turn's $TMPDIR (case 1), a write
// anywhere else the paths the turn may write (case 3). The note goes once the
// turn ends. A Direct turn, which has no wall, has none.
func TestWalledTurnNamesItsRefusal(t *testing.T) {
	for _, h := range []string{"claude", "codex", "opencode"} {
		for _, copy := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/copy=%v", h, copy), func(t *testing.T) { walledTurnNote(t, h, copy) })
		}
	}
}

func walledTurnNote(t *testing.T, h string, copy bool) {
	t.Setenv("HOME", realTemp(t))
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	data := realTemp(t)
	var built Wall
	var mu sync.Mutex
	var report []WallRefusal
	e, err := New(Config{TurnTempRoot: linkedTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Args: []string{"-c", "exec sleep 100000"}}, nil
		},
		Wall: func(w Wall, argv []string) ([]string, string, error) {
			built = w
			return argv, "s", os.Mkdir(w.Dir, 0o700)
		},
		WallWritable: func(w Wall) ([]string, error) {
			if w.Dir != built.Dir {
				t.Errorf("the note's list is of wall %q, want the turn's own %q", w.Dir, built.Dir)
			}
			return append(append([]string{w.Folder}, w.Keep...), "/state/of/a/cli"), nil
		},
		WallRefused: func(dir string) ([]WallRefusal, bool) {
			if dir != built.Dir {
				t.Errorf("the note read the report of wall %q, want the turn's own %q", dir, built.Dir)
			}
			mu.Lock()
			defer mu.Unlock()
			return report, true
		},
		WallFolders: func() ([]string, []string) { return []string{realTemp(t)}, []string{data} }, WallFiles: filepath.Join(data, "walls")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.StopAll)
	folder := realTemp(t)
	turn, err := e.Start(Request{Harness: h, Folder: folder, Boxed: copy, Prompt: "hi"})
	if err != nil {
		t.Fatalf("copy %v: Start: %v", copy, err)
	}
	note := e.WallNote(turn.Session, turn.ID, nil)
	if !copy {
		if note != "" {
			t.Errorf("a Direct turn has a note: %q", note)
		}
		e.Stop(turn.ID)
		turn.Ended()
		return
	}
	tmp := turn.temp
	for _, want := range []string{
		"  - " + folder + "\n", "  - " + tmp + "\n", "  - /state/of/a/cli\n",
		"$TMPDIR, which is " + tmp + "/, never elsewhere in /tmp", `mktemp "$TMPDIR/x.XXXXXX"`,
		"GET /api/v0/turns/" + turn.ID + "/processes", "an agent that can see them",
	} {
		if !strings.Contains(note, want) {
			t.Errorf("the general note does not hold %q:\n%s", want, note)
		}
	}
	if e.WallNote(turn.Session, "t_0000000000000000", nil) != "" || e.WallNote("other", turn.ID, nil) != "" {
		t.Error("another turn's note is this turn's")
	}
	mu.Lock()
	report = []WallRefusal{{Path: "/private/tmp/gate.95226", Operation: "file-write-create", Process: "sh"}}
	mu.Unlock()
	want := "Refused by this turn's wall: writing /private/tmp/gate.95226. To keep temporary files, use $TMPDIR (" + tmp + "/).\n" +
		"Don't try another path or tool to get around it; the wall refuses the same."
	if got := e.WallNote(turn.Session, turn.ID, nil); got != want {
		t.Errorf("a refused /tmp write:\n got %q\nwant %q", got, want)
	}
	mu.Lock()
	report = append(report, WallRefusal{Path: "/Users/me/project/a.txt", Operation: "file-write-create", Process: "touch"})
	mu.Unlock()
	if got := e.WallNote(turn.Session, turn.ID, nil); !strings.HasPrefix(got, "Refused by this turn's wall: writing /Users/me/project/a.txt. This turn may write only in: "+folder+", ") ||
		!strings.Contains(got, ", /state/of/a/cli.\n") {
		t.Errorf("a refused write outside the copy: %q", got)
	}
	e.Stop(turn.ID)
	turn.Ended()
	if n := e.WallNote(turn.Session, turn.ID, nil); n != "" {
		t.Errorf("the note outlived its turn: %q", n)
	}
}

// linkedTurnTempRoot is a test's own root of turns' temp folders reached
// through a link, as macOS's default TMPDIR (/var/folders, a link to
// /private/var/folders) reaches t.TempDir: a note that names the real path
// where the turn's TMPDIR is the linked one shows on any machine (found
// 2026-12-22, on the Mac's default TMPDIR only).
func linkedTurnTempRoot(t *testing.T) string {
	t.Helper()
	base := realTemp(t)
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(base, "link", "ab")
}
