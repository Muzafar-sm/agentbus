//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// openRouterService is runService with OpenRouter at upstream.
func openRouterService(t *testing.T, home, upstream string) *service {
	return openRouterServiceOpt(t, home, upstream, true)
}

// openRouterServiceReplay is openRouterService with own replay on.
func openRouterServiceReplay(t *testing.T, home, upstream string) *service {
	return openRouterServiceOpt(t, home, upstream, false)
}

func openRouterServiceOpt(t *testing.T, home, upstream string, noReplay bool) *service {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), openrouter: mustURL(upstream), logf: t.Logf,
		lookPath: func(string) (string, error) { return self, nil }, noReplay: noReplay,
		heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	setModelKey(t, svc, readToken(t, home), "openrouter", testORKey)
	return svc
}

// testORKey is the OpenRouter key openRouterService sets: made up.
const testORKey = "sk-or-v1-TESTkey0000111122223333"

// setModelKey sets the model key named name on control, the secret
// model/<name>, as the cockpit's secrets page does.
func setModelKey(t *testing.T, svc *service, tok, name, key string) {
	t.Helper()
	req, _ := http.NewRequest("PUT", "http://"+svc.addr+"/api/v0/secrets/model/"+name, strings.NewReader(`{"value":"`+key+`"}`))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-Match", "*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("set model/%s: %d %s", name, resp.StatusCode, b)
	}
}

