//go:build integration

package main

// A runner that does not hear control's answers to its start keeps its turn,
// across processes: control and a runner of their own, with a proxy between
// them that hands each start to control and loses the answer, as a connection
// lost mid-call does (a control too slow for the runner's 10 s client did,
// before 2026-12-20). The runner sends the start again a
// second later, and sends no heartbeat until one is answered (runner.work), so
// its starts are the only calls control hears from it. Control's clock moves on
// a step short of half a lease at each start, so no step counts as control
// away (queue.ExtendLeasesWhenAway), and together they outlast the lease. Seen
// 2026-12-15 on CI run 49515800048 (macOS, a loaded runner): the lease counted
// from the first start ran out under the starts sent again, and the turn of a
// runner that never stopped calling ended failed, runner_lost.

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
)

var reStartCall = regexp.MustCompile(`^/api/v0/runner/attempts/[^/]+/start$`)

// lostStartProxy forwards HTTP to control, and loses control's answer to the
// first lose starts: each reaches control whole, and the runner's connection
// is closed with no answer. Before it hands control the start after the
// first, it moves control's clock on by step (clock, the file of
// AGENTBUS_TEST_CLOCK_SKEW_FILE).
type lostStartProxy struct {
	srv *httptest.Server

	mu     sync.Mutex
	starts int
}

func newLostStartProxy(t *testing.T, base, clock string, lose int, step time.Duration) *lostStartProxy {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	p := &lostStartProxy{}
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }, FlushInterval: -1}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || !reStartCall.MatchString(r.URL.Path) {
			rp.ServeHTTP(w, r)
			return
		}
		p.mu.Lock()
		p.starts++
		n := p.starts
		p.mu.Unlock()
		if n > 1 {
			// Whole, then renamed into place: control never reads half a number.
			skew := []byte(strconv.FormatInt((time.Duration(n-1) * step).Milliseconds(), 10))
			if err := os.WriteFile(clock+".new", skew, 0o600); err != nil {
				t.Errorf("move control's clock: %v", err)
			} else if err := os.Rename(clock+".new", clock); err != nil {
				t.Errorf("move control's clock: %v", err)
			}
		}
		if n > lose {
			rp.ServeHTTP(w, r)
			return
		}
		rp.ServeHTTP(httptest.NewRecorder(), r) // control takes it; its answer is lost
		if c, _, err := http.NewResponseController(w).Hijack(); err == nil {
			c.Close()
		}
	}))
	t.Cleanup(func() { p.srv.CloseClientConnections(); p.srv.Close() })
	return p
}

func (p *lostStartProxy) url() string { return p.srv.URL }

func (p *lostStartProxy) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

func TestXProcRunnerKeepsTurnWhoseStartAnswersAreLost(t *testing.T) {
	t.Parallel() // its own control, runner, proxy and data folder
	folder := t.TempDir()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	// Four starts lost, each a third of a lease after the one before: the last
	// one control hears comes 4/3 of a lease after the first.
	const lose = 4
	step := jobs.Lease / 3
	p := newLostStartProxy(t, x.base, clock, lose, step)
	mark := filepath.Join(t.TempDir(), "stopped")
	x.setAgentEnv("ABTEST_FAKE_TERM_MARK="+mark, "ABTEST_FAKE_STDOUT=done")
	// The runner reaches control only through the proxy.
	x.addRunnerVia(p.url(), "far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s) after %d of its starts' answers were lost, %s apart, want completed", state, why, lose, step)
	}
	if n := p.count(); n != lose+1 {
		t.Errorf("the runner sent %d starts, want %d: %d lost and the one answered", n, lose+1, lose)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the runner stopped the agent of a turn control still held")
	}
}
