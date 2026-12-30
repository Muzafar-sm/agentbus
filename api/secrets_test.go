package api

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/tokenshape"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
)

// secretMark is the made-up value the secret tests set and look for. Not a
// key.
const secretMark = "sk-ant-api03-FAKEsweepMARK7f3e9a0123456789abcdef"

func mustSecretName(t *testing.T, s string) credentials.Name {
	t.Helper()
	n, err := credentials.ParseName(s)
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// secretsEnv is an API with control's secret store, in a data folder of its
// own (dir), and the service log's lines.
type secretsEnv struct {
	*env
	dir  string
	mu   sync.Mutex
	logs []string
}

func (s *secretsEnv) log() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.logs, "\n")
}

func newSecretsEnv(t *testing.T) *secretsEnv {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	se := &secretsEnv{dir: dir}
	logf := func(format string, args ...any) {
		se.mu.Lock()
		defer se.mu.Unlock()
		se.logs = append(se.logs, format)
		for _, a := range args {
			b, _ := json.Marshal(a)
			se.logs = append(se.logs, string(b))
		}
	}
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	a, err := New(Config{Store: st, Keys: keysOf(token), Port: port, BaseURL: "http://127.0.0.1:" + port,
		Ping: 50 * time.Millisecond, BodyTimeout: 300 * time.Millisecond, Logf: logf,
		Secrets: &credentials.Files{Dir: filepath.Join(dir, "secrets"), Record: RecordSecrets(st, logf)}})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	srv.Start()
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
		st.Close()
	})
	se.env = &env{srv: srv, api: a, store: st, port: port}
	return se
}

// secretCall is one call with headers; the reply's status, headers and body.
func secretCall(t *testing.T, e *env, method, path, body string, hdrs ...string) (*http.Response, string) {
	t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := e.req(t, method, path, rd)
	for i := 0; i+1 < len(hdrs); i += 2 {
		r.Header.Set(hdrs[i], hdrs[i+1])
	}
	return do(t, r)
}

