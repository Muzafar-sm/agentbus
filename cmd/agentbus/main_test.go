package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

func startService(t *testing.T, home string, upstreamURL string) *service {
	t.Helper()
	up, _ := url.Parse(upstreamURL)
	// codex's upstream is unreachable here: no test reaches chatgpt.com.
	// agentbus up sends every model call to its own relay, which the upstream
	// backs (nosecrets and up_signin tests cover the credential path).
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: up, chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	return svc
}

// fakeLoginEnv makes the fake agent (fake_integration_test.go) a tool
// logged in on its machine: its status commands say yes (claude's auth
// status, codex's login status), claude sends fakeSubscription from
// CLAUDE_CODE_OAUTH_TOKEN as it reads a token there, and codex sends it as
// it would the token of its auth.json. Since 0.6.11 every plan turn runs on
// its tool's own login, on the machine that runs it.
var fakeLoginEnv = []string{"ABTEST_FAKE_AUTH_EXIT=0", "ABTEST_FAKE_LOGIN_EXIT=0",
	"CLAUDE_CODE_OAUTH_TOKEN=" + fakeSubscription, "ABTEST_FAKE_CODEX_LOGIN=" + fakeSubscription}

// fakeLoginVars are fakeLoginEnv and a HOME of the test's own, for the
// processes a test starts (xproc.agentEnv): with no t.Setenv, so a parallel
// test can use them.
func fakeLoginVars(t *testing.T) []string {
	t.Helper()
	return append(append([]string(nil), fakeLoginEnv...), "HOME="+t.TempDir())
}

// loginFake sets fakeLoginEnv in this test's environment, which every
// runner and agent it starts inherits, HOME to a new folder, and PATH to one
// without the machine's harness programs (withoutHarnesses): a turn on its
// tool's own login runs in the runner's real home, which in a test must
// never be the person's, and a probe or a turn must never run the person's
// real claude, codex or agy. A parallel test adds fakeLoginEnv to its
// processes' environments itself.
func loginFake(t *testing.T) {
	t.Helper()
	ownEnv(t).Setenv("HOME", t.TempDir())
	ownEnv(t).Setenv("PATH", withoutHarnesses(t, ownEnv(t).Getenv("PATH"), os.Getenv("PATH")))
	for _, kv := range fakeLoginEnv {
		k, v, _ := strings.Cut(kv, "=")
		ownEnv(t).Setenv(k, v)
	}
}

// codexOwnArgs is how codex is pointed at a turn's base URL (BASE) on its
// own login: its built-in provider openai pinned, the gateway in
// openai_base_url, and its own auth.json (harness codex Wire).
const codexOwnArgs = `-c model_provider="openai" -c openai_base_url="BASE/backend-api/codex"`

// fakeSubscription is the fake tool's own login token (fakeLoginEnv). It has
// digits and capitals, as a real token does.
const fakeSubscription = "FAKE-subscription-token-0123456789"

