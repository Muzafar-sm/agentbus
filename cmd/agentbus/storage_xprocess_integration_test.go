//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// The runner's storage report (DESIGN_packages 16.12 R2, tests 7 to 9), with
// control and a separate runner process each.

// xStorage is a runner's storage section as GET /api/v0/runners lists it.
type xStorage struct {
	DiskFree   int64  `json:"disk_free"`
	DiskTotal  int64  `json:"disk_total"`
	Low        bool   `json:"low"`
	TightMark  int64  `json:"tight_mark"`
	FullMark   int64  `json:"full_mark"`
	State      string `json:"state"`
	Taking     *bool  `json:"taking"`
	Why        string `json:"why"`
	FreedBytes int64  `json:"freed_bytes"`
	Outside    *int64 `json:"outside_bytes"`
	Bytes      int64  `json:"bytes"`
	Kinds      []struct {
		Kind  string `json:"kind"`
		Bytes int64  `json:"bytes"`
		Count *int   `json:"count"`
		Freed int64  `json:"freed_bytes"`
	} `json:"kinds"`
}

// freed is the bytes of kind k the runner cleared.
func (s *xStorage) freed(k string) int64 {
	for _, r := range s.Kinds {
		if r.Kind == k {
			return r.Freed
		}
	}
	return 0
}

// takes says the report says the runner takes turns.
func (s *xStorage) takes() bool { return s.Taking != nil && *s.Taking }

// kind is the bytes and count of kind k; count -1 when absent.
func (s *xStorage) kind(k string) (bytes int64, count int) {
	for _, r := range s.Kinds {
		if r.Kind == k {
			if r.Count == nil {
				return r.Bytes, -1
			}
			return r.Bytes, *r.Count
		}
	}
	return -1, -1
}

// storageOf is the storage control lists for the runner named name, or nil.
func storageOf(t *testing.T, x *xproc, name string) *xStorage {
	t.Helper()
	code, raw := x.get("/api/v0/runners")
	var l struct {
		Runners []struct {
			Name    string    `json:"name"`
			Storage *xStorage `json:"storage"`
		} `json:"runners"`
	}
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	for _, r := range l.Runners {
		if r.Name == name {
			return r.Storage
		}
	}
	return nil
}

// waitStorage waits until control lists a storage of runner name that ok
// accepts, and answers it.
func waitStorage(t *testing.T, x *xproc, name, what string, ok func(*xStorage) bool) *xStorage {
	t.Helper()
	var got *xStorage
	waitFor(t, "runner "+name+"'s storage: "+what, func() bool {
		got = storageOf(t, x, name)
		return got != nil && ok(got)
	})
	return got
}

// storageSetup starts control and a runner of a folder in root, with its
// disk's free space reported as free bytes, and plants a folder by hand in
// the runner's work/homes/agents/. It answers the folder, the runner's real
// folder and the planted file.
func storageSetup(t *testing.T, free string) (x *xproc, folder, real, planted string) {
	t.Helper()
	x = startServerEnv(t, nil)
	x.setAgentEnv("AGENTBUS_TEST_DISK_FREE="+free, "ABTEST_FAKE_STDOUT=done", "CLAUDE_CONFIG_DIR=", "ABTEST_FAKE_HOME=1",
		"ABTEST_FAKE_WRITE=made.txt=made by the turn\n")
	folder = realTemp(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	x.startRunnerAt(x.base, "far", root, folder)
	var err error
	if real, err = filepath.EvalSymlinks(root); err != nil {
		t.Fatal(err)
	}
	planted = filepath.Join(real, "work", "homes", "agents", "made-by-hand", "notes.txt")
	// It comes into place whole, by one rename: the runner is walking its
	// folder, and a walk between a mkdir and the write measured an empty
	// folder and kept its 0 bytes (storageMaxAge; the Mac gate, 2026-12-24).
	made := filepath.Join(real, "made-by-hand")
	if err := os.Mkdir(made, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(made, filepath.Base(planted)), []byte("kept by hand\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Dir(planted)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(made, filepath.Dir(planted)); err != nil {
		t.Fatal(err)
	}
	return x, folder, real, planted
}

// workspaceOf is the workspace of session.
func workspaceOf(t *testing.T, x *xproc, session string) string {
	t.Helper()
	code, raw := x.get("/api/v0/sessions/" + session)
	var s struct {
		Session struct {
			Workspace string `json:"workspace"`
		} `json:"session"`
	}
	if code != 200 || json.Unmarshal(raw, &s) != nil || s.Session.Workspace == "" {
		t.Fatalf("session %s: %d %s", session, code, raw)
	}
	return s.Session.Workspace
}

// 7. After a turn of an agent with its own home, storage shows the agent's home
// and its cache, and the folder made by hand in work/homes/agents/ as
// unrecorded, which stays.
func TestXProcStorageReport(t *testing.T) {
	t.Parallel()
	x, folder, real, planted := storageSetup(t, "1000000000000")
	agent := newAgent(t, x, "Keeper", "direct", "agent")
	body := map[string]any{"folder": folder, "agent": agent, "prompt": "hi", "mode": "direct"}
	signInHome(t, x, "far", agent, body)
	code, st := x.startTurnX(body)
	if code/100 != 2 {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")

	open := waitStorage(t, x, "far", "one agent home", func(s *xStorage) bool {
		hb, homes := s.kind("agent_homes")
		return homes == 1 && hb > 0
	})
	if b, n := open.kind("unrecorded"); n != 1 || b <= 0 {
		t.Errorf("unrecorded: %d bytes, count %d, want the planted folder", b, n)
	}
	if open.Low || open.DiskFree != 1000000000000 || open.DiskTotal <= 0 {
		t.Errorf("disk: free %d total %d low %v, want the test's free, the disk's total, not low", open.DiskFree, open.DiskTotal, open.Low)
	}
	if b, _ := open.kind("store"); b <= 0 {
		t.Errorf("store: %d bytes, want the runner's record", b)
	}
	if open.Bytes <= 0 {
		t.Errorf("bytes %d, want the folder whole", open.Bytes)
	}
	if dirs, err := os.ReadDir(filepath.Join(real, "work", "caches")); err != nil || len(dirs) != 1 {
		t.Errorf("agents' caches: %v (%v), want the agent's", dirs, err)
	}
	if b, err := os.ReadFile(planted); err != nil || string(b) != "kept by hand\n" {
		t.Errorf("the planted folder: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(real, "state", "homes-made", "agents", "made-by-hand")); err == nil {
		t.Error("the runner recorded the planted folder as a home it made")
	}
}
