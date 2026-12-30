package runner

// Remove jobs: what an archived session, or an agent the person removed (its
// home and its cache), holds on this machine goes (queue/remove.go). Control
// decided it, by an event of its record the job names; this runner never decides one. The removal itself
// is reclaimDisk's, as every removal of the runner's is (reclaimRecorded).
//
// The order is the record's. Every turn carries the record's place it was made
// at (queue.Spec.RecordSeq), and markRan keeps the latest that ran in each home
// and copy here, before the turn starts. A removal decided at an earlier place
// than that removes nothing, so an attempt that comes late, or twice, never
// takes what a session brought back since is using. No clock is read.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/workspace"
)

// orderFolder is the folder in the runner's state that keeps, by session home
// ("s.<session>") and by copy ("c.<key>"), the record's place of the latest
// turn that ran there. The marks of the scratches this runner made are beside
// them (scratchMark).
const orderFolder = "record-order"

// orderPath is the file of name in orderFolder, or "" when the runner keeps no
// state folder.
func (r *Runner) orderPath(name string) string {
	if s := r.cfg.Storage; s != nil && s.State != "" {
		return filepath.Join(s.State, orderFolder, name)
	}
	return ""
}

func homeOrder(session string) string        { return "s." + session }
func copyOrder(key workspace.CopyKey) string { return "c." + key.String() }

// ranAt is the record's place of the latest turn that ran in name's home or
// copy: 0 when none did, or only turns of a control or a runner before 0.7.2.
func (r *Runner) ranAt(name string) (int64, error) {
	p := r.orderPath(name)
	if p == "" {
		return 0, errors.New("runner: no state folder")
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
}

// markRan keeps turn job's place in the record for the session's home and the
// copy it runs in, before it starts. The turn holds the copy's line, and so
// does whatever removes either.
func (r *Runner) markRan(job queue.Job) error {
	if job.Spec.RecordSeq == 0 || r.orderPath("") == "" {
		return nil
	}
	var names []string
	session := job.Session
	if session == "" {
		session = string(job.Spec.Session)
	}
	if run.SessionShape.MatchString(session) {
		names = append(names, homeOrder(session))
	}
	if key := copyKeyOf(job); key.Named() {
		names = append(names, copyOrder(key))
	}
	for _, n := range names {
		was, err := r.ranAt(n)
		if err == nil && was >= job.Spec.RecordSeq {
			continue // the lane runs the person's turns ahead of others
		}
		p := r.orderPath(n)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p+".new", []byte(strconv.FormatInt(job.Spec.RecordSeq, 10)), 0o600); err != nil {
			return err
		}
		if err := os.Rename(p+".new", p); err != nil {
			return err
		}
	}
	return nil
}

// notMarked is why a turn did not start: its place could not be written, so a
// removal could not be told from one decided after it.
const notMarked = "this runner could not write to its state folder, so the turn did not start. Check that its disk has room and that the folder may be written, and send the turn again"

// uses counts the turns that use each folder several turns share on this
// runner, and lets a removal of one wait until none does: an agent's own home,
// by the agent, and an agent's cache, by the key its turns act with.
type uses[K comparable] struct {
	mu sync.Mutex
	n  map[K]int
	// free is closed when the folder's last turn ends, or its removal does.
	free map[K]chan struct{}
}

// removing is the count of a folder that is being removed.
const removing = -1

// change changes k's count when may says it can. When it cannot, it answers
// what closes once the folder is free.
func (u *uses[K]) change(k K, may func(n int) (int, bool)) (free <-chan struct{}, ok bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.n == nil {
		u.n, u.free = map[K]int{}, map[K]chan struct{}{}
	}
	n, ok := may(u.n[k])
	if !ok {
		return u.free[k], false
	}
	if u.free[k] == nil {
		u.free[k] = make(chan struct{})
	}
	u.n[k] = n
	return nil, true
}

// take is change that waits for the folder to be free; it says false when stop
// closed or ctx ended first.
func (u *uses[K]) take(ctx context.Context, stop <-chan struct{}, k K, may func(n int) (int, bool)) bool {
	for {
		free, ok := u.change(k, may)
		if ok {
			return true
		}
		select {
		case <-free:
		case <-stop:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// leave ends one use of k, a turn's or a removal's.
func (u *uses[K]) leave(k K) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.n[k]--; u.n[k] <= 0 {
		close(u.free[k])
		delete(u.n, k)
		delete(u.free, k)
	}
}

// use is a turn's use of k, until leave.
func (u *uses[K]) use(ctx context.Context, stop <-chan struct{}, k K) bool {
	return u.take(ctx, stop, k, func(n int) (int, bool) { return n + 1, n != removing })
}

// unused is a removal's hold of k when no turn uses it now.
func unused(n int) (int, bool) { return removing, n == 0 }

// remove is a removal's hold of k once no turn uses it, until leave.
func (u *uses[K]) remove(ctx context.Context, stop <-chan struct{}, k K) bool {
	return u.take(ctx, stop, k, unused)
}

// tryRemove is remove without waiting: false while a turn uses k.
func (u *uses[K]) tryRemove(k K) bool {
	_, ok := u.change(k, unused)
	return ok
}

// recorded is a removal control recorded, for reclaimDisk: the decision and the
// attempt's own stop. done is what reclaimDisk did of it. A copy is no part of
// one: a removal an older control queued may say so (Removal.Copy), and the copy
// stays.
type recorded struct {
	removal queue.Removal
	key     workspace.CopyKey // the workspace's line, empty for an agent's
	stale   <-chan struct{}
	done    *removalDone
}

// removalDone is what became of a recorded removal: what went, and why
// something could not (fixed wording). left: it was let go before it began,
// since the attempt is no longer current or the runner stops.
type removalDone struct {
	files  queue.RemovedFiles
	failed string
	left   bool
}

// fail and keep add why the scratch or the home could not go, or stays: each is
// said, and neither hides the other's.
func (d *removalDone) fail(why string) { d.failed = joinWhy(d.failed, why) }
func (d *removalDone) keep(why string) { d.files.Kept = joinWhy(d.files.Kept, why) }

func joinWhy(was, why string) string {
	if was == "" {
		return why
	}
	return was + "; " + why
}

// removeWork does a remove job. ok is false when it was let go: control hands
// the job out again.
func (r *Runner) removeWork(ctx context.Context, at *attempt) (f queue.Finish, ok bool) {
	d := at.job.Spec.Remove
	if d == nil || d.Event == "" || d.Seq <= 0 || (d.Session == "") == (d.Agent == "") {
		return queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
			Result: mustJSON(queue.Result{Refused: "the job names no decision of the record, so nothing was removed", Status: http.StatusBadRequest})}, true
	}
	var done removalDone
	r.reclaimDisk(ctx, candidate{kind: kindRecorded, why: d.Why, recorded: &recorded{removal: *d, key: copyKeyOf(at.job), stale: at.stale, done: &done}})
	if done.left {
		return queue.Finish{}, false
	}
	// The report's list of agent homes shows the removal (homelogins.go).
	if d.Agent != "" && r.homeKick != nil {
		select {
		case r.homeKick <- struct{}{}:
		default:
		}
	}
	res := queue.Result{Removed: &done.files}
	if done.failed == "" {
		return queue.Finish{Status: queue.Finished, Result: mustJSON(res)}, true
	}
	res.Refused, res.Status = done.failed, http.StatusInternalServerError
	return queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: json.RawMessage(mustJSON(res))}, true
}
