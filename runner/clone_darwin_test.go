package runner

import "golang.org/x/sys/unix"

// cloneFile makes dst a clone of src, which shares its blocks.
func cloneFile(src, dst string) error { return unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW) }
