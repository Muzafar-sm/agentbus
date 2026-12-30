package runner

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

const (
	rmWS      = "ws_0123456789abcdef"
	rmSession = "s_0123456789abcdef"
	rmAgent   = "a_0123456789abcdef"
)

// removeJob is a remove job as queue.Take hands it out, decided at seq.
func removeJob(seq int64, d queue.Removal) queue.Job {
	d.Event, d.Seq, d.Why = "evt_0123456789abcdef", seq, "person"
	j := queue.Job{ID: "job_d0d0d0d0d0d0d0d0", Kind: queue.KindRemove, Spec: queue.Spec{Remove: &d}}
	if d.Session != "" {
		j.Spec.Workspace = ids.WorkspaceID(rmWS)
		j.Workspace = &queue.Workspace{Kind: queue.WorkspaceCopy, Space: rmWS}
	}
	return j
}

func archiveJob(seq int64) queue.Job {
	return removeJob(seq, queue.Removal{Session: rmSession, Workspace: rmWS, Copy: true})
}

// turnAt is a turn of the session made at the record's place seq.
func turnAt(seq int64) queue.Job {
	return queue.Job{ID: "job_e0e0e0e0e0e0e0e0", Kind: queue.KindTurn, Session: rmSession, Spec: queue.Spec{Workspace: rmWS, RecordSeq: seq}}
}

func tried(r *Runner, job queue.Job) *attempt {
	return &attempt{r: r, job: job, cancel: make(chan struct{}), stale: make(chan struct{})}
}

// removalRig is a runner that holds the session's home, which a turn made at
// place 5 ran in, and the copy an older release left of its workspace. The
// removals name the copy as an older control queued them (archiveJob).
func removalRig(t *testing.T) (r *Runner, home string) {
	t.Helper()
	r, root := storageRunner(t)
	copies := filepath.Join(root, "work", "copies")
	copyAt(t, copies, rmWS, time.Now().Add(-48*time.Hour))
	if err := r.markRan(turnAt(5)); err != nil {
		t.Fatal(err)
	}
	return r, homeOf(t, root, rmSession)
}

