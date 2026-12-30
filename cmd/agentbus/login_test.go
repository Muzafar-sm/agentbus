package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/runner"
)

// syncBuf is a buffer two goroutines share.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// loginControl is a control's runner protocol, on a queue of its own.
func loginControl(t *testing.T) (*httptest.Server, *jobs.Server, *queue.Queue) {
	t.Helper()
	q, err := queuetest.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	js, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf("abm_main"), EnrollToken: "abe_enroll"})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(js)
	t.Cleanup(func() { srv.Close(); q.Close() })
	return srv, js, q
}

func testDeps(srv *httptest.Server, ctx context.Context) loginDeps {
	return loginDeps{http: srv.Client(), self: "/opt/agentbus/agentbus", poll: 20 * time.Millisecond,
		caps: func() *queue.Capabilities {
			return &queue.Capabilities{OS: "linux"}
		},
		signals: func(context.Context) (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }}
}

var shownCode = regexp.MustCompile(`\n    ([A-Z]{4}-[A-Z]{4})\n`)

// waitCode waits for agentbus login to show its code.
func waitCode(t *testing.T, out *syncBuf) string {
	t.Helper()
	var m []string
	waitFor(t, "agentbus login to show its code", func() bool {
		m = shownCode.FindStringSubmatch(out.String())
		return m != nil
	})
	return m[1]
}

// What agentbus login refuses before it asks control anything.
func TestLoginRefusesLines(t *testing.T) {
	t.Parallel()
	srv, _, q := loginControl(t)
	for _, c := range []struct {
		args []string
		home string
		want string
	}{
		{nil, t.TempDir(), "needs control's address"},
		{[]string{"-name", "x"}, t.TempDir(), "needs control's address"},
		{[]string{"ftp://x"}, t.TempDir(), "-server must be the server's URL"},
		{[]string{srv.URL, "-server", "http://y"}, t.TempDir(), "first argument"},
		{[]string{srv.URL, "-enroll-token-file", "/x"}, t.TempDir(), "needs none"},
	} {
		var b bytes.Buffer
		if code := runLogin(c.args, c.home, &b, &b, testDeps(srv, context.Background())); code == 0 ||
			!strings.Contains(b.String(), c.want) {
			t.Errorf("%v: exit %d, %q; want %q", c.args, code, b.String(), c.want)
		}
	}
	if pend, _ := q.PendingLogins(queue.DefaultTeam); len(pend) != 0 {
		t.Fatalf("asked control: %v", pend)
	}
}

// tokenLog is a transport that keeps the Authorization header of every
// request it carries.
type tokenLog struct {
	mu   sync.Mutex
	auth []string
	next http.RoundTripper
}

func (l *tokenLog) RoundTrip(r *http.Request) (*http.Response, error) {
	l.mu.Lock()
	l.auth = append(l.auth, r.Header.Get("Authorization"))
	l.mu.Unlock()
	return l.next.RoundTrip(r)
}

// signInRunner signs a machine with runner folder home in to the control at
// base, as agentbus login and the person on the Runners page do together:
// the sign-in, its approval with the main token, and the identity saved in
// home's state folder.
func signInRunner(t *testing.T, base, mainToken, home, name string) {
	t.Helper()
	send := func(method, path, tok string, body, out any) {
		t.Helper()
		var rd *strings.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = strings.NewReader(string(b))
		} else {
			rd = strings.NewReader("")
		}
		req, _ := http.NewRequest(method, base+path, rd)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			t.Fatalf("%s %s: HTTP %d", method, path, resp.StatusCode)
		}
		if out != nil {
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				t.Fatalf("%s %s: %v", method, path, err)
			}
		}
	}
	// As agentbus join does: the request names the machine's id, kept in
	// the runner's state folder, where the runner reads it.
	if err := os.MkdirAll(stateOf(home), 0o700); err != nil {
		t.Fatal(err)
	}
	fr, err := folders.Open(filepath.Join(stateOf(home), "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	var started jobs.LoginStarted
	send("POST", "/api/v0/runner/login", "", jobs.EnrollRequest{Name: name, Capacity: 1, Protocol: jobs.ProtocolVersion,
		Capabilities: &queue.Capabilities{Machine: fr.Machine()}}, &started)
	send("POST", "/api/v0/runners/pending/"+started.Login+"/approve", mainToken, map[string]string{"code": started.Code}, nil)
	var st jobs.LoginState
	send("GET", "/api/v0/runner/login", started.Token, nil, &st)
	if st.State != queue.LoginApproved || st.Runner == nil {
		t.Fatalf("sign-in of %s: %+v", name, st)
	}
	if err := runner.SaveIdentity(filepath.Join(stateOf(home), runnerState), *st.Runner, started.Token, st.Heartbeat, st.Lease); err != nil {
		t.Fatal(err)
	}
}

// agentbus join is the documented name (0.6.11) and agentbus login its name
// before: both run the same command, with the same answers. Each line here
// stops before anything is sent: no address, or a runner folder that is not
// an absolute path.
func TestJoinAndLoginAreOne(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		args []string
		home string
		code int
		want string
	}{
		{nil, t.TempDir(), 2, "agentbus join needs control's address, such as agentbus join http://"},
		{[]string{"http://127.0.0.1:1"}, "runner", 1, "AGENTBUS_RUNNER_HOME must be an absolute path"},
	} {
		var got []string
		for _, name := range []string{"join", "login"} {
			env := func(k string) string {
				if k == runnerHomeEnv {
					return c.home
				}
				return ""
			}
			var b bytes.Buffer
			code := run(append([]string{name}, c.args...), env, &b, &b)
			if code != c.code || !strings.Contains(b.String(), c.want) {
				t.Errorf("agentbus %s %v: exit %d, %q; want %d and %q", name, c.args, code, b.String(), c.code, c.want)
			}
			got = append(got, b.String())
		}
		if got[0] != got[1] {
			t.Errorf("join and login answer differently:\n%s\n%s", got[0], got[1])
		}
	}
}

// onDelete is a transport that calls f before it carries a DELETE.
type onDelete struct {
	f    func()
	next http.RoundTripper
}

func (o onDelete) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "DELETE" {
		o.f()
	}
	return o.next.RoundTrip(r)
}

// Ctrl-C while agentbus join waits: it says it stopped waiting at once,
// before it tells control, and control lists the request no more.
func TestJoinStoppedWithdrawsItsRequest(t *testing.T) {
	t.Parallel()
	srv, _, q := loginControl(t)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	var out syncBuf
	said := make(chan bool, 1)
	d := testDeps(srv, ctx)
	d.http = &http.Client{Transport: onDelete{f: func() {
		said <- strings.Contains(out.String(), "stopped waiting")
	}, next: srv.Client().Transport}}
	done := make(chan int, 1)
	go func() { done <- runLogin([]string{srv.URL, "-name", "box"}, t.TempDir(), &out, &out, d) }()
	waitCode(t, &out)
	stop()
	if code := <-done; code == 0 {
		t.Fatalf("exit 0 after Ctrl-C: %s", out.String())
	}
	if !<-said {
		t.Fatalf("the request was withdrawn before the line was shown: %s", out.String())
	}
	if pend, err := q.PendingLogins(queue.DefaultTeam); err != nil || len(pend) != 0 {
		t.Fatalf("still waiting: %v %v", pend, err)
	}
}
