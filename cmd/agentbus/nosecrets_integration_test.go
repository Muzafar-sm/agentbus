//go:build integration

package main

// A runner that holds no secret (agentbus runner, -gateway server by
// default): an agent on a key gets a stand-in, minted by the server, as its
// model credential, and the server's relay swaps the key in on the way out;
// an agent on its tool's own login (a plan turn) uses that login on the
// runner's machine, and the runner's gateway sends its calls to the vendor.
// The turn's record reaches the server while it runs. Every credential here
// is fake.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A fake vendor: it keeps each request's path and Authorization, and answers
// an Anthropic Messages reply.
type fakeVendor struct {
	*httptest.Server
	mu       sync.Mutex
	auths    []string
	accounts []string // each request's ChatGPT-Account-ID
	keys     []string // each request's path, X-Api-Key and X-Goog-Api-Key
	// stream, when set, is the reply instead: written as server-sent events
	// with no Content-Type, as chatgpt.com answers codex.
	stream []byte
	// ctype, when set, is the reply's Content-Type instead, its body the
	// same: a format the adapter may not read.
	ctype string
}

func newFakeVendor(t *testing.T) *fakeVendor {
	v := &fakeVendor{}
	v.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		v.mu.Lock()
		v.auths = append(v.auths, r.URL.Path+" "+r.Header.Get("Authorization"))
		v.accounts = append(v.accounts, r.Header.Get("ChatGPT-Account-ID"))
		v.keys = append(v.keys, r.URL.Path+" "+r.Header.Get("X-Api-Key")+"|"+r.Header.Get("X-Goog-Api-Key"))
		stream, ctype := v.stream, v.ctype
		v.mu.Unlock()
		if stream != nil {
			w.Header()["Content-Type"] = nil // no type at all, not a sniffed one
			w.Write(stream)
			return
		}
		if ctype == "" {
			ctype = "application/json"
		}
		w.Header().Set("Content-Type", ctype)
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"hello from the fake"}],`+
			`"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`)
	}))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeVendor) seen() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.auths...)
}

type noSecretsSetup struct {
	server, runner *service
	tok            string
	ref, connector string
	serverHome     string
	runnerHome     string
	anth, or, chat *fakeVendor
	cc             *fakeVendor // agy's Code Assist
	// keyed are the vendor APIs of access api, by harness.
	keyed           map[string]*fakeVendor
	report, release string
}

// keysSeen are each request's path, X-Api-Key and X-Goog-Api-Key.
func (v *fakeVendor) keysSeen() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.keys...)
}

// nsORKey is the OpenRouter key TestRunnerHoldsNoKey sets: made up.
const nsORKey = "sk-or-v1-FAKEnosecrets0000111122"

// putSecret sets the secret name (kind/name) to value on svc, whatever is
// kept, as the cockpit's secrets page does.
func putSecret(t *testing.T, svc *service, tok, name, value string) (int, map[string]any) {
	t.Helper()
	return secretCall(t, svc, tok, "PUT", name, map[string]any{"value": value})
}

// deleteSecret removes the secret name (kind/name) on svc, whatever is kept.
func deleteSecret(t *testing.T, svc *service, tok, name string) (int, map[string]any) {
	t.Helper()
	return secretCall(t, svc, tok, "DELETE", name, nil)
}