func resultOf(t *testing.T, f queue.Finish) queue.Result {
	t.Helper()
	res, err := queue.ReadResult(f.Result)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func isThere(p string) bool { _, err := os.Lstat(p); return err == nil }

// An archive removes the session's home, and says so with its bytes. The copy its
// workspace had stays whole, though the job, as an older control queued it, names
// it, and the answer does not say it went. Done again it finds nothing, and is no
// failure.
func TestArchiveRemovesTheHomeAndLeavesTheCopy(t *testing.T) {
	r, home := removalRig(t)
	was := treeOf(t, r.cfg.Workdir)
	f, ok := r.removeWork(context.Background(), tried(r, archiveJob(9)))
	res := resultOf(t, f)
	got := res.Removed
	if !ok || f.Status != queue.Finished || got == nil || !got.Home || got.HomeBytes == 0 || got.Copy || got.CopyBytes != 0 {
		t.Fatalf("the removal ended %+v %+v", f, got)
	}
	if isThere(home) {
		t.Error("the home is still there")
	}
	f, _ = r.removeWork(context.Background(), tried(r, archiveJob(9)))
	if got := resultOf(t, f).Removed; f.Status != queue.Finished || got.Home || got.Copy {
		t.Errorf("the removal again: %+v %+v", f, got)
	}
	if now := treeOf(t, r.cfg.Workdir); now != was {
		t.Errorf("the copies changed:\n%s\nwas:\n%s", now, was)
	}
}

// An attempt that comes after the session was brought back and ran again
// removes nothing: the turn's place in the record is after the decision.
func TestLateRemovalLeavesASessionThatRanAgain(t *testing.T) {
	r, home := removalRig(t)
	if err := r.markRan(turnAt(12)); err != nil {
		t.Fatal(err)
	}
	// An older turn that ran after it, as the lane may order them, does not
	// move the place back.
	if err := r.markRan(turnAt(11)); err != nil {
		t.Fatal(err)
	}
	f, _ := r.removeWork(context.Background(), tried(r, archiveJob(11)))
	res := resultOf(t, f)
	if f.Status != queue.Finished || res.Removed.Home || res.Removed.Kept != homeUsedSince {
		t.Errorf("the late removal ended %+v %+v", f, res.Removed)
	}
	if !isThere(home) {
		t.Fatal("a late removal took the home of a session that ran again")
	}
	// The next archive, decided after that turn, takes it.
	if f, _ := r.removeWork(context.Background(), tried(r, archiveJob(13))); f.Status != queue.Finished || isThere(home) {
		t.Errorf("the next archive ended %+v, home there %v", f, isThere(home))
	}
}

// A place that cannot be read removes nothing, and says so.
func TestRemovalWithNoReadableOrderRemovesNothing(t *testing.T) {
	r, home := removalRig(t)
	write(t, r.orderPath(homeOrder(rmSession)), "not a number")
	f, _ := r.removeWork(context.Background(), tried(r, archiveJob(9)))
	if res := resultOf(t, f); f.Status != queue.Failed || res.Refused != homeOrderUnread {
		t.Errorf("the removal ended %+v", f)
	}
	if !isThere(home) {
		t.Error("the home was removed")
	}
}

// A turn that runs in the session's line keeps its home until it ends; then the
// removal that waited takes it. One let go while it waits takes nothing.
func TestRemovalWaitsForTheRunningTurn(t *testing.T) {
	r, home := removalRig(t)
	turn := tried(r, turnAt(5))
	release, ok := r.holdCopy(context.Background(), turn)
	if !ok {
		t.Fatal("the turn could not hold its copy")
	}
	gone := tried(r, archiveJob(9))
	close(gone.stale)
	if _, ok := r.removeWork(context.Background(), gone); ok {
		t.Fatal("a removal control let go of went on")
	}
	waits := tried(r, archiveJob(9))
	done := make(chan queue.Finish, 1)
	go func() { f, _ := r.removeWork(context.Background(), waits); done <- f }()
	testwait.Until(t, "the removal to join the copy's line", func() bool {
		r.copiesMu.Lock()
		defer r.copiesMu.Unlock()
		return len(r.copies[keyOf(t, rmWS)]) == 2
	})
	if !isThere(home) || len(done) != 0 {
		t.Fatal("the removal did not wait for the turn")
	}
	release()
	if f := testwait.Recv(t, "the removal to end", done); f.Status != queue.Finished {
		t.Fatalf("the removal ended %+v", f)
	}
	if isThere(home) {
		t.Error("the home is still there")
	}
}

// A removed agent's home goes with the runner's records of it, once no turn
// uses it. Another agent's stays, and so does a folder there that this runner
// did not make.
func TestAgentHomeRemoval(t *testing.T) {
	r, root := storageRunner(t)
	agents, made := filepath.Join(root, "work", "homes", "agents"), filepath.Join(root, "state", "homes-made", "agents")
	const other, planted = "a_1111111111111111", "a_2222222222222222"
	for _, a := range []string{rmAgent, other} {
		writeN(t, filepath.Join(agents, a, ".claude", "x.json"), 3000)
		writeN(t, filepath.Join(made, a), 1)
		writeN(t, filepath.Join(made, a+".claude.signed-in"), 1)
	}
	writeN(t, filepath.Join(agents, planted, "x"), 1)
	never := make(chan struct{})
	if !r.agentUse.use(context.Background(), never, rmAgent) {
		t.Fatal("the turn could not use its agent's home")
	}
	done := make(chan queue.Finish, 1)
	go func() {
		f, _ := r.removeWork(context.Background(), tried(r, removeJob(9, queue.Removal{Agent: rmAgent})))
		done <- f
	}()
	gone := tried(r, removeJob(9, queue.Removal{Agent: rmAgent}))
	close(gone.stale)
	if _, ok := r.removeWork(context.Background(), gone); ok || !isThere(filepath.Join(agents, rmAgent)) {
		t.Fatal("the home went while a turn uses it")
	}
	r.agentUse.leave(rmAgent)
	f := testwait.Recv(t, "the removal to end", done)
	if got := resultOf(t, f).Removed; f.Status != queue.Finished || !got.Home || got.HomeBytes == 0 {
		t.Errorf("the removal ended %+v %+v", f, got)
	}
	for _, p := range []string{filepath.Join(agents, rmAgent), filepath.Join(made, rmAgent), filepath.Join(made, rmAgent+".claude.signed-in")} {
		if isThere(p) {
			t.Errorf("%s is still there", p)
		}
	}
	r.removeWork(context.Background(), tried(r, removeJob(9, queue.Removal{Agent: planted})))
	for _, p := range []string{filepath.Join(agents, other), filepath.Join(made, other), filepath.Join(made, other+".claude.signed-in"), filepath.Join(agents, planted, "x")} {
		if !isThere(p) {
			t.Errorf("%s was removed", p)
		}
	}
}

// A remove job that names no decision of the record removes nothing.
func TestRemovalNeedsADecision(t *testing.T) {
	r, home := removalRig(t)
	for name, change := range map[string]func(*queue.Job){
		"no removal":       func(j *queue.Job) { j.Spec.Remove = nil },
		"no event":         func(j *queue.Job) { j.Spec.Remove.Event = "" },
		"no place":         func(j *queue.Job) { j.Spec.Remove.Seq = 0 },
		"session or agent": func(j *queue.Job) { j.Spec.Remove.Agent = rmAgent },
	} {
		job := archiveJob(9)
		change(&job)
		if f, ok := r.removeWork(context.Background(), tried(r, job)); !ok || f.Status != queue.Failed {
			t.Errorf("%s: %+v", name, f)
		}
	}
	r.reclaimDisk(context.Background(), candidate{kind: kindRecorded, recorded: &recorded{key: keyOf(t, rmWS), removal: queue.Removal{Session: rmSession, Workspace: rmWS, Copy: true}, done: &removalDone{}}})
	if !isThere(home) {
		t.Error("something was removed without a decision")
	}
}

// A removal's copy line is the one its session's turns stand in, whatever its
// own spec names (Agy review, P1): a machine the copy is not on gets none.
func TestRemovalHoldsItsSessionsLine(t *testing.T) {
	job := archiveJob(9)
	job.Spec.Workspace = ""
	if got, want := copyKeyOf(job), copyKeyOf(turnAt(5)); got != want {
		t.Errorf("the removal's line is %q, want the turn's %q", got, want)
	}
	if k := copyKeyOf(removeJob(9, queue.Removal{Agent: rmAgent})); !k.IsZero() {
		t.Errorf("an agent's removal holds the line %q, want none", k)
	}
}

// The scratch a removal names goes, whichever session's archive took it, and
// stays while control says another open session works in it, or once a turn made
// after the decision ran there. A later turn finds a scratch again.
func TestScratchRemoval(t *testing.T) {
	const child = "s_fedcba9876543210"
	rig := func(seq int64) (*Runner, string, queue.Job) {
		r, root := storageRunner(t)
		r.cfg.Scratch = filepath.Join(root, "work", "scratch")
		turn := queue.Job{Kind: queue.KindTurn, Session: child, Spec: queue.Spec{Workspace: rmSession, Scratch: rmSession, RecordSeq: seq}}
		if res := r.useScratch(tried(r, turn)); res != nil {
			t.Fatalf("no scratch: %+v", res)
		}
		if err := r.markRan(turn); err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(r.cfg.Scratch, rmSession)
		writeN(t, filepath.Join(dir, "f"), 5000)
		job := removeJob(9, queue.Removal{Session: child, Workspace: rmSession, Scratch: rmSession})
		job.Workspace = nil
		return r, dir, job
	}
	r, dir, job := rig(5)
	f, _ := r.removeWork(context.Background(), tried(r, job))
	if got := resultOf(t, f).Removed; f.Status != queue.Finished || !got.Scratch || got.ScratchBytes == 0 || isThere(dir) {
		t.Errorf("the last session's archive: %+v %+v, there %v", f, got, isThere(dir))
	}
	if res := r.useScratch(tried(r, queue.Job{Kind: queue.KindTurn, Session: child, Spec: queue.Spec{Scratch: rmSession}})); res != nil || !isThere(dir) {
		t.Errorf("a session brought back has no scratch to run in: %+v", res)
	}
	r, dir, job = rig(5)
	job.Spec.Remove.Shared = true
	f, _ = r.removeWork(context.Background(), tried(r, job))
	if got := resultOf(t, f).Removed; f.Status != queue.Finished || got.Scratch || !isThere(filepath.Join(dir, "f")) {
		t.Errorf("a shared scratch: %+v %+v", f, got)
	}
	r, dir, job = rig(12)
	f, _ = r.removeWork(context.Background(), tried(r, job))
	if got := resultOf(t, f).Removed; got.Scratch || got.Kept == "" || !isThere(filepath.Join(dir, "f")) {
		t.Errorf("a scratch used since: %+v %+v", f, got)
	}
}

// A turn refused at its setup leaves no empty scratch, since its session may go
// to another machine. One that holds a file stays.
func TestARefusedTurnLeavesNoEmptyScratch(t *testing.T) {
	r, root := storageRunner(t)
	r.cfg.Scratch = filepath.Join(root, "work", "scratch")
	at := tried(r, queue.Job{Kind: queue.KindTurn, Session: rmSession, Spec: queue.Spec{Workspace: rmSession, Scratch: rmSession}})
	dir := filepath.Join(r.cfg.Scratch, rmSession)
	for _, holds := range []bool{false, true} {
		if res := r.useScratch(at); res != nil {
			t.Fatalf("no scratch: %+v", res)
		}
		if holds {
			writeN(t, filepath.Join(dir, "f"), 10)
		}
		r.dropEmptyScratch(at)
		if isThere(dir) != holds {
			t.Errorf("holds a file %v: there %v", holds, isThere(dir))
		}
	}
	// A file in its place is refused, and stays.
	const other = "s_fedcba9876543210"
	at = tried(r, queue.Job{Kind: queue.KindTurn, Session: other, Spec: queue.Spec{Workspace: other, Scratch: other}})
	file := filepath.Join(r.cfg.Scratch, other)
	writeN(t, file, 10)
	if res := r.useScratch(at); res == nil || res.Refused != scratchNotOurs {
		t.Fatalf("a file as scratch: %+v", res)
	}
	r.dropEmptyScratch(at)
	if !isThere(file) {
		t.Error("the refused turn removed the file")
	}
}

// A scratch swapped for a link to an empty folder outside is not taken for an empty
// scratch: the link, its target and the scratch's mark all stay.
func TestAScratchSwappedForALinkIsLeft(t *testing.T) {
	r, _ := scratchRunner(t)
	at := tried(r, scratchTurnOf(rmSession, rmSession, 5))
	if res := r.useScratch(at); res != nil {
		t.Fatalf("no scratch: %+v", res)
	}
	dir, outside := filepath.Join(r.cfg.Scratch, rmSession), t.TempDir()
	mark := r.orderPath(scratchMark(rmSession))
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, dir); err != nil {
		t.Fatal(err)
	}
	r.dropEmptyScratch(at)
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link was removed: %v", err)
	}
	if !isThere(outside) || !isThere(mark) {
		t.Errorf("the folder outside there %v, the mark there %v", isThere(outside), isThere(mark))
	}
}

