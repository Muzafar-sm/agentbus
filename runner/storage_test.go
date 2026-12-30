package runner

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// storageRunner is a runner whose folder is laid out as the command lays it
// out (cmd/agentbus/runnerfolder.go), with nothing in it yet.
func storageRunner(t *testing.T) (*Runner, string) {
	t.Helper()
	root := t.TempDir()
	state, work := filepath.Join(root, "state"), filepath.Join(root, "work")
	for _, d := range []string{state, filepath.Join(state, "homes-made", "agents"), filepath.Join(state, "logs"),
		filepath.Join(work, "copies"), filepath.Join(work, "homes", "sessions"), filepath.Join(work, "homes", "agents")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	st, err := store.Open(filepath.Join(state, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(),
		Homes: filepath.Join(work, "homes", "sessions"), AgentHomes: filepath.Join(work, "homes", "agents"),
		HomesMade: filepath.Join(state, "homes-made"), TurnTempRoot: filepath.Join(root, "ab"), TurnTempOwner: state})
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Engine: eng, Workdir: filepath.Join(work, "copies"), Logf: t.Logf,
		Storage: &Storage{State: state, Work: work, Store: filepath.Join(state, "events.db"),
			Logs: filepath.Join(state, "logs"), TestFree: func() (int64, error) { return 1, nil }}},
		meter: meter{kick: make(chan struct{}, 1)}}
	return r, root
}

func writeN(t *testing.T, p string, n int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, n), 0o600); err != nil {
		t.Fatal(err)
	}
}

func kindOf(t *testing.T, rep *queue.StorageReport, k string) queue.StorageKind {
	t.Helper()
	row, ok := rep.Kind(k)
	if !ok {
		t.Fatalf("no %s row in %+v", k, rep)
	}
	return row
}

func count(row queue.StorageKind) int {
	if row.Count == nil {
		return -1
	}
	return *row.Count
}

// Each kind is counted where the runner keeps it: an agent home and a session
// home by their record. What a release before 0.7.7 left in the copies' folder is in
// the whole only, and in no row. A home or a name in
// work/ with no record is unrecorded, and is left where it is.
func TestStorageKinds(t *testing.T) {
	r, root := storageRunner(t)
	work, state := filepath.Join(root, "work"), filepath.Join(root, "state")
	copies := filepath.Join(work, "copies")
	ws := "ws_0123456789abcdef"
	writeN(t, filepath.Join(copies, ws, "a.txt"), 10000)
	writeRecord(t, copies, ws, "")
	writeN(t, filepath.Join(copies, ".caches", ws, "go", "x"), 5000)
	writeN(t, filepath.Join(copies, ".temps", ws, "t1", "y"), 5000)
	r.cfg.Caches = filepath.Join(work, "caches")
	writeN(t, filepath.Join(r.cfg.Caches, "key_0123456789abcdef", "go", "x"), 5000)
	writeN(t, filepath.Join(r.cfg.Engine.TurnTemps(), "0badc0de", "y"), 5000)
	agent, session := "0123456789abcdef0123456789abcdef", "fedcba9876543210fedcba9876543210"
	writeN(t, filepath.Join(work, "homes", "agents", agent, ".claude", "c"), 3000)
	writeN(t, filepath.Join(state, "homes-made", "agents", agent), 0)
	writeN(t, filepath.Join(work, "homes", "sessions", session, "s"), 3000)
	writeN(t, filepath.Join(state, "homes-made", session), 0)
	planted := filepath.Join(work, "homes", "agents", "made-by-hand", "f")
	writeN(t, planted, 2000)
	writeN(t, filepath.Join(work, "stray", "g"), 2000)
	r.cfg.Scratch = filepath.Join(work, "scratch")
	writeN(t, filepath.Join(r.cfg.Scratch, "0123456789abcdef", "clone", "h"), 3000)
	writeN(t, filepath.Join(state, "logs", "runner.log"), 4000)
	// Nothing a link among the copies points at is listed or measured.
	outside := filepath.Join(t.TempDir(), "shared")
	writeN(t, filepath.Join(outside, ws, "big"), 1<<20)
	if err := os.Symlink(outside, filepath.Join(copies, ".discard")); err != nil {
		t.Fatal(err)
	}

	rep := r.measureStorage(time.Now())
	r.disk.fill(rep, r.readDisk(), t.Logf)
	for _, k := range []string{queue.StorageCaches, queue.StorageTemps, queue.StorageStore, queue.StorageLogs} {
		if c := kindOf(t, rep, k); c.Bytes <= 0 || c.Count != nil {
			t.Errorf("%s %+v, want bytes and no count", k, c)
		}
	}
	if c := kindOf(t, rep, queue.StorageAgentHomes); count(c) != 1 || c.Bytes <= 0 {
		t.Errorf("agent homes %+v, want count 1", c)
	}
	if c := kindOf(t, rep, queue.StorageSessionHomes); count(c) != 1 || c.Bytes <= 0 {
		t.Errorf("session homes %+v, want count 1", c)
	}
	if c := kindOf(t, rep, queue.StorageScratch); count(c) != 1 || c.Bytes <= 0 {
		t.Errorf("scratch %+v, want count 1 and bytes", c)
	}
	// The planted home and the stray folder.
	if c := kindOf(t, rep, queue.StorageUnrecorded); count(c) != 2 || c.Bytes <= 0 {
		t.Errorf("unrecorded %+v, want count 2", c)
	}
	var sum int64
	for _, k := range rep.Kinds {
		sum += k.Bytes
	}
	if rest := rep.Bytes - sum; rest < 20000 || rest >= 1<<20 {
		t.Errorf("bytes %d, its kinds' %d: want the old copies in the whole, and nothing behind the link", rep.Bytes, sum)
	}
	if !rep.Low || rep.DiskFree != 1 || rep.DiskTotal <= 0 || rep.State != queue.DiskFull || rep.Taking == nil || *rep.Taking {
		t.Errorf("disk: free %d total %d low %v state %q, want the test's free, the disk's total, low and full, taking no turns", rep.DiskFree, rep.DiskTotal, rep.Low, rep.State)
	}
	if _, err := os.Stat(planted); err != nil {
		t.Errorf("the planted folder: %v", err)
	}
	if len(rep.Kinds) != len(queue.StorageKinds) {
		t.Errorf("%d kinds, want %d", len(rep.Kinds), len(queue.StorageKinds))
	}
}