func secretCall(t *testing.T, svc *service, tok, method, name string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, "http://"+svc.addr+"/api/v0/secrets/"+name, r)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-Match", "*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func startNoSecrets(t *testing.T) *noSecretsSetup {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	// The fake agent takes a set key as a turn on a Gemini API key: the
	// person's own must never reach it (#293).
	ownEnv(t).Setenv("GEMINI_API_KEY", "")
	ns := &noSecretsSetup{anth: newFakeVendor(t), or: newFakeVendor(t), chat: newFakeVendor(t), cc: newFakeVendor(t), serverHome: t.TempDir(),
		keyed: map[string]*fakeVendor{"claude": newFakeVendor(t), "codex": newFakeVendor(t), "agy": newFakeVendor(t)}}
	apiKeys := map[string]*url.URL{}
	for h, v := range ns.keyed {
		apiKeys[h] = mustURL(v.URL)
	}
	look := func(string) (string, error) { return self, nil }
	// Since 0.7.1 control reads no key from its environment: a test sets
	// each with PUT /api/v0/secrets (putSecret).
	serverEnv := func(k string) string { return ownEnv(t).Getenv(k) }
	ns.server, err = startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: ns.serverHome, upstream: mustURL(ns.anth.URL),
		chatgpt: mustURL(ns.chat.URL), openrouter: mustURL(ns.or.URL), cloudCode: mustURL(ns.cc.URL), apiKeys: apiKeys, getenv: serverEnv, logf: t.Logf,
		heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ns.server.stop)
	ns.tok = readToken(t, ns.serverHome)
	folder, runnerHome := t.TempDir(), t.TempDir()
	ns.runnerHome = runnerHome
	fr, err := runnerFolders(runnerHome)
	if err != nil {
		t.Fatal(err)
	}
	ns.ref, ns.connector = folders.Ref(folder), fr.Machine()
	// The runner's own upstreams are the vendors a turn on its tool's own
	// login reaches; every other call goes to the server's relay.
	signInRunner(t, "http://"+ns.server.addr, ns.tok, runnerHome, "far")
	ns.runner, err = startT(t, config{mode: modeRunner, listen: "127.0.0.1:0", home: stateOf(runnerHome), work: workOf(runnerHome), upstream: mustURL(ns.anth.URL),
		chatgpt: mustURL(ns.chat.URL), cloudCode: mustURL(ns.cc.URL), openrouter: mustURL("http://127.0.0.1:1"), logf: t.Logf, lookPath: look, noReplay: true,
		getenv: func(k string) string { return ownEnv(t).Getenv(k) },
		server: "http://" + ns.server.addr, runnerName: "far", folders: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(ns.runner.stop)
	dir := t.TempDir()
	ns.report, ns.release = filepath.Join(dir, "report.json"), filepath.Join(dir, "release")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", ns.report)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")
	return ns
}

// reportOf is the fake agent's report.
func reportOf(t *testing.T, report string) fakeReport {
	t.Helper()
	var rep fakeReport
	b, err := os.ReadFile(report)
	if err != nil || json.Unmarshal(b, &rep) != nil {
		t.Fatalf("no report: %v", err)
	}
	return rep
}

func envOf(t *testing.T, report string) map[string]string {
	t.Helper()
	var rep fakeReport
	b, err := os.ReadFile(report)
	if err != nil || json.Unmarshal(b, &rep) != nil {
		t.Fatalf("no report: %v", err)
	}
	env := map[string]string{}
	for _, kv := range rep.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	return env
}

// settingsEnvOf is envOf overlaid with the env block AgentBus now passes to
// Claude Code in a --settings argument (the gateway URL and the Connect
// stand-in travel there, not in a process env var; VERIFY_copy_level.md). The
// settings value wins, as it does in the real Claude Code.
func settingsEnvOf(t *testing.T, report string) map[string]string {
	t.Helper()
	out := envOf(t, report)
	var rep fakeReport
	if b, err := os.ReadFile(report); err == nil {
		_ = json.Unmarshal(b, &rep)
	}
	for i := 0; i+1 < len(rep.Args); i++ {
		if rep.Args[i] != "--settings" {
			continue
		}
		var s struct {
			Env map[string]string `json:"env"`
		}
		if json.Unmarshal([]byte(rep.Args[i+1]), &s) == nil {
			for k, v := range s.Env {
				out[k] = v
			}
		}
	}
	return out
}

