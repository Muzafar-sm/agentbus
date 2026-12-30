package settings

// Files is the store of one data folder: permissions.toml, read fresh on every call, so an edit by hand applies to the next turn
// without a restart. No service uses it: tests do.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// Files keeps the settings as files in a data folder.
type Files struct {
	dir string
}

// NewFiles is the store of the data folder dir.
func NewFiles(dir string) *Files { return &Files{dir: dir} }

// noFile is the version of a file that is not there.
const noFile Version = "none"

// What a turn's refusal says of each file.
const (
	policyWhere = "the permissions file " + PolicyFile + " in the data folder"
	policyFix   = "Fix the file, or remove it for the defaults"
)

// Protected are the data folder's own files.
func (f *Files) Protected() []string { return protected(f.dir) }

// Policy reads permissions.toml. A missing file is every default.
func (f *Files) Policy() (Policy, Version, error) {
	b, v, err := readFile(filepath.Join(f.dir, PolicyFile))
	if err != nil {
		return Policy{}, v, &Error{Setting: "permissions", Where: policyWhere, Why: err.Error(), Fix: policyFix}
	}
	p, err := ParsePolicy(b)
	if err != nil {
		return Policy{}, v, &Error{Setting: "permissions", Where: policyWhere, Why: err.Error(), Fix: policyFix}
	}
	return p, v, nil
}

// readFile reads path and its version. A missing file is no bytes at
// version noFile. The error says what is wrong in words of its own and never
// names the path. Its version is "" when nothing could be read.
func readFile(path string) ([]byte, Version, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// A symlink whose target is gone is not a missing file: the person
		// meant a policy, and it is not there (found in review).
		if _, lerr := os.Lstat(path); lerr == nil {
			return nil, "", errors.New("it is a link to a file that does not exist")
		}
		return nil, noFile, nil
	}
	if err != nil {
		return nil, "", errors.New("it could not be read")
	}
	return b, versionOf(b), nil
}

// versionOf names the bytes b.
func versionOf(b []byte) Version {
	sum := sha256.Sum256(b)
	return Version(hex.EncodeToString(sum[:16]))
}
