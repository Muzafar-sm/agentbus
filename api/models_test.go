package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/models"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
)

// A fake OpenRouter key: no one's credential.
const fakeORModelsKey = "sk-or-v1-fake-models-key-0000111122223333"

// modelsEnv is an API whose lists come from a fake OpenRouter, a fake agy
// listing and a runner's report, on a control with a subscriptions folder.
func modelsEnv(t *testing.T) (*env, *credentials.Subscriptions, *atomic.Int32) {
	e, subs, calls, _ := modelsEnvKeys(t)
	return e, subs, calls
}

// setModelKey sets the model key named name, as PUT /api/v0/secrets does.
func setModelKey(t *testing.T, e *env, name, key string) {
	t.Helper()
	r := e.req(t, "PUT", "/api/v0/secrets/model/"+name, strings.NewReader(`{"value":"`+key+`"}`))
	r.Header.Set("If-Match", "*")
	if resp, raw := do(t, r); resp.StatusCode != 200 {
		t.Fatalf("set %s: %d %s", name, resp.StatusCode, raw)
	}
}

// modelsEnvKeys is modelsEnv, with its secret store.
func modelsEnvKeys(t *testing.T) (*env, *credentials.Subscriptions, *atomic.Int32, *credentials.Files) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	q, err := queuetest.Open(filepath.Join(dir, "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	or := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/api/v1/models" || r.Header.Get("Authorization") != "Bearer "+fakeORModelsKey {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Write([]byte(`{"data":[{"id":"deepseek/deepseek-v4.1-flash","name":"DeepSeek: V4.1 Flash"},{"id":"openai/gpt-oss-120b","name":"OpenAI: gpt-oss-120b"}]}`))
	}))
	t.Cleanup(or.Close)
	subs := &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}
	secrets := &credentials.Files{Dir: filepath.Join(dir, "secrets"), Record: RecordSecrets(st, nil)}
	src := &ModelSources{Cache: &models.Cache{}, Client: or.Client(), OpenRouterBase: or.URL + "/api", Secrets: secrets}
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	a, err := New(Config{Store: st, Keys: keysIn(q, token), Port: port, BaseURL: "http://127.0.0.1:" + port, Queue: q,
		Subscriptions: subs, Models: src, Secrets: secrets})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	srv.Start()
	t.Cleanup(func() { srv.Close(); q.Close(); st.Close() })
	return &env{srv: srv, api: a, store: st, port: port, q: q}, subs, &calls, secrets
}

func listOf(t *testing.T, e *env, path string) (int, ModelList, string) {
	t.Helper()
	resp, raw := do(t, e.req(t, "GET", path, nil))
	var l ModelList
	json.Unmarshal([]byte(raw), &l)
	return resp.StatusCode, l, raw
}

func idsOf(l ModelList) string {
	var s []string
	for _, m := range l.Models {
		if m.Label != "" {
			s = append(s, m.ID+"="+m.Label)
		} else {
			s = append(s, m.ID)
		}
	}
	return strings.Join(s, ",")
}

