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

// The marks come from the disk's size: a share of a small disk, a cap on a
// large one.
func TestMarksFor(t *testing.T) {
	for _, c := range []struct{ total, tight, full int64 }{
		{30_000_000_000, 4_500_000_000, 1_500_000_000},
		{460_000_000_000, 20_000_000_000, 5_000_000_000},
		{0, 0, 0},
	} {
		if tight, full := marksFor(c.total); tight != c.tight || full != c.full {
			t.Errorf("marksFor(%d) = %d, %d; want %d, %d", c.total, tight, full, c.tight, c.full)
		}
	}
}

// The walled turns' temp folders are in a short root outside the work
// folder (run.TurnTempRoot): the walk counts them with the temps, and under
// the tight mark the runner clears what a turn's end left there.
func TestMakeRoomClearsLeftTurnTemps(t *testing.T) {
	r, _ := storageRunner(t)
	left := filepath.Join(r.cfg.Engine.TurnTemps(), "0badc0de")
	writeN(t, filepath.Join(left, "y"), 5000)
	if c := kindOf(t, r.measureStorage(time.Now()), queue.StorageTemps); c.Bytes < 5000 {
		t.Errorf("temps %+v, want the turn's temp folder counted", c)
	}
	r.makeRoom(context.Background(), r.readDisk())
	if _, err := os.Lstat(left); !os.IsNotExist(err) {
		t.Errorf("%s: %v, want it cleared", left, err)
	}
	rep := r.measureStorage(time.Now())
	r.disk.fill(rep, r.readDisk(), t.Logf)
	if c := kindOf(t, rep, queue.StorageTemps); c.Freed < 5000 {
		t.Errorf("temps %+v, want its bytes cleared", c)
	}
}

// Under the mark the runner clears its rotated logs only: a rotated log
// goes; the log it writes now stays, and so does every session's run log,
// a quiet session's between its turns too, since it is not rebuildable
// (12-22: a tight Mac cleared a session's first turn from its run log).
func TestMakeRoomClearsOldLogsOnly(t *testing.T) {
	r, root := storageRunner(t)
	logs := filepath.Join(root, "state", "logs")
	current := filepath.Join(logs, "runner.log")
	rotated := filepath.Join(logs, "runner.log.1")
	quietRun := filepath.Join(logs, "runs", "s_quiet.log")
	busyRun := filepath.Join(logs, "runs", "s_busy.log")
	for _, p := range []string{current, rotated, quietRun, busyRun} {
		writeN(t, p, 4000)
	}
	r.meter.jobBegan(sessionTouch("s_busy"))
	r.makeRoom(context.Background(), r.readDisk())
	if _, err := os.Lstat(rotated); !os.IsNotExist(err) {
		t.Errorf("%s: %v, want it cleared", rotated, err)
	}
	for _, p := range []string{current, quietRun, busyRun} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s: %v, want it kept", p, err)
		}
	}
	if r.disk.freed[queue.StorageLogs] <= 0 {
		t.Errorf("freed %v, want the logs' bytes counted", r.disk.freed)
	}
}

// The reading is reported before the clear: control has a report that says
// taking is false while the clear still runs, not only once it ended (Codex
// review of the disk step, P1). The blob cache's sweep, a step of the clear,
// reads what control holds at that moment.
func TestDiskStateReportedBeforeTheClear(t *testing.T) {
	r, _ := storageRunner(t)
	var mu sync.Mutex
	var last *queue.StorageReport
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/heartbeat") {
			var b jobs.RunnerBeat
			if json.NewDecoder(req.Body).Decode(&b) == nil && b.Capabilities != nil && b.Capabilities.Storage != nil {
				mu.Lock()
				last = b.Capabilities.Storage
				mu.Unlock()
			}
			json.NewEncoder(w).Encode(jobs.RunnerBeatReply{Protocol: jobs.ProtocolVersion})
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	r.cfg.HTTP, r.cfg.Queue = srv.Client(), srv.URL
	r.ctlProto.Store(jobs.ProtocolVersion)
	var during *queue.StorageReport
	// An agent's cache used just now: only the tight mark clears it.
	r.cfg.Caches = filepath.Join(r.cfg.Storage.Work, "caches")
	writeN(t, r.built(cacheKey), 5000)
	logf := r.cfg.Logf
	r.cfg.Logf = func(f string, a ...any) {
		if strings.HasPrefix(f, "runner.disk_cleared") && during == nil {
			mu.Lock()
			during = last
			mu.Unlock()
		}
		logf(f, a...)
	}
	r.storageStep(context.Background())
	if during == nil || during.State != queue.DiskFull || during.TakesTurns() {
		t.Fatalf("control's storage while the clear ran: %+v, want full and taking no turns", during)
	}
	mu.Lock()
	defer mu.Unlock()
	if last == nil || last.State != queue.DiskFull || len(last.Kinds) == 0 {
		t.Fatalf("control's storage after the clear: %+v, want the walk's report, full", last)
	}
}

// The one removal function refuses a session's run log under the tight
// rule, whoever passes it: it goes by its age alone.
func TestTightRuleNeverTakesARunLog(t *testing.T) {
	r, root := storageRunner(t)
	run := filepath.Join(root, "state", "logs", "runs", "s_quiet.log")
	writeN(t, run, 4000)
	logs := r.oldLogs(filepath.Join(root, "state", "logs"))
	if len(logs) != 1 {
		t.Fatalf("logs %v, want the run log", logs)
	}
	if _, ok := r.reclaimDisk(context.Background(), candidate{kind: queue.StorageLogs, why: whyTight, log: logs[0]}); ok {
		t.Error("the tight rule removed a session's run log")
	}
	if _, err := os.Stat(run); err != nil {
		t.Errorf("the run log: %v, want it kept", err)
	}
}