// mainTokenOf is the first API key of a service a test started with data
// folder home: the token file holds it until the person moves it out.
func mainTokenOf(home string) (string, error) {
	b, err := os.ReadFile(filepath.Join(home, tokenFile))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// readToken is mainTokenOf, failing t when there is none.
func readToken(t *testing.T, home string) string {
	t.Helper()
	tok, err := mainTokenOf(home)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// rawGet sends the path exactly as written, so no client library cleans it.
func rawGet(t *testing.T, addr, path, auth string) int {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	req := "GET " + path + " HTTP/1.1\r\nHost: " + addr + "\r\nConnection: close\r\n"
	if auth != "" {
		req += "Authorization: " + auth + "\r\n"
	}
	fmt.Fprint(c, req+"\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestAPIPathsNeverReachUpstream(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		t.Errorf("upstream reached: %s", r.URL.Path)
	}))
	defer upstream.Close()
	home := t.TempDir()
	svc := startService(t, home, upstream.URL)
	tok := readToken(t, home)

	paths := []string{
		"/api", "/api/", "/api/v1/events", "/api/v0/sessions", "/api/v0/actions",
		"/s/abc/api", "/s/abc/api/", "/s/abc/api/v0/events", "/s/a.b/api/x", "/s/abc%2Fapi/x",
		"//api/v0/sessions", "/v1/../api/v0", "/s/abc/../api", "/s/abc/v1/../../api/v1/x",
		// Raw paths under an API prefix that clean to a vendor path.
		"/api/../v1/messages", "/s/abc/api/../v1/messages", "/api/%2e%2e/v1/messages",
		// A run's base URL names its turn: the API under it is still never forwarded.
		"/s/abc/t/t_0123456789abcdef/api/v0/sessions", "/s/abc/t/t_1/api/../v1/messages",
	}
	for _, p := range paths {
		for _, auth := range []string{"", "Bearer wrong", "Bearer " + tok} {
			if code := rawGet(t, svc.addr, p, auth); code/100 == 5 || code == 0 {
				t.Errorf("%s: status %d", p, code)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream reached %d times", hits.Load())
	}
}

func TestTokenMadeOnceWithMode0600(t *testing.T) {
	t.Parallel()
	ownEnv(t).Setenv(newFolderEnv, "1")
	home := filepath.Join(t.TempDir(), "nested", "home")
	svc := startService(t, home, "http://127.0.0.1:1")
	info, err := os.Stat(filepath.Join(home, "token"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %v", info.Mode().Perm())
	}
	tok := readToken(t, home)
	id := svc.store.ID()
	svc.stop()

	svc2 := startService(t, home, "http://127.0.0.1:1")
	if readToken(t, home) != tok {
		t.Fatal("token changed across restarts")
	}
	if svc2.store.ID() != id {
		t.Fatal("store id changed across restarts")
	}
	if code := rawGet(t, svc2.addr, "/api/v0/sessions", "Bearer "+tok); code != 200 {
		t.Fatalf("old token after restart: %d", code)
	}
}

func TestTokenReadableByOthersRefused(t *testing.T) {
	t.Parallel()
	ownEnv(t).Setenv(newFolderEnv, "1")
	home := t.TempDir()
	os.WriteFile(filepath.Join(home, "token"), []byte("abc\n"), 0o644)
	os.Chmod(filepath.Join(home, "token"), 0o644)
	up, _ := url.Parse("http://127.0.0.1:1")
	_, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: up, logf: t.Logf})
	if err == nil || strings.Contains(err.Error(), "abc") {
		t.Fatalf("err %v", err)
	}
}

func TestOriginFlag(t *testing.T) {
	t.Parallel()
	for o, ok := range map[string]bool{
		"": true, "http://localhost:5173": true, "https://cockpit.example": true,
		"http://localhost:5173/": false, "localhost:5173": false, "*": false, "http://a/b": false,
	} {
		if err := checkOrigin(o); (err == nil) != ok {
			t.Errorf("%q: %v", o, err)
		}
	}
}

func TestDataFolder(t *testing.T) {
	t.Parallel()
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{"AGENTBUS_HOME": "/a", "XDG_DATA_HOME": "/x", "HOME": "/h"}, "/a"},
		{map[string]string{"XDG_DATA_HOME": "/x", "HOME": "/h"}, "/x/agentbus"},
		{map[string]string{"HOME": "/h"}, "/h/.local/share/agentbus"},
	}
	for _, c := range cases {
		if got, _ := dataFolder(env(c.env)); got != c.want {
			t.Errorf("%v: %q, want %q", c.env, got, c.want)
		}
	}
}

// A relative AGENTBUS_HOME is refused, saying what to set. Taken as given,
// "~/agentbus" (a shell leaves ~ as it is inside quotes) was a folder named
// ~ under the folder agentbus started in, while up said "Data folder:
// ~/agentbus", and isolation.holds, which cannot compare a relative path,
// passed a copied folder that held it.
func TestDataFolderRelativeRefused(t *testing.T) {
	t.Parallel()
	for _, h := range []string{"~/agentbus", "~", "agentbus", "./agentbus", "../agentbus"} {
		got, err := dataFolder(func(k string) string {
			return map[string]string{"AGENTBUS_HOME": h, "HOME": "/h"}[k]
		})
		want := "AGENTBUS_HOME must be an absolute path, and " + strconv.Quote(h) +
			` is not (a shell expands ~ only outside quotes): set it to the absolute path of the folder you used before, or for a new install one such as "$HOME/agentbus"`
		if got != "" || err == nil || err.Error() != want {
			t.Errorf("AGENTBUS_HOME=%s: %q, %v; want the refusal %q", h, got, err, want)
		}
	}
}

func TestUsage(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	if run(nil, os.Getenv, &b, &b) != 2 || run([]string{"down"}, os.Getenv, &b, &b) != 2 ||
		run([]string{"version", "x"}, os.Getenv, &b, &b) != 2 {
		t.Fatal("unknown subcommand accepted")
	}
}

func TestSecondServiceOnOneFolderRefused(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	startService(t, home, "http://127.0.0.1:1")
	up, _ := url.Parse("http://127.0.0.1:1")
	if svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: up, logf: t.Logf}); err == nil {
		svc.stop()
		t.Fatal("a second service started on the same data folder")
	} else if !strings.Contains(err.Error(), "another agentbus service") {
		t.Fatalf("message %q", err)
	}
}

