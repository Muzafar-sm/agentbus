//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// A turn's token across processes (#150): control and a separate runner,
// which reaches control through a proxy that holds the attempt's finish, as
// a large upload does. The test calls control's API with the agent's token
// once the agent exits, as a process it left behind would. The runner's live
// forward brings run.ended to control first, so the token gets 401 while the
// finish is still held. Before the fix it worked until the finish.

// finishHoldProxy passes every call on to control, and holds an attempt's
// finish until the test lets it go.
type finishHoldProxy struct {
	srv  *httptest.Server
	hold chan struct{} // closed: finishes go on
	once sync.Once
	mu   sync.Mutex
	went bool // a finish went on to control
}

func newFinishHoldProxy(t *testing.T, base string) *finishHoldProxy {
	t.Helper()
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	p := &finishHoldProxy{hold: make(chan struct{})}
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }, FlushInterval: -1}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v0/runner/attempts/") && strings.HasSuffix(r.URL.Path, "/finish") {
			select {
			case <-p.hold:
			case <-r.Context().Done():
				return
			}
			p.mu.Lock()
			p.went = true
			p.mu.Unlock()
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(func() { p.letGo(); p.srv.CloseClientConnections(); p.srv.Close() })
	return p
}

// letGo lets every finish go on to control.
func (p *finishHoldProxy) letGo() { p.once.Do(func() { close(p.hold) }) }

func (p *finishHoldProxy) finished() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.went
}

func TestXProcTurnTokenEndsWhenChildExits(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x := startServer(t, "claude")
	p := newFinishHoldProxy(t, x.base)
	report := filepath.Join(t.TempDir(), "report")
	release := filepath.Join(t.TempDir(), "go")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release,
		"ABTEST_FAKE_STDOUT=done", "ABTEST_FAKE_WRITE=made.txt=hello")
	x.addRunnerVia(p.srv.URL, "far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the agent's report", func() bool { _, err := os.Stat(report); return err == nil })
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var rep fakeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	tok := rep.ToolsToken
	if !strings.HasPrefix(tok, "abr_") {
		t.Fatalf("no control-minted turn token for the agent's tool server: %q", tok)
	}
	call := func() int {
		req, _ := http.NewRequest("GET", x.base+"/api/v0/sessions/"+st.Session+"/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if c := call(); c != http.StatusOK {
		t.Fatalf("the running turn's token: %d, want 200", c)
	}
	// The agent exits now; the left-behind caller is this test.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	// The finish is held until the token is refused: a token that worked
	// until the finish would never be refused here, and the wait would not
	// end.
	waitFor(t, "the turn token to be refused while the finish is held", func() bool { return call() == http.StatusUnauthorized })
	if p.finished() {
		t.Fatal("a finish reached control while it was held")
	}
	p.letGo()
	waitFor(t, "the finish to reach control", p.finished)
}
