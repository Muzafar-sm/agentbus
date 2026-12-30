package runner

// The storage section of the runner's report (DESIGN_packages 16.12 part 5,
// 0.7.1 R2): what the runner's own folder holds, by kind, and the free space
// on its disk. The runner measures and reports; control only reads it. Each
// walk first reads the disk against the runner's marks, and makes room when
// it is tight (disk.go).
//
// Keeping it cheap. A home or a scratch can hold hundreds of thousands of
// files, so a walk of each on every report would cost seconds a minute on a
// busy machine. So:
//
//   - The walk runs on a loop of its own, never in a beat: a beat sends the
//     last walk's figures (caps), whatever the walk costs.
//   - Each top-level part (a home, a cache, the logs) keeps the size its last walk found. A walk
//     measures a part again only when a job that names it (its
//     session or agent) ran since, when it is new, or when its size is
//     older than storageMaxAge. A part whose job is still running is
//     measured on every walk. An idle machine's walk reads a few folders
//     and stats the store, nothing more.
//   - A walk stays on the runner folder's own filesystem, as du -x does: an
//     overlay copy's mount is not walked, and its layers in the record are
//     counted once.
//
// Measured: see the change's report (runner.storage log line, took= and
// files=).

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/runner/owndirs"
)

// Storage is the runner's own folder, which the runner sizes and reports.
// Its homes are where the engine keeps
// them (run.Engine.HomeFolders), all inside Work.
type Storage struct {
	// State is the runner's state folder, and Work its work folder.
	State, Work string
	// Store is the runner's record, a file in State; its -wal and -shm
	// files beside it count with it. Logs is a folder in State.
	Store, Logs string
	// TestFree, when set, is the free space reported for the disk, in
	// bytes, in place of the disk's own (AGENTBUS_TEST_DISK_FREE), read at
	// each reading: a test of the marks needs no full disk. Tests only.
	TestFree func() (int64, error)
}

// storageMaxAge is how old a part's size may grow before a walk measures it
// again though no job named it: what changed it outside a job is seen
// within this.
const storageMaxAge = 30 * time.Minute

// stateName is the name every part of the state folder is touched by: any
// job may add to the blob cache, the logs and the rest of the state.
const stateName = "\x00state"

// meter is the storage walk's state. sizes is the walk loop's own; the rest
// is marked by jobs and the funnel, under mu.
type meter struct {
	mu sync.Mutex
	// busy and dirty are, by name (the state folder, a session, an agent),
	// what a running job holds and what one that ended held since the last
	// walk.
	busy  map[string]int
	dirty map[string]bool
	kick  chan struct{}

	sizes map[string]sized // by path, the walk loop's own
}

// sized is a part's size and when it was measured.
type sized struct {
	bytes, files int64
	at           time.Time
}

// touch is what a job may change, by name: the state folder, its session's
// home, its agent's home and its agent's cache (by the key it acts with).
type touch struct {
	names []string
}

// touchOf is what job may change.
func touchOf(job queue.Job) touch {
	t := touch{names: []string{stateName}}
	own := []string{job.Session, string(job.Spec.AgentID), job.Spec.AgentKey, string(job.Spec.Scratch)}
	if d := job.Spec.Remove; d != nil {
		own = append(own, d.Session, string(d.Agent), string(d.Scratch))
	}
	for _, n := range own {
		if n != "" {
			t.names = append(t.names, n)
		}
	}
	return t
}

// jobBegan marks what t names as held by a running job: each walk measures
// it until the job ends.
func (m *meter) jobBegan(t touch) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.made()
	for _, n := range t.names {
		m.busy[n]++
	}
}

// jobEnded lets go of what t names, marks it for the next walk, and asks
// for a walk now, so a removal or a turn shows in the report without waiting
// for the next interval.
func (m *meter) jobEnded(t touch) {
	m.mu.Lock()
	m.made()
	for _, n := range t.names {
		if m.busy[n]--; m.busy[n] <= 0 {
			delete(m.busy, n)
		}
		m.dirty[n] = true
	}
	m.mu.Unlock()
	m.walkNow()
}

