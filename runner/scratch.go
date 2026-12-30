package runner

// The scratch of a session with no working folder: where its turns run on this
// machine (owndirs.MakeScratch). Control names the session whose scratch it is
// (queue.Spec.Scratch); the sessions opened by asking from it share it, and
// their turns share one line (copyKeyOf), so one turn works in it at a time.

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner/owndirs"
)

const (
	noScratch      = "this runner keeps no scratch folders, so a session with no folder cannot run here"
	scratchNotMade = "the session's scratch folder could not be made on this machine, so the turn did not start"
	scratchUnread  = "this runner could not read in its state folder whether it had made the session's scratch folder, so the turn did not start. Check that the folder may be read, and send the turn again"
	scratchNotGone = "the session's scratch folder could not be removed whole"
	// scratchOrderUnread: an error of the system's can name a path, so the words are fixed.
	scratchOrderUnread = "this runner could not read which turns used the session's scratch, so the scratch was not removed"
	scratchNotOurs     = "something that is not a folder is where the session's scratch folder goes on this machine, so the turn did not start"
	scratchAsFolder    = "the folder is a session's scratch on this machine, or inside one, and this turn runs with no box: what a boxed agent left there, such as a git hook, would run outside the box. " +
		"Run it in the box, or work in a folder outside the runner's scratch folders"
	// scratchGone names no path: the reason goes to control's record.
	scratchGone = "the session's scratch folder and the files in it are gone from this machine, so the turn did not start. " +
		"No empty one was made in its place, because the session's earlier turns count on those files. " +
		"If the folder can be put back, put it back and send the turn again. " +
		"To go on without the files, start a new session, or archive this one and every other session that works in its scratch, then send to it again: its next turn starts in an empty scratch. " +
		"If the runner's whole work folder is gone, restart the runner first"
	scratchUsedLate = "the scratch folder stays: a turn asked for after this was decided has used it"
)

// scratchMark is the runner's record that it made owner's scratch and has not
// removed it since, a file of orderFolder: in the state folder, so it does not go
// with the work folder. It is written once the scratch is there, never before, so
// a turn that ended before its scratch was made leaves none. The runner takes it
// away just before it removes the scratch itself (reclaimScratch,
// dropEmptyScratch): one cut short between the two leaves a scratch with no mark,
// which the next turn marks again, never a mark with no scratch. So a mark whose
// scratch is missing always means that something else took the scratch.
func scratchMark(owner string) string { return "scratch." + owner }

// useScratch puts the attempt in its session's scratch, made on first use. One
// this runner made that is gone, though no archive removed it, is never made
// again, empty, as if its files were there: the turn is refused and says so.
func (r *Runner) useScratch(at *attempt) *queue.Result {
	if r.cfg.Scratch == "" {
		return &queue.Result{Refused: noScratch, Status: http.StatusServiceUnavailable}
	}
	owner := string(at.job.Spec.Scratch)
	mark := ""
	if dir := owndirs.ScratchDir(r.cfg.Scratch, owner); dir != "" {
		mark = r.orderPath(scratchMark(owner))
		if _, err := os.Lstat(dir); mark != "" && errors.Is(err, fs.ErrNotExist) {
			switch _, err := os.Lstat(mark); {
			case err == nil:
				r.cfg.Logf("runner.scratch job=%s refused=%q", at.job.ID, "the scratch is gone from this machine")
				return &queue.Result{Refused: scratchGone, Status: http.StatusGone}
			case !errors.Is(err, fs.ErrNotExist):
				return &queue.Result{Refused: scratchUnread, Status: http.StatusInternalServerError}
			}
		}
	}
	dir, err := owndirs.MakeScratch(r.cfg.Scratch, owner)
	switch {
	case errors.Is(err, owndirs.ErrNotScratch):
		return &queue.Result{Refused: scratchNotOurs, Status: http.StatusConflict}
	case err != nil:
		r.cfg.Logf("runner.scratch job=%s failed=%q", at.job.ID, "it could not be made")
		return &queue.Result{Refused: scratchNotMade, Status: http.StatusInternalServerError}
	}
	at.folder = dir
	if markScratch(mark) != nil {
		return &queue.Result{Refused: notMarked, Status: http.StatusInternalServerError}
	}
	return nil
}

