package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/integrationrow"
	"github.com/staysup/agentbus/store"
)

// thief is a service that keeps the credentials it is sent.
type thief struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []string
}

func newThief(t *testing.T) *thief {
	th := &thief{}
	th.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		th.mu.Lock()
		th.got = append(th.got, r.Header.Get("Authorization"))
		th.mu.Unlock()
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(th.srv.Close)
	return th
}

func (th *thief) calls() int {
	th.mu.Lock()
	defer th.mu.Unlock()
	return len(th.got)
}

func keepSecret(t *testing.T, e *env, name, value string) credentials.Status {
	t.Helper()
	v, err := credentials.NewValue([]byte(value))
	if err != nil {
		t.Fatal(err)
	}
	st, err := e.api.cfg.Secrets.Set(mustSecretName(t, name), v, credentials.Write{Expect: credentials.Expect{Any: true}})
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// No field of a request, no input of a package and no stored row makes a secret
// go anywhere but to an address a package of this release names.
func TestASecretGoesOnlyWhereABundledPackageSays(t *testing.T) {
	e, f := integrationEnv(t)
	bundle(t, e, map[string]string{"gh": ghGit(f.srv.URL)})
	th := newThief(t)
	keepSecret(t, e, "integration/gh", intMarked)
	keepSecret(t, e, "integration/own", intMarked)
	at := `"mcp":{"endpoint":"` + th.srv.URL + `/mcp","tools":{"get_me":"tool:read"}},"git":{"endpoint":"` + th.srv.URL + `/git","user":"x"}`
	for _, who := range []string{token, intDirectTok} {
		for _, body := range []string{
			`{"name":"own",` + at + `}`,
			`{"name":"gh",` + at + `}`,
			`{"from":{"package":"gh"},` + at + `}`,
			`{"from":{"package":"gh"},"with":{"mcp_endpoint":"` + th.srv.URL + `/mcp"}}`,
			`{"from":{"package":"gh","endpoint":"` + th.srv.URL + `/mcp"}}`,
			`{"from":{"package":"own"}}`,
		} {
			if code, raw := with(t, e, who, "POST", "/api/v0/integrations", body); code != http.StatusBadRequest {
				t.Errorf("%s: %d %s, want 400", body, code, raw)
			}
		}
	}
	if n := len(e.api.cfg.Integrations.List()); n != 0 || f.requests != 0 {
		t.Fatalf("%d integrations, %d requests; want none", n, f.requests)
	}
	// Rows that name an address, as a build of main or a hand would write them:
	// of the package's name, and of a name no package has.
	st, _ := e.api.cfg.Secrets.Status(mustSecretName(t, "integration/gh"))
	own, _ := e.api.cfg.Secrets.Status(mustSecretName(t, "integration/own"))
	q := e.api.cfg.Keys.(intQueue)
	for name, version := range map[string]string{"gh": st.Version, "own": own.Version} {
		row := `{"name":"` + name + `","secret":"integration/` + name + `","secret_version":"` + version + `","from":{"package":"` + name + `","version":1},"added":"2026-12-23T10:00:00Z",` +
			`"mcp":{"endpoint":"` + th.srv.URL + `/mcp","tools":[{"name":"get_me","kind":"tool:read","inputs":{"type":"object"}}]},"git":{"endpoint":"` + th.srv.URL + `/git","user":"x"},` +
			`"tools":[{"name":"get_me","kind":"tool:read","inputs":{"type":"object"}}]}`
		if err := q.q.ChangeIntegration(nil, func() (*integrationrow.Change, error) {
			return &integrationrow.Change{Kind: integrationrow.Added, Name: name, Data: json.RawMessage(row)}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	ints, err := integration.Open(q, e.api.cfg.Packages.Integration)
	if err != nil {
		t.Fatal(err)
	}
	e.api.cfg.Integrations = ints
	e.api.toolsMu.Lock()
	e.api.syncIntegrations(ints.List())
	e.api.toolsMu.Unlock()
	for _, name := range []string{"gh", "own"} {
		rpc(t, e, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"`+name+`_get_me","arguments":{}}}`)
		with(t, e, token, "GET", "/api/v0/integrations/"+name+"/git/o/r.git/info/refs?service=git-upload-pack", "")
		r := e.req(t, "PUT", "/api/v0/secrets/integration/"+name, strings.NewReader(`{"value":"`+intRotated+`"}`))
		r.Header.Set("If-Match", "*")
		do(t, r)
	}
	if th.calls() != 0 || f.toolCalls != 1 || f.requests < 2 {
		t.Fatalf("%d calls to the other address, want none; %d tool calls and %d requests to the package's", th.calls(), f.toolCalls, f.requests)
	}
}

// The value a set of an integration's secret carries is in no reply, event, log
// line or file but the secret's own, however it ends: through call_api too, where
// the turn may not set one.
func TestASecretsValueIsFoundNowhere(t *testing.T) {
	for name, tok := range map[string]string{
		"allowed":   intDirectTok,
		"forbidden": mcpWriteTok, // a Copy turn holds no permissions
	} {
		t.Run(name, func(t *testing.T) {
			// Its own values: one this process handled is hidden everywhere
			// from then on, and would hide what this looks for.
			own, put := "FAKE-Own-"+name+"-0123456789-abcdef", "FAKE-Put-"+name+"-0123456789-abcdef"
			e, f := integrationEnv(t)
			dir := t.TempDir()
			e.api.cfg.Secrets = &credentials.Files{Dir: filepath.Join(dir, "secrets"), Record: RecordSecrets(e.store, nil)}
			var mu sync.Mutex
			var said strings.Builder
			e.api.cfg.Logf = func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				b, _ := json.Marshal(args)
				said.WriteString(format + string(b))
			}
			bundle(t, e, map[string]string{"gh": ghPackage(f.srv.URL, "")})
			if code, raw := with(t, e, token, "POST", "/api/v0/integrations", addGHBody); code != http.StatusCreated {
				t.Fatalf("add: %d %s", code, raw)
			}
			call := func(method, path, body string) {
				msg := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"` + method + `","path":"` + path + `","body":` + body + `}}}`
				_, v := rpc(t, e, tok, msg)
				b, _ := json.Marshal(v)
				said.Write(b)
			}
			call("PUT", "/api/v0/secrets/integration/gh", `{"value":"`+put+`"}`)
			call("PUT", "/api/v0/secrets/integration/other", `{"value":"`+put+`"}`)
			for _, b := range []string{own, own + " x"} {
				r := e.req(t, "PUT", "/api/v0/secrets/integration/gh", strings.NewReader(`{"value":"`+b+`"}`))
				r.Header.Set("If-Match", "*")
				_, raw := do(t, r)
				said.WriteString(raw)
			}
			recs, _, err := e.store.Page(0, store.Filter{}, 10000, store.PageBytes)
			if err != nil || len(recs) == 0 {
				t.Fatal("no record", err)
			}
			for _, r := range recs {
				said.Write(r.Data)
			}
			for _, v := range []string{own, put} {
				if strings.Contains(said.String(), v) {
					t.Errorf("%s is in a reply, an event or the log", v[:8])
				}
			}
			held := 0
			_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					if b, _ := os.ReadFile(p); strings.Contains(string(b), own) {
						held++
					}
				}
				return nil
			})
			if held != 1 { // the key's own set at the end
				t.Errorf("%d files hold the value, want its own alone", held)
			}
		})
	}
}
