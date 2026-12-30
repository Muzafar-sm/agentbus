package runner

// The runner manages its own disk (0.7.1 item 14, slice 1; his decisions
// 2026-12-21, research/2026-12-21-runner-disk-management.md). Before each
// walk of its folder (storage.go) the runner reads its disk against two
// marks worked out from the disk's size:
//
//   - tight, under 15% of the disk or 20 GB free, whichever is less: it
//     clears what rebuilds itself, in this order, until free space is back
//     above the tight mark plus 5% of the disk: what no live turn holds in
//     its folder of turns' temp folders, then the caches of agents with no
//     running turn (cache.go), least recently used first,
//     then its store's free pages while it runs no job, then its rotated
//     service logs, oldest first, never one it writes now (his word,
//     2026-12-21). A session's run log is never cleared to make room: it
//     is not rebuildable, and goes by its age alone (lifecycle.go);
//   - full, under 5% of the disk or 5 GB, whichever is less: as tight, and
//     its report says taking is false, so control hands it no new turn.
//     Turns already running carry on.
//
// An agent's next turn makes its cache again. A copy a release before 0.7.7
// left, homes, the record,
// and anything outside the runner's folder are never touched; what else uses
// the disk is reported as outside_bytes. The runner logs each thing it
// cleared and reports the bytes (freed_bytes). Control only reads the
// report (his rule of 2026-12-03).
//
// As kubelet and BuildKit do: marks from the machine's own size, a gap
// between where clearing starts and where it stops, and only what is
// finished or rebuilds itself goes. Unlike them, nothing that may hold the
// only copy of someone's work is ever removed.

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner/owndirs"
)

// The marks, as shares of the disk and caps in bytes: each mark is the
// share or the cap, whichever is less, so a small disk (a VM's 30 GB) is
// not full at once, and a large one does not keep 15% of itself idle.
const (
	tightShare = 15 // percent
	tightCap   = 20_000_000_000
	fullShare  = 5 // percent
	fullCap    = 5_000_000_000
	// roomShare is how far above the tight mark clearing goes once it
	// starts, as a share of the disk: a gap, so one turn's writes do not
	// start it again at once.
	roomShare = 5 // percent
)

// marksFor is the tight and full marks of a disk of total bytes.
func marksFor(total int64) (tight, full int64) {
	return min(total*tightShare/100, tightCap), min(total*fullShare/100, fullCap)
}

// diskReading is one reading of the runner's disk against its marks. read
// is false when the disk could not be read: no state, and turns are taken.
type diskReading struct {
	read                bool
	free, total, used   int64
	tightMark, fullMark int64
	state               string
}

// readDisk reads the disk that holds the runner's state folder, or the
// test's free space in place of its own (Storage.TestFree), against the
// marks of its size.
func (r *Runner) readDisk() diskReading {
	s := r.cfg.Storage
	free, total, used, err := diskOf(s.State)
	if err != nil {
		return diskReading{}
	}
	if s.TestFree != nil {
		f, err := s.TestFree()
		if err != nil {
			return diskReading{}
		}
		free, used = f, max(total-f, 0)
	}
	d := diskReading{read: true, free: free, total: total, used: used}
	d.tightMark, d.fullMark = marksFor(total)
	switch {
	case free < d.fullMark:
		d.state = queue.DiskFull
	case free < d.tightMark:
		d.state = queue.DiskTight
	default:
		d.state = queue.DiskOK
	}
	return d
}

// diskBook is what the runner keeps of its disk across walks: the bytes it
// cleared since it started, by storage kind, and the last state it logged.
// The storage loop writes it and the report reads it, from different
// goroutines, so mu guards every read and write (Codex review of round 5,
// P2).
type diskBook struct {
	mu    sync.Mutex
	freed map[string]int64
	state string
}

// freedOf is the bytes of kind cleared so far.
func (b *diskBook) freedOf(kind string) int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.freed[kind]
}

// add counts bytes of kind as cleared.
func (b *diskBook) add(kind string, bytes int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.freed == nil {
		b.freed = map[string]int64{}
	}
	b.freed[kind] += bytes
}

// makeRoom clears what rebuilds itself, in the order the file's comment
// gives, until the disk is back above the tight mark plus roomShare of the
// disk, and answers the disk as it reads after.
func (r *Runner) makeRoom(ctx context.Context, d diskReading) diskReading {
	target := d.tightMark + d.total*roomShare/100
	enough := func() bool {
		d = r.readDisk()
		return !d.read || d.free >= target
	}
	var cleared int64
	clear := func(kind string, bytes int64) {
		r.disk.add(kind, bytes)
		cleared += bytes
	}
	// First what a turn's end left in the runner's folder of turns' temp
	// folders: no live turn holds it (run.Engine.ClearIdleTemps). Only what
	// is on the tight disk, the state folder's (readDisk), counts as freed,
	// as storage.go counts only the work folder's.
	if r.cfg.Engine != nil && !enough() {
		var dev uint64
		if fi, err := os.Lstat(r.cfg.Storage.State); err == nil {
			dev = devOf(fi)
		}
		if n, ok := r.reclaimDisk(ctx, candidate{kind: kindTurnTemps, why: whyTight, measure: measureOn(dev)}); ok && n > 0 {
			cleared += n
			r.cfg.Logf("runner.disk_cleared kind=%s bytes=%d", queue.StorageTemps, n)
		}
	}
	type usedAt struct {
		candidate
		at time.Time
	}
	var caches []usedAt
	for _, key := range owndirs.AgentCaches(r.cfg.Caches) {
		caches = append(caches, usedAt{candidate{kind: queue.StorageCaches, why: whyTight, cache: key}, r.cacheUsedAt(key)})
	}
	slices.SortStableFunc(caches, func(a, b usedAt) int { return a.at.Compare(b.at) })
	for _, c := range caches {
		if ctx.Err() != nil || enough() {
			return r.roomMade(d, cleared)
		}
		if n, ok := r.reclaimDisk(ctx, c.candidate); ok {
			cleared += n
		}
	}
	if st := r.cfg.Store; st != nil && ctx.Err() == nil && r.busy.Load() == 0 && !enough() {
		n, err := st.ReturnFreePages()
		switch {
		case err != nil:
			r.cfg.Logf("runner.disk_clear kind=%s failed=%q", queue.StorageStore, "the store's free pages could not be given back")
		case n > 0:
			clear(queue.StorageStore, n)
			r.cfg.Logf("runner.disk_cleared kind=%s bytes=%d", queue.StorageStore, n)
		}
	}
	if s := r.cfg.Storage; s.Logs != "" && ctx.Err() == nil {
		for _, f := range r.oldLogs(s.Logs) {
			if ctx.Err() != nil || enough() {
				break
			}
			// A session's run log is not rebuildable: it goes by its age
			// alone (runLogAge), never to make room. Only rotated logs do.
			if f.session != "" {
				continue
			}
			if n, ok := r.reclaimDisk(ctx, candidate{kind: queue.StorageLogs, why: whyTight, log: f}); ok {
				cleared += n
			}
		}
	}
	enough()
	return r.roomMade(d, cleared)
}

