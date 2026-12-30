//go:build !darwin

package owndirs

import "os"

// unlock is macOS only: Linux's immutable attribute needs root.
func unlock(string) {}

func unlockAt(*os.Root, string) {}
