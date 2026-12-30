//go:build integration

package runner

import (
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// TestOldCopyJobsAreRefusedByTheRunner: a control that hands out a job of a
// copy, such as an apply, gets it back failed with a reason, and nothing is
// written in the person's folder. A folder's check still runs.
func TestOldCopyJobsAreRefusedByTheRunner(t *testing.T) {
	w := newWorld(t, 1)
	folder := t.TempDir()
	check, _, err := w.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: w.r.cfg.Folders.Machine(), Paths: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the folder's check", func() bool { return w.job(t, check.ID).Ended != nil })
	got := w.job(t, check.ID)
	if got.State != queue.Finished {
		t.Fatalf("the folder's check: %s %s", got.State, got.Result)
	}
	was := entries(t, folder)
	spec, _ := json.Marshal(map[string]any{"workspace": "ws_1", "folder_ref": result(t, got).FolderRef, "machine": w.r.cfg.Folders.Machine(), "apply_to": strings.Repeat("a", 64)})
	db, err := sql.Open("sqlite", w.jobsDB+"?_pragma=busy_timeout(60000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, kind := range []string{"apply", "preview", "discard", "update", "close"} {
		if _, err := db.Exec(`INSERT INTO jobs(id, team, kind, state, request_hash, spec, links, created, updated)
			VALUES(?, ?, ?, 'queued', 'h', ?, '{"applies_turn":"t_0"}', 1, 1)`, "job_"+kind, queue.DefaultTeam, kind, string(spec)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the "+kind+" to end", func() bool { return w.job(t, "job_"+kind).Ended != nil })
		if j := w.job(t, "job_"+kind); j.State != queue.Failed || result(t, j).Refused == "" {
			t.Errorf("%s: %s %s, want it failed with a reason", kind, j.State, j.Result)
		}
	}
	if now := entries(t, folder); !slices.Equal(was, now) {
		t.Errorf("the person's folder holds %v, was %v", now, was)
	}
}