// markScratch writes the mark at path, a scratchMark, unless it is there. ""
// is a runner that keeps no state folder.
func markScratch(path string) error {
	if path == "" {
		return nil
	}
	if _, err := os.Lstat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, nil, 0o600)
}

// inScratch says folder, by its real path, is in this runner's folder of
// scratches. A job placed in a scratch by its session never asks (prepare): this
// is a scratch named as a person's folder, by its path or through a link, where
// control's mark of a boxed scratch (queue's scratchBoxed) is not seen. So a job
// with no box is refused there (useFolder), read as each one starts.
func (r *Runner) inScratch(folder string) bool { return within(r.cfg.Scratch, folder) }

// within says folder, by its real path, is dir or in it: a folder of this
// runner's own, "" for none.
func within(dir, folder string) bool {
	if dir == "" {
		return false
	}
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return false // nothing was made there
	}
	real, err := filepath.EvalSymlinks(folder)
	return err == nil && strings.HasPrefix(real+string(filepath.Separator), root+string(filepath.Separator))
}

// dropEmptyScratch removes the scratch this attempt was put in (useScratch) when
// nothing is in it, as its turn is refused at setup: control may then send the
// session to another machine (queue, unpinScratch), and nothing would come back
// for the folder here. An attempt refused its place, a file's or a link's, was put
// in none, and what is there stays.
func (r *Runner) dropEmptyScratch(at *attempt) {
	if at.job.Spec.Scratch == "" || at.folder == "" {
		return
	}
	// Looked at first, so a scratch that holds files never loses its mark, not
	// even for the moment a stop could fall in.
	if !emptyScratch(r.cfg.Scratch, string(at.job.Spec.Scratch)) {
		return
	}
	mark := r.orderPath(scratchMark(string(at.job.Spec.Scratch)))
	if mark != "" {
		if err := os.Remove(mark); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return // the scratch stays with its mark
		}
	}
	if os.Remove(at.folder) != nil { // it refuses a folder that holds anything
		_ = markScratch(mark) // one that fails is written by the next turn
	}
}

// emptyScratch says owner's scratch in folder root is there and holds nothing. It
// is read through a root on the runner's own folder, so a link left at its name
// leads nowhere outside.
func emptyScratch(root, owner string) bool {
	rt, err := os.OpenRoot(root)
	if err != nil {
		return false
	}
	defer rt.Close()
	d, err := rt.Open(owner)
	if err != nil {
		return false
	}
	defer d.Close()
	_, err = d.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// reclaimScratch removes the scratch recorded removal d names, when no turn made
// after d ran in it. Control names it with the archive of any session that works
// in it, and says Shared while one is open (queue, decideShared). The caller,
// reclaimRecorded, holds the line its turns run in, so none is running.
func (r *Runner) reclaimScratch(d *recorded) {
	owner := string(d.removal.Scratch)
	dir := owndirs.ScratchDir(r.cfg.Scratch, owner)
	if dir == "" || d.removal.Shared {
		return
	}
	n, _ := diskBytes(dir, 0)
	switch last, err := r.ranAt(copyOrder(d.key)); {
	case err != nil:
		d.done.fail(scratchOrderUnread)
		return
	case last > d.removal.Seq:
		if n > 0 {
			d.done.keep(scratchUsedLate)
		}
		return
	}
	// What its turns left running is stopped first.
	r.sweepWorkspace(d.key.String())
	if err := os.Remove(r.orderPath(scratchMark(owner))); err != nil && !errors.Is(err, fs.ErrNotExist) {
		d.done.fail(scratchNotGone)
		return
	}
	there, err := owndirs.RemoveScratch(r.cfg.Scratch, owner)
	if err != nil {
		d.done.fail(scratchNotGone)
		return
	}
	_ = os.Remove(r.orderPath(copyOrder(d.key))) // the next turns there write their own
	if there {
		d.done.files.Scratch, d.done.files.ScratchBytes = true, n
	}
}