func sendAPI(t *testing.T, svc *service, tok, method, path string, body any) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, "http://"+svc.addr+path, r)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// An OpenRouter agent's turn reaches OpenRouter through the gateway: the
// child is pointed at /openrouter of its base URL with a placeholder as its
// key, the call is forwarded to OpenRouter's /api/v1/messages with the key,
// the secret model/openrouter (up's relay adds it, as for a runner's), and
// neither the child nor the record holds the key.
func TestOpenRouterAgentTurnGoesThroughTheGateway(t *testing.T) {
	t.Parallel()
	const keyValue = testORKey
	var mu sync.Mutex
	var gotPath, gotAuth, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"x","content":[{"type":"text","text":"42"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	defer up.Close()
	home := t.TempDir()
	svc := openRouterService(t, home, up.URL+"/api")
	tok := readToken(t, home)

	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	id := ag["id"].(string)

	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")
	out, _ := postRunRunning(t, svc, tok, map[string]any{"agent": id, "folder": t.TempDir(), "prompt": "hi"})
	session, base := out["session"].(string), out["base_url"].(string)
	waitClosed(t, svc.store, session)

	r := readReport(t, report)
	// The non-secret OpenRouter config (gateway, model aliases, betas, empty
	// api key) is pinned in --settings so a settings.json cannot redirect it;
	// the auth token (a stand-in here) stays in env, checked below.
	se := settingsEnvOf(t, report)
	for k, want := range map[string]string{
		"ANTHROPIC_BASE_URL":                     base + "/openrouter",
		"ANTHROPIC_API_KEY":                      "",
		"ANTHROPIC_DEFAULT_SONNET_MODEL":         "deepseek/deepseek-v4.1-flash",
		"CLAUDE_CODE_SUBAGENT_MODEL":             "deepseek/deepseek-v4.1-flash",
		"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS": "1",
	} {
		if v, ok := se[k]; !ok || v != want {
			t.Errorf("child %s = %q (set %v), want %q", k, v, ok, want)
		}
	}
	// ANTHROPIC_AUTH_TOKEN is now pinned in --settings (a stand-in on this
	// relayed path); AB_TEST_OR_KEY stays in the process env. settingsEnvOf has both.
	for _, k := range []string{"ANTHROPIC_AUTH_TOKEN", "AB_TEST_OR_KEY"} {
		if !strings.HasPrefix(se[k], jobs.StandInPrefix) {
			t.Errorf("child %s is not the placeholder: %q", k, se[k])
		}
	}
	if strings.Contains(strings.Join(r.Env, "\n"), keyValue) {
		t.Error("the child's environment holds the key")
	}
	if !strings.Contains(strings.Join(r.Args, " "), "--model deepseek/deepseek-v4.1-flash -- hi") {
		t.Errorf("args %q", r.Args)
	}
	waitFor(t, "the forwarded call", func() bool { mu.Lock(); defer mu.Unlock(); return gotPath != "" })
	mu.Lock()
	if gotPath != "/api/v1/messages" || gotAuth != "Bearer "+keyValue || !strings.Contains(gotBody, `"content":"hi"`) {
		t.Errorf("OpenRouter got %s %q %s", gotPath, gotAuth, gotBody)
	}
	mu.Unlock()

	// The record: the agent and its access, never the key.
	recs, err := svc.store.After(0, store.Filter{Session: session, Only: true}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var opened map[string]any
	for _, rec := range recs {
		if strings.Contains(string(rec.Data), keyValue) {
			t.Errorf("an event holds the key: %s", rec.Data)
		}
		var e map[string]any
		json.Unmarshal(rec.Data, &e)
		if e["kind"] == "run.started" {
			opened = e
		}
	}
	if opened["agent"] != "claude" || opened["agent_id"] != id || opened["access"] != "openrouter" || opened["key_env"] != "AB_TEST_OR_KEY" {
		t.Errorf("run.started %v", opened)
	}
	var responded bool
	waitFor(t, "model.responded", func() bool {
		recs, _ := svc.store.After(0, store.Filter{Session: session, Only: true}, 1000)
		for _, rec := range recs {
			responded = responded || strings.Contains(string(rec.Data), `"model.responded"`)
		}
		return responded
	})
	svc.stop()
	logs, _ := os.ReadFile(filepath.Join(home, "logs", "service.log"))
	if strings.Contains(string(logs), keyValue) {
		t.Error("service.log holds the key")
	}
}

// An opencode agent's turn reaches OpenRouter's Chat Completions through the
// gateway: the call opencode's provider makes goes to /api/v1/chat/completions
// with the key, the secret model/openrouter, the child
// holding only the placeholder, and it is recorded by the Chat Completions
// adapter: the request, the reply, its usage and the turn's end.
func TestOpenRouterOpencodeTurnIsRecorded(t *testing.T) {
	t.Parallel()
	const keyValue = testORKey
	var mu sync.Mutex
	var gotPath, gotAuth, gotBody string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotPath, gotAuth, gotBody = r.URL.Path, r.Header.Get("Authorization"), string(b)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		for _, c := range []string{
			`{"id":"gen-1","object":"chat.completion.chunk","model":"z-ai/glm-5.3-flash","choices":[{"index":0,"delta":{"role":"assistant","content":"4"},"finish_reason":null}]}`,
			`{"id":"gen-1","object":"chat.completion.chunk","model":"z-ai/glm-5.3-flash","choices":[{"index":0,"delta":{"content":"2"},"finish_reason":"stop"}]}`,
			`{"id":"gen-1","object":"chat.completion.chunk","model":"z-ai/glm-5.3-flash","choices":[],"usage":{"prompt_tokens":12,"completion_tokens":2,"total_tokens":14,"prompt_tokens_details":{"cached_tokens":4}}}`,
		} {
			io.WriteString(w, "data: "+c+"\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer up.Close()
	home := t.TempDir()
	svc := openRouterService(t, home, up.URL+"/api")
	tok := readToken(t, home)

	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode",
		"access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_OPENCODE_BODY", `{"model":"z-ai/glm-5.3-flash","messages":[{"role":"system","content":"You are opencode."},`+
		`{"role":"user","content":"what is 6 times 7?"}],"tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object"}}}],`+
		`"stream":true,"stream_options":{"include_usage":true}}`)
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "what is 6 times 7?"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	session := out["session"].(string)
	waitClosed(t, svc.store, session)

	r := readReport(t, report)
	if v, _ := envValue(r.Env, "AB_TEST_OR_KEY"); !strings.HasPrefix(v, jobs.StandInPrefix) {
		t.Error("the child's key variable is not the placeholder")
	}
	if strings.Contains(strings.Join(r.Env, "\n")+strings.Join(r.Args, " "), keyValue) {
		t.Error("the child holds the key")
	}
	waitFor(t, "the forwarded call", func() bool { mu.Lock(); defer mu.Unlock(); return gotPath != "" })
	mu.Lock()
	if gotPath != "/api/v1/chat/completions" || gotAuth != "Bearer "+keyValue || !strings.Contains(gotBody, "6 times 7") {
		t.Errorf("OpenRouter got %s %q %s", gotPath, gotAuth, gotBody)
	}
	mu.Unlock()

	var responded map[string]any
	waitFor(t, "model.responded", func() bool {
		recs, _ := svc.store.After(0, store.Filter{Session: session, Only: true}, 1000)
		for _, rec := range recs {
			var e map[string]any
			json.Unmarshal(rec.Data, &e)
			if e["kind"] == "model.responded" {
				responded = e
			}
		}
		return responded != nil
	})
	recs, err := svc.store.After(0, store.Filter{Session: session, Only: true}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	for _, rec := range recs {
		if strings.Contains(string(rec.Data), keyValue) {
			t.Errorf("an event holds the key: %s", rec.Data)
		}
		var e map[string]any
		json.Unmarshal(rec.Data, &e)
		kinds[e["kind"].(string)] = true
		if e["kind"] == "model.requested" && e["vendor"] != "chatcompletions" {
			t.Errorf("model.requested by %v, want the chatcompletions adapter: %s", e["vendor"], rec.Data)
		}
	}
	if responded["vendor"] != "chatcompletions" || responded["status"] != float64(200) || responded["usage"] == nil {
		t.Errorf("model.responded %v", responded)
	}
	for _, k := range []string{"model.requested", "model.responded", "turn.completed"} {
		if !kinds[k] {
			t.Errorf("no %s recorded; kinds %v", k, kinds)
		}
	}

	// The turn's context view reports opencode's own compaction point,
	// labelled as read from its source (#21).
	code, ctx := sendAPI(t, svc, tok, "GET", "/api/v0/turns/"+out["turn"].(string)+"/context", nil)
	w, _ := ctx["window"].(map[string]any)
	if code != http.StatusOK || w["harness"] != "opencode" || w["compaction_point"] != 0.85 || w["compaction_source"] != "vendor" ||
		w["used_tokens"] != float64(12) {
		t.Errorf("context %d %v", code, ctx)
	}
}

// codex on OpenRouter gets a provider of its own through -c flags, reading
// the key from the named variable itself, and no ChatGPT base URL.
func TestOpenRouterCodexArgs(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := openRouterService(t, home, "http://127.0.0.1:1")
	tok := readToken(t, home)
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "gpt-oss", "harness": "codex",
		"access": "openrouter", "model": "openai/gpt-oss-120b", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	out, _ := postRunRunning(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
	waitClosed(t, svc.store, out["session"].(string))
	args := strings.Join(readReport(t, report).Args, " ")
	base := out["base_url"].(string)
	want := `-c model_provider=agentbus_openrouter -c model_providers.agentbus_openrouter.name="OpenRouter" ` +
		`-c model_providers.agentbus_openrouter.base_url="` + base + `/openrouter/v1" ` +
		`-c model_providers.agentbus_openrouter.env_key="AB_TEST_OR_KEY" ` +
		`-c model_providers.agentbus_openrouter.wire_api="responses" ` +
		`-c model_providers.agentbus_openrouter.supports_websockets=false exec `
	if !strings.HasPrefix(args, want) || strings.Contains(args, "openai_base_url") || !strings.Contains(args, "--model openai/gpt-oss-120b -- hi") {
		t.Errorf("args\n%s\nwant prefix\n%s", args, want)
	}
}

// An OpenRouter agent with no key set (the secret model/openrouter) is
// refused before anything is stored, saying which secret to set and where.
// A key in the variable it names, where control runs, is not read: since
// 0.7.1 the store is the one place a key comes from.
func TestOpenRouterAgentWithoutKeyRefused(t *testing.T) {
	t.Parallel()
	ownEnv(t).Setenv("AB_TEST_OR_KEY", "sk-or-v1-ENVkeyNeverRead0000111122")
	home := t.TempDir()
	svc := openRouterService(t, home, "http://127.0.0.1:1")
	tok := readToken(t, home)
	req, _ := http.NewRequest("DELETE", "http://"+svc.addr+"/api/v0/secrets/model/openrouter", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("If-Match", "*")
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("remove the key: %v %v", resp, err)
	}
	waitFirstReport(t, svc)
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	// The making of the agent and its key is in the record first.
	if _, err := jobs.RecordDue(svc.queue, svc.store, nil); err != nil {
		t.Fatal(err)
	}
	before := svc.store.Last()
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "no OpenRouter key is set on control: set it as the secret model/openrouter (PUT /api/v0/secrets/model/openrouter") {
		t.Fatalf("%d %s", code, raw)
	}
	// The session and its workspace were created before the turn (the 3-call
	// flow), and the typed folder was registered then too (folder.registered);
	// the turn job's end is recorded (turn.ended), as for every ended turn job;
	// the session's first turn gave it the agent it asked for (session.agent);
	// nothing else runs or is stored (C0). A runner's own events are left out
	// (notRunners): the runner records runner.reported on its own schedule,
	// when a probe finds a CLI changed, not on any request.
	if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
		t.Fatal(err)
	} else {
		for _, k := range notRunners(evs) {
			switch k {
			case "turn.asked", "turn.taken", "turn.ended", "workspace.created", "session.created", "folder.registered", "session.agent":
			default:
				t.Fatalf("a refused turn stored %s", k)
			}
		}
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(ownEnv(t).Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

// A new session's turn runs in its folder itself, a repo's subfolder or not a repo
// at all, as the folder is now, uncommitted edits included.
func TestNewSessionRunsInItsFolder(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q")
	os.MkdirAll(filepath.Join(repo, "sub"), 0o700)
	os.WriteFile(filepath.Join(repo, "sub", "a.txt"), []byte("v1"), 0o600)
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "one")
	os.WriteFile(filepath.Join(repo, "sub", "a.txt"), []byte("uncommitted"), 0o600)
	plain := t.TempDir()
	os.WriteFile(filepath.Join(plain, "a.txt"), []byte("uncommitted"), 0o600)
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }

	{
		home := t.TempDir()
		svc := runService(t, home, nil, 0)
		tok := readToken(t, home)
		for _, tc := range []struct{ name, folder string }{
			{"repo subfolder", filepath.Join(repo, "sub")},
			{"not a repo", plain},
		} {
			name := tc.name
			report := filepath.Join(t.TempDir(), "report")
			ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
			body := map[string]any{"agent": "claude", "folder": tc.folder, "prompt": "hi"}
			code, out, raw := postRun(t, svc, tok, body)
			if code != http.StatusAccepted {
				t.Fatalf("%s: %d %s", name, code, raw)
			}
			session := out["session"].(string)
			waitClosed(t, svc.store, session)
			r := readReport(t, report)
			if real(r.Cwd) != real(tc.folder) {
				t.Errorf("%s: ran in %s, want %s", name, r.Cwd, tc.folder)
			}
			if b, err := os.ReadFile(filepath.Join(r.Cwd, "a.txt")); err != nil || string(b) != "uncommitted" {
				t.Errorf("%s: the session does not start from the folder as it is: %q %v", name, b, err)
			}
		}
		svc.stop()
	}
	// A turn carries no isolate or sandbox: the mode is its session's workspace's,
	// so isolate on a turn is an unknown field, refused.
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	code, out, _ := postRun(t, svc, readToken(t, home), map[string]any{"session": "abc", "agent": "claude", "prompt": "hi", "isolate": true})
	if code != http.StatusBadRequest || !strings.Contains(out["error"].(string), "the body must be one JSON object with prompt") {
		t.Errorf("isolate with session: %d %v", code, out)
	}
}

// A session's turns run in its folder; archiving the session (closed:true, now
// retired to archive) removes nothing of it and hides the session from the
// default list.
func TestSessionKeptAcrossTurnsAndArchive(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "a.txt"), []byte("v1"), 0o600)
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","session_id":"sess-1"}`+"\n")
	code, j := startTurn(t, svc, tok, map[string]any{"agent": "claude", "folder": folder, "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d", code)
	}
	j = waitJob(t, svc, tok, j.ID)
	// Control knows the folder by its reference, never by a path.
	if j.State != queue.Finished || j.Workspace == nil || j.Workspace.Kind != queue.WorkspaceFolder || j.Workspace.Folder != "" {
		t.Fatalf("first job %s, workspace %+v, want the folder", j.State, j.Workspace)
	}
	// The second turn writes a file in the folder, through the fake agent.
	ownEnv(t).Setenv("ABTEST_FAKE_MARK", filepath.Join(folder, "made.txt"))
	code, next := startTurn(t, svc, tok, map[string]any{"session": j.Session, "agent": j.Spec.Harness, "prompt": "two"})
	if code != http.StatusAccepted {
		t.Fatalf("next turn: %d", code)
	}
	if next = waitJob(t, svc, tok, next.ID); next.State != queue.Finished {
		t.Fatalf("next job %s %s %s", next.State, next.Reason, next.Result)
	}
	if code := callAPI(t, svc, tok, "PATCH", "/api/v0/sessions/"+j.Session, map[string]any{"closed": true}, nil); code/100 != 2 {
		t.Fatalf("archive: %d", code)
	}
	// Close is retired (B14): closed:true archives and removes nothing.
	for _, f := range []string{"a.txt", "made.txt"} {
		if _, err := os.Stat(filepath.Join(folder, f)); err != nil {
			t.Fatalf("the folder after the archive: %v", err)
		}
	}
	// It is archived: hidden from the default list, present with archived=true.
	type sessRow struct {
		ID       string  `json:"id"`
		Archived *string `json:"archived"`
	}
	var hidden struct {
		Sessions []sessRow `json:"sessions"`
	}
	if code := callAPI(t, svc, tok, "GET", "/api/v0/sessions", nil, &hidden); code != 200 || len(hidden.Sessions) != 0 {
		t.Fatalf("default list hides the archived session: %d %+v", code, hidden.Sessions)
	}
	var shown struct {
		Sessions []sessRow `json:"sessions"`
	}
	if code := callAPI(t, svc, tok, "GET", "/api/v0/sessions?archived=true", nil, &shown); code != 200 ||
		len(shown.Sessions) != 1 || shown.Sessions[0].ID != j.Session || shown.Sessions[0].Archived == nil {
		t.Fatalf("archived=true shows the session: %d %+v", code, shown.Sessions)
	}
}

// A data folder from before new folders started blank keeps its default
// agents; the saved agents outlast a restart, and a default the person
// removed is refused.
func TestSavedAgentsKeptAndDefaultsSeeded(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	keepDefaults(t, home)
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	code, list := sendAPI(t, svc, tok, "GET", "/api/v0/agents", nil)
	ags, _ := list["agents"].([]any)
	if code != 200 || len(ags) != 3 || ags[0].(map[string]any)["id"] != "claude" || ags[1].(map[string]any)["id"] != "codex" ||
		ags[2].(map[string]any)["id"] != "agy" {
		t.Fatalf("seeded: %d %v", code, list)
	}
	code, made := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "Claude Code · haiku", "harness": "claude",
		"access": "subscription", "model": "haiku"})
	if code != 201 {
		t.Fatalf("create: %d %v", code, made)
	}
	if code, _ := sendAPI(t, svc, tok, "DELETE", "/api/v0/agents/claude", nil); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	svc.stop()

	svc = runService(t, home, nil, 0)
	_, list = sendAPI(t, svc, tok, "GET", "/api/v0/agents", nil)
	ags, _ = list["agents"].([]any)
	if len(ags) != 3 || ags[0].(map[string]any)["id"] != "codex" || ags[2].(map[string]any)["id"] != made["id"] {
		t.Fatalf("after restart: %v", list)
	}
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": made["id"], "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("turn: %d %s", code, raw)
	}
	waitClosed(t, svc.store, out["session"].(string))
	if args := strings.Join(readReport(t, report).Args, " "); !strings.Contains(args, "--model haiku -- hi") {
		t.Errorf("the agent's model is not used: %s", args)
	}
	// The default the person removed is removed: a turn naming it is
	// refused, and names no way past the saved agents.
	code, _, raw = postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusForbidden || !strings.Contains(raw, "was removed; pick another") {
		t.Fatalf("removed default: %d %s", code, raw)
	}
}

