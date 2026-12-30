//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// runOut is the error a client's own limit gives (http.Client.Timeout).
type runOut struct{}

func (runOut) Error() string   { return "the call ran out" }
func (runOut) Timeout() bool   { return true }
func (runOut) Temporary() bool { return true }

// failOnce hands every call to control, but fails the first runner
// heartbeat that fail picks: with fail's error, or its reply.
type failOnce struct {
	mu   sync.Mutex
	done bool
	seen []int64 // the generation of each heartbeat sent
	fail func(b jobs.RunnerBeat) (*http.Response, error)
}

func (f *failOnce) RoundTrip(r *http.Request) (*http.Response, error) {
	if strings.HasSuffix(r.URL.Path, "/api/v0/runner/heartbeat") && r.Body != nil {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var b jobs.RunnerBeat
		_ = json.Unmarshal(body, &b)
		f.mu.Lock()
		f.seen = append(f.seen, b.Generation)
		first := !f.done
		f.mu.Unlock()
		if first {
			if resp, err := f.fail(b); resp != nil || err != nil {
				f.mu.Lock()
				f.done = true
				f.mu.Unlock()
				if resp != nil {
					resp.Request = r
				}
				return resp, err
			}
		}
	}
	return http.DefaultTransport.RoundTrip(r)
}

// restartWorld is a runner control knows, its saved identity and control,
// for a restart's Enroll.
func restartWorld(t *testing.T) (Config, *queue.Queue, queue.Runner) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: filepath.Join(t.TempDir(), "ab"), TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := openQueue(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	tok := queue.NewID("abr_")
	rn, err := q.RegisterRunner(queue.DefaultTeam, "saved", nil, queue.HashToken(tok), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RunnerBeat(rn.ID, queue.Beat{Generation: 7, Report: &queue.Capabilities{}}); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(dir, "runner.state")
	if err := SaveIdentity(stateFile, rn, tok, int64(50), int64(2000)); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(mainTok), EnrollToken: enrollTok})
	if err != nil {
		t.Fatal(err)
	}
	plane := httptest.NewServer(s)
	t.Cleanup(plane.Close)
	return Config{Queue: plane.URL, Name: "saved", StateFile: stateFile, Engine: eng, Store: st,
		Workdir: filepath.Join(dir, "wt"), Logf: t.Logf}, q, rn
}

// A restarted runner whose first call to control runs out tries it again,
// with the take loops' retry, and starts. (Flake shape 1, 2026-12-20: a
// control slow under load outlasted the runner's 10 s client, a guess, and
// the restarted runner stopped with the call's error.)
func TestRestartTriesARunOutCallAgain(t *testing.T) {
	cfg, q, rn := restartWorld(t)
	tr := &failOnce{fail: func(jobs.RunnerBeat) (*http.Response, error) { return nil, runOut{} }}
	cfg.HTTP = &http.Client{Transport: tr}
	r, err := Enroll(context.Background(), cfg)
	if err != nil {
		t.Fatalf("a restart whose first call ran out: %v", err)
	}
	if r.ID() != rn.ID {
		t.Fatalf("the runner started as %s, want its saved identity %s", r.ID(), rn.ID)
	}
	if got, err := q.GetRunner(queue.DefaultTeam, rn.ID); err != nil || got.Generation != 8 {
		t.Fatalf("control holds generation %d (%v), want the restart's first report, 8", got.Generation, err)
	}
	if len(tr.seen) < 3 || tr.seen[0] != 0 || tr.seen[1] != 0 {
		t.Fatalf("heartbeats sent %v, want the identity check twice, then the report", tr.seen)
	}
}

// A restarted runner whose first report control does not take sends it
// again until control takes it. (Flake shape 1, 2026-12-20: one failed
// report stopped the restarted runner.)
func TestRestartSendsItsFirstReportAgain(t *testing.T) {
	cfg, q, rn := restartWorld(t)
	tr := &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
		if b.Generation == 0 {
			return nil, nil // the identity check goes through
		}
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: http.Header{},
			Body: io.NopCloser(strings.NewReader(`{"error":"busy"}`))}, nil
	}}
	cfg.HTTP = &http.Client{Transport: tr}
	if _, err := Enroll(context.Background(), cfg); err != nil {
		t.Fatalf("a restart whose first report was not taken: %v", err)
	}
	if got, err := q.GetRunner(queue.DefaultTeam, rn.ID); err != nil || got.Generation != 8 {
		t.Fatalf("control holds generation %d (%v), want the restart's first report, 8", got.Generation, err)
	}
}