func secretList(t *testing.T, e *env) SecretList {
	t.Helper()
	resp, raw := secretCall(t, e, "GET", "/api/v0/secrets", "")
	if resp.StatusCode != 200 {
		t.Fatalf("list: %d %s", resp.StatusCode, raw)
	}
	var l SecretList
	if err := json.Unmarshal([]byte(raw), &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// secretEvents are the record's secret.set and secret.removed events.
func secretEvents(t *testing.T, st *store.Store) []event.Event {
	t.Helper()
	recs, _, err := st.Page(0, store.Filter{}, 1000, store.PageBytes)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		if r.Kind != event.SecretSet && r.Kind != event.SecretRemoved {
			continue
		}
		var e event.Event
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

// A secret set through PUT is listed as set, with its version, when and by
// whom; the reply holds no value. (404 before 0.7.1.)
func TestSecretSetThenListed(t *testing.T) {
	t.Parallel()
	e := newSecretsEnv(t)
	if l := secretList(t, e.env); len(l.Secrets) != 0 {
		t.Fatalf("a new store lists %+v", l.Secrets)
	}
	resp, raw := secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`"}`, "If-None-Match", "*")
	if resp.StatusCode != 200 {
		t.Fatalf("set: %d %s", resp.StatusCode, raw)
	}
	var s SecretStatus
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatal(err)
	}
	if !s.Set || s.Name != "model/anthropic" || s.Version == "" || s.Source != credentials.SourceControl || s.SetAt == nil {
		t.Fatalf("status %+v", s)
	}
	if s.SetBy == nil || s.SetBy.Kind != event.ByPerson {
		t.Fatalf("set_by %+v", s.SetBy)
	}
	if resp.Header.Get("ETag") != `"`+s.Version+`"` {
		t.Fatalf("ETag %q, want the version", resp.Header.Get("ETag"))
	}
	l := secretList(t, e.env)
	if len(l.Secrets) != 1 || l.Secrets[0].Name != "model/anthropic" || !l.Secrets[0].Set || l.Secrets[0].Version != s.Version {
		t.Fatalf("list %+v", l.Secrets)
	}
	// Another kind of name is its own secret.
	if resp, raw := secretCall(t, e.env, "PUT", "/api/v0/secrets/model/openai", `{"value":"`+secretMark+`2"}`, "If-Match", "*"); resp.StatusCode != 200 {
		t.Fatalf("set another: %d %s", resp.StatusCode, raw)
	}
	if l := secretList(t, e.env); len(l.Secrets) != 2 || l.Secrets[1].Name != "model/openai" {
		t.Fatalf("list %+v", l.Secrets)
	}
}

// A set and a remove are recorded, with the name and who, never the value;
// a remove of nothing records nothing.
func TestSecretChangesAreRecorded(t *testing.T) {
	t.Parallel()
	e := newSecretsEnv(t)
	resp, raw := secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`"}`, "If-None-Match", "*")
	if resp.StatusCode != 200 {
		t.Fatalf("set: %d %s", resp.StatusCode, raw)
	}
	var s SecretStatus
	_ = json.Unmarshal([]byte(raw), &s)
	evs := secretEvents(t, e.store)
	if len(evs) != 1 {
		t.Fatalf("%d secret events, want 1", len(evs))
	}
	set := evs[0]
	if set.Kind != event.SecretSet || set.Secret != "model/anthropic" || set.SecretSource != credentials.SourceControl ||
		set.SecretVersion != s.Version || set.By == nil || set.By.Kind != event.ByPerson || set.Session != "" {
		t.Fatalf("secret.set %+v", set)
	}
	if resp, raw := secretCall(t, e.env, "DELETE", "/api/v0/secrets/model/anthropic", "", "If-Match", `"`+s.Version+`"`); resp.StatusCode != 204 {
		t.Fatalf("remove: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := secretCall(t, e.env, "DELETE", "/api/v0/secrets/model/anthropic", "", "If-Match", "*"); resp.StatusCode != 204 {
		t.Fatalf("remove of nothing: %d %s", resp.StatusCode, raw)
	}
	evs = secretEvents(t, e.store)
	if len(evs) != 2 || evs[1].Kind != event.SecretRemoved || evs[1].Secret != "model/anthropic" || evs[1].By == nil {
		t.Fatalf("events %+v", evs)
	}
	if l := secretList(t, e.env); len(l.Secrets) != 0 {
		t.Fatalf("list after remove %+v", l.Secrets)
	}
}

// A write names the version it read: none named is 428, a stale one 412,
// and a new-only set over a kept secret 412.
func TestSecretWriteNamesItsVersion(t *testing.T) {
	t.Parallel()
	e := newSecretsEnv(t)
	p := "/api/v0/secrets/model/openai"
	body := `{"value":"` + secretMark + `"}`
	if resp, raw := secretCall(t, e.env, "PUT", p, body); resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("no If-Match: %d %s", resp.StatusCode, raw)
	}
	resp, raw := secretCall(t, e.env, "PUT", p, body, "If-None-Match", "*")
	if resp.StatusCode != 200 {
		t.Fatalf("set: %d %s", resp.StatusCode, raw)
	}
	first := resp.Header.Get("ETag")
	if resp, raw := secretCall(t, e.env, "PUT", p, body, "If-None-Match", "*"); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("new-only over a kept one: %d %s", resp.StatusCode, raw)
	}
	resp, raw = secretCall(t, e.env, "PUT", p, body, "If-Match", first)
	if resp.StatusCode != 200 {
		t.Fatalf("set at its version: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := secretCall(t, e.env, "PUT", p, body, "If-Match", first); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match on a set: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := secretCall(t, e.env, "DELETE", p, "", "If-Match", first); resp.StatusCode != http.StatusPreconditionFailed {
		t.Fatalf("stale If-Match on a remove: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := secretCall(t, e.env, "DELETE", p, ""); resp.StatusCode != http.StatusPreconditionRequired {
		t.Fatalf("remove with no If-Match: %d %s", resp.StatusCode, raw)
	}
	for _, h := range [][2]string{{"If-Match", "abc"}, {"If-Match", `""`}, {"If-None-Match", `"x"`}} {
		if resp, raw := secretCall(t, e.env, "PUT", p, body, h[0], h[1]); resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s: %s: %d %s", h[0], h[1], resp.StatusCode, raw)
		}
	}
	if n := len(secretEvents(t, e.store)); n != 2 {
		t.Fatalf("%d secret events, want the two sets", n)
	}
	// A name of another shape is no route.
	for _, bad := range []string{"/api/v0/secrets/model", "/api/v0/secrets/Model/openai", "/api/v0/secrets/model/open.ai", "/api/v0/secrets/a/b/c"} {
		if resp, raw := secretCall(t, e.env, "PUT", bad, body, "If-Match", "*"); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s: %d %s", bad, resp.StatusCode, raw)
		}
	}
}