// made makes each of m's maps that is not made yet, each on its own: the
// walk and the funnel set some to nil or make some alone. The caller holds
// m.mu.
func (m *meter) made() {
	if m.busy == nil {
		m.busy = map[string]int{}
	}
	if m.dirty == nil {
		m.dirty = map[string]bool{}
	}
}

// walkNow asks the walk loop to walk at once. One asked already is not
// asked twice.
func (m *meter) walkNow() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// storageLoop walks the runner's folder at start, when a job ended, and
// once a probe interval, until ctx ends. Each walk whose figures differ
// from the last is sent with the report at once.
func (r *Runner) storageLoop(ctx context.Context) {
	if r.cfg.Storage == nil {
		return
	}
	r.every(ctx, r.meter.kick, func() { r.storageStep(ctx) })
}

// storageStep is one turn of the storage loop. The reading comes first, and
// is reported before anything is cleared whenever the disk is tight or full
// or its state changed since the last report, so control reads taking false
// while either clearing path runs, never only once it ends (Codex review of
// the disk step, P1; round 5, P2). Then the always-on lifecycle runs, then
// the tight mark's clearing when the disk is tight or full, then the walk,
// and the report goes again.
func (r *Runner) storageStep(ctx context.Context) {
	disk := r.readDisk()
	r.probeMu.Lock()
	last := r.storage
	r.probeMu.Unlock()
	if disk.state == queue.DiskTight || disk.state == queue.DiskFull || last == nil || last.State != disk.state {
		r.publishStorage(ctx, r.lastWithDisk(disk))
	}
	r.tidy(ctx, clock.Now())
	if disk.state == queue.DiskTight || disk.state == queue.DiskFull {
		disk = r.makeRoom(ctx, disk)
	} else {
		disk = r.readDisk()
	}
	rep := r.measureStorage(clock.Now())
	r.disk.fill(rep, disk, r.cfg.Logf)
	r.publishStorage(ctx, rep)
	if privateUnread.Load() {
		r.privateOnce.Do(func() {
			r.cfg.Logf("runner.storage private_bytes=unread: a file's own bytes could not be read, so it counts by its blocks, a clone in full")
		})
	}
}

// lastWithDisk is the last walk's report with the disk as d reads it: what a
// report says before a clear, which a walk follows. Before the first walk it
// holds the disk only.
func (r *Runner) lastWithDisk(d diskReading) *queue.StorageReport {
	r.probeMu.Lock()
	last := r.storage
	r.probeMu.Unlock()
	rep := &queue.StorageReport{MeasuredAt: clock.Now().UTC()}
	if last != nil {
		c := *last
		c.Kinds = slices.Clone(last.Kinds)
		rep = &c
	}
	r.disk.fill(rep, d, r.cfg.Logf)
	return rep
}

// publishStorage makes rep the report's storage and sends it.
func (r *Runner) publishStorage(ctx context.Context, rep *queue.StorageReport) {
	r.probeMu.Lock()
	r.storage = rep
	r.probeMu.Unlock()
	r.beat(ctx)
}