// A walk measures again only what a job touched since the last one, what is
// new, and what a running job holds; what nobody touched keeps its size
// until storageMaxAge.
func TestStorageWalksOnlyWhatAJobTouched(t *testing.T) {
	r, root := storageRunner(t)
	a, b := "s_aaaaaaaaaaaaaaaa", "s_bbbbbbbbbbbbbbbb"
	homeA, homeB := homeOf(t, root, a), homeOf(t, root, b)
	now := time.Now()
	bytes := func(at time.Time) int64 { return kindOf(t, r.measureStorage(at), queue.StorageSessionHomes).Bytes }
	first := bytes(now)

	// Both grow; only a's job ends.
	writeN(t, filepath.Join(homeA, "g"), 1<<20)
	writeN(t, filepath.Join(homeB, "g"), 1<<20)
	r.meter.jobBegan(sessionTouch(a))
	r.meter.jobEnded(sessionTouch(a))
	second := bytes(now.Add(time.Second))
	if second-first < 1<<20 || second-first >= 2<<20 {
		t.Errorf("after a's job: grew %d, want a's new MB only", second-first)
	}
	// Nothing touched: kept.
	if again := bytes(now.Add(2 * time.Second)); again != second {
		t.Errorf("a walk with nothing touched: %d, want %d kept", again, second)
	}
	// A running job's parts are measured on every walk.
	r.meter.jobBegan(sessionTouch(b))
	running := bytes(now.Add(3 * time.Second))
	if running-second < 1<<20 {
		t.Errorf("while b's job runs: grew %d, want b's new MB", running-second)
	}
	r.meter.jobEnded(sessionTouch(b))
	// Past storageMaxAge everything is measured again.
	writeN(t, filepath.Join(homeA, "h"), 1<<20)
	if late := bytes(now.Add(storageMaxAge + time.Hour)); late-running < 1<<20 {
		t.Errorf("past the max age: grew %d, want a's new MB", late-running)
	}
	// A removed home leaves the report.
	if err := os.RemoveAll(homeA); err != nil {
		t.Fatal(err)
	}
	if c := kindOf(t, r.measureStorage(now.Add(storageMaxAge+2*time.Hour)), queue.StorageSessionHomes); count(c) != 1 {
		t.Errorf("after a's home went: %+v, want count 1", c)
	}
}

// The runner's own folder of turns' temp folders, with only its owner file
// in it, is no copy's temps: with no turn, the report counts 0 bytes there
// (found 2026-12-21: the owner file's block showed as 4096 bytes of temps
// after the last copy closed). A turn's folder in it still counts.
func TestStorageTempsLeaveTheRunnersOwnFile(t *testing.T) {
	r, _ := storageRunner(t)
	dir := r.cfg.Engine.TurnTemps()
	if _, err := os.Lstat(filepath.Join(dir, ".owner")); err != nil {
		t.Fatalf("the runner's folder %s has no owner file: %v", dir, err)
	}
	if c := kindOf(t, r.measureStorage(time.Now()), queue.StorageTemps); c.Bytes != 0 {
		t.Errorf("temps with no turn: %d bytes, want 0", c.Bytes)
	}
	writeN(t, filepath.Join(dir, "0badc0de", "y"), 5000)
	if c := kindOf(t, r.measureStorage(time.Now()), queue.StorageTemps); c.Bytes < 5000 {
		t.Errorf("temps %+v, want the turn's temp folder counted", c)
	}
}
