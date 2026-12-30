package owndirs

import (
	"encoding/binary"
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// userLocks are the flags Finder's Locked and chflags uchg set (and uappnd):
// a file or folder with one cannot be removed or renamed, whatever its mode.
const userLocks = unix.UF_IMMUTABLE | unix.UF_APPEND

// unlock clears the user's lock flags on p itself, a file or folder a turn wrote.
// It sets them by path with setattrlist and FSOPT_NOFOLLOW, never opening p,
// so a folder its mode keeps closed (chmod 0) is unlocked too, and a link put
// in p's place is changed itself, never what it points to. Nothing happens
// where p has none, or is not there.
func unlock(p string) {
	var st syscall.Stat_t
	if syscall.Lstat(p, &st) != nil || st.Flags&userLocks == 0 {
		return
	}
	al := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	buf := make([]byte, 4)
	binary.NativeEndian.PutUint32(buf, st.Flags&^userLocks)
	_ = unix.Setattrlist(p, &al, buf, unix.FSOPT_NOFOLLOW)
}

// unlockAt is unlock of the entry name of dir, looked up in dir only: a
// folder a turn swaps for a link on the way cannot lead it elsewhere, and a
// link at name is unlocked itself. It calls setattrlistat(2) (macOS 10.13),
// which x/sys does not wrap, on dir's own descriptor; a locked folder with
// its mode at 0 cannot be opened to unlock it by its own descriptor.
func unlockAt(dir *os.Root, name string) {
	var st syscall.Stat_t
	d, err := dir.Open(".")
	if err != nil {
		return
	}
	defer d.Close()
	fd := int(d.Fd())
	if unix.Fstatat(fd, name, (*unix.Stat_t)(unsafe.Pointer(&st)), unix.AT_SYMLINK_NOFOLLOW) != nil || st.Flags&userLocks == 0 {
		return
	}
	al := unix.Attrlist{Bitmapcount: unix.ATTR_BIT_MAP_COUNT, Commonattr: unix.ATTR_CMN_FLAGS}
	buf := make([]byte, 4)
	binary.NativeEndian.PutUint32(buf, st.Flags&^userLocks)
	n, err := unix.BytePtrFromString(name)
	if err != nil {
		return
	}
	_, _, _ = unix.Syscall6(unix.SYS_SETATTRLISTAT, uintptr(fd), uintptr(unsafe.Pointer(n)), uintptr(unsafe.Pointer(&al)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unix.FSOPT_NOFOLLOW))
}
