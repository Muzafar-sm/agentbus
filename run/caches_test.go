package run

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// A cache that holds its tool's config gets the person's config files
// linked in, from the folder the tool's variable names, else its default
// under HOME: a Cargo alias kept working (found in review 2026-12-07,
// t_45380dd238dd5747). A file the person lacks is not linked, and a link a
// turn left at that name is replaced.
func TestCacheConfigIsLinkedIn(t *testing.T) {
	home, own, moved := t.TempDir(), t.TempDir(), t.TempDir()
	for _, f := range []string{".cargo/config.toml", ".gradle/gradle.properties", ".gradle/init.d/a.gradle"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, f)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(moved, "config.toml"), []byte("moved"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(own, "cargo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(own, "cargo", "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := linkCacheConfig(own, []string{"HOME=" + home}); err != nil {
		t.Fatal(err)
	}
	for link, want := range map[string]string{
		"cargo/config.toml":        filepath.Join(home, ".cargo/config.toml"),
		"gradle/gradle.properties": filepath.Join(home, ".gradle/gradle.properties"),
		"gradle/init.d":            filepath.Join(home, ".gradle/init.d"),
	} {
		if got, err := os.Readlink(filepath.Join(own, link)); err != nil || got != want {
			t.Errorf("%s links to %q (%v), want %s", link, got, err, want)
		}
	}
	for _, none := range []string{"cargo/credentials.toml", "cargo/config", "gradle/init.gradle"} {
		if _, err := os.Lstat(filepath.Join(own, none)); !os.IsNotExist(err) {
			t.Errorf("%s is there, though the person has none: %v", none, err)
		}
	}
	// CARGO_HOME, set on the runner, is where cargo's config is.
	if err := linkCacheConfig(own, []string{"HOME=" + home, "CARGO_HOME=" + moved}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.Readlink(filepath.Join(own, "cargo/config.toml")); got != filepath.Join(moved, "config.toml") {
		t.Errorf("with CARGO_HOME set, config.toml links to %q", got)
	}
}

// A turn writes its cache, so it may leave a link in a tool's folder there: no
// config is linked through it, and nothing lands in the folder it names. The
// link goes and the tool gets a folder of its own again, so one turn's link
// does not stop every later turn of its agent (#848). A link in the cache's own
// place, which no turn can make, is refused.
func TestCacheConfigNotThroughLink(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".cargo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cargo/config.toml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, at := range []string{"cache", "cache/cargo"} {
		parent, project := t.TempDir(), t.TempDir()
		own := filepath.Join(parent, "cache")
		if at != "cache" {
			if err := os.Mkdir(own, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(project, filepath.Join(parent, at)); err != nil {
			t.Fatal(err)
		}
		err := linkCacheConfig(own, []string{"HOME=" + home})
		if at == "cache" && err == nil {
			t.Errorf("a link at %s: the config was linked through it", at)
		}
		if at != "cache" {
			checkCargoLinked(t, own, home, err)
		}
		if left, _ := os.ReadDir(project); len(left) != 0 {
			t.Errorf("a link at %s: the folder it names holds %v", at, left)
		}
	}
	// A link in one agent's cache to another's, beside it under the
	// same parent: nothing is linked into the other agent's cache
	// (found in review 2026-12-07, t_ee33f8850732ec63).
	parent := t.TempDir()
	own, other := filepath.Join(parent, "key_a"), filepath.Join(parent, "key_b")
	for _, d := range []string{own, filepath.Join(other, "cargo")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../key_b/cargo", filepath.Join(own, "cargo")); err != nil {
		t.Fatal(err)
	}
	checkCargoLinked(t, own, home, linkCacheConfig(own, []string{"HOME=" + home}))
	if left, _ := os.ReadDir(filepath.Join(other, "cargo")); len(left) != 0 {
		t.Errorf("another agent's cache gained %v", left)
	}
}

// checkCargoLinked checks that own's cargo folder is a real one with the
// person's config linked in, after linkCacheConfig answered err.
func checkCargoLinked(t *testing.T, own, home string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("the config could not be linked in: %v", err)
	}
	if fi, err := os.Lstat(filepath.Join(own, "cargo")); err != nil || !fi.IsDir() {
		t.Errorf("the cache's cargo is no folder of its own: %v", err)
	}
	if got, _ := os.Readlink(filepath.Join(own, "cargo", "config.toml")); got != filepath.Join(home, ".cargo", "config.toml") {
		t.Errorf("config.toml links to %q, want the person's", got)
	}
}

// The cache outlives its turns, so whatever one left there, the next turn of
// its agent starts: a file or a folder it cannot write in a tool's place, a
// folder where a link goes, a cache made read-only. A link to a config file the
// person has no more goes, and a file a turn wrote where the person has none
// stays.
func TestCacheConfigOutlivesWhatATurnLeft(t *testing.T) {
	home := t.TempDir()
	put := func(p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put(filepath.Join(home, ".cargo", "config.toml"))
	for name, leave := range map[string]func(own string) error{
		"a file":             func(own string) error { return os.WriteFile(filepath.Join(own, "cargo"), nil, 0o600) },
		"a read-only folder": func(own string) error { return os.Mkdir(filepath.Join(own, "cargo"), 0o500) },
		"a folder in the link's place": func(own string) error {
			put(filepath.Join(own, "cargo", "config.toml", "in", "f"))
			return os.Chmod(filepath.Join(own, "cargo", "config.toml", "in"), 0o500)
		},
		"a folder nothing opens, with work in it": func(own string) error {
			put(filepath.Join(own, "cargo", "registry", "in", "f"))
			return errors.Join(os.Chmod(filepath.Join(own, "cargo", "registry"), 0), os.Chmod(filepath.Join(own, "cargo"), 0))
		},
		"a read-only cache": func(own string) error { return os.Chmod(own, 0o500) },
	} {
		own := t.TempDir()
		if err := leave(own); err != nil {
			t.Fatal(err)
		}
		t.Log(name)
		checkCargoLinked(t, own, home, linkCacheConfig(own, []string{"HOME=" + home}))
	}
	own := t.TempDir()
	put(filepath.Join(own, "cargo", "credentials.toml"))
	if err := linkCacheConfig(own, []string{"HOME=" + home}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(home, ".cargo", "config.toml")); err != nil {
		t.Fatal(err)
	}
	if err := linkCacheConfig(own, []string{"HOME=" + home}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(own, "cargo", "config.toml")); !os.IsNotExist(err) {
		t.Errorf("the link to a file the person removed: %v, want it gone", err)
	}
	if fi, err := os.Lstat(filepath.Join(own, "cargo", "credentials.toml")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("the file a turn wrote: %v, want it kept", err)
	}
}

// Turns of one agent that start at the same moment link the person's config
// into the one cache they share, each without an error (#848: with no lock they
// link over each other, and a turn is refused).
func TestCacheConfigLinkedAtOnce(t *testing.T) {
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".cargo"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".cargo", "config.toml"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var locks cacheLocks
	for range 100 {
		own := t.TempDir()
		const n = 16
		errs, ready := make(chan error, n), make(chan struct{})
		for range n {
			go func() {
				<-ready
				errs <- locks.link(own, []string{"HOME=" + home})
			}()
		}
		close(ready)
		for range n {
			if err := testwait.Recv(t, "a link to end", errs); err != nil {
				t.Fatal(err)
			}
		}
		checkCargoLinked(t, own, home, nil)
	}
}

// MAVEN_ARGS is split on spaces by mvn, so a cache folder with a space in
// its path leaves it unset rather than handing Maven a cut path; every
// other variable still points into the cache.
func TestMavenArgsNotSplitOnASpace(t *testing.T) {
	got := cacheVars("/tmp/session cache", nil)
	for _, kv := range got {
		if strings.HasPrefix(kv, "MAVEN_ARGS=") {
			t.Errorf("MAVEN_ARGS set with a spaced path: %q", kv)
		}
	}
	if !slices.Contains(got, "CARGO_HOME=/tmp/session cache/cargo") {
		t.Errorf("CARGO_HOME lost with a spaced path: %q", got)
	}
	if !slices.Contains(cacheVars("/tmp/cache", nil), "MAVEN_ARGS=-Dmaven.repo.local=/tmp/cache/m2") {
		t.Errorf("MAVEN_ARGS without a space: %q", cacheVars("/tmp/cache", nil))
	}
	// The person's own Maven options stay, and the cache's setting comes
	// after them, so it is the one Maven takes (found in review 2026-12-07).
	own := cacheVars("/tmp/cache", []string{"MAVEN_ARGS=-Pteam -s /config/team-settings.xml"})
	if !slices.Contains(own, "MAVEN_ARGS=-Pteam -s /config/team-settings.xml -Dmaven.repo.local=/tmp/cache/m2") {
		t.Errorf("the person's MAVEN_ARGS were not kept: %q", own)
	}
}
