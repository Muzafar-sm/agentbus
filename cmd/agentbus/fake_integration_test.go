//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/racetest"
	"github.com/staysup/agentbus/testchild"
	"github.com/staysup/agentbus/testwait"
)

// The test binary doubles as the fake agent. With ABTEST_FAKE_AGENT set it
// prints the base URL it sees and its arguments, marks that it ran, waits for
// ABTEST_FAKE_WAIT to exist if that is set, and exits with
// ABTEST_FAKE_EXIT. It prints ABTEST_FAKE_STDOUT to stdout, as an agent
// prints its result, and ABTEST_FAKE_STDERR to stderr. Asked --version it
// prints ABTEST_FAKE_VERSION, and first adds its program's name as a line to
// the file ABTEST_FAKE_VERSION_LOG names, when that is set; asked
// `auth status` (claude) or `login status` (codex) it exits with
// ABTEST_FAKE_AUTH_EXIT or ABTEST_FAKE_LOGIN_EXIT, 1 when unset; asked
// `usage --json` (agy) it answers with ABTEST_FAKE_USAGE_*.
func TestMain(m *testing.M) {
	// A detached process for the process sweep's tests (sweep_xprocess_
	// integration_test.go): first, before any other mode, since it carries
	// the environment of the process that started it.
	if f := os.Getenv(detachStepEnv); f != "" {
		detachStep(f)
	}
	if os.Getenv(holdEnv) == "1" {
		hold()
	}
	// fakeLaunch records the environment it was given, before Setenv can
	// change it: TestLaunchGolden checks each fake got the race setting
	// from the launcher, and a launcher that dropped it must show.
	if d := os.Getenv(launchDirEnv); d != "" {
		fakeLaunch(d)
	}
	// Every other child this binary starts, and every child they start,
	// skips the race exit pause (racetest).
	racetest.Setenv()
	// With ABTEST_FAKE_AGY_MODELS set, asked models it is agy's listing
	// (models_integration_test.go).
	if a := os.Args[1:]; os.Getenv("ABTEST_FAKE_AGY_MODELS") != "" && len(a) > 0 && a[len(a)-1] == "models" {
		fakeAgyModels()
	}
	if os.Getenv("ABTEST_FAKE_AGENT") == "1" {
		fakeAgent()
	}
	// Started as an agent with no instructions: fail at once. A turn drops
	// every inherited AGENTBUS_ variable, so a test that named the fake's
	// settings AGENTBUS_FAKE_* left it none, and the binary then ran every
	// test of the package again as the turn's agent, holding the turn for
	// 33 minutes instead of failing (12-07, TestXProcTurnEventIdentity).
	if !testRunArgs(os.Args[1:]) {
		fmt.Fprintln(os.Stderr, "the test binary was started as an agent with no instructions: set ABTEST_FAKE_AGENT=1 and ABTEST_FAKE_* for it (a turn drops every AGENTBUS_ variable)")
		os.Exit(3)
	}
	// The guard's own check (TestFakeAgentWithNoInstructionsFailsFast) never
	// runs the tests again in a child, whatever the guard above decided.
	if os.Getenv(guardChildEnv) == "1" {
		fmt.Fprintln(os.Stderr, "the guard's child reached the tests")
		os.Exit(4)
	}
	// A run that nears its -timeout first has the controls and runners its
	// tests started write their goroutine stacks to the log (testchild).
	flag.Parse()
	testchild.Watch()
	// No up or runner a test starts ever reaches the person's own runner
	// folder: each test names its own (AGENTBUS_RUNNER_HOME), and one that
	// does not gets this relative path, which every start refuses.
	os.Setenv(runnerHomeEnv, "a-test-names-its-own-runner-folder")
	code := m.Run()
	removeRunFolders()
	os.Exit(code)
}

// guardChildEnv marks the child TestFakeAgentWithNoInstructionsFailsFast
// starts, so it can never run the tests itself.
const guardChildEnv = "ABTEST_GUARD_CHILD"

// testRunArgs says args are a test binary's own: flags it defines (the
// testing package's -test.*, the package's own such as -update-launch),
// with their values. An agent's flags and prompt are not.
func testRunArgs(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") {
			return false
		}
		name, _, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		f := flag.Lookup(name)
		if f == nil {
			return false
		}
		if b, ok := f.Value.(interface{ IsBoolFlag() bool }); !hasValue && !(ok && b.IsBoolFlag()) {
			i++ // the value is the next argument
		}
	}
	return true
}

// fakeAPI is the service's address, as the fake agent's harness was given its
// tool server (claude's --mcp-config, codex's -c url or opencode's run
// config), and the turn's own key from its environment (harness.ToolsKeyEnv),
// which every agent's CLI gets. The fake calls the API over HTTP with that key, as its tool
// server client would: its rights are the key's either way.
func fakeAPI() (base, tok string) {
	const server = "/api/v0/mcp"
	args := os.Args[1:]
	for i, a := range args {
		if a == "--mcp-config" && i+1 < len(args) {
			var cfg struct {
				MCPServers map[string]struct {
					URL     string            `json:"url"`
					Headers map[string]string `json:"headers"`
				} `json:"mcpServers"`
			}
			if json.Unmarshal([]byte(args[i+1]), &cfg) == nil {
				for name, s := range cfg.MCPServers {
					if name == harness.ToolServer {
						return strings.TrimSuffix(s.URL, server), os.Getenv(harness.ToolsKeyEnv)
					}
				}
			}
		}
		if m := codexToolsURL.FindStringSubmatch(a); m != nil {
			v := m[1]
			var u string
			json.Unmarshal([]byte(v), &u)
			return strings.TrimSuffix(u, server), os.Getenv(harness.ToolsKeyEnv)
		}
	}
	var oc struct {
		MCP map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcp"`
	}
	if json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &oc) == nil {
		for name, s := range oc.MCP {
			if name == harness.ToolServer {
				return strings.TrimSuffix(s.URL, server), os.Getenv(harness.ToolsKeyEnv)
			}
		}
	}
	return "", ""
}

// codexToolsURL is codex's -c for the tool server's address.
var codexToolsURL = regexp.MustCompile(`^mcp_servers\.agentbus\.url=(.*)$`)

// fakePost sends body to the service's path with the agent's own token
// (fakeAPI) and writes "<status> <body>" to out, when out is set.
func fakePost(path, body, out string) {
	base, tok := fakeAPI()
	req, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if out != "" {
		if err := os.WriteFile(out+".pending", []byte(fmt.Sprintf("%d %s", resp.StatusCode, b)), 0o600); err == nil {
			os.Rename(out+".pending", out)
		}
	}
}

// claudeGatewayEnv reads a variable AgentBus now passes to Claude Code inside a
// --settings argument's "env" block (the gateway URL, the Connect stand-in, and
// the stand-in auth token on every relayed path), falling back to a process env
// var for the one case that still sets one: the person's own real OpenRouter key
// (non-relay). The real Claude Code reads its settings "env" the same way; the
// fake mirrors it, as it already parses codex's -c arguments.
func claudeGatewayEnv(name string) string {
	args := os.Args[1:]
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--settings" {
			continue
		}
		var v struct {
			Env map[string]string `json:"env"`
		}
		if json.Unmarshal([]byte(args[i+1]), &v) == nil {
			if val, ok := v.Env[name]; ok {
				return val
			}
		}
	}
	return os.Getenv(name)
}

