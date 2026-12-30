//go:build integration

package main

// Folders are part of a machine's report (DESIGN_0_6_11 3.1a), across real
// processes: agentbus up in a process of its own, and a runner of another
// machine in another. Control never opens folders.json, in up as in server:
// a typed path is a folder job to the machine, answered 202, and the folder
// reaches control in that machine's report.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// up's runner folder holds a folders.json no one can read. Before 0.6.11
// up's control opened it at start and stopped there. Now control never opens
// it: its own built-in runner cannot start, and a runner of another machine,
// the only one online, checks every typed path. Its folders reach control
// in its report, with when each appeared and the report's age; a workspace
// typed by path is made once the check registers it. The file is untouched.
func TestXProcTypedFolderOnRemoteRunnerUnderUp(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	home := t.TempDir()
	unreadable := []byte("not the folders of any machine")
	if err := os.MkdirAll(upRunnerState(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(upRunnerState(home), "folders.json"), unreadable, 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(ownEnv(t).Environ(), usedHome(t, home), "AGENTBUS_TEST_PROBE_MS=3000")
	// Cleanups run last first: up stops (startUp's), then its runner leaves.
	var up *upProc
	t.Cleanup(func() { waitRunnerGone(t, home, up.listens()) })
	up = startUp(t, bin, "up", "", env)
	x := &xproc{t: t, bin: bin, serverHome: home, base: "http://" + up.addr, tok: readToken(t, home)}
	t.Cleanup(func() {
		if t.Failed() {
			for _, f := range []string{"service.log", "runner.out"} {
				b, _ := os.ReadFile(filepath.Join(home, "logs", f))
				t.Logf("%s:\n%s", f, b)
			}
		}
	})
	x.startRunner(x.base, "far")
	folder, other := personFolder(t), personFolder(t)

	// A typed path: answered at once with the check, on the only machine online.
	c := actX(t, x, "folder.check", "", map[string]any{"folder": folder})
	if c.State != "done" || c.Result == nil || c.Result.FolderRef == "" {
		t.Fatalf("the check: %+v", c)
	}
	machine := c.Machine
	ref := c.Result.FolderRef

	// The folder is a row of the machine's report, with its age.
	type row struct {
		Ref, Name, Machine, Reason string
		Method, Fallback           string
		Since                      *time.Time `json:"since"`
		ReportedAt                 *time.Time `json:"reported_at"`
		Used                       *time.Time `json:"used"`
		Missing                    bool       `json:"missing"`
	}
	var got row
	waitFor(t, "the machine's report lists the folder", func() bool {
		code, b := x.get("/api/v0/folders")
		var list struct{ Folders []row }
		if code != 200 || json.Unmarshal(b, &list) != nil {
			return false
		}
		for _, f := range list.Folders {
			if f.Ref == ref {
				got = f
				return f.ReportedAt != nil
			}
		}
		return false
	})
	if got.Machine != machine || got.Name != filepath.Base(folder) || got.Since == nil || got.Reason != "" || got.Used == nil || got.Missing {
		t.Fatalf("the folder's row: %+v", got)
	}
	// The view is the runner's own report: GET /api/v0/runners/{id} holds
	// the folder in its folders section, from the same runner.
	far, ok := x.runnerNamed("far")
	if !ok {
		t.Fatal("no runner far")
	}
	code, b := x.get("/api/v0/runners/" + far.ID)
	var one struct {
		ID      string
		Machine string
		Folders []row
	}
	if code != 200 || json.Unmarshal(b, &one) != nil || one.ID != far.ID || one.Machine != machine {
		t.Fatalf("GET /api/v0/runners/%s: %d %s", far.ID, code, b)
	}
	if !slices.ContainsFunc(one.Folders, func(f row) bool { return f.Ref == ref && f.Machine == machine && f.Name == got.Name }) {
		t.Fatalf("the runner's report holds no row of the folder: %s", b)
	}
	// No copy is made, so none of how one would be is said.
	far, ok = x.runnerNamed("far")
	if !ok || got.Method != "" || got.Fallback != "" || far.Copies != nil {
		t.Fatalf("the report says how a copy is made: %+v %+v", got, far.Copies)
	}

	// A folder no longer there stays a row of the report, as missing, with
	// no method: its machine looks at each folder at each report
	// (folders.Tidy), and a screen says folder missing.
	if err := os.RemoveAll(folder); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the machine's report says the folder is missing", func() bool {
		code, b := x.get("/api/v0/folders")
		var list struct{ Folders []row }
		if code != 200 || json.Unmarshal(b, &list) != nil {
			return false
		}
		for _, f := range list.Folders {
			if f.Ref == ref {
				got = f
				return f.Missing
			}
		}
		return false
	})
	if got.Method != "" || got.Fallback != "" || got.Used == nil {
		t.Fatalf("the missing folder's row: %+v", got)
	}

	// A workspace typed by path: 202 with the check, made once it registers.
	key := "typed-" + testKey(t)
	code, b = x.post("/api/v0/workspaces", map[string]any{"folder": other, "mode": "direct", "idempotency_key": key})
	if code != 202 || json.Unmarshal(b, &c) != nil || c.Kind != "folder.check" || c.Result == nil || c.Result.Workspace == "" {
		t.Fatalf("POST /api/v0/workspaces with a typed folder: %d %s", code, b)
	}
	var ws struct {
		Workspace, Machine, Folder string
		FolderRef                  string `json:"folder_ref"`
	}
	waitFor(t, "the workspace is made", func() bool {
		code, b = x.post("/api/v0/workspaces", map[string]any{"folder": other, "mode": "direct", "idempotency_key": key})
		return code == 201 && json.Unmarshal(b, &ws) == nil
	})
	if ws.Workspace != c.Result.Workspace || ws.Machine != machine || ws.FolderRef == "" || ws.Folder != "" {
		t.Fatalf("the workspace made: %s, want %s on %s with no path", b, c.Result.Workspace, machine)
	}

	// Nothing wrote up's runner's folders.json, and control keeps no path.
	if b, err := os.ReadFile(filepath.Join(upRunnerState(home), "folders.json")); err != nil || string(b) != string(unreadable) {
		t.Fatalf("up's runner's folders.json: %q %v", b, err)
	}
	for _, pat := range []string{"jobs.db*", "events.db*"} {
		files, _ := filepath.Glob(filepath.Join(home, pat))
		for _, f := range files {
			if b, err := os.ReadFile(f); err == nil && (strings.Contains(string(b), folder) || strings.Contains(string(b), other)) {
				t.Errorf("%s holds a typed path", filepath.Base(f))
			}
		}
	}
}