// oldLog is a log file the runner may clear: its path, its bytes, when it
// last changed, and the session whose run log it is ("" for a rotated log).
type oldLog struct {
	path    string
	bytes   int64
	at      time.Time
	session string
}

// oldLogs is the log files in logs the runner may clear, oldest first: a
// rotated log at its top (service.log.1, any name not ending in .log), and a
// session's run log in runs/. Never a log it writes now: a top-level .log is
// held open by its process, and a running session's run log, written as its
// turn runs, is passed over when it is removed (reclaimLog). A run log is
// opened at each write, so a later turn makes it again. Links, folders and
// names in any other place are left alone.
func (r *Runner) oldLogs(logs string) []oldLog {
	var out []oldLog
	add := func(p, session string) {
		fi, err := os.Lstat(p)
		if err == nil && fi.Mode().IsRegular() {
			out = append(out, oldLog{path: p, bytes: blocksOf(fi), at: fi.ModTime(), session: session})
		}
	}
	ents, _ := os.ReadDir(logs)
	for _, e := range ents {
		if e.Type().IsRegular() && !strings.HasSuffix(e.Name(), ".log") {
			add(filepath.Join(logs, e.Name()), "")
		}
	}
	runs := filepath.Join(logs, "runs")
	if fi, err := os.Lstat(runs); err == nil && fi.IsDir() {
		ents, _ := os.ReadDir(runs)
		for _, e := range ents {
			session, ok := strings.CutSuffix(e.Name(), ".log")
			if ok && session != "" && e.Type().IsRegular() {
				add(filepath.Join(runs, e.Name()), session)
			}
		}
	}
	slices.SortStableFunc(out, func(a, b oldLog) int { return a.at.Compare(b.at) })
	return out
}

// roomMade logs what one makeRoom cleared, when it cleared anything, and
// answers d.
func (r *Runner) roomMade(d diskReading, cleared int64) diskReading {
	if cleared > 0 {
		r.cfg.Logf("runner.disk_room state=%s free=%d cleared=%d", d.state, d.free, cleared)
	}
	return d
}

// fill sets on rep what d and the book say: the disk, its marks, its state,
// whether the runner takes turns and why, what it cleared, and what else
// uses the disk. It logs a change of state.
func (b *diskBook) fill(rep *queue.StorageReport, d diskReading, logf func(string, ...any)) {
	taking := true
	rep.Taking = &taking
	if !d.read {
		rep.Why = "the disk's free space could not be read: the runner takes turns"
		return
	}
	rep.DiskFree, rep.DiskTotal = d.free, d.total
	rep.TightMark, rep.FullMark, rep.State = d.tightMark, d.fullMark, d.state
	rep.Low = d.state != queue.DiskOK
	taking = d.state != queue.DiskFull
	rep.Why = whyOf(d)
	rep.Outside = max(d.used-rep.Bytes, 0)
	b.mu.Lock()
	defer b.mu.Unlock()
	rep.FreedBytes = 0
	for i, k := range rep.Kinds {
		rep.Kinds[i].Freed = b.freed[k.Kind]
		rep.FreedBytes += b.freed[k.Kind]
	}
	if d.state != b.state {
		logf("runner.disk state=%s free=%d tight_mark=%d full_mark=%d taking=%t", d.state, d.free, d.tightMark, d.fullMark, taking)
		b.state = d.state
	}
}

// whyOf says in words what d's state and the take come from.
func whyOf(d diskReading) string {
	switch d.state {
	case queue.DiskFull:
		return "disk: " + gb(d.free) + " free, under the full mark of " + gb(d.fullMark) +
			": the runner asks for no new turns and clears what rebuilds itself; running turns carry on"
	case queue.DiskTight:
		return "disk: " + gb(d.free) + " free, under the tight mark of " + gb(d.tightMark) +
			": the runner clears what rebuilds itself and takes turns"
	}
	return "disk: " + gb(d.free) + " free of " + gb(d.total) + ", above the tight mark of " + gb(d.tightMark)
}

// gb is n bytes in GB, one decimal.
func gb(n int64) string {
	return strconv.FormatFloat(float64(n)/1e9, 'f', 1, 64) + " GB"
}