// A set value is found nowhere but its own file: not in any reply, the
// record, the service log, or any other file of the data folder, the
// record's database and its kept bodies included. A value refused as bad is
// not echoed either.
func TestSecretValueFoundNowhere(t *testing.T) {
	t.Parallel()
	e := newSecretsEnv(t)
	var replies []string
	keep := func(resp *http.Response, raw string) {
		replies = append(replies, raw)
		for k, v := range resp.Header {
			replies = append(replies, k+": "+strings.Join(v, " "))
		}
	}
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`"}`, "If-None-Match", "*"))
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`"}`, "If-None-Match", "*"))
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+` and more"}`, "If-Match", "*"))
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`","x":1}`, "If-Match", "*"))
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+secretMark+`"}`, "If-Match", `"`+secretMark+`"`))
	keep(secretCall(t, e.env, "PUT", "/api/v0/secrets/model/openai", `{"value":"`+secretMark+`"}`, "If-Match", "*"))
	keep(secretCall(t, e.env, "DELETE", "/api/v0/secrets/model/openai", "", "If-Match", "*"))
	keep(secretCall(t, e.env, "GET", "/api/v0/secrets", ""))
	keep(secretCall(t, e.env, "GET", "/api/v0/openapi.json", ""))
	for i, r := range replies {
		if strings.Contains(r, secretMark) {
			t.Fatalf("reply %d holds the value: %s", i, r)
		}
	}
	if strings.Contains(e.log(), secretMark) {
		t.Fatal("the service log holds the value")
	}
	if !strings.Contains(e.log(), "secret.set") {
		t.Fatalf("the service log has no line of the set: %s", e.log())
	}
	if len(secretEvents(t, e.store)) == 0 {
		t.Fatal("no secret event: the sweep looked at an empty record")
	}
	recs, _, err := e.store.Page(0, store.Filter{}, 1000, store.PageBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if strings.Contains(string(r.Data), secretMark) {
			t.Fatalf("the record holds the value: %s", r.Data)
		}
	}
	// Every file of the data folder: the record's database and its log,
	// kept bodies, anything. Only the secret's own file holds it.
	secretsDir := filepath.Join(e.dir, "secrets")
	held := 0
	err = filepath.WalkDir(e.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), secretMark) {
			if filepath.Dir(p) != secretsDir {
				t.Errorf("%s holds the value", p)
			}
			held++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if held != 1 {
		t.Fatalf("%d files hold the value, want its own file only", held)
	}
}

// No store here (a runner's service): 404 in fixed words.
func TestSecretsNotHere(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, c := range [][2]string{{"GET", "/api/v0/secrets"}, {"PUT", "/api/v0/secrets/model/anthropic"}, {"DELETE", "/api/v0/secrets/model/anthropic"}} {
		resp, raw := secretCall(t, e, c[0], c[1], `{"value":"`+secretMark+`"}`, "If-Match", "*")
		if c[0] != "PUT" {
			resp, raw = secretCall(t, e, c[0], c[1], "", "If-Match", "*")
		}
		if resp.StatusCode != http.StatusNotFound || !strings.Contains(raw, noSecrets) || strings.Contains(raw, secretMark) {
			t.Fatalf("%s %s: %d %s", c[0], c[1], resp.StatusCode, raw)
		}
	}
}

// CodeRabbit on PR #632: a model key that is a token AgentBus minted (a
// paste mistake) is refused up front, in fixed words, by the relay's own
// check (tokenshape.Is). Nothing is kept, and the reply and the
// service log never hold the value.
func TestSecretModelKeyIsNoAgentBusToken(t *testing.T) {
	t.Parallel()
	e := newSecretsEnv(t)
	turn := tokenshape.TokenPrefix + "r.a.1.0123456789abcdef"
	for _, tok := range []string{turn, tokenshape.StandInPrefix + "0123456789abcdef0123", tokenshape.PersonTokenPrefix + "0123456789abcdef0123",
		// Codex, 2026-12-22: the value is read as it is kept, after
		// NewValue trims it, so a leading space hides nothing.
		" " + turn, `\t` + turn, // the JSON escape: NewValue gets a tab
		// And by the guard's own answer: a token in another form.
		"vendorkey0123456789:" + turn, base64.StdEncoding.EncodeToString([]byte("user:" + turn))} {
		resp, raw := secretCall(t, e.env, "PUT", "/api/v0/secrets/model/anthropic", `{"value":"`+tok+`"}`, "If-None-Match", "*")
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(raw, secretIsAgentBusToken) || strings.Contains(raw, strings.TrimSpace(tok)) {
			t.Fatalf("set an AgentBus token as a model key: %d %s", resp.StatusCode, raw)
		}
		if strings.Contains(e.log(), tok) {
			t.Fatal("the service log holds the token")
		}
	}
	if l := secretList(t, e.env); len(l.Secrets) != 0 {
		t.Fatalf("an AgentBus token was kept: %+v", l.Secrets)
	}
}
