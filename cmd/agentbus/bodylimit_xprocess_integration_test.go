//go:build integration

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// limitProxy is a proxy in front of control with a body limit, as nginx's
// client_max_body_size: a runner call whose body is over limit bytes is
// answered 413 in the proxy's own words (no mark of control's), for good.
// records counts the record batches it refused.
type limitProxy struct {
	srv     *httptest.Server
	records atomic.Int32
}

func newLimitProxy(t *testing.T, control string, limit int64) *limitProxy {
	t.Helper()
	p := &limitProxy{}
	u := mustURL(control)
	rp := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u) }, FlushInterval: -1}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v0/runner/") && r.ContentLength > limit {
			if strings.HasSuffix(r.URL.Path, "/record") {
				p.records.Add(1)
			}
			io.Copy(io.Discard, r.Body)
			http.Error(w, "413 Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

// A runner behind a proxy with a body limit: a turn with a long record ends
// completed, control holds its record whole, and the session's next turn starts
// and completes. The record goes in batches the proxy lets through (the runner
// halves them on its 413). (Before, the record never left the outbox, and every
// next turn of the session failed with FlushFailed.)
func TestXProcBodyLimitProxy(t *testing.T) {
	t.Parallel()
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	const limit = 512 << 10
	const fill = 700 << 10 // each message: the call's record is past the limit
	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_FILL="+strconv.Itoa(fill), "ABTEST_FAKE_STDOUT=done",
		`ABTEST_FAKE_BODY={"model":"claude-x","messages":[{"role":"user","content":"one @FILL@"},{"role":"assistant","content":"two @FILL@"},{"role":"user","content":"three"}]}`)
	proxy := newLimitProxy(t, x.base, limit)
	x.addRunnerVia(proxy.srv.URL, "far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "big"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("turn: %d %+v", code, st)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s), want completed; the runner's log:\n%s", state, why, x.runnerLogOf("far"))
	}
	if proxy.records.Load() == 0 {
		t.Fatal("the proxy refused no record batch: the test does not reach its limit")
	}
	// Its record, whole: the large call's two pieces, byte for byte.
	var exchange string
	waitFor(t, "the call's model.requested on control", func() bool {
		for _, e := range x.events(st.Session) {
			if e.Kind == "model.requested" && e.Exchange != "" {
				exchange = e.Exchange
				return true
			}
		}
		return false
	})
	var call struct {
		Pieces []struct {
			Hash string `json:"hash"`
		} `json:"pieces"`
	}
	waitFor(t, "the large call's body on control", func() bool {
		c, b := x.get("/api/v0/turns/" + st.Turn + "/calls/" + exchange)
		return c == 200 && json.Unmarshal(b, &call) == nil
	})
	want := map[string]bool{}
	for _, m := range []string{`{"role":"user","content":"one ` + strings.Repeat("<&> ", fill/4) + `"}`,
		`{"role":"assistant","content":"two ` + strings.Repeat("<&> ", fill/4) + `"}`} {
		h := sha256.Sum256([]byte(m))
		want[hex.EncodeToString(h[:])] = true
	}
	got := 0
	for _, p := range call.Pieces {
		if want[p.Hash] {
			got++
		}
	}
	if got != 2 {
		t.Fatalf("control's copy holds %d of the two large pieces byte for byte", got)
	}
	// The session's next turn starts: nothing of the first is left to send.
	code, st2 := x.startTurnX(map[string]any{"session": st.Session, "agent": "claude", "prompt": "again"})
	if code/100 != 2 || st2.Turn == "" {
		t.Fatalf("the next turn: %d %+v", code, st2)
	}
	if state, why := waitEndedState(t, x, st2.Turn); state != "completed" {
		t.Fatalf("the next turn ended %s (%s), want completed", state, why)
	}
}
