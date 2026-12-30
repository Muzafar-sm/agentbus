//go:build integration

package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/run"
)

// A folder registered while the machine's runner has a report on its way,
// built before the folder was, is listed once the registration is done: the
// runner is the one writer of its machine's report. The order is made on
// purpose. The runner's first report, which carries no folder, is held until
// the runner works on a folder (an attempt of its own) or both folders are
// registered. Should control refuse it as stale (409), because another writer
// put a newer report on the runner's row, the runner sends the same body
// again as a newer generation: that one passes, and the runner's next report
// is held until the workspace is asked for. With the test writing reports
// onto the runner's row (main c16054e), control then listed neither folder,
// and the workspace was refused (CI run 50162680846 on macOS).
func TestFolderRefWhileTheRunnerReports(t *testing.T) {
	var once, settle sync.Once
	release, settled, asked := make(chan struct{}), make(chan struct{}), make(chan struct{})
	free := func() { once.Do(func() { close(release) }) }
	var mu sync.Mutex
	var heldCaps string
	resent := false
	capsOf := func(b []byte) string {
		var v struct {
			Capabilities json.RawMessage `json:"capabilities"`
		}
		_ = json.Unmarshal(b, &v)
		return string(v.Capabilities)
	}
	wrap := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.URL.Path, "/api/v0/runner/attempts/") {
				free() // the runner works on a folder: its held report may go
			}
			if r.URL.Path != "/api/v0/runner/heartbeat" {
				next.ServeHTTP(w, r)
				return
			}
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			c := capsOf(b)
			if c == "" || c == "null" {
				next.ServeHTTP(w, r)
				return
			}
			mu.Lock()
			first, again, after := heldCaps == "", heldCaps == c, resent
			switch {
			case first:
				heldCaps = c
			case again:
				resent = true
			}
			mu.Unlock()
			switch {
			case first:
				<-release
			case after && !again:
				<-asked // the runner's next report, after its stale one
			}
			rec := httptest.NewRecorder()
			next.ServeHTTP(rec, r)
			// The held report is settled once control took it, or took the
			// same body sent again after refusing it.
			if (first && rec.Code != http.StatusConflict) || (again && !first) {
				settle.Do(func() { close(settled) })
			}
			for k, v := range rec.Header() {
				w.Header()[k] = v
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(rec.Body.Bytes())
		})
	}
	// No turn runs here: an agent that exits at once.
	wire := func(string, string, run.Access) (run.Launch, error) {
		return run.Launch{Path: "/bin/true"}, nil
	}
	e := stackEnv(t, stack{wire: wire, wrap: wrap, holdsReport: true})
	one, two := t.TempDir(), t.TempDir()
	r1, machine := e.folderRef(t, one)
	r2, _ := e.folderRef(t, two)
	free()
	<-settled
	t.Cleanup(func() {
		select {
		case <-asked:
		default:
			close(asked)
		}
	})
	// Each folder is known by its machine's report: a workspace of each, by
	// reference alone, finds its machine there (a workspace of both was a
	// copy, and Copy is retired).
	for _, ref := range []string{r1, r2} {
		code, out := as(t, e, token, "POST", "/api/v0/workspaces", `{"folder_ref":"`+ref+`","mode":"direct"}`)
		if code != http.StatusCreated || !strings.Contains(out, machine) {
			t.Fatalf("a workspace of %s: %d %s", ref, code, out)
		}
	}
	close(asked)
}
