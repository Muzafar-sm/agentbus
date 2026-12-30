//go:build integration

package main

// A turn that fails because its model's vendor could not be reached is
// continued once the vendor is back, and its asker hears once (queue/retry.go),
// across processes: control and a separate runner, the fake agent calling the
// vendor through control's relay. On 2026-12-03 a DNS outage from 16:19 to
// 16:45 failed a builder's turn (t_ae182954813f7d94), then the turn that
// delivered that failure to its asker (t_e9c43f14edea93c5), and nothing woke
// anyone once the connection came back. The vendor here is a fake on a fixed
// loopback port that the test takes down and brings back: a call made while it
// is down fails on the dial, as a call does when DNS is out.

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// retryBody is every turn's model call, in Claude Code's layout, so own
// replay can rebuild each turn's history; @PROMPT@ is the turn's prompt.
const retryBody = `{"model":"claude-x","messages":[{"role":"user","content":[{"type":"text","text":"<system-reminder>r</system-reminder>"},{"type":"text","text":"@PROMPT@"}]},` +
	`{"role":"system","content":[{"type":"text","text":"# Environment\nenv\n\nToday's date is d.","cache_control":{"type":"ephemeral"}}]}],"tools":[{"name":"Bash","input_schema":{}}],"stream":true}`

// awayVendor is a fake vendor on a fixed loopback address that can be taken
// down (nothing listens: a call fails on the dial) and brought back.
type awayVendor struct {
	t    *testing.T
	addr string
	// awayAfter: once it answers a call whose body holds this, it goes down.
	awayAfter string

	mu     sync.Mutex
	srv    *http.Server
	l      net.Listener
	went   bool
	bodies []string
}

func newAwayVendor(t *testing.T, awayAfter string) *awayVendor {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	v := &awayVendor{t: t, addr: l.Addr().String(), awayAfter: awayAfter}
	v.serve(l)
	t.Cleanup(v.down)
	return v
}

func (v *awayVendor) url() string { return "http://" + v.addr }

func (v *awayVendor) serve(l net.Listener) {
	srv := &http.Server{Handler: http.HandlerFunc(v.answer)}
	v.mu.Lock()
	v.srv, v.l = srv, l
	v.mu.Unlock()
	go srv.Serve(l)
}

func (v *awayVendor) answer(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	v.mu.Lock()
	v.bodies = append(v.bodies, string(b))
	away := v.awayAfter != "" && !v.went && strings.Contains(string(b), v.awayAfter)
	if away {
		// Away from now on: no new connection is taken, and this one is
		// not kept for another call.
		v.went = true
		v.l.Close()
		w.Header().Set("Connection", "close")
	}
	v.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	io.WriteString(w, streamedReply)
}

// down stops listening and closes every connection, at the test's end.
func (v *awayVendor) down() {
	v.mu.Lock()
	srv := v.srv
	v.srv = nil
	v.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// back listens on the same address again.
func (v *awayVendor) back() {
	v.t.Helper()
	var l net.Listener
	waitFor(v.t, "the vendor to listen again on "+v.addr, func() bool {
		var err error
		l, err = net.Listen("tcp", v.addr)
		return err == nil
	})
	v.serve(l)
}

func (v *awayVendor) isDown() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.went
}

// calls is how many calls it has answered.
func (v *awayVendor) calls() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.bodies)
}