// measureStorage walks the runner's folder as the meter's rules say and
// answers what it holds.
func (r *Runner) measureStorage(now time.Time) *queue.StorageReport {
	s, m := r.cfg.Storage, &r.meter
	began := clock.Now()
	m.mu.Lock()
	dirty, busy := m.dirty, maps.Clone(m.busy)
	m.dirty = nil
	m.mu.Unlock()
	if m.sizes == nil {
		m.sizes = map[string]sized{}
	}
	_, dev := r.workDisk()
	var walked, files int64
	seen := map[string]bool{}
	// size is the bytes of the part at path, which names touch: kept, or
	// measured again.
	size := func(path string, names ...string) int64 {
		seen[path] = true
		c, ok := m.sizes[path]
		again := !ok || now.Sub(c.at) >= storageMaxAge
		for _, n := range names {
			again = again || dirty[n] || busy[n] > 0
		}
		if again {
			c.bytes, c.files = diskBytes(path, devFor(path, s.Work, dev))
			c.at = now
			m.sizes[path] = c
			walked++
			files += c.files
		}
		return c.bytes
	}
	rows := map[string]*queue.StorageKind{}
	for _, k := range queue.StorageKinds {
		rows[k] = &queue.StorageKind{Kind: k}
	}
	counted := func(k string) {
		n := 0
		rows[k].Count = &n
	}
	counted(queue.StorageAgentHomes)
	counted(queue.StorageSessionHomes)
	counted(queue.StorageScratch)
	counted(queue.StorageUnrecorded)
	add := func(k string, b int64, count bool) {
		rows[k].Bytes += b
		if count {
			*rows[k].Count++
		}
	}
	var total int64

	// The state folder: the store by its files, the logs, and the rest of it in the whole only.
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if fi, err := os.Lstat(s.Store + suffix); err == nil {
			add(queue.StorageStore, blocksOf(fi), false)
		}
	}
	total += rows[queue.StorageStore].Bytes
	if ents, err := os.ReadDir(s.State); err == nil {
		for _, e := range ents {
			p := filepath.Join(s.State, e.Name())
			switch {
			case p == s.Store || p == s.Store+"-wal" || p == s.Store+"-shm":
			case p == s.Logs:
				b := size(p, stateName)
				add(queue.StorageLogs, b, false)
				total += b
			default:
				total += size(p, stateName)
			}
		}
	}

	// The work folder: the homes, the caches, and what nobody made.
	unrecorded := func(path string, names ...string) {
		b := size(path, names...)
		add(queue.StorageUnrecorded, b, true)
		total += b
	}
	sessions, agents := "", ""
	if r.cfg.Engine != nil {
		sessions, agents = r.cfg.Engine.HomeFolders()
	}
	homes := func(dir string, agent bool) {
		kind := queue.StorageSessionHomes
		if agent {
			kind = queue.StorageAgentHomes
		}
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			p := filepath.Join(dir, e.Name())
			if !e.IsDir() || !r.cfg.Engine.HomeMade(e.Name(), agent) {
				unrecorded(p, e.Name())
				continue
			}
			b := size(p, e.Name())
			add(kind, b, true)
			total += b
		}
	}
	ents, _ := os.ReadDir(s.Work)
	for _, e := range ents {
		p := filepath.Join(s.Work, e.Name())
		switch {
		case p == r.cfg.Workdir && e.IsDir():
			// No kind of the runner's: in the whole only, as the rest of the
			// state folder is.
			total += size(p)
		case p == r.cfg.Caches && e.IsDir():
			keys := owndirs.AgentCaches(p)
			subs, _ := os.ReadDir(p)
			for _, sub := range subs {
				sp := filepath.Join(p, sub.Name())
				if !slices.Contains(keys, sub.Name()) {
					unrecorded(sp)
					continue
				}
				b := size(sp, sub.Name())
				add(queue.StorageCaches, b, false)
				total += b
			}
		case p == r.cfg.Scratch && e.IsDir():
			subs, _ := os.ReadDir(p)
			for _, sub := range subs {
				b := size(filepath.Join(p, sub.Name()), sub.Name())
				add(queue.StorageScratch, b, true)
				total += b
			}
		case e.IsDir() && (p == filepath.Dir(sessions) || p == filepath.Dir(agents)):
			subs, _ := os.ReadDir(p)
			for _, sub := range subs {
				sp := filepath.Join(p, sub.Name())
				switch {
				case sp == sessions && sub.IsDir():
					homes(sp, false)
				case sp == agents && sub.IsDir():
					homes(sp, true)
				default:
					unrecorded(sp)
				}
			}
		default:
			unrecorded(p)
		}
	}
	// The walled turns' temp folders, in the machine's short root outside
	// the work folder (run.TurnTempRoot): counted with the copies' temps,
	// measured at each walk since each turn makes and removes its own, and
	// only where they share the work folder's disk. The runner's own owner
	// file there is no turn's (run.Engine.TurnTempBytes), and the walk
	// goes down from the engine's held folder, never by a path.
	if r.cfg.Engine != nil {
		b := r.cfg.Engine.TurnTempBytes(measureOn(dev))
		add(queue.StorageTemps, b, false)
		total += b
	}
	for p := range m.sizes {
		if !seen[p] {
			delete(m.sizes, p)
		}
	}

	rep := &queue.StorageReport{MeasuredAt: now.UTC(), Bytes: total}
	for _, k := range queue.StorageKinds {
		rep.Kinds = append(rep.Kinds, *rows[k])
	}
	if walked > 0 {
		r.cfg.Logf("runner.storage walked=%d files=%d took=%s bytes=%d", walked, files, clock.Since(began).Round(time.Millisecond), total)
	}
	return rep
}

