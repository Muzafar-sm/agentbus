package runner

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// plentyFree is free space above every mark of any disk.
func plentyFree() (int64, error) { return 1 << 50, nil }

// ageAll sets the change time of every name under each of paths, and of the
// paths themselves, to at.
func ageAll(t *testing.T, at time.Time, paths ...string) {
	t.Helper()
	for _, root := range paths {
		err := filepath.WalkDir(root, func(p string, _ os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			return os.Chtimes(p, at, at)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

// A run log not written for 31 days goes; one of 29 days stays, and so does
// an old one whose session's job runs.
func TestTidyClearsRunLogsOverThirtyDays(t *testing.T) {
	r, root := storageRunner(t)
	r.cfg.Storage.TestFree = plentyFree
	runs := filepath.Join(root, "state", "logs", "runs")
	now := time.Now()
	old, recent, busy := filepath.Join(runs, "s_old.log"), filepath.Join(runs, "s_recent.log"), filepath.Join(runs, "s_busy.log")
	rotated := filepath.Join(root, "state", "logs", "runner.log.1")
	for _, p := range []string{old, recent, busy, rotated} {
		writeN(t, p, 4000)
	}
	ageAll(t, now.Add(-31*24*time.Hour), old, busy, rotated)
	ageAll(t, now.Add(-29*24*time.Hour), recent)
	r.meter.jobBegan(sessionTouch("s_busy"))
	r.tidy(context.Background(), now)
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Errorf("the 31-day run log: %v, want it cleared", err)
	}
	for _, p := range []string{recent, busy, rotated} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v, want it kept", p, err)
		}
	}
}

// homeOf makes a session home the runner made.
func homeOf(t *testing.T, root, session string) string {
	t.Helper()
	writeN(t, filepath.Join(root, "state", "homes-made", session), 10)
	p := filepath.Join(root, "work", "homes", "sessions", session)
	writeN(t, filepath.Join(p, ".claude", "settings.json"), 3000)
	return p
}

// A cloned file shares its blocks with the one it is a clone of: the walk counts
// what is the file's own, so it counts next to nothing, where its blocks would
// count it in full.
func TestWalkCountsClonedFilesByOwnBytes(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("private bytes are read on APFS only")
	}
	r, root := storageRunner(t)
	r.cfg.Scratch = filepath.Join(root, "work", "scratch")
	src := filepath.Join(root, "work", "source.bin")
	writeN(t, src, 4<<20)
	dst := filepath.Join(r.cfg.Scratch, "0123456789abcdef", "build", "out.bin")
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cloneFile(src, dst); err != nil {
		t.Skipf("no clonefile on this disk: %v", err)
	}
	rep := r.measureStorage(time.Now())
	if b := kindOf(t, rep, queue.StorageScratch).Bytes; b >= 1<<20 {
		t.Errorf("the scratch: %d bytes with a 4 MB clone, want it counted by its own bytes", b)
	}
}

// Nothing the runner does on its own touches a copy an older release left: not a
// start, not days without use, not a disk under its full mark. Its cache, its
// temps and what a close had set aside stay too. The old blobs stay as well, in
// the runner's folder and beside it. No row of the report holds any of them.
func TestOldCopiesAndBlobsAreLeftWhole(t *testing.T) {
	r, root := storageRunner(t)
	storageControl(t, r)
	long := time.Now().Add(-400 * 24 * time.Hour)
	copies, control := filepath.Join(root, "work", "copies"), filepath.Join(t.TempDir(), "blobs")
	own := filepath.Join(r.cfg.Storage.State, "blob-cache")
	copyAt(t, copies, "ws_0123456789abcdef", long)
	writeN(t, filepath.Join(own, "ab", "abcd"), 20000)
	writeN(t, filepath.Join(control, "cd", "cdef"), 30000)
	ageAll(t, long, own, control)
	read := func() string { return treeOf(t, copies) + treeOf(t, own) + treeOf(t, control) }
	was := read()

	r.cfg.Storage.TestFree = plentyFree
	r.storageStep(context.Background())
	r.cfg.Storage.TestFree = func() (int64, error) { return 0, nil }
	r.storageStep(context.Background())
	if now := read(); now != was {
		t.Errorf("it is now:\n%s\nwas:\n%s", now, was)
	}
	rep := r.measureStorage(time.Now())
	r.disk.fill(rep, r.readDisk(), t.Logf)
	for _, k := range rep.Kinds {
		// An empty folder takes a block of its own on Linux: each old file is
		// larger than what is allowed here.
		if k.Freed != 0 || k.Kind != queue.StorageStore && k.Bytes >= 10000 {
			t.Errorf("%+v, want nothing of the copies or the blobs, and nothing cleared", k)
		}
	}
}