// heldSince says whether a call answered after the first n holds s.
func (v *awayVendor) heldSince(n int, s string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	for _, b := range v.bodies[min(n, len(v.bodies)):] {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

// startRetryServer starts control with its Anthropic upstream at v and the
// waits before a continue shortened to ms, and the fake agent asking as
// "ask someone", one call per turn through control's relay, and failing when
// that call fails.
func startRetryServer(t *testing.T, v *awayVendor, ms, asked string) *xproc {
	t.Helper()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + v.url(), "AGENTBUS_TEST_RETRY_MS=" + ms}, "claude")
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(x.serverHome, "logs", "service.log"))
			t.Logf("control's service.log:\n%s", b)
		}
	})
	x.setAgentEnv(
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"do the work"}`,
		"ABTEST_FAKE_ASKED="+asked,
		"ABTEST_FAKE_BODY="+retryBody,
		"ABTEST_FAKE_FAIL_5XX=1",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	return x
}

// resultsFrom is the turns of session that deliver a result of a turn of
// work, the session the work ran in.
func (x *xproc) resultsFrom(session, work string) []hearTurn {
	var out []hearTurn
	for _, t := range x.turnsIn(session) {
		if t.Origin != nil && t.Origin.Kind == "result" && t.Origin.Session == work {
			out = append(out, t)
		}
	}
	return out
}

// retries is the turns of session that continue a failed one.
func (x *xproc) retries(session string) []hearTurn {
	var out []hearTurn
	for _, t := range x.turnsIn(session) {
		if t.Origin != nil && t.Origin.Kind == "retry" {
			out = append(out, t)
		}
	}
	return out
}

// turnPrompt is a turn's prompt, as GET /api/v0/turns/{id} shows it.
func (x *xproc) turnPrompt(id string) string {
	x.t.Helper()
	code, b := x.get("/api/v0/turns/" + id)
	if code != 200 {
		x.t.Fatalf("GET /api/v0/turns/%s: %d %s", id, code, b)
	}
	var v struct {
		Turn struct {
			Prompt string `json:"prompt"`
		} `json:"turn"`
	}
	json.Unmarshal(b, &v)
	return v.Turn.Prompt
}

// The builder's turn fails while the vendor is away; it is continued once
// the vendor is back and finishes, and its asker hears once, with the turn
// that finished.
func TestXProcUnreachedTurnFinishesOnceBackAndItsAskerHearsOnce(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	v := newAwayVendor(t, "ask someone") // away once the asker's own call is answered
	x := startRetryServer(t, v, "300", asked)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	work, first := askedSession(t, asked)

	waitFor(t, "the asked turn failed and a turn continuing it", func() bool {
		failed := false
		for _, tt := range x.turnsIn(work) {
			failed = failed || tt.ID == first && tt.State == "failed"
		}
		return failed && len(x.retries(work)) > 0
	})
	if !v.isDown() {
		t.Fatal("the vendor was not away")
	}
	if got := x.resultsFrom(asker, work); len(got) != 0 {
		t.Fatalf("the asker heard %d results while the work was still being tried: %+v", len(got), got)
	}

	v.back()
	if r, err := http.Post(v.url()+"/v1/messages", "application/json", strings.NewReader("{}")); err != nil {
		t.Fatalf("the vendor is not back: %v", err)
	} else {
		r.Body.Close()
	}
	var done string
	waitFor(t, "a turn of the work finished once the vendor is back", func() bool {
		for _, tt := range x.retries(work) {
			if tt.State == "completed" {
				done = tt.ID
				return true
			}
		}
		return false
	})
	waitFor(t, "the asker hears", func() bool { return len(x.resultsFrom(asker, work)) > 0 })
	time.Sleep(3 * time.Second) // a second delivery would come within a few ticks
	got := x.resultsFrom(asker, work)
	if len(got) != 1 || got[0].Origin.Turn != done {
		t.Fatalf("the asker heard %+v; want once, of the finished turn %s", got, done)
	}
}

// The builder's work finishes, and the turn that delivers its result to the
// asker fails while the vendor is away. The asker's session is continued once
// the vendor is back, and that turn's model call holds the result.
func TestXProcDeliveredResultFailingOnDialIsDeliveredAgain(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	v := newAwayVendor(t, "do the work") // away once the asked turn's call is answered
	x := startRetryServer(t, v, "300", asked)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	work, _ := askedSession(t, asked)

	waitFor(t, "the delivered result failed and a turn continuing it", func() bool {
		failed := false
		for _, tt := range x.resultsFrom(asker, work) {
			failed = failed || tt.State == "failed"
		}
		return failed && len(x.retries(asker)) > 0
	})
	seen := v.calls()
	v.back()
	waitFor(t, "the asker's session continued once the vendor is back", func() bool {
		for _, tt := range x.retries(asker) {
			if tt.State == "completed" {
				return true
			}
		}
		return false
	})
	if !v.heldSince(seen, "[AgentBus notice: result, from agent ") {
		t.Fatal("no model call after the vendor came back held the delivered result")
	}
	if got := x.resultsFrom(asker, work); len(got) != 1 {
		t.Fatalf("%d turns delivered the result, want 1, then continued: %+v", len(got), got)
	}
}

// The vendor never comes back: the work is continued up to the limit, then
// ends failed, and the asker hears that, once.
func TestXProcUnreachedPastTheLimitEndsFailedAndTheAskerHears(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	v := newAwayVendor(t, "ask someone")
	x := startRetryServer(t, v, "50", asked)
	asker := startAsker(t, x, folder)
	waitFor(t, "the ask", func() bool { _, err := os.Stat(asked); return err == nil })
	work, first := askedSession(t, asked)

	var heard []hearTurn
	waitFor(t, "the asker hears", func() bool {
		heard = x.resultsFrom(asker, work)
		return len(heard) > 0
	})
	turns := x.turnsIn(work)
	if len(turns) != 9 {
		t.Fatalf("the work has %d turns, want the first and 8 that continue it", len(turns))
	}
	for _, tt := range turns {
		if tt.State != "failed" {
			t.Fatalf("turn %s of the work is %s, want failed", tt.ID, tt.State)
		}
	}
	p := x.turnPrompt(heard[0].ID)
	if heard[0].Origin.Turn != turns[0].ID || !strings.Contains(p, "could not be reached") ||
		!strings.Contains(p, "continued this work 8 times") || !strings.Contains(p, first) {
		t.Fatalf("the asker heard of %s:\n%s\nwant the last try, saying the vendor could not be reached and the tries stopped", heard[0].Origin.Turn, p)
	}
	time.Sleep(3 * time.Second)
	if got := x.resultsFrom(asker, work); len(got) != 1 {
		t.Fatalf("the asker heard %d times, want once", len(got))
	}
}
