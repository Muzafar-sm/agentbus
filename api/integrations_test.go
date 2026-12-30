package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/integrationrow"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// intMarked is a made-up token these tests keep as integration/gh.
const intMarked = "ghp_FAKEapiINTEGRATION0123456789abcdefXY"

// intDirectTok is a Direct agent's turn token: it holds ActAdmin.
const intDirectTok = "turn-tok-direct-0123456789abcdef"

// fakeService is an MCP server and a git server at /git/, on loopback, that
// keeps what reached it, and at each request, whether the record already
// held integration.requested. Its git is a real git's (gitBackend), set by
// the tests that push; without one, /git/ answers 404.
type fakeService struct {
	srv *httptest.Server
	e   *env

	mu        sync.Mutex
	requests  int
	recorded  []bool // per request: integration.requested was in the record
	git       http.Handler
	gitCalls  int      // pushes that reached it
	gitSent   []string // per push: the host it was sent to, and its Authorization
	toolCalls int
}

func newFakeService(t *testing.T, e *env) *fakeService {
	f := &fakeService{e: e}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested := false
		recs, _, _ := e.store.Page(0, store.Filter{}, 1000, store.PageBytes)
		for _, rec := range recs {
			if rec.Kind == event.IntegrationRequested {
				requested = true
			}
		}
		f.mu.Lock()
		f.requests++
		f.recorded = append(f.recorded, requested)
		f.mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/git/") {
			f.mu.Lock()
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
				f.gitCalls++
				f.gitSent = append(f.gitSent, r.Host+" "+r.Header.Get("Authorization"))
			}
			git := f.git
			f.mu.Unlock()
			if git == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/git")
			git.ServeHTTP(w, r2)
			return
		}
		if r.Method != "POST" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "get_me", "description": "Who I am.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
		case "tools/call":
			f.mu.Lock()
			f.toolCalls++
			f.mu.Unlock()
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "me"}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(f.srv.Close)
	return f
}

// sent is what each git call carried: its host and Authorization.
func (f *fakeService) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.gitSent...)
}

// integrationEnv is an API with an integrations store, a secret store with no
// secret kept, a fake service, a Copy turn (mcpWriteTok) and a Direct turn
// (intDirectTok).
func integrationEnv(t *testing.T) (*env, *fakeService) {
	t.Helper()
	e := mcpEnv(t)
	e.api.cfg.RunnerTokens = fakeTurns(e.store, map[string]run.Grant{
		mcpWriteTok:  {Session: "s1", Turn: "t_copy", Root: "s1"},
		intDirectTok: {Session: "s_d", Turn: "t_direct", Root: "s_d", InFolder: true},
	})
	withIntegrations(t, e)
	secrets := &credentials.Files{Dir: filepath.Join(t.TempDir(), "secrets"), Record: RecordSecrets(e.store, nil)}
	e.api.cfg.Secrets = secrets
	e.api.cfg.IntegrationVia = credentials.NewSender(credentials.SenderOptions{RootsPEM: testCert, OwnConn: true, DisableCompression: true})
	return e, newFakeService(t, e)
}

// intQueue is a queue that keeps an env's integrations, with the env's keys: a
// change of one is refused as the key store refuses its caller, and what the
// queue owes the record is told with what the keys owe.
type intQueue struct {
	KeyStore
	q *queue.Queue
}

func (k intQueue) Integrations() ([]json.RawMessage, error) { return k.q.Integrations() }

func (k intQueue) ChangeIntegration(asker integrationrow.Asker, fn func() (*integrationrow.Change, error)) error {
	by, _ := asker.(*queue.By)
	return k.WithLive(queue.DefaultTeam, by, func() error { return k.q.ChangeIntegration(nil, fn) })
}

