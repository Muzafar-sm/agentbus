package wall

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// fakeBundle makes a tools bundle at a new root, with the wall's node,
// srt's library and CLI, and Linux's tools in it, puts it where the wall looks
// beside the binary, and locks this platform to it, until the test ends.
func fakeBundle(t *testing.T) string {
	t.Helper()
	root := filepath.Join(realTemp(t), BundleDir, Dir())
	for f, mode := range map[string]os.FileMode{
		bundleNode:                           0o755,
		filepath.Join(bundleSrt, "index.js"): 0o644,
		filepath.Join(bundleSrt, "cli.js"):   0o644,
		filepath.Join("node", "LICENSE"):     0o644,
		filepath.Join("srt", "package.json"): 0o644,
		bundleBwrap:                          0o755,
		bundleSocat:                          0o755,
		bundleRg:                             0o755,
	} {
		p := filepath.Join(root, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(f), mode); err != nil {
			t.Fatal(err)
		}
	}
	sum, err := Sum(root)
	if err != nil {
		t.Fatal(err)
	}
	was, wasBeside, wasTools, wasLoads := lock, beside, linuxTools, loads
	lock = Lock{Bundle: was.Bundle, Node: was.Node, Srt: was.Srt, Sums: map[string]string{Platform(): sum}}
	beside = func() string { return root }
	linuxTools = false
	loads = func(string) bool { return true }
	t.Cleanup(func() { lock, beside, linuxTools, loads = was, wasBeside, wasTools, wasLoads })
	return root
}

// lookNothing finds nothing, as a PATH with neither srt nor node on it.
func lookNothing(string) (string, error) { return "", exec.ErrNotFound }

// The wall's node and srt are the bundle's when no node and no srt are on
// PATH.
func TestFindUsesTheBundleWithNothingOnPath(t *testing.T) {
	root := fakeBundle(t)
	w, err := Find(lookNothing)
	if err != nil {
		t.Fatalf("Find: %v", err)
	}
	want := Wall{Node: filepath.Join(root, "node", "bin", "node"), Lib: filepath.Join(root, bundleSrt, "index.js"),
		Root: root, cli: filepath.Join(root, bundleSrt, "cli.js")}
	if w.Node != want.Node || w.Lib != want.Lib || w.Root != want.Root || w.cli != want.cli || w.Tools != nil {
		t.Fatalf("Find: %+v, want %+v", w, want)
	}
}