func TestRunnerHoldsNoKey(t *testing.T) {
	t.Parallel()
	ns := startNoSecrets(t)
	// A resume id, so the session can take a next turn.
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","subtype":"success","result":"done","session_id":"fake-resume-2"}`+"\n")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", ns.release)
	// Spaces and <, > and &, which JSON's own encoding would change on the
	// way to control's record.
	ownEnv(t).Setenv("ABTEST_FAKE_BODY", `{"model": "claude-x", "messages": [{"role": "user", "content": "fake turn <system-reminder> & more"}]}`)
	if code, out := putSecret(t, ns.server, ns.tok, "model/openrouter", nsORKey); code != http.StatusOK {
		t.Fatalf("set the key: %d %v", code, out)
	}
	code, ag := sendAPI(t, ns.server, ns.tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": ag["id"], "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	// While the turn runs, the server's record holds it and its model call.
	var turn, exchange string
	waitFor(t, "the running turn in the server's record", func() bool {
		jj := waitState(t, ns.server, ns.tok, j.ID)
		if len(jj.Attempts) == 0 {
			return false
		}
		turn = jj.Turn
		recs, _ := ns.server.store.After(0, store.Filter{Turn: turn}, 1000)
		for _, r := range recs {
			var e struct{ Exchange string }
			if r.Kind == "model.responded" && json.Unmarshal(r.Data, &e) == nil && e.Exchange != "" {
				exchange = e.Exchange
			}
		}
		return exchange != ""
	})
	waitFor(t, "the call's context on the server", func() bool {
		code, raw := getAPI(t, ns.server, ns.tok, "/api/v0/turns/"+turn+"/calls/"+exchange)
		return code == 200 && strings.Contains(raw, "fake turn") && strings.Contains(raw, "hello from the fake")
	})
	if st := waitState(t, ns.server, ns.tok, j.ID); st.State != queue.Running {
		t.Fatalf("the job is %s while its turn waits", st.State)
	}
	// The running turn is a Direct agent's, so its token acts as its owner
	// (his call, 2026-12-10): it reads the Keys tab as the person does. That
	// page says only whether each key is set: no key value reaches the turn.
	agentTok := reportOf(t, ns.report).ToolsToken
	if code, raw := getAPI(t, ns.server, agentTok, "/api/v0/subscriptions"); code != http.StatusOK || strings.Contains(raw, nsORKey) {
		t.Fatalf("a Direct turn token on /api/v0/subscriptions: %d %s, want 200 with no key", code, raw)
	}
	if code, _ := getAPI(t, ns.server, agentTok, "/api/v0/settings"); code != http.StatusOK {
		t.Fatalf("a turn token reading the settings' state: %d", code)
	}
	// The vendor got the server's key; the agent never had it. On this relayed
	// OpenRouter turn ANTHROPIC_AUTH_TOKEN is pinned in --settings (a stand-in);
	// AB_TEST_OR_KEY stays in env. settingsEnvOf has both.
	env := settingsEnvOf(t, ns.report)
	placeholder := env["ANTHROPIC_AUTH_TOKEN"]
	rep := reportOf(t, ns.report)
	turnTok := rep.ToolsToken
	if !strings.HasPrefix(placeholder, jobs.StandInPrefix) || env["AB_TEST_OR_KEY"] != placeholder ||
		!strings.HasPrefix(turnTok, jobs.TokenPrefix) || rep.ToolsBase != "http://"+ns.server.addr || env["AGENTBUS_TOKEN"] != turnTok || env["AGENTBUS_URL"] != rep.ToolsBase {
		t.Fatalf("the agent's credential and API: stand-in %v, tool server %q, its key is the turn's %v, AGENTBUS_URL %q",
			strings.HasPrefix(placeholder, jobs.StandInPrefix) && env["AB_TEST_OR_KEY"] == placeholder, rep.ToolsBase, env["AGENTBUS_TOKEN"] == turnTok && turnTok != "", env["AGENTBUS_URL"])
	}
	b, _ := os.ReadFile(ns.report)
	if strings.Contains(string(b), nsORKey) {
		t.Fatal("the agent's environment holds the key")
	}
	if got := ns.or.seen(); len(got) != 1 || got[0] != "/v1/messages Bearer "+nsORKey {
		t.Fatalf("OpenRouter saw %v", got)
	}
	// The running turn's own token, sent as a model call's credential, gets
	// none: only its stand-in does.
	req, _ := http.NewRequest("POST", "http://"+ns.server.addr+"/relay/openrouter/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+turnTok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(ns.or.seen()) != 1 {
		t.Fatalf("a running turn's token as a credential: %d, %d calls", resp.StatusCode, len(ns.or.seen()))
	}
	// The runner's own copy of the call, read while the turn waits: once the
	// turn ends and control holds it all, the runner removes it (runner/trim.go).
	runnerIDs := map[string]bool{}
	waitFor(t, "the call in the runner's record", func() bool {
		recs, err := ns.runner.store.After(0, store.Filter{Turn: turn}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		done := false
		for _, r := range recs {
			var e event.Event
			if json.Unmarshal(r.Data, &e) == nil && e.Exchange == exchange {
				runnerIDs[e.ID] = true
				done = done || e.Kind == event.ModelResponded
			}
		}
		return done
	})
	os.WriteFile(ns.release, nil, 0o600)
	if jj := waitJob(t, ns.server, ns.tok, j.ID); jj.State != queue.Finished {
		t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
	}
	// The call is in the server's record once, from the relay's own copy:
	// the runner sent none of its call's events. Both name the call by the
	// runner's exchange.
	counts := map[string]int{}
	recs, _ := ns.server.store.After(0, store.Filter{Turn: turn}, 1000)
	for _, r := range recs {
		var e event.Event
		if json.Unmarshal(r.Data, &e) != nil || e.Exchange == "" {
			continue
		}
		if runnerIDs[e.ID] {
			t.Fatalf("the runner sent its copy of a call's event: %s", r.Data)
		}
		counts[string(e.Kind)]++
	}
	if counts["model.requested"] != 1 || counts["model.responded"] != 1 {
		t.Fatalf("the server's record of the call: %v", counts)
	}
	// Once the attempt ended, its stand-in adds no credential and its token
	// calls no API.
	req, _ = http.NewRequest("POST", "http://"+ns.server.addr+"/relay/openrouter/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+placeholder)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || len(ns.or.seen()) != 1 {
		t.Fatalf("an ended turn's stand-in: %d, %d calls", resp.StatusCode, len(ns.or.seen()))
	}
	if code, _ := getAPI(t, ns.server, turnTok, "/api/v0/sessions"); code != http.StatusUnauthorized {
		t.Fatalf("an ended turn's token on the API: %d", code)
	}
	// A forged stand-in is refused.
	req, _ = http.NewRequest("POST", "http://"+ns.server.addr+"/relay/openrouter/v1/messages", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+strings.TrimSuffix(placeholder, placeholder[len(placeholder)-4:])+"0000")
	if resp, err = http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("a forged stand-in: %v %v", err, resp)
	}
	resp.Body.Close()
	// A next turn names its agent, and gets that saved agent's key.
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")
	code, out, raw := postRun(t, ns.server, ns.tok, map[string]any{"session": j.Session, "agent": j.Spec.AgentID, "prompt": "again"})
	if code != 202 {
		t.Fatalf("next turn: %d %s", code, raw)
	}
	_ = out
	waitFor(t, "the next turn's call", func() bool { return len(ns.or.seen()) == 2 })
	if got := ns.or.seen(); got[1] != "/v1/messages Bearer "+nsORKey {
		t.Fatalf("OpenRouter saw %v", got)
	}
	// The whole turn is in the server's record, without the runner's path.
	if list, _ := ns.server.store.Turns(store.TurnQuery{Turn: turn, Limit: 1}); len(list.Turns) != 1 || list.Turns[0].Folder != "" ||
		list.Turns[0].ModelCalls != 1 || list.Turns[0].State != "completed" {
		t.Fatalf("the server's record of the turn: %+v", list.Turns)
	}
}

