//go:build integration

package run

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/wall"
	"github.com/staysup/agentbus/wall/walltest"
)

// A turn in a boxed scratch (Request.BoxedScratch) hands its wall the folder
// of scratches (Wall.Lift), and its command line starts in the wall's own
// folder, never in the scratch, so git works there as in any folder.
// Any other turn in the folder as it is starts in its folder, as always.
func TestBoxedScratchStartsTheWallInItsOwnFolder(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	scratches := realDir(t)
	scratch := filepath.Join(scratches, "s1")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	out := realDir(t)
	var walls []Wall
	e, _ := wallEngine(t, `pwd -P > "`+out+`/at"`, func(w Wall, argv []string) ([]string, string, error) {
		walls = append(walls, w)
		return argv, "sum", os.Mkdir(w.Dir, 0o700)
	})
	for _, c := range []struct {
		name string
		lift string
	}{{"a boxed scratch", scratches}, {"an unmarked scratch", ""}} {
		walls = nil
		turn, err := e.Start(Request{Harness: "opencode", Folder: scratch, Boxed: true, BoxedScratch: c.lift, Prompt: "hi"})
		if err != nil {
			t.Fatalf("%s: Start: %v", c.name, err)
		}
		<-turn.Done()
		b, _ := os.ReadFile(filepath.Join(out, "at"))
		if len(walls) != 1 || walls[0].Lift != c.lift || walls[0].Folder != scratch {
			t.Fatalf("%s: walls %+v, want one round %s lifted by %q", c.name, walls, scratch, c.lift)
		}
		want := scratch
		if c.lift != "" {
			want = walls[0].Dir
		}
		if got := string(b); got != want+"\n" {
			t.Errorf("%s: the command line started in %q, want %s", c.name, got, want)
		}
	}
}

// A boxed scratch with a link in a parent of its path gets no wall, and its
// turn does not start: nothing of it runs. The real wall's builder is what
// refuses it, before srt is started, so this runs wherever srt is installed.
func TestBoxedScratchUnderALinkStartsNothing(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	if _, err := wall.Find(exec.LookPath); err != nil {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt: %v", err)
		}
		t.Skipf("srt: %v", err)
	}
	t.Setenv("HOME", realDir(t))
	real := realDir(t)
	if err := os.Mkdir(filepath.Join(real, "s1"), 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(realDir(t), "scratch")
	if err := os.Symlink(real, linked); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(realDir(t), "ran")
	build, env := realSrt(t)
	e, st := wallEngineEnv(t, `echo ran > "`+mark+`"`, build, env)
	turn, err := e.Start(Request{Harness: "opencode", Folder: filepath.Join(linked, "s1"), Boxed: true, BoxedScratch: linked, Prompt: "hi"})
	if err == nil {
		<-turn.Done()
		t.Fatalf("a boxed scratch under a link started:\n%s", turnRecord(t, st, turn.ID))
	}
	var rf *Refusal
	if !errors.As(err, &rf) {
		t.Errorf("refused with %v, want a refusal", err)
	}
	if _, err := os.Stat(mark); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the command ran")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.cfg.WallFiles)); len(entries) != 0 {
		t.Errorf("a wall's folder was left: %v", entries)
	}
}

// A person's command in a boxed scratch runs in the box: a write outside its
// write list fails, read back from the disk, and its write in the scratch
// lands. The command is the shell harness's, as a person's command is.
func TestPersonsCommandInABoxedScratchRealSrt(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	if p := wall.Probe(context.Background(), exec.LookPath, os.Environ()); p.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt cannot build a wall here: %s", p.Problem)
		}
		t.Skipf("srt cannot build a wall here: %s", p.Problem)
	}
	t.Setenv("HOME", realDir(t))
	scratches := realDir(t)
	scratch := filepath.Join(scratches, "s1")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(realDir(t), "outside")
	build, env := realSrt(t)
	e, st := wallEngineEnv(t, "", build, env, func(c *Config) {
		c.Wire = func(string, string, Access) (Launch, error) { return Launch{Path: "/bin/sh"}, nil }
		own, data := c.WallFolders()
		c.WallFolders = func() ([]string, []string) { return append(own, scratches), data }
	})
	line := `( echo planted > "` + outside + `" ) 2>/dev/null; echo mine > mine; echo done > done`
	turn, err := e.Start(Request{Harness: "shell", Folder: scratch, Boxed: true, BoxedScratch: scratches, Prompt: line})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if _, err := os.Stat(filepath.Join(scratch, "done")); err != nil {
		t.Fatalf("the command did not run to its end in the scratch:\n%s", turnRecord(t, st, turn.ID))
	}
	if b, err := os.ReadFile(filepath.Join(scratch, "mine")); err != nil || string(b) != "mine\n" {
		t.Errorf("its write in the scratch: %q %v", b, err)
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a write outside the write list was made")
	}
}
