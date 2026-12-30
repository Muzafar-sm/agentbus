package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/store"
)

// POST /api/v0/workspaces takes mode direct. Any other, copy too, and none, is
// refused with 400 and nothing is recorded. A copy workspace made before 0.7.7
// reads back with its mode, and a session in it lists with it.
func TestWorkspaceMode(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	make := func(body string) (int, store.Workspace, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(body)))
		var ws store.Workspace
		_ = json.Unmarshal([]byte(raw), &ws)
		return resp.StatusCode, ws, raw
	}
	made := func() int {
		t.Helper()
		all, err := e.store.Workspaces()
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	code, ws, raw := make(`{"folder_ref":"fld_0000000000000005","mode":"direct"}`)
	if code != http.StatusCreated || ws.Mode != store.ModeDirect || strings.Contains(raw, "sandbox") {
		t.Errorf("direct: %d %s", code, raw)
	}
	if made, found, err := e.store.EventByID("", "", "wc_"+ws.ID); err != nil || !found || made.Mode != store.ModeDirect {
		t.Errorf("workspace.created mode %q (%v %v), want direct", made.Mode, found, err)
	}
	cp := store.Workspace{ID: e.copyWorkspace(t, "fld_000000000000000b", "")}
	before := made()
	for _, body := range []string{
		`{"folder_ref":"fld_0000000000000001"}`,
		`{"folder_ref":"fld_0000000000000003","mode":"copy"}`,
		`{"folder_ref":"fld_0000000000000003","mode":"copy","idempotency_key":"new"}`,
		`{"folders_of":{"workspace":"` + cp.ID + `"}}`,
	} {
		if code, _, raw := make(body); code != http.StatusBadRequest || !strings.Contains(raw, badMode) {
			t.Errorf("%s: %d %s, want 400 with badMode", body, code, raw)
		}
	}
	if n := made(); n != before {
		t.Errorf("the refused requests made %d workspaces", n-before)
	}
	for _, mode := range []string{"locked", "sandbox"} {
		if code, _, raw := make(`{"folder_ref":"fld_0000000000000009","mode":"` + mode + `"}`); code != http.StatusBadRequest || !strings.Contains(raw, badMode) {
			t.Errorf("mode %s: %d %s, want 400", mode, code, raw)
		}
	}
	// sandbox, the switch from before mode, is gone: a body that sends it is
	// refused as any unknown field is.
	for _, body := range []string{
		`{"folder_ref":"fld_0000000000000009","sandbox":true}`,
		`{"folder_ref":"fld_0000000000000009","mode":"direct","sandbox":false}`,
	} {
		if code, _, raw := make(body); code != http.StatusBadRequest || !strings.Contains(raw, badWorkspace) {
			t.Errorf("%s: %d %s, want 400", body, code, raw)
		}
	}

	// A copy workspace reads back with its mode, and a session in it lists
	// with it.
	resp, raw := do(t, e.req(t, "GET", "/api/v0/workspaces/"+cp.ID, nil))
	var back store.Workspace
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &back) != nil || back.Mode != store.ModeCopy || strings.Contains(raw, "sandbox") {
		t.Errorf("GET of a copy workspace: %d %s", resp.StatusCode, raw)
	}
	resp, raw = do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(`{"workspace":"`+cp.ID+`"}`)))
	var sc SessionCreated
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &sc) != nil {
		t.Fatalf("session: %d %s", resp.StatusCode, raw)
	}
	_, raw = do(t, e.req(t, "GET", "/api/v0/sessions", nil))
	var snap store.Snapshot
	if json.Unmarshal([]byte(raw), &snap) != nil {
		t.Fatalf("sessions: %s", raw)
	}
	found := false
	for _, s := range snap.Sessions {
		if s.ID == sc.Session {
			found = s.Mode == store.ModeCopy && s.Workspace == cp.ID
		}
	}
	if !found {
		t.Errorf("the session does not list with mode copy: %s", raw)
	}
}