// scratchTurnOf is a turn of session in owner's scratch, made at the record's
// place seq.
func scratchTurnOf(session, owner string, seq int64) queue.Job {
	return queue.Job{Kind: queue.KindTurn, Session: session, Spec: queue.Spec{Workspace: ids.WorkspaceID(owner), Scratch: ids.SessionID(owner), RecordSeq: seq}}
}

// scratchRunner is a runner that makes scratches, as r after a restart too.
func scratchRunner(t *testing.T) (r, restarted *Runner) {
	t.Helper()
	r, root := storageRunner(t)
	r.cfg.Scratch = filepath.Join(root, "work", "scratch")
	return r, &Runner{cfg: r.cfg}
}

// A scratch that is gone, though no archive removed it, is not made again: the
// turn is refused, says the files are gone and what to do, for every session
// that works in it, each time, and after a restart. Put back, the turn runs.
func TestAScratchThatIsGoneIsSaid(t *testing.T) {
	const child = "s_fedcba9876543210"
	for name, take := range map[string]func(r *Runner) string{
		"the scratch":           func(r *Runner) string { return filepath.Join(r.cfg.Scratch, rmSession) },
		"every scratch":         func(r *Runner) string { return r.cfg.Scratch },
		"the whole work folder": func(r *Runner) string { return filepath.Dir(r.cfg.Scratch) },
	} {
		t.Run(name, func(t *testing.T) {
			r, restarted := scratchRunner(t)
			dir := filepath.Join(r.cfg.Scratch, rmSession)
			if res := r.useScratch(tried(r, scratchTurnOf(rmSession, rmSession, 5))); res != nil {
				t.Fatalf("a first turn: %+v", res)
			}
			writeN(t, filepath.Join(dir, "f"), 10)
			away := filepath.Join(t.TempDir(), "away")
			if err := os.Rename(take(r), away); err != nil {
				t.Fatal(err)
			}
			for i, session := range []string{rmSession, rmSession, child} {
				for _, on := range []*Runner{r, restarted} {
					at := tried(on, scratchTurnOf(session, rmSession, int64(6+i)))
					res := on.useScratch(at)
					if res == nil || res.Refused != scratchGone || res.Status != http.StatusGone {
						t.Fatalf("a turn of %s: %+v, want it refused", session, res)
					}
					on.dropEmptyScratch(at) // as its end does (finish)
					if isThere(dir) {
						t.Fatal("an empty scratch was made in its place")
					}
				}
			}
			if err := os.Rename(away, take(r)); err != nil {
				t.Fatal(err)
			}
			if res := r.useScratch(tried(r, scratchTurnOf(rmSession, rmSession, 9))); res != nil || !isThere(filepath.Join(dir, "f")) {
				t.Errorf("the scratch put back: %+v", res)
			}
		})
	}
}

