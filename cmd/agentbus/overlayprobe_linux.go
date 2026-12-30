package main

// Whether the runner's own namespace can mount: it mounts a small overlay to
// find out (userns_linux.go, overlayIn).

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/staysup/agentbus/runner/owndirs"
)

// overlayWhy says why this process cannot mount an overlay in workdir, in words
// for the person, or "" when it can. It mounts a small one to find out.
func overlayWhy(workdir string) string {
	dir := filepath.Join(workdir, ".probe")
	m := filepath.Join(dir, "m")
	_ = unmountAll(m)
	_ = owndirs.RemoveAll(dir)
	defer func() {
		_ = unmountAll(m)
		_ = owndirs.RemoveAll(dir)
	}()
	for _, d := range []string{"l", "u", "w", "m"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o700); err != nil {
			return "the workdir cannot be written"
		}
	}
	if os.WriteFile(filepath.Join(dir, "l", "f"), []byte("f"), 0o600) != nil ||
		os.MkdirAll(filepath.Join(dir, "l", "d"), 0o700) != nil ||
		os.WriteFile(filepath.Join(dir, "l", "d", "g"), []byte("g"), 0o600) != nil {
		return "the workdir cannot be written"
	}
	err := mountIn(dir, m, "lowerdir=l,upperdir=u,workdir=w,"+overlayOptions)
	switch {
	case err == unix.EPERM:
		return fmt.Sprintf("mounting an overlay needs root or CAP_SYS_ADMIN, and this runner runs as uid %d", os.Geteuid())
	case err == unix.EACCES:
		// The kernel makes the mount's work folder with mode 0, so a runner
		// with CAP_SYS_ADMIN but not CAP_DAC_OVERRIDE is refused here.
		return fmt.Sprintf("mounting an overlay was refused access to its own folders: it needs CAP_DAC_OVERRIDE as well as CAP_SYS_ADMIN, and this runner (uid %d) lacks one", os.Geteuid())
	case err == unix.ENODEV:
		return "this kernel has no overlay filesystem"
	case err == unix.EINVAL:
		var st unix.Statfs_t
		_ = unix.Statfs(workdir, &st)
		return fmt.Sprintf("the workdir's disk (filesystem type 0x%x) cannot hold an overlay's upper layer", st.Type)
	case err != nil:
		return "mounting an overlay failed: " + err.Error()
	}
	// It mounted: a read, a write and a removal must land where they belong.
	if b, err := os.ReadFile(filepath.Join(m, "f")); err != nil || string(b) != "f" {
		return "an overlay mounted but did not show its lower layer"
	}
	if os.WriteFile(filepath.Join(m, "g"), []byte("g"), 0o600) != nil || os.Remove(filepath.Join(m, "f")) != nil {
		return "an overlay mounted but could not be written"
	}
	if _, err := os.Stat(filepath.Join(dir, "u", "g")); err != nil {
		return "an overlay mounted but its writes did not reach its upper layer"
	}
	if fi, err := os.Lstat(filepath.Join(dir, "u", "f")); err != nil || !isWhiteout(fi) {
		return "an overlay mounted but a removal did not leave a whiteout"
	}
	if os.RemoveAll(filepath.Join(m, "d")) != nil || os.Mkdir(filepath.Join(m, "d"), 0o700) != nil ||
		!opaque(filepath.Join(dir, "u", "d")) {
		return "an overlay mounted but a folder removed and made again was not marked opaque"
	}
	return ""
}

// overlayOptions keep the upper layer plain: a renamed folder is copied, not
// redirected, and a changed file is copied whole, so the upper layer alone
// says what changed. userxattr keeps overlay's own marks (an opaque folder)
// under user., which a mount in a user namespace needs, so a root mount
// takes it too: one name to read. redirect_dir=nofollow makes no redirect
// and follows none; off conflicts with userxattr, since a kernel may build
// off as follow.
const overlayOptions = "userxattr,redirect_dir=nofollow,index=off,metacopy=off"

// mountIn mounts an overlay at target with opts, whose paths are relative
// to dir. The working folder is the thread's own (CLONE_FS), and the thread
// is never given back: it ends with the goroutine, so no other code runs in
// dir.
func mountIn(dir, target, opts string) error {
	errc := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_FS); err != nil {
			errc <- err
			return
		}
		if err := unix.Chdir(dir); err != nil {
			errc <- err
			return
		}
		errc <- unix.Mount("overlay", target, "overlay", 0, opts)
	}()
	return <-errc
}

// mounted says whether p is an overlay mount.
func mounted(p string) bool {
	var st unix.Statfs_t
	if unix.Statfs(p, &st) != nil || st.Type != unix.OVERLAYFS_SUPER_MAGIC {
		return false
	}
	var a, b unix.Stat_t
	return unix.Lstat(p, &a) == nil && unix.Lstat(filepath.Dir(p), &b) == nil && a.Dev != b.Dev
}

// unmountAll unmounts p until no overlay is mounted there. A mount still in
// use, by a process a turn left running, is detached: it goes once that
// process lets go of it.
func unmountAll(p string) error {
	for i := 0; i < 8 && mounted(p); i++ {
		if err := unix.Unmount(p, 0); err == unix.EBUSY {
			if err := unix.Unmount(p, unix.MNT_DETACH); err != nil {
				return err
			}
		} else if err != nil && err != unix.EINVAL {
			return err
		}
	}
	if mounted(p) {
		return errors.New("the probe could not be unmounted")
	}
	return nil
}

// isWhiteout: a character device 0/0, overlayfs's mark of a removed file.
func isWhiteout(fi fs.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && fi.Mode()&fs.ModeCharDevice != 0 && st.Rdev == 0
}

// opaque is opaqueIn of the folder p (the probe's own).
func opaque(p string) bool {
	rt, err := os.OpenRoot(p)
	if err != nil {
		return false
	}
	defer rt.Close()
	return opaqueIn(rt)
}

// opaqueIn says whether the upper folder dir hides what the snapshot holds
// there. Every mount takes userxattr (overlayOptions), so the mark is under
// user., whether the runner is root or in a user namespace. The mark is read
// from the open folder, never by its path.
func opaqueIn(dir *os.Root) bool {
	d, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer d.Close()
	b := make([]byte, 4)
	n, err := unix.Fgetxattr(int(d.Fd()), "user.overlay.opaque", b)
	return err == nil && n == 1 && b[0] == 'y'
}
