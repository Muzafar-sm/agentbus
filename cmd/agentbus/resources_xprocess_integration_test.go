//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"testing"
)

// A turn's CPU time and peak memory, across processes: control and a
// separate runner. The runner reads them from its agent's process state
// (run.ResourcesOf) and records them on the turn's run.ended; control's
// GET /api/v0/turns/{id} serves them from that record. The turn is a shell
// line whose awk builds a 32 MiB string and counts to 3 million. The line
// ends in "; true", so the shell forks awk rather than execing it: awk is a
// child that ends and is waited for, and its use reaching the turn's numbers
// is what this checks.
func TestXProcTurnRecordsItsCPUAndPeakMemory(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x := startServer(t)
	x.addRunner("far", folder)
	fs := x.folders()
	line := `awk 'BEGIN { s = "x"; while (length(s) < 33554432) s = s s; for (i = 0; i < 3000000; i++) n += i; print length(s), n }'; true`
	code, st := x.startTurnX(map[string]any{"agent": "shell", "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": line})
	if code != http.StatusAccepted {
		t.Fatalf("the line: %d %+v", code, st)
	}
	type resources struct {
		CPUUserMS       int64  `json:"cpu_user_ms"`
		CPUSystemMS     int64  `json:"cpu_system_ms"`
		PeakMemoryBytes *int64 `json:"peak_memory_bytes"`
	}
	var view struct {
		Turn struct {
			State     string     `json:"state"`
			Resources *resources `json:"resources"`
		} `json:"turn"`
	}
	waitFor(t, "the line's turn to end", func() bool {
		code, b := x.get("/api/v0/turns/" + st.Turn)
		view.Turn.Resources = nil
		return code == 200 && json.Unmarshal(b, &view) == nil && view.Turn.State != "" && view.Turn.State != "submitted" && view.Turn.State != "working"
	})
	check := func(where string, r *resources) {
		t.Helper()
		if r == nil {
			t.Fatalf("%s: no resources", where)
		}
		if r.CPUUserMS <= 0 {
			t.Errorf("%s: cpu_user_ms %d, want above 0", where, r.CPUUserMS)
		}
		if r.PeakMemoryBytes == nil {
			t.Fatalf("%s: no peak_memory_bytes", where)
		}
		if *r.PeakMemoryBytes < 32<<20 {
			t.Errorf("%s: peak_memory_bytes %v, want at least 32 MiB", where, r.PeakMemoryBytes)
		}
	}
	if view.Turn.State != "completed" {
		t.Fatalf("the line's turn: %s", view.Turn.State)
	}
	check("the turn view", view.Turn.Resources)
	code, b := x.get("/api/v0/sessions/" + st.Session + "/events")
	if code != 200 {
		t.Fatalf("events: %d %s", code, b)
	}
	var page struct {
		Events []struct {
			Kind      string     `json:"kind"`
			Turn      string     `json:"turn"`
			Resources *resources `json:"resources"`
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		t.Fatal(err)
	}
	ends := 0
	for _, e := range page.Events {
		if e.Kind == "run.ended" && e.Turn == st.Turn {
			ends++
			check("run.ended in control's record", e.Resources)
			if r, v := e.Resources, view.Turn.Resources; r.CPUUserMS != v.CPUUserMS || r.CPUSystemMS != v.CPUSystemMS || *r.PeakMemoryBytes != *v.PeakMemoryBytes {
				t.Errorf("run.ended's resources %+v differ from the turn view's %+v", *r, *v)
			}
		}
	}
	if ends != 1 {
		t.Fatalf("control's record holds %d run.ended of the turn, want 1", ends)
	}
}