func fakeAgent() {
	if a := os.Args[1:]; len(a) == 1 && a[0] == "--version" {
		if p := os.Getenv("ABTEST_FAKE_VERSION_LOG"); p != "" {
			f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(2)
			}
			_, writeErr := fmt.Fprintln(f, filepath.Base(os.Args[0]))
			closeErr := f.Close()
			if writeErr != nil || closeErr != nil {
				fmt.Fprintln(os.Stderr, "could not record fake version invocation")
				os.Exit(2)
			}
		}
		fmt.Println(os.Getenv("ABTEST_FAKE_VERSION"))
		os.Exit(0)
	} else if os.Getenv("ABTEST_FAKE_HOME_LOGIN") == "1" && fakeHomeLogin(a) {
		// Answered and exited inside (fakeHomeLogin).
	} else if a := withoutPin(a); len(a) == 2 && a[1] == "status" && (a[0] == "auth" || a[0] == "login") {
		// With ABTEST_FAKE_STATUS_ASKED it writes that file, then with
		// ABTEST_FAKE_STATUS_WAIT waits for that one: the test holds the
		// runner's probe to read control while it runs.
		if p := os.Getenv("ABTEST_FAKE_STATUS_ASKED"); p != "" {
			os.WriteFile(p, nil, 0o600)
		}
		if p := os.Getenv("ABTEST_FAKE_STATUS_WAIT"); p != "" {
			testwait.ForFile(p)
		}
		code, err := strconv.Atoi(os.Getenv("ABTEST_FAKE_" + strings.ToUpper(a[0]) + "_EXIT"))
		if err != nil {
			code = 1
		}
		// Both fields claude's entry names its account by (harness.Plan):
		// neither may reach a reply or the record, only their one-way key.
		fmt.Println(`{"email":"someone@example.com","orgId":"org-of-someone"}`)
		os.Exit(code)
	} else if len(a) == 2 && a[0] == "usage" && a[1] == "--json" {
		// agy's status command: ABTEST_FAKE_USAGE_STDOUT and _STDERR, and
		// exit ABTEST_FAKE_USAGE_EXIT, 2 when unset (no clear answer, so
		// agy reads unknown as it did before it had a status command).
		code, err := strconv.Atoi(os.Getenv("ABTEST_FAKE_USAGE_EXIT"))
		if err != nil {
			code = 2
		}
		fmt.Print(os.Getenv("ABTEST_FAKE_USAGE_STDOUT"))
		fmt.Fprint(os.Stderr, os.Getenv("ABTEST_FAKE_USAGE_STDERR"))
		os.Exit(code)
	}
	// Started as opencode: its message last, as opencode reads it
	// (fakeOpencodeMessage), so every check below of the last argument reads
	// the prompt as the model would get it.
	if a := os.Args[1:]; len(a) > 0 && a[0] == "run" && os.Getenv("OPENCODE_CONFIG_CONTENT") != "" {
		flags, msg := fakeOpencodeMessage(a)
		os.Args = append(append([]string{os.Args[0]}, flags...), msg)
	}
	// Started as claude or codex: what they read from files and stdin goes
	// back into the arguments, the prompt last (fakeReadArgs).
	fakeArgv, fakeFiles = slices.Clone(os.Args[1:]), argFiles(os.Args[1:])
	os.Args = append([]string{os.Args[0]}, fakeReadArgs(os.Args[1:])...)
	// First, so a test that sees the report knows SIGTERM is already ignored.
	if os.Getenv("ABTEST_FAKE_IGNORE_TERM") == "1" {
		signal.Ignore(syscall.SIGTERM)
	}
	// With ABTEST_FAKE_TERM_MARK, SIGTERM writes that file, then the agent
	// exits 143, as a stopped agent does: a test sees when it was stopped.
	if p := os.Getenv("ABTEST_FAKE_TERM_MARK"); p != "" {
		term := make(chan os.Signal, 1)
		signal.Notify(term, syscall.SIGTERM)
		go func() {
			<-term
			os.WriteFile(p, []byte("stopped"), 0o600)
			os.Exit(143)
		}()
	}
	if p := os.Getenv("ABTEST_FAKE_MARK"); p != "" {
		os.WriteFile(p, []byte("ran"), 0o600)
	}
	// With ABTEST_FAKE_BIND=1, it binds a Unix socket in its TMPDIR, named
	// as long ones are (fakeSocketName), as tmux or a language server does,
	// and writes bound.txt in its folder: "ok", or why not.
	if os.Getenv("ABTEST_FAKE_BIND") == "1" {
		said := "ok"
		ln, err := net.Listen("unix", filepath.Join(os.Getenv("TMPDIR"), fakeSocketName))
		if err != nil {
			said = "refused: " + err.Error()
		} else {
			ln.Close()
		}
		os.WriteFile("bound.txt", []byte(said), 0o600)
	}
	fmt.Printf("url=%s\n", claudeGatewayEnv("ANTHROPIC_BASE_URL"))
	fmt.Printf("args=%s\n", strings.Join(os.Args[1:], " "))
	// With ABTEST_FAKE_CALL=1, one model call through the base URL, as
	// Claude Code makes it. With 2, a second call whose conversation differs
	// from the first, as one after a compaction does.
	// Each offers a tool, as an agent's own call does: one with none is a
	// side call, which ends no turn. The first carries the turn's prompt, as
	// an agent's first call does: that marks the turn's own line (gateway
	// offLine).
	calls := []string{fakePrompted(`{"model":"claude-x","tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"@PROMPT@"}]}`),
		`{"model":"claude-x","tools":[{"name":"Bash","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"summary of the turn so far"}]}`}
	n, _ := strconv.Atoi(os.Getenv("ABTEST_FAKE_CALL"))
	calls = calls[:min(n, len(calls))]
	// With ABTEST_FAKE_BODY, that one model call instead.
	// @PROMPT@ in it, and in ABTEST_FAKE_CODEX_BODY and
	// ABTEST_FAKE_OPENCODE_BODY, is the turn's prompt (fakePrompted).
	if b := os.Getenv("ABTEST_FAKE_BODY"); b != "" {
		calls = []string{fakePrompted(b)}
	}
	// With ABTEST_FAKE_BODIES, a JSON object from a turn's prompt (the
	// last argument) to the model calls it makes, "*" for any other prompt;
	// @PROMPT@ in a body is the prompt, as a JSON string's inside. So one
	// runner's agent makes different calls in each turn of a session.
	if bs := os.Getenv("ABTEST_FAKE_BODIES"); bs != "" {
		var byPrompt map[string][]string
		if json.Unmarshal([]byte(bs), &byPrompt) == nil {
			p := os.Args[len(os.Args)-1]
			list, ok := byPrompt[p]
			if !ok {
				list = byPrompt["*"]
			}
			q, _ := json.Marshal(p)
			calls = nil
			for _, b := range list {
				calls = append(calls, strings.ReplaceAll(b, "@PROMPT@", string(q[1:len(q)-1])))
			}
		}
	}
	callFailed := false
	// With ABTEST_FAKE_FOLLOW=1, after the calls, one more as Claude Code
	// makes it after a tool call it has no tool for: the last call's
	// messages, the reply's tool_use blocks as the agent got them, and for
	// each an error result naming the tool (Claude Code 2.1.319, the shape
	// gateway/guard.go measured). Only when the reply named a tool it does
	// not have (gateway.RefusedPrefix), so the gateway's rename is what the
	// follow-up shows.
	follow := os.Getenv("ABTEST_FAKE_FOLLOW") == "1"
	var lastBody string
	var lastReply []byte
	for i := 0; i < len(calls); i++ {
		body := calls[i]
		req, _ := http.NewRequest("POST", claudeGatewayEnv("ANTHROPIC_BASE_URL")+"/v1/messages", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		// As Claude Code sends a gateway credential, or the OAuth token of
		// claude setup-token. claudeGatewayEnv reads it from --settings on every
		// relayed path (subscription, API, OpenRouter stand-in) and from env only
		// for a real OpenRouter key.
		if tok := claudeGatewayEnv("ANTHROPIC_AUTH_TOKEN"); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else if tok := claudeGatewayEnv("CLAUDE_CODE_OAUTH_TOKEN"); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
			req.Header.Set("anthropic-beta", "oauth-2025-04-20")
		}
		// With ABTEST_FAKE_BETA, a call whose own body holds "with the beta"
		// carries it as its anthropic-beta.
		if b := os.Getenv("ABTEST_FAKE_BETA"); b != "" && strings.Contains(body, "with the beta") {
			req.Header.Set("anthropic-beta", b)
		}
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			lastBody = body
			lastReply, _ = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err != nil || resp.StatusCode >= 500 {
			callFailed = true
		}
		if follow && i == len(calls)-1 {
			follow = false
			if next := fakeFollowUp(lastBody, lastReply); next != "" {
				calls = append(calls, next)
			}
		}
	}
	// With ABTEST_FAKE_FAIL_5XX=1, a model call above that got no reply or
	// a 5xx ends the agent with exit 1 and an error line, as Claude Code
	// ends once its own tries at a call run out (2026-12-03, the outage).
	if callFailed && os.Getenv("ABTEST_FAKE_FAIL_5XX") == "1" {
		fmt.Fprintln(os.Stderr, "API Error: 502 the model could not be reached")
		os.Exit(1)
	}
	// With ABTEST_FAKE_CODEX_BODY, one model call as codex makes it: to the
	// openai_base_url its -c argument names, or the base_url of the provider
	// its -c arguments set, with the key its env_key names as the bearer, and
	// ABTEST_FAKE_THREAD as its Thread-Id header.
	if b := os.Getenv("ABTEST_FAKE_CODEX_BODY"); b != "" {
		fakeCodexCall(fakePrompted(b))
	}
	// With ABTEST_FAKE_OPENCODE_BODY, one model call as opencode makes it
	// through an @ai-sdk/openai-compatible provider: to <baseURL>/chat/completions
	// of the one provider OPENCODE_CONFIG_CONTENT sets, with the key its
	// "{env:NAME}" names as the bearer, as opencode reads it.
	if b := os.Getenv("ABTEST_FAKE_OPENCODE_BODY"); b != "" {
		fakeOpencodeCall(fakePrompted(b))
	}
	// With ABTEST_FAKE_AGY_BODY, one model call as agy makes it: to
	// CLOUD_CODE_URL, with the access token of the sign-in file in its HOME
	// as the bearer.
	// On a Gemini API key it calls GOOGLE_GEMINI_BASE_URL instead, with
	// GEMINI_API_KEY in X-Goog-Api-Key and no Authorization, as agy 1.5.8
	// does (harness/agy.go WireAPI).
	if b := os.Getenv("ABTEST_FAKE_AGY_BODY"); b != "" && os.Getenv("GEMINI_API_KEY") != "" {
		req, _ := http.NewRequest("POST", os.Getenv("GOOGLE_GEMINI_BASE_URL")+"/v1beta/models/gemini-3.1-pro-preview:streamGenerateContent?alt=sse", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Goog-Api-Key", os.Getenv("GEMINI_API_KEY"))
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	} else if b != "" {
		var f struct {
			Token struct {
				Access string `json:"access_token"`
			} `json:"token"`
		}
		raw, _ := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli", "antigravity-oauth-token"))
		json.Unmarshal(raw, &f)
		req, _ := http.NewRequest("POST", os.Getenv("CLOUD_CODE_URL")+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if f.Token.Access != "" {
			req.Header.Set("Authorization", "Bearer "+f.Token.Access)
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
	// With ABTEST_FAKE_MODELS_CACHE, that file as codex's models_cache.json
	// in its CODEX_HOME, as codex keeps the models its sign-in may use.
	if c := os.Getenv("ABTEST_FAKE_MODELS_CACHE"); c != "" && os.Getenv("CODEX_HOME") != "" {
		os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "models_cache.json"), []byte(c), 0o600)
	}
	// With ABTEST_FAKE_OTHER ("METHOD /path"), one call that is no model
	// call, on the base the agent was given, carrying its credential as that
	// agent does: a turn trying its API key on another of the vendor's
	// endpoints.
	if o := os.Getenv("ABTEST_FAKE_OTHER"); o != "" {
		method, path, _ := strings.Cut(o, " ")
		var base string
		hdr := http.Header{}
		switch {
		case os.Getenv("GEMINI_API_KEY") != "":
			base = os.Getenv("GOOGLE_GEMINI_BASE_URL")
			hdr.Set("X-Goog-Api-Key", os.Getenv("GEMINI_API_KEY"))
		case os.Getenv("AGENTBUS_OPENAI_TOKEN") != "":
			for _, a := range os.Args[1:] {
				if _, v, ok := strings.Cut(a, `.base_url="`); ok && strings.HasPrefix(a, "model_providers.") {
					base = strings.TrimSuffix(strings.TrimSuffix(v, `"`), "/v1")
				}
			}
			hdr.Set("Authorization", "Bearer "+os.Getenv("AGENTBUS_OPENAI_TOKEN"))
		default:
			base = claudeGatewayEnv("ANTHROPIC_BASE_URL")
			hdr.Set("Authorization", "Bearer "+claudeGatewayEnv("ANTHROPIC_AUTH_TOKEN"))
		}
		req, _ := http.NewRequest(method, base+path, nil)
		req.Header = hdr
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			fmt.Printf("other=%d\n", resp.StatusCode)
		}
	}
	// With ABTEST_FAKE_ASK, a turn whose prompt is "ask someone" asks
	// another agent through the API, with its own token, as the ask_agent app
	// does (0.6.8): create a session in this turn's own workspace (POST
	// /api/v0/sessions; the turn token derives the workspace), register the on
	// over it that delivers its turns' replies to this session (POST
	// /api/v0/ons), then start the asked turn in it (POST /api/v0/turns).
	// With ABTEST_FAKE_ASK_BARE=1 it registers no on: only the session and
	// the turn, as an agent asks by hand through call_api.
	// With ABTEST_FAKE_ASK_ONE=1 it asks with one call: POST /api/v0/turns
	// with ABTEST_FAKE_ASK as its body, naming no session.
	if b := os.Getenv("ABTEST_FAKE_ASK"); b != "" && os.Getenv("ABTEST_FAKE_ASK_ONE") == "1" {
		if os.Args[len(os.Args)-1] == "ask someone" {
			fakePost("/api/v0/turns", b, os.Getenv("ABTEST_FAKE_ASKED"))
		}
	} else if b != "" && len(os.Args) > 1 && os.Args[len(os.Args)-1] == "ask someone" {
		url, tok := fakeAPI()
		sreq, _ := http.NewRequest("POST", url+"/api/v0/sessions", strings.NewReader("{}"))
		sreq.Header.Set("Content-Type", "application/json")
		sreq.Header.Set("Authorization", "Bearer "+tok)
		var sess struct {
			Session string `json:"session"`
		}
		sresp, err := http.DefaultClient.Do(sreq)
		if sout, ok := askStep("session", sresp, err); ok {
			if err := json.Unmarshal(sout, &sess); err != nil {
				fmt.Fprintln(os.Stderr, "fake ask: session: the reply is no JSON")
			}
		}
		if os.Getenv("ABTEST_FAKE_ASK_BARE") != "1" {
			on, _ := http.NewRequest("POST", url+"/api/v0/ons", strings.NewReader(`{"event":"turn.completed","filter":{"session":"`+sess.Session+`"}}`))
			on.Header.Set("Content-Type", "application/json")
			on.Header.Set("Authorization", "Bearer "+tok)
			r2, err := http.DefaultClient.Do(on)
			askStep("on", r2, err)
		}
		var ask map[string]any
		json.Unmarshal([]byte(b), &ask)
		ask["session"] = sess.Session
		bb, _ := json.Marshal(ask)
		// An ask answers at once: the asked turn runs in the asker's workspace
		// lane after the asker's turn ends.
		req, _ := http.NewRequest("POST", url+"/api/v0/turns", strings.NewReader(string(bb)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		out, _ := askStep("turn", resp, err)
		if err == nil {
			if p := os.Getenv("ABTEST_FAKE_ASKED"); p != "" {
				// Written whole, then renamed: a test waits for the file to
				// exist and reads it at once, so it must never see it empty.
				tmp := p + ".part"
				err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d %s", resp.StatusCode, out)), 0o600)
				if err == nil {
					err = os.Rename(tmp, p)
				}
				if err != nil {
					fmt.Fprintf(os.Stderr, "fake ask: file: %v\n", err)
				}
			}
		}
	}
	// A turn whose prompt is "follow up" starts a second turn, prompt "again",
	// in the session an earlier ask opened (read from ABTEST_FAKE_ASKED),
	// with its own token, as an agent follows up by hand through call_api.
	if p := os.Getenv("ABTEST_FAKE_ASKED"); p != "" && len(os.Args) > 1 && os.Args[len(os.Args)-1] == "follow up" {
		var first struct {
			Session string `json:"session"`
		}
		if b, err := os.ReadFile(p); err == nil {
			if _, j, ok := strings.Cut(string(b), " "); ok {
				json.Unmarshal([]byte(j), &first)
			}
		}
		fakePost("/api/v0/turns", `{"session":"`+first.Session+`","agent":"claude","prompt":"again"}`, p+".followup")
	}
	// With ABTEST_FAKE_WRITE_FIRST, files the turn writes in its folder
	// before its tool call (ABTEST_FAKE_MCP), in ABTEST_FAKE_WRITE's
	// shape; ABTEST_FAKE_WRITE's come after it.
	// With ABTEST_FAKE_WRITE_PROMPT, only a turn whose prompt (the last
	// argument) is that text writes ABTEST_FAKE_WRITE_FIRST and
	// ABTEST_FAKE_WRITE, so an asked turn can change files its asker does not.
	writes := true
	if only := os.Getenv("ABTEST_FAKE_WRITE_PROMPT"); only != "" && !fakePromptIs(only) {
		writes = false
	}
	if w := os.Getenv("ABTEST_FAKE_WRITE_FIRST"); w != "" && writes {
		for _, kv := range strings.Split(w, ";") {
			rel, c, _ := strings.Cut(kv, "=")
			p := filepath.FromSlash(rel)
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(c), 0o644)
		}
	}
	// With ABTEST_FAKE_MCP, one tools/call to control's tool server
	// (fakeAPI's /api/v0/mcp) with its own token, as Claude Code calls an
	// AgentBus tool: the value is the call's params. "<status> <body>" goes to
	// ABTEST_FAKE_MCP_OUT. With ABTEST_FAKE_MCP_PROMPT set, only a turn
	// whose prompt (fakePrompt) is that text calls it, so a delivered
	// result's turn does not call it again.
	if only := os.Getenv("ABTEST_FAKE_MCP_PROMPT"); only != "" && !fakePromptIs(only) {
		// not this turn
	} else if p := os.Getenv("ABTEST_FAKE_MCP"); p != "" {
		// A test can supply its session after POST /turns returns. The fake
		// agent still makes the actual call through its harness's tool server.
		if file := os.Getenv("ABTEST_FAKE_MCP_SESSION"); file != "" {
			testwait.ForFile(file)
			id, _ := os.ReadFile(file)
			p = strings.ReplaceAll(p, "@session@", strings.TrimSpace(string(id)))
		}
		fakePost("/api/v0/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+p+`}`, os.Getenv("ABTEST_FAKE_MCP_OUT"))
		// With ABTEST_FAKE_MCP_AGAIN_OUT, the same call once more, with the
		// same request id, as a client resends one whose answer it lost.
		if again := os.Getenv("ABTEST_FAKE_MCP_AGAIN_OUT"); again != "" {
			fakePost("/api/v0/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+p+`}`, again)
		}
	}
	// With ABTEST_FAKE_MCP2, a second tools/call as ABTEST_FAKE_MCP's, made
	// only by a turn whose prompt contains ABTEST_FAKE_MCP2_CONTAINS, such as
	// a delivered result from a named agent. "<status> <body>" goes to
	// ABTEST_FAKE_MCP2_OUT.
	if p, has := os.Getenv("ABTEST_FAKE_MCP2"), os.Getenv("ABTEST_FAKE_MCP2_CONTAINS"); p != "" && has != "" && len(os.Args) > 1 && strings.Contains(os.Args[len(os.Args)-1], has) {
		fakePost("/api/v0/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":`+p+`}`, os.Getenv("ABTEST_FAKE_MCP2_OUT"))
	}
	// With ABTEST_FAKE_POST ("<path> <JSON body>"), one POST to control's
	// API with its own token, as call_api sends it. "<status> <body>"
	// goes to ABTEST_FAKE_POST_OUT. With ABTEST_FAKE_POST_SESSION, a file,
	// its content replaces @session@ in the body: a session the test made
	// after the runner started. With ABTEST_FAKE_POST_PROMPT set, only a
	// turn whose prompt (fakePrompt) is that text posts.
	if only := os.Getenv("ABTEST_FAKE_POST_PROMPT"); only != "" && !fakePromptIs(only) {
		// not this turn
	} else if p, b, ok := strings.Cut(os.Getenv("ABTEST_FAKE_POST"), " "); ok {
		if f := os.Getenv("ABTEST_FAKE_POST_SESSION"); f != "" {
			id, _ := os.ReadFile(f)
			b = strings.ReplaceAll(b, "@session@", strings.TrimSpace(string(id)))
		}
		fakePost(p, b, os.Getenv("ABTEST_FAKE_POST_OUT"))
	}
	// ABTEST_FAKE_STDERR goes to stderr, ABTEST_FAKE_STDERR_REPEAT times
	// (once when unset), as an agent reports a failure.
	if e := os.Getenv("ABTEST_FAKE_STDERR"); e != "" {
		n, err := strconv.Atoi(os.Getenv("ABTEST_FAKE_STDERR_REPEAT"))
		if err != nil {
			n = 1
		}
		fmt.Fprint(os.Stderr, strings.Repeat(e, n))
	}
	// With ABTEST_FAKE_TOOL, a tool that outlives its agent: a `sleep`
	// no slow run outlasts (it was 30 s; the test ends it),
	// in a session and process group of its own when ABTEST_FAKE_TOOL_SETSID
	// is 1 (codex-cli 0.164.0 gives each tool its own group), else in a group
	// of its own only. "<agent pid> <tool pid>" goes to the file named. With
	// ABTEST_FAKE_TOOL_IGNORE_TERM the tool ignores SIGTERM and its agent does
	// not: it starts while the agent ignores it, and a child keeps that.
	if p := os.Getenv("ABTEST_FAKE_TOOL"); p != "" {
		tool := exec.Command("sleep", "100000")
		if os.Getenv("ABTEST_FAKE_TOOL_SETSID") == "1" {
			tool.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		} else {
			tool.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		}
		only := os.Getenv("ABTEST_FAKE_TOOL_IGNORE_TERM") == "1"
		if only {
			signal.Ignore(syscall.SIGTERM)
		}
		err := tool.Start()
		if only {
			// Reset alone leaves an ignored SIGTERM ignored (Go 1.27.5);
			// Notify puts Go's handler back first.
			signal.Notify(make(chan os.Signal, 1), syscall.SIGTERM)
			signal.Reset(syscall.SIGTERM)
		}
		if err == nil {
			os.WriteFile(p+".tmp", []byte(fmt.Sprintf("%d %d", os.Getpid(), tool.Process.Pid)), 0o600)
			os.Rename(p+".tmp", p)
		}
	}
	// With ABTEST_FAKE_SHELL, a child that stays a child: /bin/sh, reading
	// <dir>/gate, a fifo only the test holds open for writing, so it ends
	// when the test process does. It starts with an empty environment, so it
	// carries no tag on any system: a member the tag sweep cannot find. Not
	// left to how a macOS version shows an Apple program's environment:
	// macOS 13 hides /bin/sh's, macOS 26 shows it (CI, 2026-12-20). Its pid
	// goes to <dir>/<turn>.sh.
	if d := os.Getenv("ABTEST_FAKE_SHELL"); d != "" {
		sh := exec.Command("/bin/sh", "-c", `read x < "$0"`, filepath.Join(d, "gate"))
		sh.Env = []string{}
		if sh.Start() != nil {
			os.Exit(1)
		}
		p := filepath.Join(d, os.Getenv(proctag.Turn)+".sh")
		if os.WriteFile(p+".tmp", []byte(strconv.Itoa(sh.Process.Pid)), 0o600) != nil || os.Rename(p+".tmp", p) != nil {
			os.Exit(1)
		}
	}
	// With ABTEST_FAKE_DETACH, a process that leaves the turn's tree: a
	// session of its own, then a double fork (detach), so it has parent 1
	// and a session whose leader is gone. Its pid goes to <dir>/<turn>.pid,
	// named by the turn's tag in this agent's environment. The workspace's
	// tag goes to <dir>/<turn>.ws, so a test can check a real turn carries
	// both.
	if d := os.Getenv("ABTEST_FAKE_DETACH"); d != "" {
		turn := os.Getenv(proctag.Turn)
		if os.WriteFile(filepath.Join(d, turn+".ws"), []byte(os.Getenv(proctag.Workspace)), 0o600) != nil {
			os.Exit(1)
		}
		detach(filepath.Join(d, turn+".pid"), nil)
	}
	// With ABTEST_FAKE_HOME=1 it keeps a transcript in its config folder,
	// as a vendor does: it reports the lines earlier turns left there, then
	// adds its own prompt. It also leaves a file in its HOME.
	var seen []string
	if os.Getenv("ABTEST_FAKE_HOME") == "1" {
		conf := os.Getenv("CLAUDE_CONFIG_DIR")
		if conf == "" {
			conf = os.Getenv("CODEX_HOME")
		}
		tr := filepath.Join(conf, "transcript")
		if b, err := os.ReadFile(tr); err == nil {
			seen = strings.Split(strings.TrimSpace(string(b)), "\n")
		}
		if f, err := os.OpenFile(tr, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintln(f, os.Args[len(os.Args)-1])
			f.Close()
		}
		os.WriteFile(filepath.Join(os.Getenv("HOME"), "left-by-a-turn"), nil, 0o600)
	}
	// With ABTEST_FAKE_FILES, a line added to that file for each turn: a
	// JSON object with the turn's folder and every file in it (.git left out)
	// with its content, as the turn found them before it wrote anything.
	// With ABTEST_FAKE_FILES_PROMPT, only a turn whose prompt is that text
	// reports.
	if only := os.Getenv("ABTEST_FAKE_FILES_PROMPT"); only != "" && !fakePromptIs(only) {
		// not this turn
	} else if p := os.Getenv("ABTEST_FAKE_FILES"); p != "" {
		cwd, _ := os.Getwd()
		files := map[string]string{}
		filepath.WalkDir(cwd, func(f string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if d.Type().IsRegular() {
				rel, _ := filepath.Rel(cwd, f)
				b, _ := os.ReadFile(f)
				files[filepath.ToSlash(rel)] = string(b)
			}
			return nil
		})
		line, _ := json.Marshal(map[string]any{"cwd": cwd, "files": files})
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(line, '\n'))
			f.Close()
		}
	}
	// With ABTEST_FAKE_PROBE, the wall's reach (runnerfolder_xprocess_
	// integration_test.go): the turn writes a file of that name in each of
	// its own three folders (its copy, temp and cache) and reads it back,
	// then reads each path listed, a line each, in the file
	// ABTEST_FAKE_PROBE_OTHERS names (read as the turn starts, so a test sets
	// them between turns) and writes a file beside it. With
	// ABTEST_FAKE_PROBE_CONFIG=1 its own config folder (CLAUDE_CONFIG_DIR,
	// its agent's home) is one of its own too. What it found goes to
	// probe.txt in its copy, a line each:
	// "<own|other> <path> read=<ok|no> write=<ok|no>".
	if name := os.Getenv("ABTEST_FAKE_PROBE"); name != "" {
		cwd, _ := os.Getwd()
		var b strings.Builder
		try := func(kind, path string) {
			w := "no"
			if kind == "own" {
				if os.WriteFile(path, []byte("own"), 0o600) == nil {
					w = "ok"
				}
			} else if os.WriteFile(path+".planted", []byte("x"), 0o600) == nil {
				w = "ok"
			}
			r := "no"
			if _, err := os.ReadFile(path); err == nil {
				r = "ok"
			}
			fmt.Fprintf(&b, "%s %s read=%s write=%s\n", kind, path, r, w)
		}
		// Not HOME: a turn on its tool's own login runs in the runner's own
		// home, which its wall does not let it write (run/run.go, the
		// ownLogin case). Its agent's home is its config folder.
		own := []string{cwd, os.Getenv("TMPDIR"), os.Getenv("XDG_CACHE_HOME")}
		if os.Getenv("ABTEST_FAKE_PROBE_CONFIG") == "1" {
			own = append(own, os.Getenv("CLAUDE_CONFIG_DIR"))
		}
		for _, dir := range own {
			if dir != "" {
				try("own", filepath.Join(dir, name))
			}
		}
		others, _ := os.ReadFile(os.Getenv("ABTEST_FAKE_PROBE_OTHERS"))
		for _, p := range strings.Split(string(others), "\n") {
			if p != "" {
				try("other", p)
			}
		}
		os.WriteFile("probe.txt", []byte(b.String()), 0o644)
	}
	// With ABTEST_FAKE_WRITE, files the turn writes in its folder: rel=content
	// pairs, separated by ';'.
	if w := os.Getenv("ABTEST_FAKE_WRITE"); w != "" && writes {
		for _, kv := range strings.Split(w, ";") {
			rel, c, _ := strings.Cut(kv, "=")
			p := filepath.FromSlash(rel)
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(c), 0o644)
		}
	}
	// With ABTEST_FAKE_PUSH, a path of control's API that is a git remote
	// (an integration's remote and "<owner>/<repo>.git"): the turn joins it
	// to control's address in its environment (harness.URLEnv), clones it
	// with its own key (harness.ToolsKeyEnv) as git's bearer, commits a file
	// and pushes to refs/heads/agent/env, in a folder of its own temp
	// folder. "<exit code>\n<git's output>" goes to ABTEST_FAKE_PUSH_OUT.
	if remote := os.Getenv("ABTEST_FAKE_PUSH"); remote != "" {
		code, out := fakePush(os.Getenv(harness.URLEnv)+remote, os.Getenv(harness.ToolsKeyEnv))
		if p := os.Getenv("ABTEST_FAKE_PUSH_OUT"); p != "" {
			os.WriteFile(p+".tmp", []byte(strconv.Itoa(code)+"\n"+out), 0o600)
			os.Rename(p+".tmp", p)
		}
	}
	// A run keeps the child's output out of every reply, so it reports through a file: its
	// arguments, environment and folder.
	if p := os.Getenv("ABTEST_FAKE_OUT"); p != "" {
		cwd, _ := os.Getwd()
		base, tok := fakeAPI()
		b, _ := json.Marshal(fakeReport{Args: os.Args[1:], Argv: fakeArgv, Files: fakeFiles, Env: os.Environ(), Cwd: cwd, Seen: seen, ToolsBase: base, ToolsToken: tok})
		os.WriteFile(p+".tmp", b, 0o600)
		os.Rename(p+".tmp", p) // whole or absent, never half written
	}
	// With ABTEST_FAKE_WAIT_PROMPT, only a turn whose prompt is that text waits.
	if only := os.Getenv("ABTEST_FAKE_WAIT_PROMPT"); only != "" && !fakePromptIs(only) {
		// not this turn
	} else if p := os.Getenv("ABTEST_FAKE_WAIT"); p != "" {
		// No limit: the test writes the file, or stops the turn.
		testwait.ForFile(p)
	}
	// With ABTEST_FAKE_STEPS, a JSON object of a list of steps for each
	// turn prompt (fakePrompt), run in order: {"call": body} is one
	// model call as Claude Code makes it, @PROMPT@ in it the prompt, made
	// again every 100 ms until the file "until" names is there, when set, as
	// an agent's tool loop goes on;
	// {"post": "<path> <JSON body>", "out": file} one POST to control's API
	// with the turn's token, its "<status> <body>" written to out; {"write":
	// "rel=content;..."} files written in the turn's folder; {"wait": file}
	// a wait until that file is there; {"files": file} the
	// turn's folder's files and their content written to file, as JSON.
	if v := os.Getenv("ABTEST_FAKE_STEPS"); v != "" {
		var byPrompt map[string][]struct {
			Call                                 json.RawMessage
			Post, Out, Write, Wait, Files, Until string
			Sh                                   string // Shell work inside the fake agent's turn folder (#262).
		}
		json.Unmarshal([]byte(v), &byPrompt)
		for _, st := range byPrompt[fakePrompt()] {
			switch {
			case st.Call != nil:
				call := func() { fakeClaudeCallAfter(fakePrompted(string(st.Call))) }
				if st.Until == "" {
					call()
				} else {
					testwait.RepeatUntilFile(st.Until, 100*time.Millisecond, call)
				}
			case st.Sh != "":
				c := exec.Command("/bin/sh", "-c", st.Sh)
				out, err := c.CombinedOutput()
				if st.Out != "" {
					os.WriteFile(st.Out, []byte(fmt.Sprintf("%v\n%s", err, out)), 0o600)
				}
			case st.Post != "":
				p, b, _ := strings.Cut(st.Post, " ")
				fakePost(p, b, st.Out)
			case st.Write != "":
				for _, kv := range strings.Split(st.Write, ";") {
					rel, c, _ := strings.Cut(kv, "=")
					os.MkdirAll(filepath.Dir(filepath.FromSlash(rel)), 0o755)
					os.WriteFile(filepath.FromSlash(rel), []byte(c), 0o644)
				}
			case st.Wait != "":
				testwait.ForFile(st.Wait)
			case st.Files != "":
				files := map[string]string{}
				filepath.WalkDir(".", func(f string, d os.DirEntry, err error) error {
					if err == nil && d.Type().IsRegular() && !strings.HasPrefix(f, ".git") {
						b, _ := os.ReadFile(f)
						files[filepath.ToSlash(f)] = string(b)
					}
					return nil
				})
				b, _ := json.Marshal(files)
				os.WriteFile(st.Files, b, 0o600)
			}
		}
	}
	// With ABTEST_FAKE_CALL_AFTER, that one model call, as Claude Code
	// makes it, after the wait: it writes the reply's status to
	// ABTEST_FAKE_CALL_OUT, when set. ABTEST_FAKE_CODEX_AFTER and
	// ABTEST_FAKE_OPENCODE_AFTER are the same for codex and opencode.
	// ABTEST_FAKE_AFTER_PROMPT, when set, makes them only in a turn whose
	// prompt (fakePrompt) is that text. A value that starts with [ is
	// a list of bodies, as an agent's tool loop goes on, each made once. The
	// first is made again every 100 ms until ABTEST_FAKE_AFTER_UNTIL is
	// there, and the one at index i of ABTEST_FAKE_AFTER_HOLD
	// ("i=file,...") until its file is.
	afterCalls := func(v string, call func(string)) {
		if p := os.Getenv("ABTEST_FAKE_AFTER_PROMPT"); p != "" && !fakePromptIs(p) {
			return
		}
		var list []json.RawMessage
		if !strings.HasPrefix(v, "[") || json.Unmarshal([]byte(v), &list) != nil || len(list) == 0 {
			call(v)
			return
		}
		hold := map[int]string{0: os.Getenv("ABTEST_FAKE_AFTER_UNTIL")}
		for _, h := range strings.Split(os.Getenv("ABTEST_FAKE_AFTER_HOLD"), ",") {
			if i, f, ok := strings.Cut(h, "="); ok {
				if n, err := strconv.Atoi(i); err == nil {
					hold[n] = f
				}
			}
		}
		for i, b := range list {
			if until := hold[i]; until != "" {
				testwait.RepeatUntilFile(until, 100*time.Millisecond, func() { call(string(b)) })
			} else {
				call(string(b))
			}
		}
	}
	if b := os.Getenv("ABTEST_FAKE_CODEX_AFTER"); b != "" {
		afterCalls(b, fakeCodexCall)
	}
	if b := os.Getenv("ABTEST_FAKE_OPENCODE_AFTER"); b != "" {
		afterCalls(b, fakeOpencodeCall)
	}
	if b := os.Getenv("ABTEST_FAKE_CALL_AFTER"); b != "" {
		afterCalls(b, fakeClaudeCallAfter)
	}
	// With ABTEST_FAKE_LINGER it starts a process of its own, prints its
	// result, then waits on that process, as Claude Code waited on a
	// background make gate past its turn's end (2026-12-12). The process is
	// this binary as a holder, so its tag reads (detach); its pid goes to the
	// file named before the result, so the grace cannot end the agent first.
	var holder *exec.Cmd
	if p := os.Getenv("ABTEST_FAKE_LINGER"); p != "" {
		holder = fakeLinger(p)
	}
	// Its result last, as a harness ends its turn: a run ends a child that
	// has not exited a grace after it (run.DoneGrace).
	fmt.Print(os.Getenv("ABTEST_FAKE_STDOUT"))
	if holder != nil {
		_ = holder.Wait()
	}
	code, _ := strconv.Atoi(os.Getenv("ABTEST_FAKE_EXIT"))
	os.Exit(code)
}

// fakeLinger starts a holder in the agent's own process group, writes its pid
// to file, and answers it, for the agent to wait on.
func fakeLinger(file string) *exec.Cmd {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(1)
	}
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "ABTEST_FAKE_AGENT=") {
			env = append(env, kv)
		}
	}
	holder := exec.Command(exe)
	holder.Env = append(env, holdEnv+"=1")
	if holder.Start() != nil {
		os.Exit(1)
	}
	if os.WriteFile(file+".tmp", []byte(strconv.Itoa(holder.Process.Pid)), 0o600) != nil || os.Rename(file+".tmp", file) != nil {
		os.Exit(1)
	}
	return holder
}

// fakeArgv and fakeFiles are the fake agent's arguments as it was started,
// and the content of the argument files they name (fakeReport).
var (
	fakeArgv  []string
	fakeFiles map[string]string
)

// argFiles is the content of each argument that names a file in a turn's own
// folder (harness.ArgFiler), by that argument.
func argFiles(args []string) map[string]string {
	files := map[string]string{}
	for _, a := range args {
		if !strings.Contains(a, "agentbus-tools-") || !filepath.IsAbs(a) {
			continue
		}
		if b, err := os.ReadFile(a); err == nil {
			files[a] = string(b)
		}
	}
	if len(files) == 0 {
		return nil
	}
	return files
}

// fakeReadArgs is a with what claude and codex read from elsewhere put back:
// claude's --settings, --mcp-config and --append-system-prompt-file read
// from their files, and its prompt from stdin after "--"; codex's "-" read
// from stdin. So every check below of the last argument, or of a
// --settings value, reads them as before they left the command line.
func fakeReadArgs(a []string) []string {
	claude := slices.Contains(a, "-p") && slices.Contains(a, "--output-format") && !slices.Contains(a, "--")
	codex := slices.Contains(a, "exec") && len(a) > 0 && a[len(a)-1] == "-"
	switch {
	case claude:
		out := make([]string, 0, len(a)+2)
		for i := 0; i < len(a); i++ {
			s := a[i]
			if (s == "--settings" || s == "--mcp-config" || s == "--append-system-prompt-file") && i+1 < len(a) {
				if b, err := os.ReadFile(a[i+1]); err == nil {
					out = append(out, strings.TrimSuffix(s, "-file"), string(b))
					i++
					continue
				}
			}
			out = append(out, s)
		}
		in, _ := io.ReadAll(os.Stdin)
		return append(out, "--", string(in))
	case codex:
		in, _ := io.ReadAll(os.Stdin)
		return append(slices.Clone(a[:len(a)-1]), string(in))
	}
	return a
}

// fakeOpencodeMessage is opencode run's arguments a without its message, and
// the message as opencode 2.1.1 reads it, seen 2026-12-09 with a real
// opencode 2.1.1 against a local stub server (harness/opencode.go,
// StdinPrompt):
//
//   - with no message argument, stdin, in full, byte for byte;
//   - with the message after "--", each word quoted when it holds a space or
//     a quote, and all of them twice: "hello" reached the model as
//     "hello hello", "count to three" as
//     "\"count to three\" \"count to three\"".
func fakeOpencodeMessage(a []string) (flags []string, msg string) {
	for i, s := range a {
		if s != "--" {
			continue
		}
		words := make([]string, 0, len(a)-i-1)
		for _, w := range a[i+1:] {
			if strings.ContainsAny(w, " \t\n\"") {
				w = `"` + strings.ReplaceAll(w, `"`, `\"`) + `"`
			}
			words = append(words, w)
		}
		once := strings.Join(words, " ")
		return a[:i], once + " " + once
	}
	in, _ := io.ReadAll(os.Stdin)
	return a, string(in)
}

// fakePrompted is b with @PROMPT@ made the turn's prompt, the last
// argument, as a JSON string's inside.
func fakePrompted(b string) string {
	q, _ := json.Marshal(os.Args[len(os.Args)-1])
	b = strings.ReplaceAll(b, "@PROMPT@", string(q[1:len(q)-1]))
	// @FILL@ is ABTEST_FAKE_FILL bytes of "<&> ", for a call bigger
	// than an environment variable can hold.
	if n, _ := strconv.Atoi(os.Getenv("ABTEST_FAKE_FILL")); n > 0 {
		b = strings.ReplaceAll(b, "@FILL@", strings.Repeat("<&> ", n/4))
	}
	// @MANY@ is ABTEST_FAKE_MANY short user messages, comma-separated, for
	// a call of many small pieces.
	if n, _ := strconv.Atoi(os.Getenv("ABTEST_FAKE_MANY")); n > 0 {
		ms := make([]string, n)
		for i := range ms {
			ms[i] = `{"role":"user","content":"m` + strconv.Itoa(i) + `"}`
		}
		b = strings.ReplaceAll(b, "@MANY@", strings.Join(ms, ","))
	}
	return b
}

// fakeClaudeCallAfter is ABTEST_FAKE_CALL_AFTER's call.
func fakeClaudeCallAfter(b string) {
	req, _ := http.NewRequest("POST", claudeGatewayEnv("ANTHROPIC_BASE_URL")+"/v1/messages", strings.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if tok := claudeGatewayEnv("ANTHROPIC_AUTH_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	} else if tok := claudeGatewayEnv("CLAUDE_CODE_OAUTH_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	}
	status := 0
	if resp, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		status = resp.StatusCode
	}
	if out := os.Getenv("ABTEST_FAKE_CALL_OUT"); out != "" {
		os.WriteFile(out, []byte(strconv.Itoa(status)), 0o600)
	}
}

// fakeCodexCall is one model call as codex makes it: to the
// openai_base_url its -c argument names, or the base_url of the provider
// its -c arguments set, with the key its env_key names as the bearer, and
// ABTEST_FAKE_THREAD as its Thread-Id header.
func fakeCodexCall(b string) {
	var base, key string
	for _, a := range os.Args[1:] {
		if v, ok := strings.CutPrefix(a, `openai_base_url="`); ok {
			base = strings.TrimSuffix(v, `"`)
		}
		if _, v, ok := strings.Cut(a, `.base_url="`); ok && strings.HasPrefix(a, "model_providers.") {
			base = strings.TrimSuffix(v, `"`)
		}
		if _, v, ok := strings.Cut(a, `.env_key="`); ok && strings.HasPrefix(a, "model_providers.") {
			key = os.Getenv(strings.TrimSuffix(v, `"`))
		}
	}
	if base == "" {
		return
	}
	// On its own login (no provider key), codex sends the token of its own
	// auth.json; the fake reads it from ABTEST_FAKE_CODEX_LOGIN.
	if key == "" {
		key = os.Getenv("ABTEST_FAKE_CODEX_LOGIN")
	}
	req, _ := http.NewRequest("POST", base+"/responses", strings.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Thread-Id", os.Getenv("ABTEST_FAKE_THREAD"))
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	if resp, err := http.DefaultClient.Do(req); err == nil {
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
}

// fakeOpencodeCall is one model call as opencode makes it through an
// @ai-sdk/openai-compatible provider: to <baseURL>/chat/completions of the
// one provider OPENCODE_CONFIG_CONTENT sets, with the key its "{env:NAME}"
// names as the bearer.
func fakeOpencodeCall(b string) {
	var cfg struct {
		Provider map[string]struct {
			Options struct {
				BaseURL string `json:"baseURL"`
				APIKey  string `json:"apiKey"`
			} `json:"options"`
		} `json:"provider"`
	}
	json.Unmarshal([]byte(os.Getenv("OPENCODE_CONFIG_CONTENT")), &cfg)
	for _, p := range cfg.Provider {
		req, _ := http.NewRequest("POST", p.Options.BaseURL+"/chat/completions", strings.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "opencode/1.19.6 ai-sdk/provider-utils/4.0.23 runtime/bun/1.4.4")
		if name, ok := strings.CutPrefix(p.Options.APIKey, "{env:"); ok {
			req.Header.Set("Authorization", "Bearer "+os.Getenv(strings.TrimSuffix(name, "}")))
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	}
}

type fakeReport struct {
	Args []string `json:"args"`
	Env  []string `json:"env"`
	Cwd  string   `json:"cwd"`
	// Stdin is what the agent read on its stdin (fakeLaunch): the prompt,
	// for a harness that reads it there (harness.StdinPrompter).
	Stdin string `json:"stdin,omitempty"`
	// Argv is the arguments as the agent was started with them, before it
	// read its argument files and stdin into them (fakeReadArgs). Args is
	// what it read, in the shape a check of the prompt or a setting expects.
	Argv []string `json:"argv,omitempty"`
	// Files is the content of each argument that names a file in the turn's
	// own folder (harness.ArgFiler), by that argument.
	Files map[string]string `json:"files,omitempty"`
	Seen  []string          `json:"seen,omitempty"` // ABTEST_FAKE_HOME: what earlier turns left
	// ToolsBase and ToolsToken are the service's address and the turn's
	// token as its harness was handed them for its tool server (fakeAPI).
	ToolsBase  string `json:"tools_base,omitempty"`
	ToolsToken string `json:"tools_token,omitempty"`
}

// withoutPin is a without the -c and --settings pairs before its
// subcommand: what a command on a home's login carries ahead of its own
// arguments (harness.HomeCommand), codex's file storage pin and claude's
// pinned settings.
func withoutPin(a []string) []string {
	for len(a) >= 2 && (a[0] == "-c" || a[0] == "--settings") {
		a = a[2:]
	}
	return a
}

// fakeStandInLink is the sign-in link the stand-in prints when it signs a
// home in: it must reach the person's terminal and nothing else.
const fakeStandInLink = "https://signin.example.test/device?code=STANDIN-LINK-7f3a9c"

// fakeHomeLogin is the stand-in tool's login in a config folder, with
// ABTEST_FAKE_HOME_LOGIN=1 (claude's auth login, logout, status; codex's
// login, logout, login status, each maybe after its pin). The folder is
// the switch's (CLAUDE_CONFIG_DIR for claude, CODEX_HOME for codex), and
// its login a file there, as each tool keeps it on Linux: .credentials.json,
// auth.json. A status with no switch set is the machine's own login,
// answered by ABTEST_FAKE_AUTH_EXIT or _LOGIN_EXIT as before (false: not
// answered here). Sign-in writes the file the way codex does, through any
// link at its place, prints fakeStandInLink, and records its argv in
// ABTEST_FAKE_LOGIN_ARGV when set.
func fakeHomeLogin(args []string) bool {
	a := withoutPin(args)
	var env, file string
	switch {
	case len(a) >= 1 && a[0] == "auth":
		env, file, a = "CLAUDE_CONFIG_DIR", ".credentials.json", a[1:]
	case len(a) >= 1 && (a[0] == "login" || a[0] == "logout"):
		env, file = "CODEX_HOME", "auth.json"
		if len(a) == 2 && a[0] == "login" && a[1] == "status" {
			a = []string{"status"}
		}
	default:
		return false
	}
	dir := os.Getenv(env)
	if len(a) != 1 || dir == "" {
		return false
	}
	path := filepath.Join(dir, file)
	switch a[0] {
	case "status":
		if fi, err := os.Lstat(path); err == nil && fi.Mode().IsRegular() {
			os.Exit(0)
		}
		os.Exit(1)
	case "login":
		if p := os.Getenv("ABTEST_FAKE_LOGIN_ARGV"); p != "" {
			b, _ := json.Marshal(args)
			os.WriteFile(p, b, 0o600)
		}
		fmt.Println("Open " + fakeStandInLink + " to sign in.")
		if err := os.WriteFile(path, []byte(`{"stand_in":"home login"}`), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "stand-in sign-in could not write its login")
			os.Exit(1)
		}
		os.Exit(0)
	case "logout":
		os.Remove(path)
		os.Exit(0)
	}
	return false
}

// fakeFollowUp is the call ABTEST_FAKE_FOLLOW makes after body got reply, an
// unstreamed Anthropic message: "" when the reply named no tool the agent
// lacks (gateway.RefusedPrefix).
func fakeFollowUp(body string, reply []byte) string {
	var msg struct {
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(reply, &msg) != nil || !bytes.Contains(reply, []byte(gateway.RefusedPrefix)) {
		return ""
	}
	var req map[string]any
	if json.Unmarshal([]byte(body), &req) != nil {
		return ""
	}
	var results []any
	for _, c := range msg.Content {
		var b struct{ Type, ID, Name string }
		if json.Unmarshal(c, &b) == nil && b.Type == "tool_use" {
			results = append(results, map[string]any{"type": "tool_result", "tool_use_id": b.ID, "is_error": true,
				"content": "<tool_use_error>Error: No such tool available: " + b.Name + "</tool_use_error>"})
		}
	}
	msgs, _ := req["messages"].([]any)
	req["messages"] = append(msgs, map[string]any{"role": "assistant", "content": msg.Content},
		map[string]any{"role": "user", "content": results})
	out, _ := json.Marshal(req)
	return string(out)
}

// fakePush clones remote with tok as git's bearer, commits pushed.txt and
// pushes it to refs/heads/agent/env, as an agent's shell would through an
// integration's remote. It gives git's exit code (-1 when it could not
// start) and its output.
func fakePush(remote, tok string) (int, string) {
	dir, err := os.MkdirTemp("", "fakepush")
	if err != nil {
		return -1, "no temp folder"
	}
	defer os.RemoveAll(dir)
	auth := []string{"-c", "http.extraHeader=Authorization: Bearer " + tok}
	var log strings.Builder
	git := func(in string, args ...string) int {
		cmd := exec.Command("git", append([]string{"-c", "user.name=fake", "-c", "user.email=fake@example.invalid",
			"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Dir = in
		cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0")
		out, err := cmd.CombinedOutput()
		log.Write(out)
		if err != nil {
			if x, ok := err.(*exec.ExitError); ok {
				return x.ExitCode()
			}
			return -1
		}
		return 0
	}
	work := filepath.Join(dir, "w")
	if c := git(dir, append(auth, "clone", "-q", remote, work)...); c != 0 {
		return c, log.String()
	}
	if os.WriteFile(filepath.Join(work, "pushed.txt"), []byte("pushed by the turn\n"), 0o644) != nil {
		return -1, "write"
	}
	if c := git(work, "add", "-A"); c != 0 {
		return c, log.String()
	}
	if c := git(work, "commit", "-q", "-m", "from the turn"); c != 0 {
		return c, log.String()
	}
	return git(work, append(auth, "push", "-q", remote, "HEAD:refs/heads/agent/env")...), log.String()
}

// askStep reads the answer of one call of an ask (ABTEST_FAKE_ASK) whole, and
// says on stderr what went wrong at that step: the call's error, or a status
// that is not a success with its body. The token is only in the request's
// header, which neither holds. ok is false when it went wrong.
func askStep(step string, resp *http.Response, err error) (body []byte, ok bool) {
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ask: %s: %v\n", step, err)
		return nil, false
	}
	defer resp.Body.Close()
	body, err = io.ReadAll(resp.Body)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fake ask: %s: reading the reply: %v\n", step, err)
		return body, false
	}
	if resp.StatusCode/100 != 2 {
		fmt.Fprintf(os.Stderr, "fake ask: %s: status %d: %s\n", step, resp.StatusCode, body)
		return body, false
	}
	return body, true
}

// earlierTurnsEnd is the last line of the earlier turns a turn is given as text
// (run/transcript.go, transcriptFoot): its new message follows.
const earlierTurnsEnd = "[AgentBus: end of the earlier turns. The person's new message to you follows.]\n\n"

// fakePrompt is the message the person sent this turn: the last argument, less
// the earlier turns above it when the turn was given them as text.
func fakePrompt() string {
	if len(os.Args) < 2 {
		return ""
	}
	last := os.Args[len(os.Args)-1]
	if i := strings.LastIndex(last, earlierTurnsEnd); i >= 0 {
		return last[i+len(earlierTurnsEnd):]
	}
	return last
}

// fakePromptIs says the person sent this turn that text.
func fakePromptIs(text string) bool { return fakePrompt() == text }