// A session in a repo's subfolder: control keeps the folder by its reference, and
// the next turn runs there too.
func TestSubfolderKeptAcrossTurns(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	repo := t.TempDir()
	gitRun(t, repo, "init", "-q")
	os.MkdirAll(filepath.Join(repo, "sub"), 0o700)
	os.WriteFile(filepath.Join(repo, "sub", "a.txt"), []byte("v1"), 0o600)
	gitRun(t, repo, "add", ".")
	gitRun(t, repo, "commit", "-q", "-m", "one")
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }

	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	// A resume id, so the session's next turn can continue (replay is off).
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","session_id":"sess-1"}`+"\n")
	code, j := startTurn(t, svc, tok, map[string]any{"agent": "claude", "folder": filepath.Join(repo, "sub"), "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("start: %d", code)
	}
	j = waitJob(t, svc, tok, j.ID)
	want := filepath.Join(repo, "sub")
	if j.State != queue.Finished || j.Workspace == nil || j.Workspace.Folder != "" {
		t.Fatalf("first job %s, workspace %+v, want no path", j.State, j.Workspace)
	}
	// The queue keeps the folder by its reference; the record has the
	// reference too.
	if j.Spec.Folder != "" || j.Spec.FolderRef != folders.Ref(filepath.Join(repo, "sub")) || j.Spec.Machine == "" {
		t.Fatalf("first job spec %+v", j.Spec)
	}
	if c, err := svc.store.Continuation(j.Session); err != nil || c.FolderRef != j.Spec.FolderRef {
		t.Fatalf("the record's folder_ref %q, want %q (%v)", c.FolderRef, j.Spec.FolderRef, err)
	}
	os.Remove(report)
	code, next := startTurn(t, svc, tok, map[string]any{"session": j.Session, "agent": j.Spec.Harness, "prompt": "two"})
	if code != http.StatusAccepted {
		t.Fatalf("next turn: %d", code)
	}
	if next = waitJob(t, svc, tok, next.ID); next.State != queue.Finished {
		t.Fatalf("next job %s %s %s", next.State, next.Reason, next.Result)
	}
	if r := readReport(t, report); real(r.Cwd) != real(want) {
		t.Fatalf("next turn ran in %s, want %s", r.Cwd, want)
	}
}

