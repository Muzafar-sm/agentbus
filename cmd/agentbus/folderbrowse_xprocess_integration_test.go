//go:build integration

package main

// Browsing a machine's folders across real processes: agentbus server in
// one, a runner in another, with a HOME of the test's own. A listing and a
// make are machine actions (POST /api/v0/machine-actions, kinds folder.list
// and folder.make), folder jobs to the runner, read at GET
// /api/v0/machine-actions/{id}; a session starts in a made folder only
// through the typed-folder routes.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// actionX is a machine action as the API answers it, with a folder kind's
// result read into one struct.
type actionX struct {
	ID, Kind, Machine, State, Refused string
	Result                            *struct {
		Path, Parent, Home string
		Folders            *[]string
		FolderRef          string `json:"folder_ref"`
		Workspace          string
	}
}

// path is the result's path, "" with none.
func (c actionX) path() string {
	if c.Result == nil {
		return ""
	}
	return c.Result.Path
}

// folders is the result's folders, nil with none.
func (c actionX) folders() *[]string {
	if c.Result == nil {
		return nil
	}
	return c.Result.Folders
}

// actX asks the machine for an action of kind with input (machine "" for
// the only one online), wants 202 with it, and waits for it to end.
func actX(t *testing.T, x *xproc, kind, machine string, input map[string]any) actionX {
	t.Helper()
	body := map[string]any{"kind": kind, "input": input}
	if machine != "" {
		body["machine"] = machine
	}
	code, b := x.post("/api/v0/machine-actions", body)
	var c actionX
	if code != 202 || json.Unmarshal(b, &c) != nil || c.ID == "" || c.Machine == "" || c.Kind != kind || c.State != "queued" {
		t.Fatalf("POST /api/v0/machine-actions %v: %d %s", body, code, b)
	}
	waitFor(t, "the machine action ends", func() bool {
		code, b := x.get("/api/v0/machine-actions/" + c.ID)
		return code == 200 && json.Unmarshal(b, &c) == nil && c.State != "queued"
	})
	return c
}