// A proxy's 404 or 401 while control restarts, with no mark of control's
// (jobs.ReplyHeader), is no answer: a restarted runner waits it out and keeps
// its saved identity, for its identity check and for its first report alike,
// never enrolling anew as on control's own refusal. (Review 2026-12-23: any
// 404 from control's address read as control's.)
func TestRestartWaitsOutAProxysRefusal(t *testing.T) {
	for _, check := range []bool{true, false} {
		for _, code := range []int{http.StatusNotFound, http.StatusUnauthorized} {
			cfg, _, rn := restartWorld(t)
			cfg.EnrollToken = enrollTok
			cfg.HTTP = &http.Client{Transport: &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
				if (b.Generation == 0) != check {
					return nil, nil // the other call goes through
				}
				return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": {"text/plain"}},
					Body: io.NopCloser(strings.NewReader("404 page not found"))}, nil
			}}}
			r, err := Enroll(context.Background(), cfg)
			if err != nil {
				t.Fatalf("identity check %v, a proxy's %d: %v", check, code, err)
			}
			if r.ID() != rn.ID {
				t.Fatalf("identity check %v, a proxy's %d: the runner is %q, want the saved %s", check, code, r.ID(), rn.ID)
			}
		}
	}
}

// A restart that waits for control ends when the runner is stopped, and
// logs no retry once it is stopping.
func TestRestartWaitEndsWithTheRunner(t *testing.T) {
	cfg, _, _ := restartWorld(t)
	var mu sync.Mutex
	var lines []string
	cfg.Logf = func(format string, args ...any) {
		mu.Lock()
		lines = append(lines, fmt.Sprintf(format, args...))
		mu.Unlock()
	}
	ctx, cancel := context.WithCancel(context.Background())
	tr := &failOnce{fail: func(jobs.RunnerBeat) (*http.Response, error) { cancel(); return nil, runOut{} }}
	cfg.HTTP = &http.Client{Transport: tr}
	if _, err := Enroll(ctx, cfg); err == nil {
		t.Fatal("a restart stopped while it waited for control started")
	}
	mu.Lock()
	defer mu.Unlock()
	for _, l := range lines {
		if strings.Contains(l, "retrying") {
			t.Errorf("a stopped restart logged a retry: %q", l)
		}
	}
}

// up's built-in runner (Config.GiveUp) stops when control does not answer its
// identity check or its first report: up may have stopped, and nothing else
// makes a runner leave before Enroll returns. A control that answers 503 is
// there, so that call is sent again.
func TestRestartOfUpsRunnerStopsWithoutControl(t *testing.T) {
	for _, check := range []bool{true, false} {
		cfg, _, _ := restartWorld(t)
		cfg.Retire, cfg.GiveUp = make(chan struct{}), make(chan struct{}) // up's own runner
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		retried := false
		cfg.Logf = func(format string, args ...any) {
			if strings.Contains(fmt.Sprintf(format, args...), "retrying") {
				retried = true
				cancel() // ends the wait, which has no end of its own
			}
		}
		tr := &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
			if (b.Generation == 0) != check {
				return nil, nil // the other call goes through
			}
			return nil, runOut{}
		}}
		cfg.HTTP = &http.Client{Transport: tr}
		if _, err := Enroll(ctx, cfg); err == nil || !tr.done || retried {
			t.Errorf("identity check %v, no answer (%v): error %v, waited to try again %v; want an error and no wait", check, tr.done, err, retried)
		}
	}
	cfg, _, _ := restartWorld(t)
	cfg.Retire, cfg.GiveUp = make(chan struct{}), make(chan struct{})
	tr := &failOnce{fail: func(jobs.RunnerBeat) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusServiceUnavailable, Header: controlsHeader(),
			Body: io.NopCloser(strings.NewReader(`{"error":"busy"}`))}, nil
	}}
	cfg.HTTP = &http.Client{Transport: tr}
	if _, err := Enroll(context.Background(), cfg); err != nil || len(tr.seen) < 2 || tr.seen[1] != 0 {
		t.Errorf("an identity check answered 503: %v, heartbeats sent %v, want the check sent again", err, tr.seen)
	}
}

// A first report control refuses with 401 or 404 (the sign-in replaced since
// the identity check) falls back to enrolling, as the check's own 401 does;
// any other refusal is the error. Neither is sent again. (Codex's review,
// 2026-12-20: every failed first report was retried, so a 401 looped forever.)
func TestRestartsFirstReportRefused(t *testing.T) {
	refuse := func(code int) *failOnce {
		return &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
			if b.Generation == 0 {
				return nil, nil // the identity check goes through
			}
			return &http.Response{StatusCode: code, Header: controlsHeader(),
				Body: io.NopCloser(strings.NewReader(`{"error":"no"}`))}, nil
		}}
	}
	for _, code := range []int{http.StatusUnauthorized, http.StatusNotFound} {
		cfg, _, rn := restartWorld(t)
		cfg.EnrollToken = enrollTok
		cfg.HTTP = &http.Client{Transport: refuse(code)}
		r, err := Enroll(context.Background(), cfg)
		if err != nil {
			t.Fatalf("%d: a refused first report did not fall back to enrolling: %v", code, err)
		}
		if r.ID() == rn.ID || r.ID() == "" {
			t.Fatalf("%d: the runner is %q, want a new enrollment, not the saved %s", code, r.ID(), rn.ID)
		}
	}
	cfg, _, _ := restartWorld(t)
	cfg.HTTP = &http.Client{Transport: refuse(http.StatusBadRequest)}
	if _, err := Enroll(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("a first report refused with 400: %v, want the error", err)
	}
}