// With a bundle there, PATH is not asked for srt, node or, on Linux, srt's
// own tools (bwrap, socat, ripgrep), even where it has them all: the wall
// runs the tools it was tested with, by their paths in the bundle.
func TestFindAsksNoPathForSrtOrNodeWithABundle(t *testing.T) {
	root := fakeBundle(t)
	pathDir := realTemp(t)
	for _, f := range []string{"srt", "index.js", "node"} {
		if err := os.WriteFile(filepath.Join(pathDir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var asked []string
	look := func(name string) (string, error) {
		asked = append(asked, name)
		return filepath.Join(pathDir, name), nil
	}
	w, err := Find(look)
	if err != nil || w.Node != filepath.Join(root, bundleNode) || w.Root != root {
		t.Fatalf("Find: %+v %v, want the bundle's node", w, err)
	}
	if len(asked) != 0 {
		t.Fatalf("Find asked PATH for %v", asked)
	}
	withTools(t)
	if w, err = Find(look); err != nil || w.Node != filepath.Join(root, bundleNode) {
		t.Fatalf("Find on Linux: %+v %v", w, err)
	}
	want := Tools{Bwrap: filepath.Join(root, "bwrap", "bwrap"), Socat: filepath.Join(root, "socat", "socat"), Rg: filepath.Join(root, "rg", "rg")}
	if w.Tools == nil || *w.Tools != want {
		t.Fatalf("Find on Linux: tools %+v, want %+v", w.Tools, want)
	}
	if len(asked) != 0 {
		t.Fatalf("Find on Linux asked PATH for %v", asked)
	}
}

// Each build looks for its bundle in the folder of its own bundle number,
// so an install of a build with another bundle, beside it, never changes or
// takes away the tools a runner still running this build uses.
func TestTheBundleIsLookedForUnderItsNumber(t *testing.T) {
	got := beside()
	if got == "" {
		t.Skip("this test binary's path is not known")
	}
	want := filepath.Join("libexec", BundleDir, strconv.Itoa(lock.Bundle))
	if !strings.HasSuffix(got, string(filepath.Separator)+want) {
		t.Fatalf("beside() = %s, want it to end in %s", got, want)
	}
	// Another bundle beside this one is not this build's to check.
	root := fakeBundle(t)
	other := filepath.Join(filepath.Dir(root), strconv.Itoa(lock.Bundle+1))
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "anything"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Find(lookNothing); err != nil {
		t.Fatalf("Find with another bundle beside: %v", err)
	}
}

// Where the bundle's programs cannot load (a musl Linux, with no glibc
// loader), the wall says so in one plain line.
func TestABundleThatCannotLoadSaysTheCLibrary(t *testing.T) {
	fakeBundle(t)
	loads = func(string) bool { return false }
	if _, err := Find(lookNothing); err == nil || err.Error() != NoLibc {
		t.Fatalf("Find: %v, want %q", err, NoLibc)
	}
	if r := Probe(context.Background(), lookNothing, nil); r.Problem != NoLibc || len(r.Levels) != 0 {
		t.Fatalf("Probe: %+v, want %q", r, NoLibc)
	}
}

// A bundle that is not the locked one is refused with the one fixed line,
// and PATH is not tried in its place: a file changed, a file added, a link,
// or no line for this platform in the lock. The probe says the same line.
func TestABundleNotLockedIsRefused(t *testing.T) {
	pathDir := realTemp(t)
	for _, f := range []string{"srt", "index.js", "node"} {
		if err := os.WriteFile(filepath.Join(pathDir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	look := func(name string) (string, error) { return filepath.Join(pathDir, name), nil }
	for name, spoil := range map[string]func(t *testing.T, root string){
		"a file changed": func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, bundleNode), []byte("another node"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"a file added": func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "srt", "extra.js"), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"an execute bit taken away": func(t *testing.T, root string) {
			if err := os.Chmod(filepath.Join(root, bundleNode), 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"a link": func(t *testing.T, root string) {
			if err := os.Symlink("/bin/sh", filepath.Join(root, "node", "bin", "sh")); err != nil {
				t.Fatal(err)
			}
		},
		"no line for this platform": func(t *testing.T, root string) {
			lock.Sums = map[string]string{}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := fakeBundle(t)
			// Found once as locked, so a spoiled bundle is not passed on a
			// sum kept from before.
			if _, err := Find(look); err != nil {
				t.Fatal(err)
			}
			spoil(t, root)
			if w, err := Find(look); err == nil || err.Error() != Mismatch {
				t.Fatalf("Find: %+v %v, want %q", w, err, Mismatch)
			}
			if r := Probe(context.Background(), look, nil); r.Problem != Mismatch || len(r.Levels) != 0 {
				t.Fatalf("Probe: %+v, want %q", r, Mismatch)
			}
		})
	}
}

// No bundle there: srt and node are found on PATH, as before.
func TestFindWithNoBundleLooksOnPath(t *testing.T) {
	fakeBundle(t)
	beside = func() string { return filepath.Join(realTemp(t), BundleDir, Dir()) }
	pathDir := realTemp(t)
	for _, f := range []string{"srt", "index.js", "node"} {
		if err := os.WriteFile(filepath.Join(pathDir, f), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	w, err := Find(func(name string) (string, error) { return filepath.Join(pathDir, name), nil })
	if err != nil || w.Node != filepath.Join(pathDir, "node") || w.Root != "" {
		t.Fatalf("Find: %+v %v", w, err)
	}
	if _, err := Find(lookNothing); err == nil || err.Error() != NotInstalled {
		t.Fatalf("Find with nothing: %v, want %q", err, NotInstalled)
	}
}

// No process in the wall writes to the bundle its node and srt are from, or
// to the folder of bundles: what one turn wrote there would run outside the
// next turn's wall, or under another build's.
func TestCommandNeverAllowsTheBundle(t *testing.T) {
	root := fakeBundle(t)
	w, err := Find(lookNothing)
	if err != nil {
		t.Fatal(err)
	}
	dir := realTemp(t)
	mkdirs(t, dir, "copy")
	args, _, err := w.Command(filepath.Join(dir, "wall"), Spec{Level: Copy, Dir: filepath.Join(dir, "copy")}, []string{"sh"})
	if err != nil {
		t.Fatal(err)
	}
	if args[0] != filepath.Join(root, bundleNode) || args[2] != filepath.Join(root, bundleSrt, "index.js") {
		t.Fatalf("command line %v", args)
	}
	b, err := os.ReadFile(filepath.Join(dir, "wall", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	var set struct {
		Filesystem struct {
			AllowWrite []string `json:"allowWrite"`
		} `json:"filesystem"`
	}
	if err := json.Unmarshal(b, &set); err != nil || covered(filepath.Dir(root), set.Filesystem.AllowWrite) || covered(root, set.Filesystem.AllowWrite) {
		t.Fatalf("allowWrite %v %v: the bundles' folder %s is writable", set.Filesystem.AllowWrite, err, filepath.Dir(root))
	}
	// A kept folder that is the bundles' folder refuses the wall.
	if _, _, err := w.Command(filepath.Join(dir, "wall2"), Spec{Level: Copy, Dir: filepath.Join(dir, "copy"), Keep: []string{filepath.Dir(root)}}, []string{"sh"}); !errors.Is(err, ErrUnprotected) {
		t.Fatalf("the bundles' folder kept: %v, want refused", err)
	}
}

// The compiled-in lock names a bundle for each release platform; a lock
// with a line it does not know is refused. A git is such a line: no bundle
// holds one since bundle 3.
func TestToolsLock(t *testing.T) {
	l, err := ParseLock(lockText)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"darwin_arm64", "darwin_amd64", "linux_arm64", "linux_amd64"} {
		if !sumShape.MatchString(l.Sums[p]) {
			t.Errorf("tools.lock has no sum for %s", p)
		}
	}
	if l.Srt != Version || l.Bundle < 1 || l.Rg == "" || l.Bwrap == "" || l.Socat == "" || l.Builder == "" {
		t.Errorf("tools.lock: %+v", l)
	}
	// Bundle 2 is 0.7.6's, which holds a git. A build that looked in its
	// folder would refuse it, or have an install replace it.
	if l.Bundle < 3 {
		t.Errorf("tools.lock: bundle %d, whose folder an older AgentBus uses", l.Bundle)
	}
	for _, bad := range []string{
		"bundle 1\nnode 22.0.0\nsrt 0.0.83\nwindows_amd64 " + strings.Repeat("a", 64),
		"bundle 1\nnode 22.0.0\nsrt 0.0.83\ndarwin_arm64 abc",
		"bundle 1\nnode 22.0.0\nsrt 0.0.83\nnpm 10.0.0",
		"node 22.0.0\nsrt 0.0.83",
		"bundle 1\nnode 22.0.0\nsrt 0.0.83\ngit 2.56.1",
		"bundle 1\nnode 22.0.0\nsrt 0.0.83\nbuilder alpine:3.22",
	} {
		if _, err := ParseLock(bad); err == nil {
			t.Errorf("ParseLock(%q) passed", bad)
		}
	}
}