// runnerLogin is the login the server reads for harness on the runner named
// name, from GET /api/v0/runners: yes, no, unknown, or "" before any report.
func runnerLogin(t *testing.T, svc *service, tok, name, harness string) string {
	t.Helper()
	var list struct {
		Runners []struct {
			Name string `json:"name"`
			CLIs []struct {
				Name  string `json:"name"`
				Login string `json:"login"`
			} `json:"harnesses"`
		} `json:"runners"`
	}
	if code := callAPI(t, svc, tok, "GET", "/api/v0/runners", nil, &list); code != 200 {
		t.Fatalf("runners: %d", code)
	}
	for _, r := range list.Runners {
		if r.Name != name {
			continue
		}
		for _, c := range r.CLIs {
			if c.Name == harness {
				return c.Login
			}
		}
	}
	return ""
}

// A plan turn on a runner whose report says its tool is not logged in there
// ends failed before the agent starts, with a sentence that names the tool,
// the machine and the tool's own login command. A token file a Connect kept
// on the server before 0.6.11 is present, and plays no part: it is not read,
// and it stays. The vendor sees nothing.
func TestRunnerPlanTurnNotLoggedIn(t *testing.T) {
	t.Parallel()
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("ABTEST_FAKE_LOGIN_EXIT", "1")
	subs := subscriptionStore(ns.serverHome)
	os.MkdirAll(subs.Dir, 0o700)
	left := filepath.Join(subs.Dir, "codex.json")
	stored := []byte(`{"token":"FAKE-stored-codex-token-0123456789","connected_at":"2026-11-20T08:00:00Z","expires_at":"2099-01-01T00:00:00Z"}`)
	if err := os.WriteFile(left, stored, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the runner's report says codex is not logged in", func() bool {
		return runnerLogin(t, ns.server, ns.tok, "far", "codex") == "no"
	})
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "codex", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	jj := waitJob(t, ns.server, ns.tok, j.ID)
	const want = "Codex isn't logged in on far. Run `codex login` there, or give this agent a key."
	if jj.State != queue.Failed || !strings.Contains(string(jj.Result), want) {
		t.Fatalf("job %s %s", jj.State, jj.Result)
	}
	waitFor(t, "the refused turn's error", func() bool {
		code, raw := getAPI(t, ns.server, ns.tok, "/api/v0/turns/"+jj.Turn)
		return code == 200 && strings.Contains(raw, `"state":"failed"`) && strings.Contains(raw, "isn't logged in on far")
	})
	if got := ns.chat.seen(); len(got) != 0 {
		t.Fatalf("the vendor saw %v", got)
	}
	if b, err := os.ReadFile(left); err != nil || string(b) != string(stored) {
		t.Fatalf("the stored token file changed: %v", err)
	}
	code, raw := getAPI(t, ns.server, ns.tok, "/api/v0/subscriptions")
	if code != 200 || strings.Contains(raw, "left_at") || strings.Contains(raw, "FAKE-stored-codex-token") || strings.Contains(raw, `"connected"`) {
		t.Fatalf("subscriptions: %d %s", code, raw)
	}
}

