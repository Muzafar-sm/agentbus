//go:build integration

package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// An agent's turn token makes a workspace within its own authority (0.6.6, his
// call 2026-11-24): on its own machine, an agent in a folder one of any folder
// there, and an agent in a scratch none. Copy is retired (0.7.7): no token makes
// a copy. A Direct agent's direct
// workspace is recorded with its maker, and its session runs turns there.
func TestAgentMakesWorkspaceWithinAuthority(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	defer func() {
		for _, p := range []string{"direct", "scratch", "builder"} {
			release(dir, p)
		}
	}()
	f1, f2 := t.TempDir(), t.TempDir()
	os.WriteFile(filepath.Join(f1, "a.txt"), []byte("one\n"), 0o600)
	ref1, _ := e.folderRef(t, f1)
	ref2, _ := e.folderRef(t, f2)

	refused := func(tok, method, path, body, want string) {
		t.Helper()
		code, out := as(t, e, tok, method, path, body)
		if code != 403 || !strings.Contains(out, want) {
			t.Fatalf("%s %s %s: %d %s, want 403 %q", method, path, body, code, out, want)
		}
	}
	gone := func(tok, body string) {
		t.Helper()
		before, _ := e.store.Workspaces()
		if code, out := as(t, e, tok, "POST", "/api/v0/workspaces", body); code != 400 {
			t.Fatalf("a copy workspace %s: %d %s, want 400", body, code, out)
		}
		if after, _ := e.store.Workspaces(); len(after) != len(before) {
			t.Fatalf("a refused workspace %s was recorded", body)
		}
	}
	session := func(tok, ws string) string {
		t.Helper()
		code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{"workspace":"`+ws+`"}`)
		if code != 201 {
			t.Fatalf("session in %s: %d %s", ws, code, out)
		}
		var sc SessionCreated
		if json.Unmarshal([]byte(out), &sc) != nil || sc.Workspace != ws {
			t.Fatalf("session: %s", out)
		}
		return sc.Session
	}

	// A Direct agent: no copy, by default or named; a Direct workspace of any
	// folder of its machine, which records its maker; another machine passes
	// its door, and what follows is the route's (that machine is offline).
	parent := e.firstTurn(t, f1, "claude", "direct")
	dtok := tokenOf(t, dir, "direct")
	gone(dtok, `{"folder":"`+f2+`"}`)
	gone(dtok, `{"folder_ref":"`+ref2+`","mode":"copy"}`)
	code, out := asUntilMade(t, e, dtok, `{"folder":"`+f2+`","mode":"direct"}`)
	var w store.Workspace
	if code != 201 || json.Unmarshal([]byte(out), &w) != nil || w.Mode != store.ModeDirect || len(w.Folders) != 1 || w.Folders[0].FolderRef != ref2 {
		t.Fatalf("a Direct agent's Direct workspace: %d %s", code, out)
	}
	if maker, err := e.store.WorkspaceMaker(ids.WorkspaceID(w.ID)); err != nil || maker == "" {
		t.Fatalf("the workspace's maker is not recorded: %q %v", maker, err)
	}
	if code, out := as(t, e, dtok, "POST", "/api/v0/workspaces", `{"folder":"`+f2+`","machine":"con_0000000000000000","mode":"direct"}`); code != 503 {
		t.Fatalf("a Direct agent's workspace on another machine: %d %s, want 503 (offline), not refused", code, out)
	}
	code, out = as(t, e, dtok, "POST", "/api/v0/turns", `{"session":"`+session(dtok, w.ID)+`","agent":"claude","prompt":"builder"}`)
	if code != 202 {
		t.Fatalf("start builder: %d %s", code, out)
	}
	if pwd := pwdOf(t, dir, "builder"); !sameFolder(pwd, f2) {
		t.Fatalf("the builder runs in %s, want the folder itself %s", pwd, f2)
	}
	if code, out := as(t, e, dtok, "GET", "/api/v0/sessions/"+parent.Session+"/events", ""); code != 200 {
		t.Fatalf("the maker reads its own session: %d %s", code, out)
	}

	// An agent in a scratch: no copy of a folder; no direct workspace; no
	// session in another's.
	startTurn(t, e, `{"agent":"claude","prompt":"scratch"}`)
	ctok := tokenOf(t, dir, "scratch")
	gone(ctok, `{"folder_ref":"`+ref1+`"}`)
	gone(ctok, `{"folder_ref":"`+ref2+`"}`)
	gone(ctok, `{"folders":[{"folder_ref":"`+ref1+`"},{"folder_ref":"`+ref2+`"}]}`)
	gone(ctok, `{"folder":"`+f1+`"}`)
	refused(ctok, "POST", "/api/v0/workspaces", `{"folder_ref":"`+ref1+`","mode":"direct"}`, agentNoWorkspace)
	refused(ctok, "POST", "/api/v0/sessions", `{"workspace":"`+w.ID+`"}`, turnWorkspaceRefused)
	if code, out := as(t, e, ctok, "GET", "/api/v0/workspaces/"+w.ID, ""); code != 200 {
		t.Fatalf("an agent in a scratch reads another's workspace: %d %s", code, out)
	}
	// The same idempotency_key and body from another maker is another
	// request, never the first maker's workspace handed back; the first maker's
	// retry gets its own.
	keyed := `{"folder_ref":"` + ref2 + `","mode":"direct","idempotency_key":"k1"}`
	_, first := asUntilMade(t, e, dtok, keyed)
	var fw store.Workspace
	if json.Unmarshal([]byte(first), &fw) != nil || fw.ID == "" {
		t.Fatalf("the keyed workspace: %s", first)
	}
	if code, out := as(t, e, ctok, "POST", "/api/v0/workspaces", keyed); code != 403 {
		t.Fatalf("another maker's key: %d %s, want it refused", code, out)
	}
	if _, again := asUntilMade(t, e, dtok, keyed); !strings.Contains(again, fw.ID) {
		t.Fatalf("the maker's retry: %s, want %s", again, fw.ID)
	}
}

// sameFolder says a and b are one folder, through links.
func sameFolder(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra != "" && ra == rb
}

// asUntilMade posts the workspace body as tok with an idempotency_key (a
// fresh one unless it names its own), again with it while it answers 202: a typed folder is checked on its
// machine first, and the workspace is made once it is registered.
func asUntilMade(t *testing.T, e *env, tok, body string) (int, string) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(body), &m); err != nil {
		t.Fatal(err)
	}
	if m["idempotency_key"] == nil {
		m["idempotency_key"] = "made-" + queue.NewID("")
	}
	b, _ := json.Marshal(m)
	var code int
	var out string
	testwait.Until(t, "the workspace made", func() bool {
		code, out = as(t, e, tok, "POST", "/api/v0/workspaces", string(b))
		return code != 202
	})
	return code, out
}
