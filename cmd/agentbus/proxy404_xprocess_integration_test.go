//go:build integration

package main

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// notFoundHole is a proxy in front of control that, while on, answers every
// runner call 404 in its own words, as a proxy does while control's container
// restarts: no mark of control's (jobs.ReplyHeader). beats counts the
// attempts' heartbeats it answered so.
type notFoundHole struct {
	srv   *httptest.Server
	on    atomic.Bool
	beats atomic.Int32
}

func newNotFoundHole(t *testing.T, control string) *notFoundHole {
	t.Helper()
	h := &notFoundHole{}
	u := mustURL(control)
	p := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }, FlushInterval: -1}
	h.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.on.Load() && strings.HasPrefix(r.URL.Path, "/api/v0/runner/") {
			if strings.HasPrefix(r.URL.Path, "/api/v0/runner/attempts/") && strings.HasSuffix(r.URL.Path, "/heartbeat") {
				h.beats.Add(1)
			}
			http.Error(w, "404 page not found", http.StatusNotFound)
			return
		}
		p.ServeHTTP(w, r)
	}))
	t.Cleanup(h.srv.Close)
	return h
}

// A proxy's 404 while control's container restarts is no answer from
// control: a running turn on a separate runner rides it out, its heartbeats
// answered 404 several times in a row, and finishes once control answers
// again. (Review 2026-12-23: the attempt's heartbeat read any 404 as "not
// current" and stopped the turn.)
func TestXProcProxys404LeavesARunningTurnRunning(t *testing.T) {
	t.Parallel() // its own control, runner and data folders
	folder := t.TempDir()
	x := startServer(t, "claude")
	report, release := filepath.Join(t.TempDir(), "report"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_STDOUT=done")
	hole := newNotFoundHole(t, x.base)
	x.addRunnerVia(hole.srv.URL, "far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the turn's agent to run", func() bool { _, err := os.Stat(report); return err == nil })
	hole.on.Store(true)
	const stopped = "is no longer current; its turn was stopped"
	waitFor(t, "three heartbeats answered 404 by the proxy, or the turn stopped", func() bool {
		return hole.beats.Load() >= 3 || strings.Contains(x.runnerLogOf("far"), stopped)
	})
	if strings.Contains(x.runnerLogOf("far"), stopped) {
		t.Fatalf("a proxy's 404 stopped the running turn:\n%s", x.runnerLogOf("far"))
	}
	hole.on.Store(false)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want completed", state, why)
	}
}