func TestOddPathsRefusedBeforeRouting(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer upstream.Close()
	home := t.TempDir()
	svc := startService(t, home, upstream.URL)
	tok := readToken(t, home)

	refused := []string{
		"/./api/../v1/messages", "/s/abc/./api/../v1/messages",
		"/api/../v1/messages", "/s/abc/api/../v1/messages",
		"/v1/./messages", "/v1/../v1/messages", "/v1/messages/.", "/v1/messages/..", "/.", "/..",
		"//v1/messages", "/v1//messages", "/s//v1/messages", "//api/v0/sessions",
		"/%2e/v1/messages", "/api/%2E%2E/v1/messages", "/v1/%2e%2e/x", "/v1/.%2E/x",
		"/v1%2fmessages", "/s/abc%2Fapi/x", "/v1%5cmessages", "/v1%5Cmessages",
		"http://" + svc.addr + "/v1/../api/x", "*",
	}
	for _, p := range refused {
		for _, auth := range []string{"", "Bearer " + tok} {
			if code := rawGet(t, svc.addr, p, auth); code != 400 {
				t.Errorf("%s: %d, want 400", p, code)
			}
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("upstream reached %d times by refused paths", hits.Load())
	}
	// That a normal path routes to its vendor is proven across processes in
	// TestXProcEachVendorPathReachesOnlyItsVendor; here only that an odd path
	// is refused before routing, which needs no running turn.
	if code := rawGet(t, svc.addr, "/api/v0/sessions", "Bearer "+tok); code != 200 {
		t.Errorf("/api/v0/sessions: %d", code)
	}
	if code := rawGet(t, svc.addr, "/api/", "Bearer "+tok); code != 404 {
		t.Errorf("/api/: %d", code)
	}
}

// readable by other users. Start makes it 0700.
func TestExistingDataFolderMadePrivate(t *testing.T) {
	t.Parallel()
	home := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(home, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o755); err != nil {
		t.Fatal(err)
	}
	startService(t, home, "http://127.0.0.1:1")
	info, err := os.Stat(home)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("data folder mode = %o, want 700", mode)
	}
}

// The turns token (turns_token, abq_) retired in 0.6.15: a new data folder
// gets no turns_token, and a token in one an older build made works on no
// route. The file is left as it is: nothing deletes it.
func TestTurnsTokenRetired(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := startService(t, home, "http://127.0.0.1:1")
	path := filepath.Join(home, "turns_token")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a new data folder has a turns_token: %v", err)
	}
	svc.stop()
	old := "abq_" + strings.Repeat("ab", 32)
	if err := os.WriteFile(path, []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc = startService(t, home, "http://127.0.0.1:1")
	for _, p := range []string{"/api/v0/turns", "/api/v0/sessions"} {
		if code := rawGet(t, svc.addr, p, "Bearer "+old); code != 401 {
			t.Errorf("GET %s with an older build's turns token: %d, want 401", p, code)
		}
	}
	if b, err := os.ReadFile(path); err != nil || strings.TrimSpace(string(b)) != old {
		t.Fatalf("turns_token was changed or removed: %v", err)
	}
}

// -max-runs was retired in 0.6.7 and -capacity in 0.6.11: a command that
// still sets either starts, and is told where the limit is now: each
// machine's turns at once, on its row on control. "-capacity 4" starts the
// runner and changes nothing.
func TestMaxRunsFlag(t *testing.T) {
	t.Parallel()
	var b bytes.Buffer
	if _, ok := parse([]string{"up", "-max-runs", "4"}, t.TempDir(), &b); !ok || !strings.Contains(b.String(), "-max-runs was retired in 0.6.7") ||
		!strings.Contains(b.String(), "turns-at-once") || strings.Contains(b.String(), "max_delegated_at_once") {
		t.Fatalf("up -max-runs 4: ok %v, %q", ok, b.String())
	}
	b.Reset()
	if _, ok := parse([]string{"up"}, t.TempDir(), &b); !ok || b.Len() != 0 {
		t.Fatalf("up: ok %v, %q", ok, b.String())
	}
	b.Reset()
	if _, ok := parse([]string{"runner", "-server", "http://127.0.0.1:1", "-capacity", "4"}, t.TempDir(), &b); !ok ||
		!strings.Contains(b.String(), "-capacity was retired in 0.6.11 and is ignored") {
		t.Fatalf("runner -capacity 4: ok %v, %q", ok, b.String())
	}
	b.Reset()
	if _, ok := parse([]string{"runner", "-server", "http://127.0.0.1:1"}, t.TempDir(), &b); !ok || b.Len() != 0 {
		t.Fatalf("runner: ok %v, %q", ok, b.String())
	}
}