// Every way a scratch can rightly not be there: its turn makes it and runs.
func TestAScratchNotMadeYetIsMade(t *testing.T) {
	const child = "s_fedcba9876543210"
	run := func(t *testing.T, r *Runner, job queue.Job) *attempt {
		t.Helper()
		if err := r.markRan(job); err != nil {
			t.Fatal(err)
		}
		at := tried(r, job)
		if res := r.useScratch(at); res != nil || !isThere(filepath.Join(r.cfg.Scratch, rmSession)) {
			t.Fatalf("the turn at %d is refused: %+v", job.Spec.RecordSeq, res)
		}
		return at
	}
	archive := func(t *testing.T, r *Runner, seq int64) {
		t.Helper()
		job := removeJob(seq, queue.Removal{Session: child, Workspace: rmSession, Scratch: rmSession})
		job.Workspace = nil
		if f, _ := r.removeWork(context.Background(), tried(r, job)); f.Status != queue.Finished {
			t.Fatalf("the archive: %+v", f)
		}
	}
	first, dir := scratchTurnOf(rmSession, rmSession, 5), func(r *Runner) string { return filepath.Join(r.cfg.Scratch, rmSession) }
	t.Run("a first turn that ended before it was made", func(t *testing.T) {
		r, restarted := scratchRunner(t)
		if err := r.markRan(first); err != nil {
			t.Fatal(err)
		}
		run(t, restarted, scratchTurnOf(rmSession, rmSession, 6))
	})
	t.Run("a first turn whose scratch could not be made", func(t *testing.T) {
		r, _ := scratchRunner(t)
		writeN(t, dir(r), 1)
		if res := r.useScratch(tried(r, first)); res == nil || res.Refused != scratchNotOurs {
			t.Fatalf("a file as scratch: %+v", res)
		}
		if err := os.Remove(dir(r)); err != nil {
			t.Fatal(err)
		}
		run(t, r, scratchTurnOf(rmSession, rmSession, 6))
	})
	t.Run("a turn refused at setup, which left none", func(t *testing.T) {
		r, _ := scratchRunner(t)
		r.dropEmptyScratch(run(t, r, first))
		if isThere(dir(r)) {
			t.Fatal("the refused turn left its scratch")
		}
		run(t, r, scratchTurnOf(rmSession, rmSession, 6))
	})
	t.Run("archived and opened again", func(t *testing.T) {
		r, restarted := scratchRunner(t)
		run(t, r, first)
		archive(t, r, 9)
		run(t, restarted, scratchTurnOf(rmSession, rmSession, 10))
	})
	t.Run("gone, then archived and opened again", func(t *testing.T) {
		r, _ := scratchRunner(t)
		run(t, r, first)
		if err := os.RemoveAll(dir(r)); err != nil {
			t.Fatal(err)
		}
		if res := r.useScratch(tried(r, first)); res == nil {
			t.Fatal("a scratch that is gone was made again")
		}
		archive(t, r, 9)
		run(t, r, scratchTurnOf(rmSession, rmSession, 10))
	})
}

// A scratch with no mark, such as one of an earlier release, or one whose
// removal was cut short, is used as it is and marked, so its loss is said. A
// refused turn that leaves its files leaves its mark too.
func TestAScratchThereIsMarked(t *testing.T) {
	r, _ := scratchRunner(t)
	dir := filepath.Join(r.cfg.Scratch, rmSession)
	writeN(t, filepath.Join(dir, "f"), 10)
	at := tried(r, scratchTurnOf(rmSession, rmSession, 5))
	if res := r.useScratch(at); res != nil {
		t.Fatalf("a scratch with no mark: %+v", res)
	}
	r.dropEmptyScratch(at)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if res := r.useScratch(tried(r, scratchTurnOf(rmSession, rmSession, 6))); res == nil || res.Refused != scratchGone {
		t.Fatalf("its loss is not said: %+v", res)
	}
}