// workDisk is the runner's work folder and the filesystem it is on, for
// devFor: "" and 0 when the runner keeps none, or it cannot be read.
func (r *Runner) workDisk() (work string, dev uint64) {
	if r.cfg.Storage == nil {
		return "", 0
	}
	if fi, err := os.Lstat(r.cfg.Storage.Work); err == nil {
		dev = devOf(fi)
	}
	return r.cfg.Storage.Work, dev
}

// devFor is the filesystem a part at path is measured on: work's (dev) for
// a part in the runner's folder, and its own for one outside it (a temp root
// on another filesystem), so neither is counted as nothing nor leaves its
// filesystem.
func devFor(path, work string, dev uint64) uint64 {
	if rel, err := filepath.Rel(work, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return dev
	}
	if fi, err := os.Lstat(path); err == nil {
		return devOf(fi)
	}
	return dev
}

// diskBytes is the bytes path takes on disk, as blocks allocated, and how
// many names it holds. It follows no link and does not leave the filesystem
// dev: an overlay copy's mount is its record's layers, counted there. A name
// that cannot be read counts as nothing.
func diskBytes(path string, dev uint64) (bytes, files int64) {
	fi, err := os.Lstat(path)
	if err != nil || (dev != 0 && devOf(fi) != dev) {
		return 0, 0
	}
	if !fi.IsDir() {
		return fileBytes(path, fi), 1
	}
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if d != nil && d.IsDir() && p != path {
				return fs.SkipDir
			}
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if d.IsDir() && dev != 0 && devOf(info) != dev {
			return fs.SkipDir
		}
		bytes += fileBytes(p, info)
		files++
		return nil
	})
	return bytes, files
}

// blocksOf is the bytes fi takes on disk: its blocks of 512 bytes, as
// stat(2) counts them on Linux and macOS.
// measureOn measures as diskBytes does, for a walk the engine makes of its
// turns' temp folders (run.Measure): blocks only of what is on dev (0: any
// disk), walking into a folder only there.
func measureOn(dev uint64) run.Measure {
	return func(fi fs.FileInfo) (int64, bool) {
		if dev != 0 && devOf(fi) != dev {
			return 0, false
		}
		return blocksOf(fi), true
	}
}

func blocksOf(fi fs.FileInfo) int64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int64(st.Blocks) * 512
	}
	return fi.Size()
}

// devOf is the filesystem fi is on. It is a variable for one kind of caller: a
// serial test, one that never calls t.Parallel, may change it to put a folder on
// another filesystem, and puts it back when it ends. Nothing guards it, so no
// parallel test and no code of the runner may change it.
var devOf = func(fi fs.FileInfo) uint64 {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev)
	}
	return 0
}

// diskOf is the free bytes the runner's user may use, the total bytes, and
// the bytes in use, of the disk that holds folder. In use counts every block
// not free, the blocks kept for root among the free ones.
func diskOf(folder string) (free, total, used int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(folder, &st); err != nil {
		return 0, 0, 0, errors.New("the disk's free space could not be read")
	}
	bs := int64(st.Bsize)
	return int64(st.Bavail) * bs, int64(st.Blocks) * bs, (int64(st.Blocks) - int64(st.Bfree)) * bs, nil
}
