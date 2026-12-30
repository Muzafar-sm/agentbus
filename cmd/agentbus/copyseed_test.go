package main

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"testing"
)

// openSessionIn opens a session in the workspace ws of svc.
func openSessionIn(t *testing.T, svc *service, tok, ws string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"workspace": ws})
	code, out, raw := postAPI(t, svc, tok, "/api/v0/sessions", b)
	session, _ := out["session"].(string)
	if code != http.StatusCreated || session == "" {
		t.Fatalf("POST /api/v0/sessions in %s: %d %s", ws, code, raw)
	}
	return session
}

// newCopies is where a runner with its own folder at root makes copies, by
// the real path the runner uses (realRunnerFolder).
func newCopies(root string) string {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	return copiesIn(workOf(root))
}
