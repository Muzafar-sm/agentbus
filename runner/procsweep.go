package runner

// The process sweep from the record (0.6.16). Every turn and command this
// runner starts carries its tag (proctag): its turn id and workspace id in
// its environment. Its end stops what carries its turn (run.stopTagged). What
// a runner that stopped, or stopped answering, never ended is found here: the
// runner reads the tags of its machine's running processes, asks control
// which of their turns ended on it (POST /api/v0/runner/ended; the record is
// the only source of truth), and stops what still runs of those. It does so
// at start, which covers a restart, and every SweepEvery after.
//
// On Linux the runner runs in a user namespace it makes again at each
// start, from which no tag of another namespace can be read: its parent,
// outside it, reads them (proctag.Through, cmd/agentbus/userns_procs_linux.go).
// The saved trees need only /proc/<pid>/stat, which any namespace reads.
//
// The tag misses Apple's own programs on macOS, whose environment the kernel
// does not give back. The turns' saved process trees (run.SavedTree) are the
// second source into the same sweep: a saved tree still running is asked
// about with the tags, and ended once the record says its turn ended.

import (
	"context"
	"net/http"
	"slices"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// SweepEvery is how often the runner sweeps after its first sweep at start.
const SweepEvery = time.Minute

// sweepLoop sweeps at once, then every SweepEvery, until ctx ends. After
// each sweep it clears the turns' temp folders no process holds any more
// (run.Engine.ClearIdleTemps): one whose turn's process outlived a crash
// stays until the sweep has stopped it.
func (r *Runner) sweepLoop(ctx context.Context) {
	for {
		r.sweepEnded(ctx)
		r.reclaimDisk(ctx, candidate{kind: kindTurnTemps, why: whySwept})
		if !sleep(ctx, SweepEvery) {
			return
		}
	}
}

// sweepEnded stops what still runs of every turn the record says ended on
// this runner, and says how many processes it signalled. A turn this runner
// runs now is never swept, whatever control says: a job taken again after
// control answered is this runner's again. A control that does not know the
// route (older than 0.6.16) sweeps nothing.
func (r *Runner) sweepEnded(ctx context.Context) int {
	ps, _ := proctag.List() // none readable: the saved trees still count
	saved := r.savedTrees()
	// The turns some process still runs for (run.LiveTurns), the same
	// answer a clear of turns' temp folders reads, less the processes of a
	// turn this runner runs now.
	turns := run.LiveTurns(slices.DeleteFunc(ps, r.runsAny), saved)
	ended := map[string]bool{}
	for len(turns) > 0 {
		n := min(len(turns), queue.MaxSweepTurns)
		var rep jobs.EndedReply
		status, err := call(ctx, r.client(), r.cfg.Queue+"/api/v0/runner/ended", r.token, jobs.EndedAsk{Turns: turns[:n]}, &rep)
		if err != nil || status != http.StatusOK {
			for _, s := range saved {
				s.Keep() // what the load found is kept, whatever control says
			}
			return 0
		}
		for _, t := range rep.Ended {
			ended[t] = true
		}
		turns = turns[n:]
	}
	var stopped int
	for _, s := range saved {
		switch {
		case r.attemptForTurn(s.Turn) != nil: // taken again since it was read
		case ended[s.Turn]:
			s.End(CommandGrace)
			stopped++
		default:
			s.Keep()
		}
	}
	if len(saved) > 0 {
		r.cfg.Logf("runner.sweep saved=%d ended=%d", len(saved), stopped)
	}
	if len(ended) == 0 {
		return 0
	}
	st := proctag.Stop(func(p proctag.Proc) bool {
		if r.runsAny(p) {
			return false
		}
		for _, t := range append([]string{p.Turn}, p.Within...) {
			if ended[t] {
				return true
			}
		}
		return false
	}, CommandGrace)
	if st.Signalled > 0 {
		r.cfg.Logf("runner.sweep stopped=%d turns=%d left=%d", st.Signalled, len(ended), st.Left)
	}
	return st.Signalled
}

// runsAny says whether this runner runs p's turn, or a turn p runs inside, now.
func (r *Runner) runsAny(p proctag.Proc) bool {
	for _, t := range append([]string{p.Turn}, p.Within...) {
		if t != "" && r.attemptForTurn(t) != nil {
			return true
		}
	}
	return false
}

// sweepWorkspace stops every process that carries workspace's tag, before
// its copy is removed: nothing started in a copy outlives it (a server left
// running in a copy closed later, found 2026-12-10).
func (r *Runner) sweepWorkspace(workspace string) {
	if workspace == "" {
		return
	}
	if st := proctag.Stop(func(p proctag.Proc) bool { return p.Workspace == workspace }, CommandGrace); st.Signalled > 0 {
		r.cfg.Logf("runner.sweep workspace=%s stopped=%d left=%d", workspace, st.Signalled, st.Left)
	}
	for _, s := range r.savedTrees() {
		if s.Workspace == workspace {
			s.End(CommandGrace)
		}
	}
}

// savedTrees is the saved process trees of turns this runner does not run
// now (run.Engine.SavedTrees).
func (r *Runner) savedTrees() []*run.SavedTree {
	if r.cfg.Engine == nil {
		return nil
	}
	return r.cfg.Engine.SavedTrees(func(turn string) bool { return r.attemptForTurn(turn) != nil })
}

// treeDir is where a command's process tree is saved (run.Command.Trees).
func (r *Runner) treeDir() string {
	if r.cfg.Engine == nil {
		return ""
	}
	return r.cfg.Engine.TreeDir()
}
