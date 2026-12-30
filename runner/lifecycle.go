package runner

// The runner's disk lifecycle, always on (0.7.1 item 14, round 5; the
// design's "Disk lifecycle, always on", research/2026-12-21-runner-disk-
// management.md). Whatever the marks say, each storage step (storage.go: at
// start, after each job, once a probe interval) clears what has outlived its
// use:
//
//   - an agent's cache with no turn of the agent for cacheIdle;
//   - a session's run log not written for runLogAge.
//
// This file only picks candidates; each goes, or stays, by reclaimDisk
// (reclaim.go), which reads the facts again under the object's job lock.
// An agent's home and a session's home are never touched: a home can hold a
// conversation the record cannot rebuild (agy keeps its own in .gemini, and a
// vendor's resume state lives there), so the runner never removes one on its
// own. A home goes only on an archive or an agent's removal that control recorded
// (removals.go, TestOnlyReclaimRemoves). Nor is a copy a release before 0.7.7
// left, with its record, its temps and its cache: Copy is retired, and what it
// left is the person's to remove.

import (
	"context"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner/owndirs"
	"github.com/staysup/agentbus/workspace"
)

const (
	// cacheIdle is how long an agent goes with no turn before its cache does.
	// The rule is about use, never about the age of what is inside: an agent
	// that works each day keeps a warm cache, and one build after a day away
	// fills it again (72 s for this repository, measured 2026-12-28).
	cacheIdle = 24 * time.Hour
	// runLogAge is how long a session's run log goes unwritten before it
	// goes.
	runLogAge = 30 * 24 * time.Hour
)

// tidy is the always-on lifecycle: it picks the candidates that look due
// at now, and hands each to reclaimDisk.
func (r *Runner) tidy(ctx context.Context, now time.Time) {
	for _, key := range owndirs.AgentCaches(r.cfg.Caches) {
		if ctx.Err() != nil {
			return
		}
		if now.Sub(r.cacheUsedAt(key)) >= cacheIdle {
			r.reclaimDisk(ctx, candidate{kind: queue.StorageCaches, why: whyIdle, cache: key})
		}
	}
	if s := r.cfg.Storage; s.Logs != "" {
		for _, f := range r.oldLogs(s.Logs) {
			if ctx.Err() != nil {
				return
			}
			if f.session != "" && now.Sub(f.at) >= runLogAge {
				r.reclaimDisk(ctx, candidate{kind: queue.StorageLogs, why: whyAge, log: f})
			}
		}
	}
}

// copyKeyOf is the key of the line job waits in here, the one rule
// (workspace.KeyOf): its workspace, or its session for a legacy or hook job with
// no workspace. A removal names them in what it removes, and an agent's home is
// in no line.
func copyKeyOf(job queue.Job) workspace.CopyKey {
	if d := job.Spec.Remove; d != nil {
		return workspace.KeyOf(string(d.Workspace), d.Session)
	}
	return workspace.KeyOf(string(job.Spec.Workspace), job.Session)
}
