// Package owndirs is the folders a runner makes for itself under its work
// folder: a session's scratch and an agent's cache. A turn writes in them, so
// their removal follows no link a turn left.
package owndirs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
)

// A session's scratch is a folder of its own under the runner's work folder,
// for a session with no working folder. It is made on first use and goes with the last open session that works in it. Whether one that is not
// there was made before is the runner's to know (runner/scratch.go).

// idName is a name the runner gives a folder: an id. It never starts with a dot.
var idName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// ErrNotScratch: what is at a scratch's name is not a folder this package made.
var ErrNotScratch = errors.New("owndirs: the scratch folder's place holds something else")

// ScratchDir is where session's scratch is under dir, or "" for a name that is
// no id. It only names it.
func ScratchDir(dir, session string) string {
	if dir == "" || !idName.MatchString(session) {
		return ""
	}
	return filepath.Join(dir, session)
}

// MakeScratch makes session's scratch under dir when it is not there, private to
// the runner's user, and answers it. A link or a file in its place is refused,
// never followed.
func MakeScratch(dir, session string) (string, error) {
	p := ScratchDir(dir, session)
	if p == "" {
		return "", ErrNotScratch
	}
	for _, d := range []string{dir, p} {
		if err := os.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", err
		}
		if fi, err := os.Lstat(d); err != nil {
			return "", err
		} else if !fi.IsDir() {
			return "", ErrNotScratch
		}
	}
	return p, nil
}

// RemoveScratch removes session's scratch under dir with everything in it, and
// says whether one was there. A link in it goes as a link; what it points to
// stays.
func RemoveScratch(dir, session string) (there bool, err error) {
	p := ScratchDir(dir, session)
	if p == "" {
		return false, nil
	}
	if _, err := os.Lstat(p); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return true, RemoveAll(p)
}
