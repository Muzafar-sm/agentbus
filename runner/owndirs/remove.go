package owndirs

import (
	"errors"
	"io/fs"
	"os"
	"path"
	"syscall"
)

// RemoveAll is os.RemoveAll that also removes what a read-only folder holds,
// as a copied module cache has, and a file or folder locked on macOS (Finder's
// Locked): p is always the runner's own, a scratch or a cache, never the
// person's folder. A turn may still write in p
// (a process it left), so what p holds is opened up through an os.Root on p,
// never by path: a folder swapped for a link leads nowhere outside p.
// os.RemoveAll itself removes by descriptor and never follows a link.
func RemoveAll(p string) error {
	if err := os.RemoveAll(p); err == nil {
		return nil
	}
	// p itself: its folder is the runner's, which no turn can swap.
	unlock(p)
	if fi, err := os.Lstat(p); err == nil && fi.IsDir() {
		_ = os.Chmod(p, 0o700)
	}
	if rt, err := os.OpenRoot(p); err == nil {
		openUp(rt, "")
		rt.Close()
	}
	return os.RemoveAll(p)
}

// beforeChange is called with each path, from the top of what is removed,
// that the runner is about to change the mode or flags of: a test swaps a folder for
// a link there.
var beforeChange = func(rel string) {}

// openUp unlocks what dir holds and makes each folder in it writable and
// searchable by its owner, deepest last, looked up in dir only. A link is
// unlocked itself (Finder's Locked may be on a link too), never
// chmodded.
func openUp(dir *os.Root, rel string) {
	names, _ := folderNames(dir)
	for _, n := range names {
		r := path.Join(rel, n)
		beforeChange(r)
		unlockAt(dir, n)
		fi, err := dir.Lstat(n)
		if err != nil || !fi.IsDir() {
			continue
		}
		// Root.Chmod follows a link only inside dir: a folder swapped for
		// one since the Lstat changes one of dir's own, at most.
		_ = dir.Chmod(n, 0o700)
		sub, err := openSub(dir, n, fi)
		if err != nil {
			continue
		}
		openUp(sub, r)
		sub.Close()
	}
}

// folderNames are the names the folder dir holds.
func folderNames(dir *os.Root) ([]string, error) {
	d, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer d.Close()
	list, err := d.Readdirnames(-1)
	return list, err
}

// openSub opens the folder name of dir as a root of its own, when it is
// still the folder info (its Lstat) describes; one gone, or no longer that
// folder, is fs.ErrNotExist.
func openSub(dir *os.Root, name string, info fs.FileInfo) (*os.Root, error) {
	sub, err := dir.OpenRoot(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return nil, fs.ErrNotExist
		}
		return nil, err
	}
	fi, err := sub.Stat(".")
	if err != nil {
		sub.Close()
		return nil, err
	}
	if !fi.IsDir() || !os.SameFile(fi, info) {
		sub.Close()
		return nil, fs.ErrNotExist
	}
	return sub, nil
}
