// Package oldcopytest gives a test a copy that an earlier release left. Copy is
// retired (0.7.7) and the code that made one is gone, so this writes what 0.7.6
// left on a runner's disk: the copy's files under its workspace's id, and beside
// them its record and its private git in .isolation (the layout and the record's
// fields read off a copy that release's own code made, 2026-12-29). Nothing in
// the product reads one. Only tests import this package.
package oldcopytest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

// Folder is one folder of the person's that the copy holds, under Name in the
// copy's top when it has one.
type Folder struct{ Name, Path, Ref string }

// Make writes, in the runner's folder of copies workdir, the copy of folders
// that belongs to the workspace id.
func Make(t testing.TB, workdir, id string, folders ...Folder) {
	t.Helper()
	top, state := filepath.Join(workdir, id), filepath.Join(workdir, ".isolation", id)
	record := map[string]any{"id": id, "backend": "copy", "root": top, "dir": top, "method": "clone",
		"shadow": true, "nested": true, "no_git_below": true, "base_taken": 1798533371765653000, "key": id}
	modes := map[string]string{}
	var places []map[string]string
	for _, f := range folders {
		if f.Name == "" {
			record["ref"] = f.Ref
		} else {
			places = append(places, map[string]string{"name": f.Name, "folder_ref": f.Ref})
		}
		err := filepath.WalkDir(f.Path, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(f.Path, p)
			if err != nil {
				return err
			}
			rel = filepath.Join(f.Name, rel)
			fi, err := d.Info()
			switch {
			case err != nil:
				return err
			case d.IsDir():
				return os.MkdirAll(filepath.Join(top, rel), 0o755)
			case fi.Mode()&fs.ModeSymlink != 0:
				to, err := os.Readlink(p)
				if err != nil {
					return err
				}
				return os.Symlink(to, filepath.Join(top, rel))
			case !fi.Mode().IsRegular():
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			modes[filepath.ToSlash(rel)] = "0600"
			return os.WriteFile(filepath.Join(top, rel), b, fi.Mode().Perm())
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if places != nil {
		record["places"] = places
	}
	write := func(name string, mode fs.FileMode, b []byte) {
		t.Helper()
		p := filepath.Join(state, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, mode); err != nil {
			t.Fatal(err)
		}
	}
	for name, v := range map[string]any{"space.json": record, "modes/base.json": modes} {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		write(name, 0o600, b)
	}
	write("git/HEAD", 0o644, []byte("ref: refs/heads/main\n"))
	write("git/refs/checkpoints/base", 0o644, []byte("e0cdf8c0eeae4fda2a76d74202a3166038610d18\n"))
	write("git/objects/56/26abf0f72e58d7a153368ba57db4c673c0e171", 0o444, []byte("not a real object"))
	for _, d := range []string{"git-scratch", "no-work"} {
		if err := os.MkdirAll(filepath.Join(state, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
}

// Blob writes b into the store of old changes at dir, as that release kept one,
// and answers its hash's name.
func Blob(t testing.TB, dir string, b []byte) string {
	t.Helper()
	sum := sha256.Sum256(b)
	h := hex.EncodeToString(sum[:])
	p := filepath.Join(dir, h[:2], h)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return h
}