func TestModelLists(t *testing.T) {
	t.Parallel()
	e, subs, orCalls := modelsEnv(t)

	// claude on its subscription: the aliases, fixed.
	code, l, raw := listOf(t, e, "/api/v0/harnesses/claude/models?access=subscription")
	if code != 200 || l.Source != models.FromFixed || idsOf(l) != "sonnet,opus,haiku" || l.FetchedAt != nil {
		t.Fatalf("claude: %d %s", code, raw)
	}
	// No such harness, or an access it does not offer.
	for _, p := range []string{"/api/v0/harnesses/opencode/models?access=subscription", "/api/v0/harnesses/agy/models?access=openrouter"} {
		if code, _, raw := listOf(t, e, p); code != http.StatusNotFound {
			t.Errorf("%s: %d %s", p, code, raw)
		}
	}

	if code, _, raw := listOf(t, e, "/api/v0/harnesses/claude/models"); code != http.StatusBadRequest {
		t.Errorf("no access: %d %s", code, raw)
	}

	// OpenRouter: with no key set, OpenRouter refuses, in fixed words.
	code, l, raw = listOf(t, e, "/api/v0/harnesses/claude/models?access=openrouter")
	if code != 200 || len(l.Models) != 0 || l.Error != models.ErrRefused.Error() {
		t.Fatalf("openrouter, no key: %d %s", code, raw)
	}
	setModelKey(t, e, credentials.AccessOpenRouter, fakeORModelsKey)
	code, l, raw = listOf(t, e, "/api/v0/harnesses/codex/models?access=openrouter")
	if code != 200 || l.Source != models.FromAPI || l.FetchedAt == nil || idsOf(l) != "deepseek/deepseek-v4.1-flash=DeepSeek: V4.1 Flash,openai/gpt-oss-120b=OpenAI: gpt-oss-120b" {
		t.Fatalf("openrouter: %d %s", code, raw)
	}
	// Kept: one list for every harness, fetched again only on demand.
	n := orCalls.Load()
	listOf(t, e, "/api/v0/harnesses/claude/models?access=openrouter")
	if orCalls.Load() != n {
		t.Fatal("fetched again within the hour")
	}
	listOf(t, e, "/api/v0/harnesses/claude/models?access=openrouter&refresh=true")
	if orCalls.Load() != n+1 {
		t.Fatal("refresh=true did not fetch again")
	}
	if strings.Contains(raw, fakeORModelsKey) {
		t.Fatal("a reply holds the key")
	}

	// agy on its own login: its entry's fixed list. Control runs no CLI
	// for a plan's models since 0.6.11, and a token file left from a
	// Connect changes nothing.
	os.MkdirAll(subs.Dir, 0o700)
	os.WriteFile(filepath.Join(subs.Dir, "agy.json"), []byte(`{"connected_at":"2026-11-20T08:00:00Z"}`), 0o600)
	code, l, raw = listOf(t, e, "/api/v0/harnesses/agy/models?access=subscription")
	if code != 200 || l.Source != models.FromFixed || idsOf(l) != "gemini-helium-low,gemini-helium-medium,gemini-helium-high,gemini-helium-xhigh,gemini-4-hydrogen-low,gemini-4-hydrogen-medium,gemini-4-hydrogen-high,gemini-4-hydrogen-xhigh" {
		t.Fatalf("agy: %d %s", code, raw)
	}
	// codex on its own login: what a runner found in codex's own models
	// cache; none reported yet says so, and that an empty model uses
	// codex's own default.
	code, l, raw = listOf(t, e, "/api/v0/harnesses/codex/models?access=subscription")
	if code != 200 || len(l.Models) != 0 || l.Error != "no runner has reported Codex's models yet: leave the model empty to use Codex's own default" {
		t.Fatalf("codex, none reported: %d %s", code, raw)
	}
}

// Fake API keys: no one's credentials.
const (
	fakeAnthModelsKey   = "sk-ant-api03-fake-models-key-0000111122223333"
	fakeOAIModelsKey    = "sk-proj-fake-models-key-4444555566667777"
	fakeGeminiModelsKey = "AIzaFakeModelsKey0000111122223333444"
)