// controlsHeader is the header of a reply control itself sends: its mark
// (jobs.ReplyHeader), without which a status is no answer from control.
func controlsHeader() http.Header { return http.Header{jobs.ReplyHeader: {jobs.ReplyControl}} }

// cutBody is a reply body cut short, as net/http reads one whose
// Content-Length is longer than what came before the connection closed.
type cutBody struct{ sent bool }

func (c *cutBody) Read(p []byte) (int, error) {
	if !c.sent {
		c.sent = true
		return copy(p, `{"err`), nil
	}
	return 0, io.ErrUnexpectedEOF
}

func (*cutBody) Close() error { return nil }

// A refusal stands when its body cannot be read: a 401 or 404 of the first
// report, or of the identity check, falls back to enrolling, and a 400 is the
// error, never a call sent again for ever. (Codex's re-look, 2026-12-20: a
// refusal whose body could not be read read as no answer, and was retried.)
func TestRestartRefusedWithAnUnreadableBody(t *testing.T) {
	refuse := func(code int, check bool) *failOnce {
		return &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
			if (b.Generation == 0) != check {
				return nil, nil // the other call goes through
			}
			return &http.Response{StatusCode: code, Header: controlsHeader(), ContentLength: 100, Body: &cutBody{}}, nil
		}}
	}
	for _, check := range []bool{false, true} {
		for _, code := range []int{http.StatusUnauthorized, http.StatusNotFound} {
			cfg, _, rn := restartWorld(t)
			cfg.EnrollToken = enrollTok
			cfg.HTTP = &http.Client{Transport: refuse(code, check)}
			r, err := Enroll(context.Background(), cfg)
			if err != nil {
				t.Fatalf("identity check %v, %d: did not fall back to enrolling: %v", check, code, err)
			}
			if r.ID() == rn.ID || r.ID() == "" {
				t.Fatalf("identity check %v, %d: the runner is %q, want a new enrollment, not the saved %s", check, code, r.ID(), rn.ID)
			}
		}
		cfg, _, _ := restartWorld(t)
		cfg.HTTP = &http.Client{Transport: refuse(http.StatusBadRequest, check)}
		if _, err := Enroll(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "400") {
			t.Fatalf("identity check %v, 400: %v, want the error", check, err)
		}
	}
}

// A first report control answers 409 is sent again, whether or not the 409's
// body could be read: an unreadable one names no generation, so the runner
// counts on by one. (Review 2026-12-21: an unreadable 409 stood as a refusal,
// and the restarted runner did not start, while a readable one was retried.)
func TestRestartsFirstReportConflictUnreadable(t *testing.T) {
	cfg, q, rn := restartWorld(t)
	tr := &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
		if b.Generation == 0 {
			return nil, nil // the identity check goes through
		}
		return &http.Response{StatusCode: http.StatusConflict, Header: controlsHeader(), ContentLength: 100, Body: &cutBody{}}, nil
	}}
	cfg.HTTP = &http.Client{Transport: tr}
	r, err := Enroll(context.Background(), cfg)
	if err != nil {
		t.Fatalf("a restart whose first report was answered an unreadable 409: %v", err)
	}
	if r.ID() != rn.ID {
		t.Fatalf("the runner started as %s, want its saved identity %s", r.ID(), rn.ID)
	}
	if got, err := q.GetRunner(queue.DefaultTeam, rn.ID); err != nil || got.Generation <= 7 {
		t.Fatalf("control holds generation %d (%v), want the restart's report, newer than 7", got.Generation, err)
	}
}

// A clean 2xx other than 200 stands as an answer, for the first report as for
// the identity check: the error, never sent again. Only a 2xx whose body could
// not be read is no answer. (Review 2026-12-21: a 204 to the first report was
// retried until the runner stopped, while the identity check failed on it.)
func TestRestartAnsweredNoContent(t *testing.T) {
	for _, check := range []bool{false, true} {
		cfg, _, _ := restartWorld(t)
		tr := &failOnce{fail: func(b jobs.RunnerBeat) (*http.Response, error) {
			if (b.Generation == 0) != check {
				return nil, nil // the other call goes through
			}
			return &http.Response{StatusCode: http.StatusNoContent, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
		}}
		cfg.HTTP = &http.Client{Transport: tr}
		if _, err := Enroll(context.Background(), cfg); err == nil || !strings.Contains(err.Error(), "204") {
			t.Fatalf("identity check %v, 204: %v, want the error", check, err)
		}
	}
}