func (k intQueue) SettleDue(page int, write func(queue.Due) error, aside func(queue.Due)) (int, error) {
	n, err := k.KeyStore.SettleDue(page, write, aside)
	if err != nil {
		return n, err
	}
	m, err := k.q.SettleDue(page, func(d queue.Due) error {
		if d.What != queue.DueIntegrationChanged {
			return nil
		}
		return write(d)
	}, aside)
	return n + m, err
}

// withIntegrations gives e an integrations store in a jobs.db of its own.
func withIntegrations(t *testing.T, e *env) *queue.Queue {
	t.Helper()
	q, err := queue.Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	k := intQueue{e.api.cfg.Keys, q}
	ints, err := integration.Open(k, func(name string) (integration.Record, bool) { return e.api.cfg.Packages.Integration(name) })
	if err != nil {
		t.Fatal(err)
	}
	e.api.cfg.Keys, e.api.cfg.Integrations = k, ints
	return q
}

func setIntSecret(t *testing.T, e *env) {
	t.Helper()
	v, err := credentials.NewValue([]byte(intMarked))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.api.cfg.Secrets.Set(mustSecretName(t, "integration/gh"), v, credentials.Write{Expect: credentials.Expect{Any: true}}); err != nil {
		t.Fatal(err)
	}
}

// bundle makes the packages docs, by name, the ones this release has.
func bundle(t *testing.T, e *env, docs map[string]string) {
	t.Helper()
	files := fstest.MapFS{}
	for name, doc := range docs {
		files["integrations/"+name+".yaml"] = &fstest.MapFile{Data: []byte(doc)}
	}
	set, err := packages.Load(files, packages.SourceBuiltin)
	if err != nil {
		t.Fatal(err)
	}
	e.api.cfg.Packages = set
}

const addGHBody = `{"from":{"package":"gh"}}`

// ghGit is ghPackage with a git form too.
func ghGit(base string) string {
	return ghPackage(base, "  git:\n    endpoint: "+base+"/git\n    user: x-access-token\n")
}

// addGH adds gh, whose package has its service at base, and sets its secret.
func addGH(t *testing.T, e *env, base string) { addGHWith(t, e, base, intMarked) }

func addGHWith(t *testing.T, e *env, base, value string) {
	t.Helper()
	bundle(t, e, map[string]string{"gh": ghGit(base)})
	if code, raw := with(t, e, token, "POST", "/api/v0/integrations", addGHBody); code != http.StatusCreated {
		t.Fatalf("add: %d %s", code, raw)
	}
	if i := saveSecret(t, e, token, value).Integration; i == nil || !i.Ready {
		t.Fatalf("set its secret: %+v", i)
	}
}

func intEvents(t *testing.T, e *env, kinds ...event.Kind) []event.Event {
	t.Helper()
	recs, _, err := e.store.Page(0, store.Filter{}, 1000, store.PageBytes)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		for _, k := range kinds {
			if r.Kind == k {
				var ev event.Event
				if err := json.Unmarshal(r.Data, &ev); err != nil {
					t.Fatal(err)
				}
				out = append(out, ev)
			}
		}
	}
	return out
}

// A Copy turn has no permissions, so it neither adds nor removes an
// integration. Removing one removes its secret, so one added again needs it set
// again.
func TestACopyTurnNeverChangesAnIntegration(t *testing.T) {
	e, f := integrationEnv(t)
	bundle(t, e, map[string]string{"gh": ghGit(f.srv.URL)})
	if code, raw := with(t, e, mcpWriteTok, "POST", "/api/v0/integrations", addGHBody); code != http.StatusForbidden {
		t.Fatalf("a Copy turn adds: %d %s", code, raw)
	}
	if len(e.api.cfg.Integrations.List()) != 0 {
		t.Fatal("a refused add was made")
	}
	addGH(t, e, f.srv.URL)
	if code, raw := with(t, e, mcpWriteTok, "DELETE", "/api/v0/integrations/gh", ""); code != http.StatusForbidden {
		t.Fatalf("a Copy turn removes: %d %s", code, raw)
	}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/integrations/gh", ""); code != http.StatusNoContent {
		t.Fatalf("the owner removes: %d %s", code, raw)
	}
	st, err := e.api.cfg.Secrets.Status(mustSecretName(t, "integration/gh"))
	if err != nil || st.Set {
		t.Fatalf("the secret outlived its integration: %+v %v", st, err)
	}
	before := f.requests
	if code, raw := with(t, e, token, "POST", "/api/v0/integrations", addGHBody); code != http.StatusCreated || !strings.Contains(raw, `"ready":false`) || f.requests != before {
		t.Fatalf("added again: %d %s, %d requests", code, raw, f.requests-before)
	}
}