func TestXProcFolderBrowseAndMake(t *testing.T) {
	t.Parallel()
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: t.TempDir(), agentEnv: fakeLoginVars(t)}
	home := ""
	for _, kv := range x.agentEnv {
		if v, ok := strings.CutPrefix(kv, "HOME="); ok {
			home = v
		}
	}
	// The runner's home: two folders (one hidden), a file, and a link to a
	// folder. The file's content is never read.
	for _, d := range []string{"alpha", ".hidden"} {
		if err := os.Mkdir(filepath.Join(home, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "note.txt"), []byte("not a folder"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "alpha"), filepath.Join(home, "link")); err != nil {
		t.Fatal(err)
	}
	env := append(ownEnv(t).Environ(), usedHome(t, x.serverHome))
	addr := x.spawn(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"}, env, reListening)
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	x.startRunner(x.base, "far")

	// No path: the runner's home, on the only machine online.
	c := actX(t, x, "folder.list", "", map[string]any{})
	if c.State != "done" || c.path() != home || c.Result.Home != home || c.Result.Parent != filepath.Dir(home) || c.folders() == nil ||
		!slices.Equal(*c.folders(), []string{".hidden", "alpha", "link"}) {
		t.Fatalf("the home's listing: %+v", c)
	}
	machine := c.Machine

	// A path, given uncleaned: listed clean, empty, its parent the home.
	c = actX(t, x, "folder.list", machine, map[string]any{"path": home + "/alpha/../alpha/"})
	if c.State != "done" || c.path() != filepath.Join(home, "alpha") || c.Result.Parent != home || c.folders() == nil || len(*c.folders()) != 0 {
		t.Fatalf("alpha's listing: %+v", c)
	}
	// Up from the home: its parent lists the home by name.
	c = actX(t, x, "folder.list", "", map[string]any{"path": filepath.Dir(home)})
	if c.State != "done" || c.folders() == nil || !slices.Contains(*c.folders(), filepath.Base(home)) {
		t.Fatalf("the home's parent's listing: %+v", c)
	}
	// A file is not listed.
	if c = actX(t, x, "folder.list", "", map[string]any{"path": filepath.Join(home, "note.txt")}); c.State != "refused" || c.Refused == "" || c.Result != nil {
		t.Fatalf("a file's listing: %+v", c)
	}

	// Make a folder in the listed home: made, and nothing more.
	made := filepath.Join(home, "fresh")
	c = actX(t, x, "folder.make", "", map[string]any{"path": home, "name": "fresh"})
	if c.State != "done" || c.path() != made || c.Result.FolderRef != "" || c.Result.Workspace != "" {
		t.Fatalf("the make: %+v", c)
	}
	if fi, err := os.Stat(made); err != nil || !fi.IsDir() {
		t.Fatalf("the made folder: %v", err)
	}
	c = actX(t, x, "folder.list", "", map[string]any{})
	if c.folders() == nil || !slices.Contains(*c.folders(), "fresh") {
		t.Fatalf("the home after the make: %+v", c)
	}
	// It registered nothing: no machine's report lists a folder yet.
	if len(x.folders()) != 0 {
		t.Fatalf("a make registered a folder: %+v", x.folders())
	}

	// The session starts in it through the typed-folder routes, as today.
	key := "made-" + testKey(t)
	code, b := x.post("/api/v0/workspaces", map[string]any{"folder": made, "mode": "direct", "idempotency_key": key})
	if code != 202 {
		t.Fatalf("POST /api/v0/workspaces with the made folder: %d %s", code, b)
	}
	var ws struct {
		Workspace string
		FolderRef string `json:"folder_ref"`
	}
	waitFor(t, "the workspace is made", func() bool {
		code, b = x.post("/api/v0/workspaces", map[string]any{"folder": made, "mode": "direct", "idempotency_key": key})
		return code == 201 && json.Unmarshal(b, &ws) == nil
	})
	if ws.FolderRef == "" {
		t.Fatalf("the workspace: %s", b)
	}
	if code, b = x.post("/api/v0/sessions", map[string]any{"workspace": ws.Workspace}); code != 201 {
		t.Fatalf("POST /api/v0/sessions in the made folder's workspace: %d %s", code, b)
	}

	// A bad name is refused before anything is queued.
	for _, name := range []string{"", ".", "..", "a/b"} {
		if code, b := x.post("/api/v0/machine-actions", map[string]any{"kind": "folder.make", "input": map[string]any{"path": home, "name": name}}); code != 400 {
			t.Errorf("name %q: %d %s", name, code, b)
		}
	}
	// A folder already of that name is refused, never reused.
	if err := os.WriteFile(filepath.Join(made, "kept.txt"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	if c = actX(t, x, "folder.make", "", map[string]any{"path": home, "name": "fresh"}); c.State != "refused" || !strings.Contains(c.Refused, "already there") || c.Result != nil {
		t.Fatalf("a make of an existing name: %+v", c)
	}
	if b, err := os.ReadFile(filepath.Join(made, "kept.txt")); err != nil || string(b) != "kept" {
		t.Fatalf("the existing folder changed: %q %v", b, err)
	}
	// A missing parent is refused, and is not made.
	missing := filepath.Join(home, "nope")
	if c = actX(t, x, "folder.make", "", map[string]any{"path": missing, "name": "x"}); c.State != "refused" || !strings.Contains(c.Refused, "does not exist") {
		t.Fatalf("a make in a missing parent: %+v", c)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("the missing parent was made: %v", err)
	}

	// Control's disk holds no path a listing or make named.
	for _, pat := range []string{"jobs.db*", "events.db*"} {
		files, _ := filepath.Glob(filepath.Join(x.serverHome, pat))
		for _, f := range files {
			if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), home) {
				t.Errorf("%s holds a path of the runner's home", filepath.Base(f))
			}
		}
	}
}
