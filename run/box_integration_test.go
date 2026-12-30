//go:build integration

package run

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// Every harness's turn in the folder as it is runs in the wall when it is
// boxed: round that folder, with its session state in its own temp folder, which
// goes when it ends, its caches in its agent's folder, which stays, and nothing
// of the person's home kept. It is
// told that it works in the folder itself.
func TestBoxedTurnInTheFolderRunsInWall(t *testing.T) {
	for _, h := range harness.All() {
		name := h.Info().Name
		t.Run(name, func(t *testing.T) {
			home := realDir(t)
			t.Setenv("HOME", home)
			t.Setenv("CLAUDE_CODE_TMPDIR", "")
			folder := realDir(t)
			var walls []Wall
			e, st := wallEngine(t, `pwd > ran; env > env`, func(w Wall, argv []string) ([]string, string, error) {
				walls = append(walls, w)
				return argv, "sum", os.Mkdir(w.Dir, 0o700)
			})
			e.cfg.Personal, e.cfg.Homes = true, realDir(t)
			cache := filepath.Join(realDir(t), "key_a")
			turn, err := e.Start(Request{Harness: name, Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			<-turn.Done()
			tmp := turn.temp
			if len(walls) != 1 || walls[0].Level != WallCopy || walls[0].Folder != folder || !slices.Contains(walls[0].Keep, tmp) || !slices.Contains(walls[0].Keep, cache) || slices.Contains(walls[0].Keep, home) {
				t.Fatalf("walls %+v, want one round %s that keeps %s", walls, folder, tmp)
			}
			env, _ := os.ReadFile(filepath.Join(folder, "env"))
			for _, want := range []string{"GOCACHE=" + cache, "TMPDIR=" + tmp} {
				if !strings.Contains(string(env), want) {
					t.Errorf("its environment lacks %s", want)
				}
			}
			if _, err := os.Stat(tmp); !os.IsNotExist(err) {
				t.Errorf("its temp folder is still there: %v", err)
			}
			if _, err := os.Stat(cache); err != nil {
				t.Errorf("its agent's cache went with it: %v", err)
			}
			if ts := turnStarted(t, st, turn.ID); ts.Wall == nil || ts.Wall.Level != WallCopy || ts.Folder != folder {
				t.Errorf("it recorded wall %+v in %s", ts.Wall, ts.Folder)
			}
			// With no wall to build it does not start: it never runs without.
			e.cfg.Wall = nil
			if turn, err := e.Start(Request{Harness: name, Folder: folder, Boxed: true, Prompt: "hi"}); err == nil {
				<-turn.Done()
				t.Error("a boxed turn started on a runner with no wall")
			}
		})
	}
}

// A harness that keeps its session state in the turn's own temp folder leaves
// no resume id there: the state went with the turn.
func TestNoResumeOfStateThatWent(t *testing.T) {
	if got := resumeOf("ses_1", true); got != "" {
		t.Errorf("resume %q, want none", got)
	}
	if got := resumeOf("ses_1", false); got != "ses_1" {
		t.Errorf("resume %q, want ses_1", got)
	}
	if !sessionState("opencode") || sessionState("claude") {
		t.Error("opencode alone keeps its session state in a folder of the session's own")
	}
}