// A retry with the same idempotency key gets the first job even after the
// saved agent was edited: the request is what was asked, not what the agent
// says now.
func TestRetryAfterAgentEditGetsTheSameTurn(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "fast", "harness": "claude",
		"access": "subscription", "model": "haiku"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	id := ag["id"].(string)
	// One session; the turn (with its idempotency key) is retried against it, so
	// a retry resolves to the same turn.
	sess := newWorkspaceSession(t, svc, tok, t.TempDir())
	body := map[string]any{"session": sess, "agent": id, "prompt": "hi", "idempotency_key": "k-1"}
	code, first, raw := postRun(t, svc, tok, body)
	if code != http.StatusAccepted {
		t.Fatalf("first: %d %s", code, raw)
	}
	waitClosed(t, svc.store, first["session"].(string))
	if code, _ := sendAPI(t, svc, tok, "PUT", "/api/v0/agents/"+id, map[string]any{"name": "fast", "harness": "claude",
		"access": "subscription", "model": "sonnet"}); code != 200 {
		t.Fatalf("edit: %d", code)
	}
	code, again, raw := postRun(t, svc, tok, body)
	if code != http.StatusAccepted || again["existing"] != true || again["turn"] != first["turn"] {
		t.Fatalf("retry: %d %s, want the first turn %v", code, raw, first["turn"])
	}
	// And after the agent is removed: the retry still gets the first turn;
	// a new key is refused.
	if code, _ := sendAPI(t, svc, tok, "DELETE", "/api/v0/agents/"+id, nil); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	code, again, raw = postRun(t, svc, tok, body)
	if code != http.StatusAccepted || again["existing"] != true || again["turn"] != first["turn"] {
		t.Fatalf("retry after remove: %d %s", code, raw)
	}
	body["idempotency_key"] = "k-3"
	if code, _, raw := postRun(t, svc, tok, body); code != http.StatusForbidden {
		t.Fatalf("new key, removed agent: %d %s", code, raw)
	}
}

// B15: TestReviewBySavedAgent retired. A reviewer is resolved exactly as any
// turn's agent (a review is ask_agent with a review prompt), covered by the
// turn-creation and agent-resolution tests.