// A plan turn of agy on a runner whose agy usage says Google refuses the
// account (agy 1.5.25's shape, harness/agy_test.go) ends failed before the
// agent starts, saying so. The vendor sees nothing.
func TestRunnerPlanTurnIneligible(t *testing.T) {
	t.Parallel()
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("ABTEST_FAKE_USAGE_EXIT", "1")
	ownEnv(t).Setenv("ABTEST_FAKE_USAGE_STDERR", "Error: Eligibility check failed: Your current account is not eligible for Antigravity, because it is not currently available in your location.\n\nPlease verify your account in your browser to continue:\nhttps://example.invalid/verify\n")
	waitFor(t, "the runner's report says agy's account is not eligible", func() bool {
		return runnerLogin(t, ns.server, ns.tok, "far", "agy") == "ineligible"
	})
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "agy", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	jj := waitJob(t, ns.server, ns.tok, j.ID)
	const want = "Antigravity is logged in on far with an account it says is not eligible. Log in there with another account, or give this agent a key."
	if jj.State != queue.Failed || !strings.Contains(string(jj.Result), want) {
		t.Fatalf("job %s %s", jj.State, jj.Result)
	}
	if got := ns.cc.seen(); len(got) != 0 {
		t.Fatalf("the vendor saw %v", got)
	}
}

