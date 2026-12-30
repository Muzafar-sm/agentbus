package run

import (
	"errors"
	"syscall"
	"time"

	"github.com/staysup/agentbus/proctag"
)

// The tag's half of an end (ending). A process that left the tree, by setsid
// and the loss of its parent within one poll, still carries the turn's tag
// (proctag.Turn). A process that cleared its own environment is the tree's to
// catch, which is why both run. A process of a turn run by an AgentBus this
// turn started (a scratch up) is this turn's too (proctag.Nested).

// tagPoll is how often stopTagged reads the tagged processes again.
const tagPoll = 50 * time.Millisecond

// listWait is how long after the deadline the listings of an end may still
// take, all of them together (finish). One that does not answer, as when the
// parent that reads for a runner in a namespace is paused, is waited for until
// then: it may answer in time to stop what is left.
const listWait = 5 * time.Second

// listTries is how often a listing that fails at once is made before the end
// takes it as failed. A few, since a failure can pass; no more, since where
// processes can never be listed each end pays for them.
const listTries = 3

// errUnlisted: the end's listings have had their time. Fixed wording.
var errUnlisted = errors.New("run: the processes were not listed in time")

// list is d.listed, tried again when it fails, until d.unlisted closes.
func (d *ending) list() ([]proctag.Proc, error) {
	type listing struct {
		ps  []proctag.Proc
		err error
	}
	for try := 1; ; try++ {
		got := make(chan listing, 1)
		go func() {
			ps, err := d.listed()
			got <- listing{ps, err}
		}()
		select {
		case l := <-got:
			if l.err == nil || try == listTries {
				return l.ps, l.err
			}
		case <-d.unlisted:
			return nil, errUnlisted
		}
		time.Sleep(tagPoll)
	}
}

// warnWhileRunning is warnTagged, again after each poll of the tree while the
// child runs: a process that starts once the end has begun and leaves the tree
// gets its SIGTERM as well. Once the child has exited, finish looks. It gives
// up when the processes cannot be listed.
func (d *ending) warnWhileRunning(killAt time.Time) {
	for {
		if _, err := d.warnTagged(killAt); err != nil || d.turn == "" {
			return
		}
		select {
		case <-d.exited:
			return
		case <-d.tree.polled:
		}
	}
}

// warnTagged sends SIGTERM to each process that carries the turn's tag and is
// not in its tree, once: the tree signals its own. It logs their pids before
// it signals them, and returns the tagged processes that run, the tree's too,
// with those a listing before found that have not ended (proctag.Seen).
// An error says they could not be listed, which is not that none runs.
func (d *ending) warnTagged(killAt time.Time) (running []proctag.Proc, err error) {
	if d.turn == "" {
		return nil, nil
	}
	d.tagMu.Lock()
	defer d.tagMu.Unlock()
	if d.over {
		return nil, nil
	}
	ps, err := d.list()
	if err != nil {
		return nil, err
	}
	for _, p := range ps {
		if p.Of(d.turn) {
			running = append(running, p)
		}
	}
	running = d.seen.With(running)
	if len(running) > 0 {
		// Read after the listing, so a process the tree can find is the tree's
		// to signal, even one that started a moment ago.
		d.tree.termNew()
	}
	proctag.ParentsFirst(running)
	var pids []int
	var found []proctag.Proc
	for _, p := range running {
		if start, ok := d.warned[p.PID]; (ok && start == p.Start) || d.tree.has(p.PID, p.Start) {
			continue
		}
		d.warned[p.PID] = p.Start
		pids, found = append(pids, p.PID), append(found, p)
	}
	if len(pids) > 0 {
		d.logf("run.term %s kill_at=%s pids=%s", d.who, logInstant(killAt), pidList(pids))
		for _, p := range found {
			_ = p.Signal(syscall.SIGTERM) // not to a process that took the pid since
		}
	}
	return running, nil
}

// stopTagged waits until no process carries the turn's tag, and every one that
// did has ended, and sends
// SIGKILL at killAt to every one that still does, also one started since,
// each named on a run.kill line before its first. It sends it again every
// tagPoll, for proctag.KillWait at most: what is left then is stuck in the
// kernel. It logs how many the tag stopped, how many are left, and killAt as
// due, when there were any.
//
// When the processes cannot be listed it cannot say that none is left, and
// says that instead, on a run.unswept line. The runner's own sweep then looks
// for the turn's tag again: at start, and every minute (runner.sweepLoop).
func (d *ending) stopTagged(killAt time.Time) {
	stopped := map[int]int64{}
	left := 0
	var giveUp time.Time
	var unread error
	for {
		running, err := d.warnTagged(killAt)
		if unread = err; err != nil || len(running) == 0 {
			break
		}
		if now := time.Now(); !now.Before(killAt) {
			if giveUp.IsZero() {
				giveUp = now.Add(proctag.KillWait)
			} else if !now.Before(giveUp) {
				left = len(running)
				break
			}
			for _, p := range running {
				if start, ok := stopped[p.PID]; !ok || start != p.Start {
					stopped[p.PID] = p.Start
					d.logKill(killAt, []int{p.PID})
				}
				_ = p.Signal(syscall.SIGKILL)
			}
		}
		time.Sleep(tagPoll)
	}
	d.tagMu.Lock()
	d.over = true
	for pid, start := range d.warned {
		stopped[pid] = start
	}
	d.tagMu.Unlock()
	if unread != nil {
		d.logf("run.unswept %s due=%s: the processes could not be listed, so one that left the process tree may still run; the runner's sweep looks for it again", d.who, logInstant(killAt))
		return
	}
	if len(stopped) > 0 {
		d.logf("run.sweep %s stopped=%d left=%d due=%s", d.who, len(stopped), left, logInstant(killAt))
	}
}