// On access api, each harness's list is its vendor's own list-models call,
// made by control with the key, the secret model/<name>, in the header that
// vendor reads; with no key set no call is made. A key replaced drops the
// list fetched with the old one. No reply holds a key.
func TestAPIKeyModelLists(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch {
		case r.URL.Path == "/anthropic/v1/models" && r.Header.Get("X-Api-Key") == fakeAnthModelsKey && r.Header.Get("Anthropic-Version") != "":
			w.Write([]byte(`{"data":[{"id":"claude-opus-5-5","display_name":"Claude Opus 5.5"}],"has_more":false}`))
		case r.URL.Path == "/openai/v1/models" && r.Header.Get("Authorization") == "Bearer "+fakeOAIModelsKey:
			w.Write([]byte(`{"object":"list","data":[{"id":"gpt-6.1"},{"id":"gpt-5.5"}]}`))
		case r.URL.Path == "/gemini/v1beta/models" && r.Header.Get("X-Goog-Api-Key") == fakeGeminiModelsKey && r.URL.Query().Get("key") == "":
			w.Write([]byte(`{"models":[{"name":"models/gemini-4-argon","displayName":"Gemini 4 Argon","supportedGenerationMethods":["generateContent","countTokens"]},` +
				`{"name":"models/text-embedding-9","supportedGenerationMethods":["embedContent"]}]}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(vendor.Close)
	e, _, _ := modelsEnv(t)
	e.api.cfg.Models.Client = vendor.Client()
	e.api.cfg.Models.APIBase = map[string]string{"anthropic": vendor.URL + "/anthropic", "openai": vendor.URL + "/openai", "gemini": vendor.URL + "/gemini"}
	// agy takes only the models it knows on a key (harness.KeyModelLister):
	// its own listing, never the Gemini API's catalogue.
	var agyRuns atomic.Int32
	e.api.cfg.Models.KeyListed = func(_ context.Context, h string) ([]byte, error) {
		agyRuns.Add(1)
		if h != "agy" {
			return nil, errors.New("no")
		}
		return []byte("gemini-4-argon-medium\tGemini 4 Argon (Medium)\n"), nil
	}

	for _, h := range []string{"claude", "codex", "agy"} {
		code, l, raw := listOf(t, e, "/api/v0/harnesses/"+h+"/models?access=api")
		if code != 200 || len(l.Models) != 0 || l.Source != models.FromAPI || !strings.HasPrefix(l.Error, "set your ") {
			t.Fatalf("%s, no key: %d %s", h, code, raw)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("a list was fetched with no key set")
	}
	for name, k := range map[string]string{"anthropic": fakeAnthModelsKey, "openai": fakeOAIModelsKey, "gemini": fakeGeminiModelsKey} {
		setModelKey(t, e, name, k)
	}
	before := calls.Load()
	for h, want := range map[string]string{"claude": "claude-opus-5-5=Claude Opus 5.5", "codex": "gpt-5.5,gpt-6.1", "agy": "gemini-4-argon-medium=Gemini 4 Argon (Medium)"} {
		code, l, raw := listOf(t, e, "/api/v0/harnesses/"+h+"/models?access=api")
		source := models.FromAPI
		if h == "agy" {
			source = models.FromCommand
		}
		if code != 200 || l.Source != source || l.FetchedAt == nil || idsOf(l) != want {
			t.Fatalf("%s: %d %s", h, code, raw)
		}
		for _, k := range []string{fakeAnthModelsKey, fakeOAIModelsKey, fakeGeminiModelsKey} {
			if strings.Contains(raw, k) {
				t.Fatalf("%s: a reply holds a key", h)
			}
		}
	}
	if n := calls.Load() - before; n != 2 || agyRuns.Load() != 1 {
		t.Fatalf("%d vendor calls and %d agy listings, want 2 and 1: agy's list is never the Gemini API's", n, agyRuns.Load())
	}
	// Replaced: the list fetched with the old key goes.
	setModelKey(t, e, "anthropic", "sk-ant-api03-fake-other-key-99998888777766665555")
	code, l, raw := listOf(t, e, "/api/v0/harnesses/claude/models?access=api")
	if code != 200 || len(l.Models) != 0 || l.Error != models.ErrRefused.Error() {
		t.Fatalf("after replace: %d %s", code, raw)
	}
	// Removed: no list and no call.
	rm := e.req(t, "DELETE", "/api/v0/secrets/model/openai", nil)
	rm.Header.Set("If-Match", "*")
	if resp, raw := do(t, rm); resp.StatusCode != 204 {
		t.Fatalf("remove: %d %s", resp.StatusCode, raw)
	}
	n := calls.Load()
	if code, l, raw := listOf(t, e, "/api/v0/harnesses/codex/models?access=api"); code != 200 || len(l.Models) != 0 || l.Error != "set your OpenAI API key as the secret model/openai (PUT /api/v0/secrets/model/openai)" || calls.Load() != n {
		t.Fatalf("after remove: %d %s", code, raw)
	}
}
