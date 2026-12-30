package owndirs

import (
	"errors"
	"os"
	"path/filepath"
)

// An agent's cache is one folder on each runner, under the runner's work
// folder: every boxed turn of the agent keeps its build and
// package caches there (run's cacheEnv), whatever session and folder it works
// in. It is named by the key those turns act with (queue.Spec.AgentKey), which
// is its agent's own, one to one, and which a command an agent hands over
// carries too. It outlives every session, and the runner's disk
// step clears it (runner/lifecycle.go, runner/disk.go).

// ErrNotCache: the name is no id, or what is there is not a folder.
var ErrNotCache = errors.New("owndirs: only an agent's own cache is cleared")

// AgentCacheDir is where the cache of the turns that act with key is under
// dir, or "" for a name that is no id. It only names it: the turn that uses it
// makes it.
func AgentCacheDir(dir, key string) string {
	if dir == "" || !idName.MatchString(key) {
		return ""
	}
	return filepath.Join(dir, key)
}

// AgentCaches are the keys that have a cache under dir. Only a real folder
// named by an id is one; anything else there is not listed.
func AgentCaches(dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		if e.IsDir() && AgentCacheDir(dir, e.Name()) != "" {
			out = append(out, e.Name())
		}
	}
	return out
}

// ClearAgentCache removes key's cache under dir with everything in it. One
// already gone is no error; a link or a file in its place is left as it is.
// The caller holds the cache, so no turn uses it meanwhile.
func ClearAgentCache(dir, key string) error {
	p := AgentCacheDir(dir, key)
	if p == "" {
		return ErrNotCache
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		return ErrNotCache
	}
	return RemoveAll(p)
}
