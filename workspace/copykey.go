// Package workspace is the one key of a workspace's line, and a folder as a job
// names it.
package workspace

import "regexp"

// CopyKey is the one key of a workspace on its runner: of the line its jobs wait
// in, and of its files in the runner's own folder. It is the workspace's id, or
// the session's for a job with no workspace (hook or legacy traffic).
//
// Its field is unexported, so a plain string never passes for a key: KeyOf makes
// one from a job's workspace and session (TestCopyKeyIsBuiltInTwoPlaces holds
// that).
type CopyKey struct{ s string }

// KeyOf is the key of the workspace a job of workspace and session runs in: the
// workspace, or the session when the job names no workspace. It is the one
// rule; queue.CopyKey is it too.
func KeyOf(workspace, session string) CopyKey {
	if workspace != "" {
		return CopyKey{workspace}
	}
	return CopyKey{session}
}

// keyShape is the shape of a key the runner names a file or folder by.
var keyShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)

// String is the key as a name: a file's, a folder's, a log line's.
func (k CopyKey) String() string { return k.s }

// IsZero says k names no workspace.
func (k CopyKey) IsZero() bool { return k.s == "" }

// Named says k has the shape a file or folder may be named by.
func (k CopyKey) Named() bool { return keyShape.MatchString(k.s) }