// Discovery is a call with the secret: recorded integration.requested
// before it leaves and integration.completed once answered, each naming
// who (review P2 7, 9). A key's own tool call names the key too.
func TestIntegrationDiscoveryAndCallsAreRecorded(t *testing.T) {
	e, f := integrationEnv(t)
	addGH(t, e, f.srv.URL)
	if len(f.recorded) == 0 || !f.recorded[0] {
		t.Fatalf("the tools list left before it was recorded: %v", f.recorded)
	}
	evs := intEvents(t, e, event.IntegrationRequested, event.IntegrationCompleted)
	if len(evs) != 2 || evs[0].ToolName != integration.ListToolsName || evs[1].Kind != event.IntegrationCompleted || evs[1].Status != 200 {
		t.Fatalf("discovery recorded %+v", evs)
	}
	for _, ev := range evs {
		if ev.By == nil || ev.By.Kind != event.ByPerson || ev.By.KeyID == "" {
			t.Fatalf("%s names no key: %+v", ev.Kind, ev.By)
		}
	}
	_, v := rpc(t, e, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)
	if dig(v, "result", "isError") == true || f.toolCalls != 1 {
		t.Fatalf("the owner's call: %v", v)
	}
	evs = intEvents(t, e, event.IntegrationRequested, event.IntegrationCompleted)
	for _, ev := range evs[2:] {
		if ev.ToolName != "gh_get_me" || ev.By == nil || ev.By.Kind != event.ByPerson || ev.By.KeyID == "" {
			t.Fatalf("a key's call: %+v by %+v", ev, ev.By)
		}
	}
}

// remote is a path, the same whatever host the request reached control by,
// over HTTP or through call_api: a turn joins it to control's address its
// runner handed it (AGENTBUS_URL), which run.TurnURL keeps off plain http
// to another machine (his answer to review P2 8, 2026-12-21). Before, it
// was built from the request's host, which control cannot trust to be the
// address the turn reaches it by.
func TestIntegrationRemoteIsAPath(t *testing.T) {
	e, f := integrationEnv(t)
	addGH(t, e, f.srv.URL)
	e.api.cfg.AnyHost = true
	const want = "/api/v0/integrations/gh/git/"
	for _, host := range []string{"control.example", "10.0.0.5:8787", "127.0.0.1:" + e.port, "[::1]:" + e.port} {
		r := e.req(t, "GET", "/api/v0/integrations/gh", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer "+token)
		resp, raw := do(t, r)
		var v IntegrationView
		if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &v) != nil {
			t.Fatalf("%s: %d %s", host, resp.StatusCode, raw)
		}
		if v.Remote != want {
			t.Errorf("%s: remote %s, want %s", host, v.Remote, want)
		}
	}
	// Through call_api, at a host off this machine.
	body := `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"GET","path":"/api/v0/integrations/gh"}}}`
	r := e.req(t, "POST", "/api/v0/mcp", strings.NewReader(body))
	r.Host = "control.example"
	r.Header.Set("Authorization", "Bearer "+mcpWriteTok)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Accept", "application/json, text/event-stream")
	_, raw := do(t, r)
	if !strings.Contains(raw, `\"remote\":\"/api/v0/integrations/gh/git/\"`) || strings.Contains(raw, `control.example/api`) {
		t.Fatalf("through call_api: %s", raw)
	}
}

