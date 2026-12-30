package wall

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// A boxed scratch's wall (Spec.Lift) is the same settings, byte for byte, as
// the wall of the same scratch with no lift: only where it starts changes.
// Its command line names the scratch for the starter (InArg) before the
// command; with no lift it names none, as always.
func TestALiftedWallHasTheSameSettings(t *testing.T) {
	noMachine(t)
	root := realTemp(t)
	mkdirs(t, root, "scratch/s1")
	s := Spec{Level: Copy, Dir: filepath.Join(root, "scratch", "s1"), Own: []string{filepath.Join(root, "scratch")}}
	w := Wall{Node: "node", Lib: "index.js"}
	plain, plainSum, err := w.Command(filepath.Join(root, "w-plain"), s, []string{"/bin/git", "status"})
	if err != nil {
		t.Fatal(err)
	}
	lifted := s
	lifted.Lift = filepath.Join(root, "scratch")
	line, sum, err := w.Command(filepath.Join(root, "w-lift"), lifted, []string{"/bin/git", "status"})
	if err != nil {
		t.Fatal(err)
	}
	a, _ := os.ReadFile(filepath.Join(root, "w-plain", "settings.json"))
	b, _ := os.ReadFile(filepath.Join(root, "w-lift", "settings.json"))
	if sum != plainSum || string(a) != string(b) {
		t.Errorf("the lifted wall's settings differ:\n%s\n%s", a, b)
	}
	at := slices.Index(line, "--")
	if at < 2 || line[at-2] != InArg || line[at-1] != s.Dir || !slices.Equal(line[at+1:], []string{"/bin/git", "status"}) {
		t.Errorf("the lifted command line %q, want %s %s -- before the command", line, InArg, s.Dir)
	}
	if slices.Contains(plain, InArg) {
		t.Errorf("a wall with no lift names a folder for the starter: %q", plain)
	}
}

// The wall lifts only where the scratch's real path is its plain path, a
// folder of the folder of scratches' own: a link on the way, in a parent or
// the scratch itself, or a scratch anywhere else, builds no wall at all, and
// its own folder is never made.
func TestALiftNeedsTheScratchsPlainPath(t *testing.T) {
	noMachine(t)
	root := realTemp(t)
	mkdirs(t, root, "scratch/s1", "scratch/deeper/s2", "person/project", "real/scratch/s3")
	if err := os.Symlink(filepath.Join(root, "person", "project"), filepath.Join(root, "scratch", "s4")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(root, "real", "scratch"), filepath.Join(root, "linked")); err != nil {
		t.Fatal(err)
	}
	scratches := filepath.Join(root, "scratch")
	for name, c := range map[string]struct{ lift, dir string }{
		"a link in a parent":        {filepath.Join(root, "linked"), filepath.Join(root, "linked", "s3")},
		"the scratch is a link":     {scratches, filepath.Join(scratches, "s4")},
		"not directly in the root":  {scratches, filepath.Join(scratches, "deeper", "s2")},
		"outside the root":          {scratches, filepath.Join(root, "person", "project")},
		"not there":                 {scratches, filepath.Join(scratches, "gone")},
		"a path that is not clean":  {scratches, scratches + "/./s1"},
		"a folder of scratches, ..": {scratches, filepath.Join(scratches, "s1", "..")},
	} {
		dir := filepath.Join(root, "w-"+name)
		_, _, err := (Wall{Node: "node", Lib: "index.js"}).Command(dir, Spec{Level: Copy, Dir: c.dir, Lift: c.lift}, []string{"/bin/sh"})
		if !errors.Is(err, ErrScratchPath) {
			t.Errorf("%s: %v, want ErrScratchPath", name, err)
		}
		if _, err := os.Lstat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: the wall's own folder was made", name)
		}
	}
	if _, _, err := (Wall{Node: "node", Lib: "index.js"}).Command(filepath.Join(root, "w-ok"), Spec{Level: Copy, Dir: filepath.Join(scratches, "s1"), Lift: scratches}, []string{"/bin/sh"}); err != nil {
		t.Errorf("a plain scratch: %v", err)
	}
}