// codex on its own login on the runner: no stand-in, no provider of ours,
// codex's own home (CODEX_HOME as the runner's), and its call goes from the
// runner's gateway to chatgpt.com with codex's own token. The streamed reply
// reaches the server's record from the runner. The relay adds nothing to a
// plan call: the turn's path there is refused.
func TestRunnerCodexOwnLogin(t *testing.T) {
	t.Parallel()
	loginFake(t)
	ns := startNoSecrets(t)
	sample, err := os.ReadFile(filepath.Join("..", "..", "adapter", "openai", "testdata", "plain_response.sse"))
	if err != nil {
		t.Fatal(err)
	}
	ns.chat.mu.Lock()
	ns.chat.stream = sample
	ns.chat.mu.Unlock()
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "")
	ownEnv(t).Setenv("ABTEST_FAKE_CODEX_BODY", `{"model":"gpt-5.5","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello"}]}]}`)
	ownEnv(t).Setenv("ABTEST_FAKE_THREAD", "fake-thread-1")
	waitFor(t, "the runner's report says codex is logged in", func() bool {
		return runnerLogin(t, ns.server, ns.tok, "far", "codex") == "yes"
	})
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "codex", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	jj := waitJob(t, ns.server, ns.tok, j.ID)
	if jj.State != queue.Finished {
		t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
	}
	if got := ns.chat.seen(); len(got) != 1 || got[0] != "/backend-api/codex/responses Bearer "+fakeSubscription {
		t.Fatalf("the vendor saw %v", got)
	}
	env := envOf(t, ns.report)
	if env["AGENTBUS_CODEX_TOKEN"] != "" || env["CODEX_HOME"] != ownEnv(t).Getenv("CODEX_HOME") || env["HOME"] != ownEnv(t).Getenv("HOME") {
		t.Fatalf("the agent's key %q, CODEX_HOME %q, HOME %q", env["AGENTBUS_CODEX_TOKEN"], env["CODEX_HOME"], env["HOME"])
	}
	var rep fakeReport
	b, _ := os.ReadFile(ns.report)
	json.Unmarshal(b, &rep)
	if a := strings.Join(rep.Args, " "); strings.Contains(a, "model_providers.") || !strings.Contains(a, `-c model_provider="openai"`) {
		t.Fatalf("an own-login turn's provider: want codex's built-in openai pinned, no provider of ours: %q", rep.Args)
	}
	waitFor(t, "the codex reply in the server's record", func() bool {
		recs, _ := ns.server.store.After(0, store.Filter{Turn: jj.Turn}, 1000)
		for _, r := range recs {
			var e event.Event
			if r.Kind == "model.responded" && json.Unmarshal(r.Data, &e) == nil {
				if e.Error != "" || e.Text != "pong" || e.Usage == nil {
					t.Fatalf("the codex reply recorded as %s", r.Data)
				}
				return true
			}
		}
		return false
	})
	// A plan call sent to the relay gets nothing: control holds no login.
	req, _ := http.NewRequest("POST", "http://"+ns.server.addr+"/relay/chatgpt/backend-api/codex/responses", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+fakeSubscription)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode/100 != 4 || len(ns.chat.seen()) != 1 {
		t.Fatalf("a plan call at the relay: %d, %v", resp.StatusCode, ns.chat.seen())
	}
}