// A key never has more than the keys above it: one a Direct agent's turn made,
// or that key made, uses an integration as far as its whole chain does.
func TestIntegrationKeyHasNoMoreThanTheKeysAbove(t *testing.T) {
	e, f := integrationEnv(t)
	addGH(t, e, f.srv.URL)
	above := keyWith(t, e, intDirectTok, "above", `"policy":{"forbid":[{"action":"use","on":"Integration::gh"}]}`)
	made := keyWith(t, e, above.Key, "below", "")
	before := f.requests
	_, v := rpc(t, e, made.Key, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)
	if dig(v, "result", "isError") != true || !strings.Contains(fmt.Sprint(v), above.ID+" forbid use on Integration::gh") {
		t.Fatalf("a call its maker may not make: %v", v)
	}
	// A refused push is refused before its pack is read.
	if code, raw := with(t, e, made.Key, "POST", "/api/v0/integrations/gh/git/o/r.git/git-receive-pack", "0000"); code != http.StatusForbidden || !strings.Contains(raw, above.ID+" forbid use on Integration::gh") || f.requests != before {
		t.Fatalf("a push its maker may not make: %d %s, %d requests", code, raw, f.requests-before)
	}
	if _, v = rpc(t, e, token, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`); dig(v, "result", "isError") == true || f.toolCalls != 1 {
		t.Fatalf("the person's own call: %v", v)
	}
}

// integration.removed is recorded only once the removal has committed, its
// secret's removal too (review 2 P2 5): a secret that cannot be removed
// keeps the integration, and the record holds no removal.
func TestIntegrationRemovedIsRecordedOnlyOnceRemoved(t *testing.T) {
	e, f := integrationEnv(t)
	addGH(t, e, f.srv.URL)
	keep := RecordSecrets(e.store, nil)
	e.api.cfg.Secrets = &credentials.Files{Dir: e.api.cfg.Secrets.(*credentials.Files).Dir, Record: func(c credentials.Change) error {
		if c.Kind == credentials.ChangeRemoved {
			return errors.New("the record is full")
		}
		return keep(c)
	}}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/integrations/gh", ""); code == http.StatusNoContent {
		t.Fatalf("a removal whose secret stayed: %d %s", code, raw)
	}
	if code, raw := with(t, e, token, "GET", "/api/v0/integrations/gh", ""); code != http.StatusOK {
		t.Fatalf("the integration is gone: %d %s", code, raw)
	}
	if evs := intEvents(t, e, event.IntegrationRemoved); len(evs) != 0 {
		t.Fatalf("a removal that did not happen is recorded: %+v", evs)
	}
}

// A secret set again for an integration still kept, as a person rotates a
// token, binds the integration to it: its destination did not change.
func TestIntegrationSecretSetAgainBindsIt(t *testing.T) {
	e, f := integrationEnv(t)
	addGH(t, e, f.srv.URL)
	st, err := e.api.cfg.Secrets.Status(mustSecretName(t, "integration/gh"))
	if err != nil {
		t.Fatal(err)
	}
	r := e.req(t, "PUT", "/api/v0/secrets/integration/gh", strings.NewReader(`{"value":"`+intRotated+`"}`))
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("If-Match", `"`+st.Version+`"`)
	if resp, raw := do(t, r); resp.StatusCode != http.StatusOK {
		t.Fatalf("set again: %d %s", resp.StatusCode, raw)
	}
	_, v := rpc(t, e, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`)
	if dig(v, "result", "isError") == true || f.toolCalls != 1 {
		t.Fatalf("a call after the secret was set again: %v", v)
	}
}

// intRotated is another made-up token, set in intMarked's place.
const intRotated = "ghp_FAKEapiINTEGRATIONrotated0123456789ab"
