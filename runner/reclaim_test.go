package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// A run log picked as 30 days old is kept when it was written after it was
// picked: its age is read again under the lock (Codex review of round 5, P2).
func TestAgedLogCandidateReadsItsAgeAgain(t *testing.T) {
	r, root := storageRunner(t)
	r.cfg.Storage.TestFree = plentyFree
	p := filepath.Join(root, "state", "logs", "runs", "s_old.log")
	writeN(t, p, 4000)
	ageAll(t, time.Now().Add(-31*24*time.Hour), p)
	logs := r.oldLogs(filepath.Join(root, "state", "logs"))
	if len(logs) != 1 {
		t.Fatalf("logs %+v, want the run log", logs)
	}
	now := time.Now()
	if err := os.Chtimes(p, now, now); err != nil { // its session's turn writes it
		t.Fatal(err)
	}
	if _, ok := r.reclaimDisk(context.Background(), candidate{kind: queue.StorageLogs, why: whyAge, log: logs[0]}); ok {
		t.Fatal("a run log written after it was picked was removed")
	}
	if _, err := os.Stat(p); err != nil {
		t.Errorf("the run log: %v, want it kept", err)
	}
}

// storageControl is a control that keeps the storage of the last report it
// was sent, and answers last with it.
func storageControl(t *testing.T, r *Runner) (last func() *queue.StorageReport) {
	t.Helper()
	var mu sync.Mutex
	var held *queue.StorageReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.HasSuffix(req.URL.Path, "/heartbeat"):
			var b jobs.RunnerBeat
			if json.NewDecoder(req.Body).Decode(&b) == nil && b.Capabilities != nil && b.Capabilities.Storage != nil {
				mu.Lock()
				held = b.Capabilities.Storage
				mu.Unlock()
			}
			json.NewEncoder(w).Encode(jobs.RunnerBeatReply{Protocol: jobs.ProtocolVersion})
		default:
			w.Write([]byte(`{}`))
		}
	}))
	t.Cleanup(srv.Close)
	r.cfg.HTTP, r.cfg.Queue = srv.Client(), srv.URL
	r.ctlProto.Store(jobs.ProtocolVersion)
	return func() *queue.StorageReport {
		mu.Lock()
		defer mu.Unlock()
		return held
	}
}

// Under the full mark, control holds a report that says full and taking no
// turns before the always-on lifecycle runs, not only after (Codex review of
// round 5, P2): what control holds as the lifecycle clears its first item.
func TestDiskStateReportedBeforeTidy(t *testing.T) {
	r := cacheRunner(t, time.Now().Add(-48*time.Hour), cacheKey)
	last := storageControl(t, r)
	var seen *queue.StorageReport
	asked := false
	logf := r.cfg.Logf
	r.cfg.Logf = func(f string, a ...any) {
		if !asked && strings.HasPrefix(f, "runner.disk_cleared") {
			seen, asked = last(), true
		}
		logf(f, a...)
	}
	r.storageStep(context.Background())
	if !asked {
		t.Fatal("the lifecycle cleared nothing")
	}
	if seen == nil || seen.State != queue.DiskFull || seen.TakesTurns() {
		t.Fatalf("control's storage while the lifecycle ran: %+v, want full and taking no turns", seen)
	}
}

// The funnel clearing an agent's cache, beside a storage step, shares the disk
// book without a race (Codex review of round 5, P2). Run with -race.
func TestClearedCacheBesideStorageStep(t *testing.T) {
	r := cacheRunner(t, time.Now(), cacheKey)
	storageControl(t, r)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 20 {
			besideWrite(r.built(cacheKey))
			// The disk is full: the tight mark clears the cache.
			r.reclaimDisk(context.Background(), candidate{kind: queue.StorageCaches, why: whyTight, cache: cacheKey})
		}
	}()
	go func() {
		defer wg.Done()
		for range 20 {
			r.storageStep(context.Background())
		}
	}()
	wg.Wait()
	if r.disk.freedOf(queue.StorageCaches) <= 0 {
		t.Errorf("freed %d of caches, want the funnel's counted", r.disk.freedOf(queue.StorageCaches))
	}
}

// besideWrite writes a file at p while another goroutine may remove its
// folder: an error is the race the test sets up, not a failure.
func besideWrite(p string) {
	if os.MkdirAll(filepath.Dir(p), 0o700) == nil {
		_ = os.WriteFile(p, make([]byte, 4000), 0o600)
	}
}

// The funnel marks a log for the walk before any job ended: a job's end after it
// does not find a map it cannot write.
func TestJobEndAfterAFunnelMark(t *testing.T) {
	r, _ := storageRunner(t)
	r.meter.mu.Lock()
	r.meter.markDirty(stateName)
	r.meter.mu.Unlock()
	r.meter.jobEnded(sessionTouch("s_0123456789abcdef"))
}
