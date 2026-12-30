package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// joinBody is what agentbus join sends: no token.
func joinBody(machine string) string {
	return `{"name":"laptop","protocol":26,"capabilities":{"machine":"` + machine + `"}}`
}

func (e *env) join(t *testing.T, machine string, set func(*http.Request)) (*http.Response, string) {
	t.Helper()
	r, err := http.NewRequest("POST", e.srv.URL+"/api/v0/runner/login", strings.NewReader(joinBody(machine)))
	if err != nil {
		t.Fatal(err)
	}
	r.Header.Set("Content-Type", "application/json")
	if set != nil {
		set(r)
	}
	return do(t, r)
}

func pendingCount(t *testing.T, e *env) int {
	t.Helper()
	l, err := e.q.PendingLogins(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	return len(l)
}

// A machine's request to join is taken only from a program, and only as
// application/json: no web page can add a sign-in or read one's code and
// token, one on this service's own address included. Its
// reply carries no Access-Control-Allow-Origin, and no preflight for it is
// answered.
func TestRunnerLoginRefusesOtherOrigins(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for _, c := range []struct {
		what string
		set  func(*http.Request)
		want int
	}{
		{"another origin", func(r *http.Request) { r.Header.Set("Origin", "https://example.com") }, http.StatusForbidden},
		{"a cross-site fetch", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, http.StatusForbidden},
		{"a null origin", func(r *http.Request) { r.Header.Set("Origin", "null") }, http.StatusForbidden},
		// A page whose origin names this service's own address: a host name
		// that resolves here passes any check of Origin against Host.
		{"a page on this address", func(r *http.Request) { r.Header.Set("Origin", "http://"+r.Host) }, http.StatusForbidden},
		{"a same-origin fetch", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }, http.StatusForbidden},
		{"a form post", func(r *http.Request) { r.Header.Set("Content-Type", "application/x-www-form-urlencoded") }, http.StatusUnsupportedMediaType},
		{"plain text", func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, http.StatusUnsupportedMediaType},
		{"no content type", func(r *http.Request) { r.Header.Del("Content-Type") }, http.StatusUnsupportedMediaType},
	} {
		resp, raw := e.join(t, queue.NewID("con_"), c.set)
		if resp.StatusCode != c.want {
			t.Errorf("%s: %d %s, want %d", c.what, resp.StatusCode, raw, c.want)
		}
		if v := resp.Header.Get("Access-Control-Allow-Origin"); v != "" {
			t.Errorf("%s: Access-Control-Allow-Origin %q", c.what, v)
		}
	}
	if n := pendingCount(t, e); n != 0 {
		t.Fatalf("sign-ins waiting after refused requests: %d", n)
	}
	pre, _ := http.NewRequest("OPTIONS", e.srv.URL+"/api/v0/runner/login", nil)
	pre.Header.Set("Origin", "https://example.com")
	pre.Header.Set("Access-Control-Request-Method", "POST")
	if resp, _ := do(t, pre); resp.StatusCode/100 == 2 || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Errorf("a preflight: %d, allow-origin %q", resp.StatusCode, resp.Header.Get("Access-Control-Allow-Origin"))
	}
	// agentbus join itself: no Origin, application/json.
	resp, raw := e.join(t, queue.NewID("con_"), nil)
	if resp.StatusCode != http.StatusCreated || resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("agentbus join: %d %s, allow-origin %q", resp.StatusCode, raw, resp.Header.Get("Access-Control-Allow-Origin"))
	}
}

// A request to join that names a machine whose runner is online says so on
// its waiting row, so the person sees that approving it moves that running
// machine. One naming a machine no runner holds now does not.
func TestPendingSignInSaysItsMachineIsOnline(t *testing.T) {
	t.Parallel()
	at := time.Now() // the queue's clock stands still: the runner stays seen
	e := newJobsEnvAt(t, func() time.Time { return at })
	live := e.fr.Machine()
	e.signIn(t, &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: live})
	other := queue.NewID("con_")
	for _, m := range []string{live, other} {
		if resp, raw := e.join(t, m, nil); resp.StatusCode != http.StatusCreated {
			t.Fatalf("join as %s: %d %s", m, resp.StatusCode, raw)
		}
	}
	list := func() map[string]PendingMachine {
		resp, raw := do(t, e.req(t, "GET", "/api/v0/runners", nil))
		var l RunnerList
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil {
			t.Fatalf("GET /api/v0/runners: %d %s", resp.StatusCode, raw)
		}
		out := map[string]PendingMachine{}
		for _, p := range l.Pending {
			out[p.Machine] = p
		}
		return out
	}
	got := list()
	if !got[live].MachineOnline || got[other].MachineOnline {
		t.Fatalf("waiting rows: %+v, want the live machine's marked online and the other not", got)
	}
}