// agy on its own Google login on the runner: agy reads its own login file in
// the runner's real home, and its Code Assist call goes from the runner's
// gateway to the vendor with that token. agy has no status command, so its
// row reads unknown, and the turn starts.
func TestRunnerAgyOwnLogin(t *testing.T) {
	t.Parallel()
	loginFake(t)
	file := filepath.Join(ownEnv(t).Getenv("HOME"), ".gemini", "antigravity-cli", "antigravity-oauth-token")
	os.MkdirAll(filepath.Dir(file), 0o700)
	if err := os.WriteFile(file, []byte(`{"token":{"access_token":"fake-agy-own-access","expiry":"2099-01-01T00:00:00Z"},"auth_method":"consumer"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	ns := startNoSecrets(t)
	ns.cc.mu.Lock()
	ns.cc.stream = []byte(`data: {"response":{"candidates":[{"content":{"role":"model","parts":[{"text":"pong"}]},"finishReason":"STOP"}],` +
		`"usageMetadata":{"promptTokenCount":3,"candidatesTokenCount":1,"totalTokenCount":4},"modelVersion":"gemini-3.8-flash","responseId":"r1"}}` + "\r\n\r\n")
	ns.cc.mu.Unlock()
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "")
	ownEnv(t).Setenv("ABTEST_FAKE_AGY_BODY", `{"model":"gemini-3.8-flash","project":"p","requestId":"q","request":{"contents":[{"role":"user","parts":[{"text":"hello"}]}]}}`)
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"conversation_id":"fake-conv-1","status":"SUCCESS","response":"pong"}`+"\n")
	waitFor(t, "the runner's report of agy", func() bool {
		return runnerLogin(t, ns.server, ns.tok, "far", "agy") == "unknown"
	})
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "agy", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	jj := waitJob(t, ns.server, ns.tok, j.ID)
	if jj.State != queue.Finished {
		t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
	}
	if got := ns.cc.seen(); len(got) != 1 || got[0] != "/v1internal:streamGenerateContent Bearer fake-agy-own-access" {
		t.Fatalf("the vendor saw %v", got)
	}
	env := envOf(t, ns.report)
	if env["HOME"] != ownEnv(t).Getenv("HOME") || !strings.HasSuffix(env["CLOUD_CODE_URL"], "/s/"+jj.Session+"/t/"+jj.Turn) {
		t.Fatalf("HOME %q, CLOUD_CODE_URL %q", env["HOME"], env["CLOUD_CODE_URL"])
	}
	if _, err := os.Stat(filepath.Join(sessionHomesIn(workOf(ns.runnerHome)), jj.Session)); !os.IsNotExist(err) {
		t.Fatalf("a home of the session's own was made: %v", err)
	}
}

// An agent on a runner asks another agent through the server's API, with
// the token the server minted; the asked turn runs, and its result comes
// back to the asking session as its next turn, all in the server's record.
func TestRunnerAgentAsksAnother(t *testing.T) {
	t.Parallel()
	loginFake(t) // before the runner's first look at who is signed in
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "")
	asked := filepath.Join(t.TempDir(), "asked")
	ownEnv(t).Setenv("ABTEST_FAKE_ASK", `{"agent":"claude","prompt":"answer me"}`)
	ownEnv(t).Setenv("ABTEST_FAKE_ASKED", asked)
	// A resume id, so the asking session can take its next turn.
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`+"\n")
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "claude", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "ask someone"})
	j = waitJob(t, ns.server, ns.tok, j.ID)
	// Set before the first check: any failure below prints every job with its
	// result, and what each fake agent wrote, its stderr included (askStep),
	// as the runner's run logs keep it.
	defer func() {
		if !t.Failed() {
			return
		}
		all, err := ns.server.queue.List(queue.DefaultTeam, queue.Filter{}, 100)
		if err != nil {
			t.Logf("the jobs could not be read: %v", err)
		}
		for _, x := range all {
			t.Logf("job %s %s %s reason %q session %s links %+v result %s", x.ID, x.Kind, x.State, x.Reason, x.Session, x.Links, x.Result)
		}
		logs, _ := filepath.Glob(filepath.Join(stateOf(ns.runnerHome), "logs", "runs", "*.log"))
		if len(logs) == 0 {
			t.Log("the runner kept no run log")
		}
		for _, p := range logs {
			b, err := os.ReadFile(p)
			t.Logf("run log %s (%v):\n%s", filepath.Base(p), err, b)
		}
	}()
	b, err := os.ReadFile(asked)
	if err != nil || !strings.HasPrefix(string(b), "202 ") {
		t.Fatalf("the ask: %v %s", err, b)
	}
	// The result comes back as the asking session's next turn.
	waitFor(t, "the result delivered to the asking session", func() bool {
		jobs, _ := ns.server.queue.List(queue.DefaultTeam, queue.Filter{Session: j.Session}, 100)
		for _, x := range jobs {
			if x.ID != j.ID && x.Links.ResultOf != nil && x.State == queue.Finished {
				return true
			}
		}
		return false
	})
	snap, err := ns.server.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Sessions) != 2 {
		t.Fatalf("the server's record holds %d sessions, want the asking one and the asked one", len(snap.Sessions))
	}
	// The asked turn says who asked it, as control's record holds it: the
	// asking job's session and turn, from the asking turn's token.
	for _, s := range snap.Sessions {
		if s.ID == j.Session {
			continue
		}
		list, err := ns.server.store.Turns(store.TurnQuery{Session: s.ID, Limit: 10})
		if err != nil || len(list.Turns) != 1 {
			t.Fatalf("the asked session's turns: %v %+v", err, list.Turns)
		}
		o := list.Turns[0].Origin
		if o == nil || o.Kind != event.OriginAsked || o.Session != j.Session || o.Turn != j.Turn {
			t.Errorf("the asked turn's origin is %+v, want asked by %s turn %s", o, j.Session, j.Turn)
		}
	}
}

// A turn that has not called its model yet is in the server's record
// already: what its start wrote is sent at once.
func TestRunnerTurnShownBeforeItsFirstCall(t *testing.T) {
	t.Parallel()
	loginFake(t) // before the runner's first look at who is signed in
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", ns.release)
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": "claude", "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	waitFor(t, "the waiting turn in the server's record", func() bool {
		jj := waitState(t, ns.server, ns.tok, j.ID)
		if jj.State == queue.Finished || jj.State == queue.Failed || jj.State == queue.Cancelled {
			t.Fatalf("the turn ended before it was seen at work: %s %s %s", jj.State, jj.Reason, jj.Result)
		}
		if len(jj.Attempts) == 0 {
			return false
		}
		list, _ := ns.server.store.Turns(store.TurnQuery{Turn: jj.Turn, Limit: 1})
		return len(list.Turns) == 1 && list.Turns[0].State == "working"
	})
	os.WriteFile(ns.release, nil, 0o600)
	waitJob(t, ns.server, ns.tok, j.ID)
}

// A runner that holds no secrets runs each session of an agent on a key in
// a home of its own: a session's next turn finds what its first left there,
// another session finds nothing of it, and the runner user's own home gets
// nothing. (A plan turn runs in the runner user's real home, where its
// tool's login is: TestRunnerCodexOwnLogin.)
func TestRunnerHomePerSession(t *testing.T) {
	t.Parallel()
	realHome := t.TempDir()
	ownEnv(t).Setenv("HOME", realHome)
	ownEnv(t).Setenv("CLAUDE_CONFIG_DIR", filepath.Join(realHome, ".claude"))
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("ABTEST_FAKE_HOME", "1")
	// A resume id, so a session can take a next turn: the runner continues
	// by the vendor's resume, which reads the transcript in the home.
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`+"\n")
	if code, out := putSecret(t, ns.server, ns.tok, "model/openrouter", nsORKey); code != http.StatusOK {
		t.Fatalf("set the key: %d %v", code, out)
	}
	code, ag := sendAPI(t, ns.server, ns.tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	turn := func(spec map[string]any) (queue.Job, fakeReport) {
		t.Helper()
		j := queueTurn(t, ns.server, ns.tok, spec)
		if jj := waitJob(t, ns.server, ns.tok, j.ID); jj.State != queue.Finished {
			t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
		}
		var rep fakeReport
		b, err := os.ReadFile(ns.report)
		if err != nil || json.Unmarshal(b, &rep) != nil {
			t.Fatalf("no report: %v", err)
		}
		return j, rep
	}
	homeOf := func(rep fakeReport) string {
		for _, kv := range rep.Env {
			if v, ok := strings.CutPrefix(kv, "HOME="); ok {
				return v
			}
		}
		return ""
	}
	first := map[string]any{"agent": ag["id"], "folder_ref": ns.ref, "machine": ns.connector}
	first["prompt"] = "first of A"
	a, repA := turn(first)
	homeA := homeOf(repA)
	if homeA != filepath.Join(sessionHomesIn(workOf(ns.runnerHome)), a.Session) || len(repA.Seen) != 0 {
		t.Fatalf("session A's home %q, seen %q", homeA, repA.Seen)
	}
	if env := envOf(t, ns.report); env["CLAUDE_CONFIG_DIR"] != filepath.Join(homeA, ".claude") {
		t.Fatalf("claude's config folder: %q", env["CLAUDE_CONFIG_DIR"])
	}
	_, repA2 := turn(map[string]any{"session": a.Session, "agent": ag["id"], "prompt": "second of A"})
	if homeOf(repA2) != homeA || strings.Join(repA2.Seen, ",") != "first of A" {
		t.Fatalf("A's next turn: home %q, seen %q", homeOf(repA2), repA2.Seen)
	}
	first["prompt"] = "first of B"
	_, repB := turn(first)
	if homeOf(repB) == homeA || len(repB.Seen) != 0 {
		t.Fatalf("session B: home %q, seen %q", homeOf(repB), repB.Seen)
	}
	// B15: the review-home step retired. A review is a normal turn with its
	// session's own home like any asked turn, so there is no review-only home
	// to assert here. The runner user's real home still holds nothing.
	if left, _ := os.ReadDir(realHome); len(left) != 0 {
		t.Fatalf("the runner user's home holds %v", left)
	}
	if code := callAPI(t, ns.server, ns.tok, "PATCH", "/api/v0/sessions/"+a.Session, map[string]any{"closed": true}, nil); code != 200 {
		t.Fatalf("archive A: %d", code)
	}
	// Close is retired (B14): archiving A removes nothing, so both homes stay.
	if _, err := os.Stat(homeA); err != nil {
		t.Fatalf("session A's home was removed by archive: %v", err)
	}
	if _, err := os.Stat(homeOf(repB)); err != nil {
		t.Fatalf("session B's home: %v", err)
	}
}
