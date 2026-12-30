package owndirs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A scratch and a cache go whole even when a turn left folders in them closed
// (chmod 0) and locked (Finder's Locked, chflags uchg), a file, a folder and a
// link alike. What a link there names, locked too, stays as it was.
func TestRemovalTakesLockedAndClosedFiles(t *testing.T) {
	outside := filepath.Join(t.TempDir(), "kept.txt")
	fixture(t, filepath.Dir(outside), map[string]string{"kept.txt": "the person's"})
	lock := func(p string) {
		t.Helper()
		if err := unix.Chflags(p, unix.UF_IMMUTABLE); err != nil {
			t.Fatal(err)
		}
	}
	lock(outside)
	t.Cleanup(func() { _ = unix.Chflags(outside, 0) })
	const id = "0123456789abcdef"
	for name, remove := range map[string]func(dir string) error{
		"a scratch": func(dir string) error { _, err := RemoveScratch(dir, id); return err },
		"a cache":   func(dir string) error { return ClearAgentCache(dir, id) },
	} {
		dir := t.TempDir()
		p := filepath.Join(dir, id)
		t.Cleanup(func() { _ = exec.Command("chflags", "-R", "-h", "nouchg", dir).Run() })
		fixture(t, p, map[string]string{"locked.txt": "x", "sub/deep/a.txt": "x", "closed/b.txt": "x"})
		link := filepath.Join(p, "sub", "to-kept")
		if err := os.Symlink(outside, link); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("chflags", "-h", "uchg", link).CombinedOutput(); err != nil {
			t.Fatalf("chflags -h: %v %s", err, out)
		}
		lock(filepath.Join(p, "locked.txt"))
		lock(filepath.Join(p, "sub", "deep"))
		if err := os.Chmod(filepath.Join(p, "closed"), 0); err != nil {
			t.Fatal(err)
		}
		lock(filepath.Join(p, "closed"))
		lock(p)
		if err := remove(dir); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s is still there (%v)", name, err)
		}
	}
	var st unix.Stat_t
	if err := unix.Stat(outside, &st); err != nil || st.Flags&unix.UF_IMMUTABLE == 0 {
		t.Errorf("what the link names changed: flags %x, %v", st.Flags, err)
	}
}
