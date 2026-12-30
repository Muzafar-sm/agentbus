package runner

// Each agent's build and package cache on this machine (#848): one folder,
// <Config.Caches>/<key> (owndirs.AgentCacheDir), that every turn of the agent
// in the box uses, whatever session and folder it works in, so a build one
// session made is warm in the next. request is the one place that gives a turn
// its cache.
//
// It is named by the key the turn acts with (queue.Spec.AgentKey), never by the
// agent the job names: a command an agent hands over runs as no agent
// (queue/box.go) and acts with that agent's key, so it shares its agent's cache
// and no other's. The wall hides the runner's work folder and opens only the
// turn's own folders in it, so no turn reads or writes another key's cache.
//
// Several turns of an agent use it at once. cacheUse counts them, and what
// clears a cache holds it first (reclaimCache), so none goes under a turn. When
// a cache was last used is its folder's own change time, which the runner sets
// as each turn with it ends (markCacheUsed).

import (
	"context"
	"os"
	"path/filepath"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner/owndirs"
)

// cacheNotGone is why a removed agent's cache could not go. Fixed wording.
const cacheNotGone = "the agent's build cache could not be removed whole"

// markCacheUsed sets the last use of key's cache to now, when it has one. A
// time that cannot be set is logged; the folder's own change time then stands.
func (r *Runner) markCacheUsed(key string) {
	p := owndirs.AgentCacheDir(r.cfg.Caches, key)
	if p == "" {
		return
	}
	if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
		return
	}
	now := clock.Now()
	if err := os.Chtimes(p, now, now); err != nil {
		r.cfg.Logf("runner.disk_used cache=%s failed=%q", key, "the cache's last use could not be recorded")
	}
}

// cacheUsedAt is when key's cache was last used; the zero time when there is
// none.
func (r *Runner) cacheUsedAt(key string) time.Time {
	if fi, err := os.Lstat(filepath.Join(r.cfg.Caches, key)); err == nil {
		return fi.ModTime()
	}
	return time.Time{}
}

// reclaimCache is reclaimDisk of an agent's cache: under the tight mark, or
// idle for cacheIdle, and only when no turn that acts with its key runs.
func (r *Runner) reclaimCache(c candidate) (int64, bool) {
	key := c.cache
	name := "cache=" + key
	if !r.cacheUse.tryRemove(key) {
		r.diskKept(c, name, "a turn of the agent runs")
		return 0, false
	}
	defer r.cacheUse.leave(key)
	switch {
	case c.why == whyTight && !r.underTarget():
		r.diskKept(c, name, "the disk is back above its target")
		return 0, false
	case c.why == whyIdle && clock.Now().Sub(r.cacheUsedAt(key)) < cacheIdle:
		r.diskKept(c, name, "the cache was used within the day")
		return 0, false
	case c.why != whyTight && c.why != whyIdle:
		return 0, false
	}
	n, err := r.clearCache(key)
	if err != nil {
		r.cfg.Logf("runner.disk_clear kind=%s %s why=%s failed=%q", c.kind, name, c.why, "it could not be removed")
		return 0, false
	}
	r.cfg.Logf("runner.disk_cleared kind=%s %s bytes=%d why=%s", c.kind, name, n, c.why)
	return n, true
}

// clearCache removes key's cache and answers its bytes. The caller holds it
// (cacheUse).
func (r *Runner) clearCache(key string) (int64, error) {
	_, dev := r.workDisk()
	n, _ := diskBytes(owndirs.AgentCacheDir(r.cfg.Caches, key), dev)
	if err := owndirs.ClearAgentCache(r.cfg.Caches, key); err != nil {
		return 0, err
	}
	m := &r.meter
	m.mu.Lock()
	m.markDirty(key)
	m.mu.Unlock()
	return n, nil
}

// reclaimAgentCache removes the cache of the agent recorded removal d names,
// once no turn that acts with its key runs here. ok is false when the attempt
// was let go while it waited.
func (r *Runner) reclaimAgentCache(ctx context.Context, d *recorded) (ok bool) {
	key := d.removal.Key
	if owndirs.AgentCacheDir(r.cfg.Caches, key) == "" {
		return true
	}
	if !r.cacheUse.remove(ctx, d.stale, key) {
		return false
	}
	defer r.cacheUse.leave(key)
	n, err := r.clearCache(key)
	switch {
	case err != nil:
		d.done.fail(cacheNotGone)
	case n > 0:
		r.cfg.Logf("runner.disk_cleared kind=%s cache=%s agent=%s bytes=%d why=%s", queue.StorageCaches, key, d.removal.Agent, n, d.removal.Why)
	}
	return true
}
