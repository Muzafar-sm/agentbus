//go:build integration

package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// ghMarked is the made-up token the fake GitHub takes, set as the secret
// integration/github. Never a real token.
const ghMarked = "ghp_FAKEedgeMARKED0123456789abcdefXYZW"

// fakeGitHub stands in for github.com: an MCP server at /mcp/ that takes
// only Authorization: Bearer <ghMarked>, and git's own smart HTTP at /git/
// (git http-backend) that takes only Basic x-access-token:<ghMarked>. It
// keeps every header value it was sent, to look for a turn's token.
type fakeGitHub struct {
	srv  *httptest.Server
	root string // GIT_PROJECT_ROOT

	mu      sync.Mutex
	silent  func(w http.ResponseWriter, r *http.Request) // answers git in the backend's place, when set
	mcp     int                                          // MCP requests
	headers []string                                     // every header value sent to it
	calls   []string                                     // tools/call names
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	t.Helper()
	backend, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Skip("no git here")
	}
	g := &fakeGitHub{root: t.TempDir()}
	git := &cgi.Handler{Path: filepath.Join(strings.TrimSpace(string(backend)), "git-http-backend"),
		Env: []string{"GIT_PROJECT_ROOT=" + g.root, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1", "HOME=" + g.root}}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+ghMarked))
	g.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		for _, vs := range r.Header {
			g.headers = append(g.headers, vs...)
		}
		g.mu.Unlock()
		switch {
		case strings.HasPrefix(r.URL.Path, "/git/"):
			if r.Header.Get("Authorization") != basic {
				w.Header().Set("WWW-Authenticate", `Basic realm="fake"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = strings.TrimPrefix(r.URL.Path, "/git")
			// net/http/cgi takes no chunked body; git http-backend does.
			r2.TransferEncoding = nil
			g.mu.Lock()
			silent := g.silent
			g.mu.Unlock()
			if silent != nil {
				silent(w, r2)
				return
			}
			git.ServeHTTP(w, r2)
		case r.URL.Path == "/mcp/":
			g.serveMCP(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func (g *fakeGitHub) serveMCP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	g.mcp++
	g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+ghMarked {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string `json:"name"`
		} `json:"params"`
	}
	b, _ := io.ReadAll(r.Body)
	_ = json.Unmarshal(b, &req)
	if req.ID == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	schema := map[string]any{"type": "object", "properties": map[string]any{"owner": map[string]any{"type": "string"}}}
	var result any
	switch req.Method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": "fake-github", "version": "1"}}
	case "tools/list":
		var tools []any
		// merge_pull_request is listed by the server, and the package does
		// not offer it.
		for _, n := range []string{"get_me", "create_pull_request", "create_branch", "push_files", "merge_pull_request"} {
			tools = append(tools, map[string]any{"name": n, "description": "Fake " + n + ".", "inputSchema": schema})
		}
		result = map[string]any{"tools": tools}
	case "tools/call":
		g.mu.Lock()
		g.calls = append(g.calls, req.Params.Name)
		g.mu.Unlock()
		// It echoes the header it got: the answer must reach no record with it.
		result = map[string]any{"content": []any{map[string]any{"type": "text",
			"text": `{"number":7,"html_url":"https://github.example/o/r/pull/7","you_sent":"` + r.Header.Get("Authorization") + `"}`}}}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}

// mcpCall is one JSON-RPC call to control's tool server with tok.
func mcpCall(t *testing.T, base, tok, method string, params any) map[string]any {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", base+"/api/v0/mcp", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var v map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return v
}

func listedTools(t *testing.T, base, tok string) []string {
	v := mcpCall(t, base, tok, "tools/list", map[string]any{})
	res, _ := v["result"].(map[string]any)
	list, _ := res["tools"].([]any)
	var out []string
	for _, x := range list {
		m, _ := x.(map[string]any)
		out = append(out, m["name"].(string))
	}
	return out
}

func callText(v map[string]any) (string, bool) {
	res, _ := v["result"].(map[string]any)
	isErr, _ := res["isError"].(bool)
	parts, _ := res["content"].([]any)
	var out []string
	for _, p := range parts {
		m, _ := p.(map[string]any)
		s, _ := m["text"].(string)
		out = append(out, s)
	}
	return strings.Join(out, "\n"), isErr
}

// edgeGit runs git in dir with a clean config, and answers its output and
// whether it worked.
func edgeGit(t *testing.T, dir string, args ...string) (string, bool) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t",
		"GIT_COMMITTER_EMAIL=t@example.com", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err == nil
}

func mustEdgeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, ok := edgeGit(t, dir, args...)
	if !ok {
		t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(out)
}

// The test of 0.7.2 item 1, across processes: control and a separate
// runner. The person saves the secret integration/github, which adds the
// github package's integration, pointed at a fake GitHub. A turn whose key narrows
// nothing lists its tools and opens a pull request: the call reaches
// the fake with the secret and without the turn's token, and the record
// holds integration.requested before integration.completed, kind tool:write,
// secret integration/github. A turn whose key forbids it does not
// list them. git's own push through the edge lands a commit with a deleted,
// a binary and an executable file (TestXProcGitOperations does the rest of
// git). With the secret removed a call
// is refused and nothing leaves. The token is in no answer, event, log or
// file of control's (but its secret file) or the runner's.
// edgeFixture is control and a separate runner process, a fake GitHub with
// the repository o/r (main with keep.txt and gone.txt), the secret
// integration/github set for the github package's integration, added before it.
type edgeFixture struct {
	x               *xproc
	gh              *fakeGitHub
	bare            string
	report, release string
	remote          string
	unlisted        []string
	fs              []xFolder
}

// registryAt is a copy of the tests' registry whose github package has the
// service at base.
func registryAt(t *testing.T, base string) string {
	t.Helper()
	return registryOf(t, "../../packages/testdata/registry", base)
}

// registryOf is registryAt for the registry in from.
func registryOf(t *testing.T, from, base string) string {
	t.Helper()
	reg := t.TempDir()
	if err := os.CopyFS(reg, os.DirFS(from)); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(reg, "integrations", "github.yaml")
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	for from, to := range map[string]string{"endpoint: https://api.githubcopilot.com/mcp/\n": base + "/mcp/", "endpoint: https://github.com\n": base + "/git"} {
		if strings.Count(text, from) != 1 {
			t.Fatalf("the github package has no %q", from)
		}
		text = strings.Replace(text, from, "endpoint: "+to+"\n", 1)
	}
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return reg
}

// certFile is a PEM file with srv's certificate.
func certFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "cert.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

// savedSecret is what the tests read of a secret's save.
type savedSecret struct {
	Integration *struct {
		Name  string `json:"name"`
		Ready bool   `json:"ready"`
		Why   string `json:"why"`
	} `json:"integration"`
}

// saveSecret sets the secret name, whatever is kept, as the person does.
func (x *xproc) saveSecret(t *testing.T, name, value string) (out savedSecret) {
	t.Helper()
	req, _ := http.NewRequest("PUT", x.base+"/api/v0/secrets/"+name, strings.NewReader(`{"value":"`+value+`"}`))
	req.Header.Set("Authorization", "Bearer "+x.tok)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("If-Match", "*")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || strings.Contains(string(b), value) || json.Unmarshal(b, &out) != nil {
		t.Fatalf("set the secret: %d %s", resp.StatusCode, strings.ReplaceAll(string(b), value, "[value]"))
	}
	return out
}

// addedEdgeFixture is an edgeFixture whose integration has no secret yet.
func addedEdgeFixture(t *testing.T, agentEnv ...string) *edgeFixture {
	t.Helper()
	return edgeFixtureVia(t, nil, nil, agentEnv...)
}

// edgeFixtureVia is addedEdgeFixture whose control has serverEnv too, and whose
// runner reaches control at the address via gives for control's own, when set.
func edgeFixtureVia(t *testing.T, serverEnv []string, via func(base string) string, agentEnv ...string) *edgeFixture {
	t.Helper()
	f := &edgeFixture{gh: newFakeGitHub(t)}
	seed := t.TempDir()
	mustEdgeGit(t, seed, "init", "-q", "-b", "main")
	os.WriteFile(filepath.Join(seed, "keep.txt"), []byte("keep\n"), 0o644)
	os.WriteFile(filepath.Join(seed, "gone.txt"), []byte("gone\n"), 0o644)
	mustEdgeGit(t, seed, "add", ".")
	mustEdgeGit(t, seed, "commit", "-q", "-m", "seed")
	f.bare = filepath.Join(f.gh.root, "o", "r.git")
	mustEdgeGit(t, f.gh.root, "clone", "-q", "--bare", seed, f.bare)
	mustEdgeGit(t, f.bare, "config", "http.receivepack", "true")

	reg := registryAt(t, f.gh.srv.URL)
	folder := t.TempDir()
	f.x = startServerEnv(t, append([]string{"AGENTBUS_TEST_PACKAGES=" + reg, "AGENTBUS_TEST_INTEGRATION_ROOTS=" + certFile(t, f.gh.srv)}, serverEnv...), "claude")
	f.report = filepath.Join(t.TempDir(), "report")
	f.release = filepath.Join(t.TempDir(), "go")
	f.x.setAgentEnv("ABTEST_FAKE_OUT="+f.report, "ABTEST_FAKE_WAIT="+f.release, "ABTEST_FAKE_STDOUT=done")
	f.x.setAgentEnv(agentEnv...)
	at := f.x.base
	if via != nil {
		at = via(at)
	}
	f.x.addRunnerVia(at, "far", folder)

	if code, raw := f.x.post("/api/v0/integrations", map[string]any{"from": map[string]any{"package": "github"}}); code != 201 {
		t.Fatalf("add the integration: %d %s", code, raw)
	}
	f.fs = f.x.folders()
	return f
}

// newEdgeFixture is addedEdgeFixture with the secret set.
func newEdgeFixture(t *testing.T, agentEnv ...string) *edgeFixture {
	t.Helper()
	f := addedEdgeFixture(t, agentEnv...)
	saved := f.x.saveSecret(t, "integration/github", ghMarked)
	if saved.Integration == nil || !saved.Integration.Ready || saved.Integration.Name != "github" {
		t.Fatalf("set the secret: %+v", saved.Integration)
	}
	code, raw := f.x.get("/api/v0/integrations/github")
	var added struct {
		Remote string `json:"remote"`
		MCP    struct {
			Tools []struct {
				Name   string         `json:"name"`
				Inputs map[string]any `json:"inputs"`
			} `json:"tools"`
		} `json:"mcp"`
	}
	if code != 200 || json.Unmarshal(raw, &added) != nil {
		t.Fatalf("read the integration: %d %s", code, raw)
	}
	f.remote = added.Remote
	for _, tool := range added.MCP.Tools {
		if tool.Inputs == nil {
			f.unlisted = append(f.unlisted, tool.Name)
		}
	}
	return f
}

// agent saves an agent of mode whose own key holds the lines spec, and answers
// its id.
func (f *edgeFixture) agent(t *testing.T, name, mode string, spec map[string]any) string {
	t.Helper()
	agentBody := map[string]any{"name": name, "mode": mode, "harness": "claude", "access": "subscription", "policy": spec}
	code, raw := f.x.post("/api/v0/agents", agentBody)
	var a struct{ ID string }
	if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
		t.Fatalf("save agent %s: %d %s", name, code, raw)
	}
	return a.ID
}

// forbids is a policy that forbids each line, an action and its object.
func forbids(lines ...[2]string) map[string]any {
	var out []any
	for _, l := range lines {
		r := map[string]any{"action": l[0]}
		if l[1] != "" {
			r["on"] = l[1]
		}
		out = append(out, r)
	}
	return map[string]any{"forbid": out}
}

// turn starts a turn in a workspace of mode and waits for its agent's
// report, which names its tools' address and token. It ends when release
// is written.
func (f *edgeFixture) turn(t *testing.T, mode string) (turnStart, fakeReport) {
	t.Helper()
	return f.turnOf(t, "claude", mode)
}

// turnOf is turn, of a saved agent.
func (f *edgeFixture) turnOf(t *testing.T, agent, mode string) (turnStart, fakeReport) {
	t.Helper()
	return f.started(t, map[string]any{"agent": agent, "folder_ref": f.fs[0].Ref, "machine": f.fs[0].Machine, "prompt": "work", "mode": mode})
}

// started starts the turn of body and waits until its agent runs.
func (f *edgeFixture) started(t *testing.T, body map[string]any) (turnStart, fakeReport) {
	t.Helper()
	os.Remove(f.report)
	os.Remove(f.release)
	code, st := f.x.startTurnX(body)
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	var rep fakeReport
	testwait.Until(t, "the agent's report", func() bool {
		b, err := os.ReadFile(f.report)
		return err == nil && json.Unmarshal(b, &rep) == nil && rep.ToolsToken != ""
	})
	return st, rep
}

// endTurn lets the fake agent end and waits for its turn to.
func (f *edgeFixture) endTurn(t *testing.T, st turnStart) {
	t.Helper()
	os.WriteFile(f.release, nil, 0o600)
	testwait.Until(t, "the turn to end", func() bool {
		_, b := f.x.get("/api/v0/turns/" + st.Turn)
		return strings.Contains(string(b), `"state":"completed"`) || strings.Contains(string(b), `"state":"failed"`)
	})
}

func hasName(list []string, n string) bool {
	for _, x := range list {
		if x == n {
			return true
		}
	}
	return false
}

// Adding and configuring are two steps, across control and a runner's turn: with
// no token set, the turn's call and its git are refused with the fixed reason and
// nothing reaches the service; once the person sets it, the same turn's call goes.
func TestXProcAnIntegrationAddedThenConfigured(t *testing.T) {
	t.Parallel()
	f := addedEdgeFixture(t)
	st, rep := f.turnOf(t, saveAgentOf(t, f.x, "Copier", "boxed"), "direct")
	call := func() (string, bool) {
		return callText(mcpCall(t, rep.ToolsBase, rep.ToolsToken, "tools/call", map[string]any{"name": "github_get_me", "arguments": map[string]any{}}))
	}
	if text, isErr := call(); !isErr || !strings.Contains(text, "it is not ready; the person can see why in AgentBus") || strings.Contains(text, "secret") {
		t.Fatalf("a call with no token: %v %s", isErr, text)
	}
	if hasName(listedTools(t, rep.ToolsBase, rep.ToolsToken), "github_get_me") {
		t.Error("a tool of an integration with no token is listed")
	}
	req, _ := http.NewRequest("GET", f.x.base+"/api/v0/integrations/github/git/o/r.git/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+rep.ToolsToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), "it is not ready") {
		t.Fatalf("git with no token: %d %s", resp.StatusCode, b)
	}
	f.gh.mu.Lock()
	if n := len(f.gh.headers); n != 0 {
		t.Errorf("with no token, the service was sent %d headers", n)
	}
	f.gh.mu.Unlock()
	if saved := f.x.saveSecret(t, "integration/github", ghMarked); saved.Integration == nil || !saved.Integration.Ready {
		t.Fatalf("set the token: %+v", saved.Integration)
	}
	if text, isErr := call(); isErr {
		t.Fatalf("a call once it is set: %s", text)
	}
	if !hasName(listedTools(t, rep.ToolsBase, rep.ToolsToken), "github_get_me") {
		t.Error("its tool is not listed once the token is set")
	}
	f.endTurn(t, st)
}

func TestXProcGitHubThroughTheEdge(t *testing.T) {
	t.Parallel()
	f := newEdgeFixture(t)
	x, gh, bare := f.x, f.gh, f.bare
	if f.remote != "/api/v0/integrations/github/git/" || len(f.unlisted) == 0 {
		t.Fatalf("the add's answer: remote %s unlisted %v", f.remote, f.unlisted)
	}
	added := struct{ Remote string }{f.remote}
	release := f.release

	copier := saveAgentOf(t, x, "Copier", "boxed")
	turn := func() (turnStart, fakeReport) { return f.turnOf(t, copier, "direct") }
	has := hasName
	st, rep := turn()
	tok := rep.ToolsToken
	listed := listedTools(t, rep.ToolsBase, tok)
	if !has(listed, "github_create_pull_request") || !has(listed, "github_get_me") || has(listed, "github_merge_pull_request") || has(listed, "github_push_files") || has(listed, "github_create_branch") || has(listed, "github_update_pull_request") {
		t.Fatalf("the allowed turn lists %v", listed)
	}
	// It opens a pull request, in any repository and between any branches:
	// that is the service's to allow.
	v := mcpCall(t, rep.ToolsBase, tok, "tools/call", map[string]any{"name": "github_create_pull_request",
		"arguments": map[string]any{"owner": "o", "repo": "other", "head": "topic", "base": "release", "title": "t"}})
	text, isErr := callText(v)
	if isErr || !strings.Contains(text, `"number":7`) || strings.Contains(text, ghMarked) {
		t.Fatalf("create_pull_request: %v %q", isErr, strings.ReplaceAll(text, ghMarked, "[marked]"))
	}
	gh.mu.Lock()
	if len(gh.calls) != 1 || gh.calls[0] != "create_pull_request" {
		t.Errorf("the fake got the calls %v", gh.calls)
	}
	for _, h := range gh.headers {
		if strings.Contains(h, tok) || strings.Contains(h, x.tok) {
			t.Errorf("the fake GitHub got a token of AgentBus in a header")
		}
	}
	gh.mu.Unlock()

	// git through the edge: clone, change, push to agent/*.
	remote := x.base + added.Remote + "o/r.git"
	auth := "http.extraHeader=Authorization: Bearer " + tok
	work := filepath.Join(t.TempDir(), "w")
	mustEdgeGit(t, filepath.Dir(work), "-c", auth, "clone", "-q", remote, work)
	os.Remove(filepath.Join(work, "gone.txt"))
	os.WriteFile(filepath.Join(work, "bin.dat"), []byte{0, 1, 2, 0xff, 0, 'x'}, 0o644)
	os.WriteFile(filepath.Join(work, "run.sh"), []byte("#!/bin/sh\necho hi\n"), 0o755)
	mustEdgeGit(t, work, "add", "-A")
	mustEdgeGit(t, work, "commit", "-q", "-m", "a whole change")
	if out, ok := edgeGit(t, work, "-c", auth, "push", remote, "HEAD:refs/heads/agent/s1"); !ok {
		t.Fatalf("push to agent/s1: %s", out)
	}
	tree := mustEdgeGit(t, bare, "ls-tree", "-r", "agent/s1")
	if strings.Contains(tree, "gone.txt") || !strings.Contains(tree, "100755 blob") || !strings.Contains(tree, "run.sh") || !strings.Contains(tree, "bin.dat") {
		t.Fatalf("agent/s1 holds:\n%s", tree)
	}
	if b := mustEdgeGit(t, bare, "cat-file", "-p", "agent/s1:bin.dat"); !strings.Contains(b, "x") {
		t.Fatalf("bin.dat: %q", b)
	}
	// The record: requested before completed, by name, kind and secret.
	var events []map[string]any
	testwait.Until(t, "the integration events in the session's record", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		var page struct {
			Events []map[string]any `json:"events"`
		}
		json.Unmarshal(b, &page)
		events = page.Events
		n := 0
		for _, e := range events {
			if e["kind"] == "integration.completed" {
				n++
			}
		}
		return n >= 6 // a pull request, a clone's 3 requests and a push's 2
	})
	var req1, done1 int = -1, -1
	for i, e := range events {
		if e["tool_name"] != "github_create_pull_request" {
			continue
		}
		switch e["kind"] {
		case "integration.requested":
			req1 = i
		case "integration.completed":
			done1 = i
			by, _ := e["by"].(map[string]any)
			if e["integration_kind"] != "tool:write" || e["secret"] != "integration/github" || e["integration"] != "github" || e["status"] != float64(200) ||
				e["repository"] != "o/other" || e["error"] != nil || by["kind"] != "agent" || by["turn"] != st.Turn {
				t.Errorf("integration.completed: %v", e)
			}
		}
	}
	if req1 < 0 || done1 < req1 {
		t.Fatalf("requested at %d, completed at %d", req1, done1)
	}
	var pushed bool
	for _, e := range events {
		by, _ := e["by"].(map[string]any)
		if e["kind"] == "integration.completed" && e["tool_name"] == "github_git_push" && e["repository"] == "o/r" && e["status"] == float64(200) &&
			e["integration_kind"] == "tool:write" && by["turn"] == st.Turn {
			sent, _ := e["integration_sent_bytes"].(float64)
			got, _ := e["integration_bytes"].(float64)
			pushed = sent > 100 && got > 0
		}
	}
	if !pushed {
		t.Error("no integration.completed holds the push: its turn, repository, status and the bytes each way")
	}

	// With the secret removed, a call is refused and nothing leaves.
	if code, raw := x.do("DELETE", "/api/v0/secrets/integration/github", nil); code != 204 {
		// x.do sends If-Match only on a PUT.
		req, _ := http.NewRequest("DELETE", x.base+"/api/v0/secrets/integration/github", nil)
		req.Header.Set("Authorization", "Bearer "+x.tok)
		req.Header.Set("If-Match", "*")
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != 204 {
			t.Fatalf("remove the secret: %d %s / %v %v", code, raw, err, resp)
		}
		resp.Body.Close()
	}
	gh.mu.Lock()
	before := gh.mcp
	gh.mu.Unlock()
	v = mcpCall(t, rep.ToolsBase, tok, "tools/call", map[string]any{"name": "github_get_me", "arguments": map[string]any{}})
	text, isErr = callText(v)
	if !isErr || !strings.Contains(text, "it is not ready; the person can see why in AgentBus") {
		t.Fatalf("with no secret: %v %s", isErr, text)
	}
	gh.mu.Lock()
	if gh.mcp != before {
		t.Errorf("with no secret, %d requests reached the fake", gh.mcp-before)
	}
	gh.mu.Unlock()
	os.WriteFile(release, nil, 0o600)
	testwait.Until(t, "the first turn to end", func() bool {
		_, b := x.get("/api/v0/turns/" + st.Turn)
		return strings.Contains(string(b), `"state":"completed"`) || strings.Contains(string(b), `"state":"failed"`)
	})

	// Set again, a turn whose agent's key may not use it lists none of its tools.
	x.saveSecret(t, "integration/github", ghMarked)
	no := f.agent(t, "Nothing there", "direct", forbids([2]string{"use", "Integration::github"}))
	st2, rep2 := f.turnOf(t, no, "direct")
	if listed := listedTools(t, rep2.ToolsBase, rep2.ToolsToken); has(listed, "github_create_pull_request") || has(listed, "github_get_me") {
		t.Fatalf("a turn whose key forbids it lists %v", listed)
	}
	f.endTurn(t, st2)
	_, b := x.get("/api/v0/sessions/" + st2.Session + "/events")
	var page struct {
		Store string `json:"store"`
	}
	json.Unmarshal(b, &page)
	all := x.streamFor("/api/v0/events?store=" + page.Store + "&after=0")

	// The sweep: the token, and its Basic form, in no answer, event, log or
	// file: control's data folder but its secrets folder, and the runner's.
	enc := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + ghMarked))
	for _, part := range []string{ghMarked, ghMarked[4:24], enc} {
		if strings.Contains(all, part) || strings.Contains(text, part) {
			t.Errorf("the record holds the token")
		}
		for _, home := range []string{x.serverHome, x.runnerHomes["far"]} {
			filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() || d.Type()&os.ModeSocket != 0 {
					return nil
				}
				if home == x.serverHome && strings.HasPrefix(path, filepath.Join(home, secretsDir)+string(filepath.Separator)) {
					return nil
				}
				if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(part)) {
					t.Errorf("%s holds the token", strings.TrimPrefix(path, home))
				}
				return nil
			})
		}
	}
	if !strings.Contains(all, "integration.added") {
		t.Error("no integration.added in the record")
	}
}

// An agent's own key decides what its turns do through an integration, in every
// mode, with the turn on a separate runner: control reads the lines, whatever the
// runner is. With the lines of the agent packages an agent reads, pushes and opens
// pull requests, as with none. One that may not write there lists the read tools
// alone, clones and does not push; one that may not use it does nothing there.
// Each refusal is one action.refused with its line, none waits for a person, and
// nothing refused reaches the service.
func TestXProcAnAgentsKeyDecidesItsIntegrations(t *testing.T) {
	t.Parallel()
	f := newEdgeFixture(t)
	const gh = "Integration::github"
	packaged := forbids([2]string{"delete"}, [2]string{"send"}, [2]string{"permissions"}, [2]string{"applyWorkspace"})
	for _, c := range []struct {
		name, mode  string
		spec        map[string]any
		read, write string // the line that refuses it; "" when it goes
	}{
		{"Packaged", "direct", packaged, "", ""},
		{"Reads there", "direct", forbids([2]string{"write", gh}), "", "forbid write on " + gh},
		{"Direct reader", "direct", forbids([2]string{"write", gh}), "", "forbid write on " + gh},
		{"Not there", "direct", forbids([2]string{"use", gh}), "forbid use on " + gh, "forbid use on " + gh},
	} {
		id := f.agent(t, c.name, c.mode, c.spec)
		key := agentKeyOf(t, f.x, id)
		st, rep := f.turnOf(t, id, c.mode)
		listed := listedTools(t, rep.ToolsBase, rep.ToolsToken)
		if hasName(listed, "github_get_me") != (c.read == "") || hasName(listed, "github_create_pull_request") != (c.write == "") || !hasName(listed, "call_api") {
			t.Errorf("%s: a turn lists %v", c.name, listed)
		}
		var want []string // the refusals it is due, each a call and its kind
		check := func(what, line, kind string, ok bool, out string, sent func() int, before int) {
			t.Helper()
			if ok != (line == "") || line != "" && (!strings.Contains(out, key+" "+line) || sent() != before) {
				t.Errorf("%s: %s: %v %s; %d reached the service", c.name, what, ok, out, sent()-before)
			}
			if line != "" {
				want = append(want, what+" "+kind+" "+key+" "+line)
			}
		}
		headers := func() int { f.gh.mu.Lock(); defer f.gh.mu.Unlock(); return len(f.gh.headers) }
		for _, call := range []struct{ tool, line, kind string }{{"github_get_me", c.read, "tool:read"}, {"github_create_pull_request", c.write, "tool:write"}} {
			before := headers()
			text, isErr := callText(mcpCall(t, rep.ToolsBase, rep.ToolsToken, "tools/call", map[string]any{"name": call.tool, "arguments": map[string]any{}}))
			check(call.tool, call.line, call.kind, !isErr, text, headers, before)
		}
		remote, auth := f.x.base+f.remote+"o/r.git", "http.extraHeader=Authorization: Bearer "+rep.ToolsToken
		work := filepath.Join(t.TempDir(), "w")
		before := headers()
		out, ok := edgeGit(t, filepath.Dir(work), "-c", auth, "clone", "-q", remote, work)
		check("github_git_read", c.read, "tool:read", ok, out, headers, before)
		if !ok {
			mustEdgeGit(t, filepath.Dir(work), "clone", "-q", f.bare, work)
		}
		mustEdgeGit(t, work, "commit", "-q", "--allow-empty", "-m", "x")
		before = headers()
		out, ok = edgeGit(t, work, "-c", auth, "push", remote, "HEAD:refs/heads/agent/"+id)
		check("github_git_push", c.write, "tool:write", ok, out, headers, before)
		f.endTurn(t, st)
		var got []string
		for _, e := range f.x.refusedOnControl() {
			if e.By != nil && e.By.Turn == st.Turn {
				got = append(got, e.ToolName+" "+e.IntegrationKind+" "+e.Rule)
			}
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s: refused in the record %q, want %q", c.name, got, want)
		}
		for _, k := range f.x.recordKinds(st.Session) {
			if k == "approval.requested" || k == "tool.refused" {
				t.Errorf("%s: the record holds %s", c.name, k)
			}
		}
	}
}

// A turn reaches control at the address its runner handed it (harness.URLEnv,
// AGENTBUS_URL), beside its key, and joins an integration's remote, a path,
// to it (his answer to review P2 8, 2026-12-21). Across processes: a Sandbox
// turn on a separate runner reads AGENTBUS_URL from its own environment,
// clones and pushes through the edge, and the push lands on agent/env at the
// fake GitHub. AGENTBUS_URL is control's address as the runner reaches it,
// never the one the runner's own environment held, and the variable reaches
// no event, no log line and no file of control's or the runner's. On main a
// turn's environment held no AGENTBUS_URL, so the push had no address.
func TestXProcTurnPushesByItsURL(t *testing.T) {
	t.Parallel()
	const remote = "/api/v0/integrations/github/git/"
	pushOut := filepath.Join(t.TempDir(), "push")
	f := newEdgeFixture(t, "ABTEST_FAKE_PUSH="+remote+"o/r.git", "ABTEST_FAKE_PUSH_OUT="+pushOut,
		"AGENTBUS_URL=http://127.0.0.1:2")
	if f.remote != remote {
		t.Fatalf("the add's remote: %q, want the path %q", f.remote, remote)
	}
	st, rep := f.turnOf(t, saveAgentOf(t, f.x, "Copier", "boxed"), "direct")
	var url string
	for _, kv := range rep.Env {
		if k, v, _ := strings.Cut(kv, "="); k == "AGENTBUS_URL" {
			url = v
		}
	}
	if url != f.x.base {
		t.Fatalf("the turn's AGENTBUS_URL is %q, want control's address %q", url, f.x.base)
	}
	b, err := os.ReadFile(pushOut)
	if err != nil {
		t.Fatal("the turn wrote no push outcome")
	}
	if code, out, _ := strings.Cut(string(b), "\n"); code != "0" {
		t.Fatalf("the turn's push: exit %s: %s", code, out)
	}
	if got := mustEdgeGit(t, f.bare, "cat-file", "-p", "agent/env:pushed.txt"); !strings.Contains(got, "pushed by the turn") {
		t.Fatalf("agent/env:pushed.txt at the fake GitHub: %q", got)
	}
	f.gh.mu.Lock()
	for _, h := range f.gh.headers {
		if strings.Contains(h, rep.ToolsToken) {
			t.Error("the fake GitHub got the turn's token")
		}
	}
	f.gh.mu.Unlock()
	f.endTurn(t, st)

	// The record, the logs and the files hold no AGENTBUS_URL: the variable
	// is the turn's environment's only.
	_, raw := f.x.get("/api/v0/sessions/" + st.Session + "/events")
	var page struct {
		Store string `json:"store"`
	}
	json.Unmarshal(raw, &page)
	all := f.x.streamFor("/api/v0/events?store=" + page.Store + "&after=0")
	if !strings.Contains(all, "github_git_push") {
		t.Fatal("the record holds no push: the sweep would read nothing")
	}
	if strings.Contains(all, "AGENTBUS_URL") {
		t.Error("the record holds AGENTBUS_URL")
	}
	if strings.Contains(f.x.logText(), "AGENTBUS_URL") {
		t.Error("a log line holds AGENTBUS_URL")
	}
	for _, home := range []string{f.x.serverHome, f.x.runnerHomes["far"]} {
		filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || d.Type()&os.ModeSocket != 0 {
				return nil
			}
			if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte("AGENTBUS_URL")) {
				t.Errorf("%s holds AGENTBUS_URL", strings.TrimPrefix(path, home))
			}
			return nil
		})
	}
}

// Turn and Workspace are no types of a line any more. A key that holds one is kept
// with a warning, control starts on it, and the line gives nothing: an allow on one
// allows nothing, and a forbid that skips one still forbids all.
func TestXProcALineOnARetiredTypeGivesNothing(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	type made struct {
		ID, Key  string
		Warnings []string
	}
	key := func(name, policy string) (k made) {
		t.Helper()
		code, raw := x.post("/api/v0/keys", map[string]any{"name": name, "policy": json.RawMessage(policy)})
		if code != 201 || json.Unmarshal(raw, &k) != nil || len(k.Warnings) == 0 {
			t.Fatalf("make %s: %d, warnings %v", name, code, k.Warnings)
		}
		return k
	}
	keys := []made{
		key("allows a turn", `{"allow":[{"action":"read","on":"Turn::t_1"},{"action":"use","on":"Workspace::ws_1"}]}`),
		key("skips a workspace", `{"forbid":[{"action":"read","except":["Workspace::ws_1","Turn::t_1"]}]}`),
	}
	check := func(when string) {
		t.Helper()
		for _, k := range keys {
			for _, path := range []string{"/api/v0/sessions", "/api/v0/turns/t_1", "/api/v0/workspaces/ws_1", "/api/v0/integrations"} {
				if code, raw := doAs(t, x, k.Key, "GET", path, nil); code == http.StatusOK {
					t.Errorf("%s: %s reads %s: %s", when, k.ID, path, raw)
				}
			}
			if code, raw := doAs(t, x, k.Key, "GET", "/api/v0/integrations", nil); code != http.StatusForbidden || !strings.Contains(string(raw), k.ID) {
				t.Errorf("%s: %s: %d %s", when, k.ID, code, raw)
			}
		}
	}
	check("made")
	x.whileStopped(func() {})
	check("after another start")
}
