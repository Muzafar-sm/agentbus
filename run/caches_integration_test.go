//go:build integration

package run

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

func realDir(t *testing.T) string {
	t.Helper()
	d, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// passWall stands in for the wall and runs the harness as it is: these tests
// are about a Copy turn's caches, not its wall (wall_integration_test.go).
func passWall(w Wall, argv []string) ([]string, string, error) {
	return argv, "stand-in", os.Mkdir(w.Dir, 0o700)
}

// Turns of one agent that start at the same moment, in sessions of their own,
// all start, with the person's config linked into the one cache they share
// (TestCacheConfigLinkedAtOnce holds the race itself).
func TestTurnsOfOneAgentStartAtOnce(t *testing.T) {
	user := realDir(t)
	t.Setenv("HOME", user)
	t.Setenv("CARGO_HOME", "")
	for _, f := range []string{"config.toml", "config", "credentials.toml", "credentials"} {
		if err := os.MkdirAll(filepath.Join(user, ".cargo"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(user, ".cargo", f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e, _ := wallEngine(t, `cat "$CARGO_HOME/config.toml" > config`, passWall)
	for range 3 {
		cache := filepath.Join(realDir(t), "caches", "key_a")
		const n = 8
		errs, ready := make(chan error, n), make(chan struct{})
		for range n {
			req := Request{Harness: "claude", Folder: realDir(t), Boxed: true, Cache: cache, Prompt: "hi"}
			go func() {
				<-ready
				turn, err := e.Start(req)
				if err == nil {
					<-turn.Done()
					if b, _ := os.ReadFile(filepath.Join(req.Folder, "config")); string(b) != "x" {
						err = errors.New("the turn did not read the person's config: " + string(b))
					}
				}
				errs <- err
			}()
		}
		close(ready)
		for range n {
			if err := testwait.Recv(t, "a turn to end", errs); err != nil {
				t.Error(err)
			}
		}
	}
}

// A walled turn's tools keep their caches in its agent's cache by
// default: every measured tool's cache variable points there, over the
// person's own, and the turn makes the folder.
func TestCopyTurnOwnCache(t *testing.T) {
	user := realDir(t)
	t.Setenv("HOME", user)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(user, "xdg"))
	// A MAVEN_ARGS of the runner's own is kept ahead of the cache's (cacheVars):
	// cleared, so this checks the cache's setting alone.
	t.Setenv("MAVEN_ARGS", "")
	t.Setenv("GOCACHE", "")
	folder := realDir(t)
	cache := filepath.Join(realDir(t), "state", "cache")
	e, _ := wallEngine(t, `env > env`, passWall)
	turn, err := e.Start(Request{Harness: "claude", Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	env, err := os.ReadFile(filepath.Join(folder, "env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range []string{"XDG_CACHE_HOME=" + cache, "GOCACHE=" + filepath.Join(cache, "go-build"),
		"UV_CACHE_DIR=" + filepath.Join(cache, "uv"), "PIP_CACHE_DIR=" + filepath.Join(cache, "pip"),
		"HOMEBREW_CACHE=" + filepath.Join(cache, "Homebrew"), "npm_config_cache=" + filepath.Join(cache, "npm"),
		"GOPATH=" + filepath.Join(cache, "gopath"), "GOMODCACHE=" + filepath.Join(cache, "gopath/pkg/mod"),
		"CARGO_HOME=" + filepath.Join(cache, "cargo"), "PNPM_HOME=" + filepath.Join(cache, "pnpm"),
		"BUN_INSTALL_CACHE_DIR=" + filepath.Join(cache, "bun"), "YARN_GLOBAL_FOLDER=" + filepath.Join(cache, "yarn-berry"),
		"GRADLE_USER_HOME=" + filepath.Join(cache, "gradle"), "MAVEN_ARGS=-Dmaven.repo.local=" + filepath.Join(cache, "m2"),
		"PLAYWRIGHT_BROWSERS_PATH=" + filepath.Join(cache, "ms-playwright")} {
		if !slices.Contains(strings.Split(string(env), "\n"), kv) {
			t.Errorf("the turn's environment has no %s", kv)
		}
	}
	if fi, err := os.Stat(cache); err != nil || !fi.IsDir() {
		t.Errorf("the session's cache folder was not made: %v", err)
	}
}

// go build and go install work in a Copy turn through the session's own
// cache even when the person's cache folders cannot be written, and what they
// keep lands in the session's cache.
func TestCopyTurnBuildsInOwnCache(t *testing.T) {
	gobin, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go on PATH: %v", err)
	}
	script := `set -e
printf 'module m\n\ngo 1.21\n' > go.mod
printf 'package main\n\nfunc main() {}\n' > main.go
GOTOOLCHAIN=local GOFLAGS= GOBIN="$PWD/bin" ` + gobin + ` build -o out . 2> build.err
GOTOOLCHAIN=local GOFLAGS= GOBIN="$PWD/bin" ` + gobin + ` install . 2>> build.err
echo ok > done`
	user := realDir(t)
	for _, d := range []string{filepath.Join(user, ".cache"), filepath.Join(user, "Library", "Caches"), filepath.Join(user, "xdg")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(d, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(d, 0o700) })
	}
	t.Setenv("HOME", user)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(user, "xdg"))
	// A MAVEN_ARGS of the runner's own is kept ahead of the cache's (cacheVars):
	// cleared, so this checks the cache's setting alone.
	t.Setenv("MAVEN_ARGS", "")
	t.Setenv("GOCACHE", "")
	folder := realDir(t)
	cache := filepath.Join(realDir(t), "state", "cache")
	e, _ := wallEngine(t, script, passWall)
	turn, err := e.Start(Request{Harness: "claude", Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
		b, _ := os.ReadFile(filepath.Join(folder, "build.err"))
		t.Fatalf("the build in the Copy turn failed: %s", b)
	}
	if _, err := os.Stat(filepath.Join(folder, "bin", "m")); err != nil {
		t.Errorf("go install left no program: %v", err)
	}
	if ents, err := os.ReadDir(filepath.Join(cache, "go-build")); err != nil || len(ents) == 0 {
		t.Errorf("the session's cache holds no Go build cache: %v", err)
	}
}
