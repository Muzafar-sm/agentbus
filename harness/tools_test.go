package harness

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const toolsURL = "http://127.0.0.1:8787/api/v0/mcp"

// flagValue is the value after flag in args, or "".
func flagValue(args []string, flag string) string {
	if i := slices.Index(args, flag); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// A claude turn with the tool server loads it by --mcp-config, whose header
// Claude Code fills from ToolsKeyEnv in its own environment: the key is in
// no argument. It may call the tools without asking, and has none of Claude
// Code's own agent tools.
func TestClaudeToolServer(t *testing.T) {
	a := claude{}.Args(Turn{Tools: toolsURL, Prompt: "hi"})
	var cfg struct {
		MCPServers map[string]struct {
			Type, URL string
			Headers   map[string]string
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(flagValue(a, "--mcp-config")), &cfg); err != nil {
		t.Fatalf("--mcp-config %q: %v", flagValue(a, "--mcp-config"), err)
	}
	s := cfg.MCPServers[ToolServer]
	if len(cfg.MCPServers) != 1 || s.Type != "http" || s.URL != toolsURL || s.Headers["Authorization"] != "Bearer ${"+ToolsKeyEnv+"}" {
		t.Errorf("config %+v", cfg)
	}
	// Read-only turns retired (B12): no turn gets --strict-mcp-config.
	if slices.Contains(a, "--strict-mcp-config") {
		t.Errorf("--strict-mcp-config on a turn: %q", a)
	}
	// The allow names our server: mcp__<server> is all of one server's tools.
	allowed := strings.Split(flagValue(a, "--allowedTools"), ",")
	if !slices.Contains(allowed, "mcp__"+ToolServer) {
		t.Errorf("tools allowed: %q", allowed)
	}
	// The prompt is on stdin, in no argument (StdinPrompt).
	if slices.Contains(a, "hi") || slices.Contains(a, "--") {
		t.Errorf("the prompt is on the command line: %q", a)
	}
	// Its own subagents are off too, on every turn: each name is denied once.
	denied := strings.Split(flagValue(a, "--disallowedTools"), ",")
	for _, n := range []string{"Task", "Agent", "Workflow", "ListAgents", "SendMessage"} {
		if c := strings.Count(","+strings.Join(denied, ",")+",", ","+n+","); c != 1 {
			t.Errorf("%s denied %d times: %q", n, c, denied)
		}
	}
}

// Without the tool server, nothing of it is on the command line, and Claude
// Code keeps its own agent tools. --no-chrome is there on every turn. Read-only
// turns retired (B12), so --strict-mcp-config is on no turn.
func TestClaudeNoToolServer(t *testing.T) {
	a := claude{}.Args(Turn{Prompt: "hi"})
	if !slices.Contains(a, "--no-chrome") {
		t.Errorf("no --no-chrome: %q", a)
	}
	if slices.Contains(a, "--strict-mcp-config") {
		t.Errorf("--strict-mcp-config: %q", a)
	}
	all := strings.Join(a, " ")
	// Task stays denied: its own subagents are off on every turn
	// (TestAlwaysOffEveryMode).
	for _, s := range []string{"--mcp-config", "mcp__agentbus", "ListAgents", "SendMessage"} {
		if strings.Contains(all, s) {
			t.Errorf("%s without the tool server: %q", s, a)
		}
	}
}

// A codex turn gets the tool server by -c for this run, before the prompt and
// before resume, its bearer read by codex from ToolsKeyEnv. Nothing of
// codex's shell policy is set: the person's own stands as it is.
func TestCodexToolServer(t *testing.T) {
	for _, resume := range []string{"", "r-1"} {
		a := codex{}.Args(Turn{Tools: toolsURL, ResumeID: resume, Prompt: "hi"})
		url := slices.Index(a, `mcp_servers.`+ToolServer+`.url="`+toolsURL+`"`)
		bearer := slices.Index(a, `mcp_servers.`+ToolServer+`.bearer_token_env_var="`+ToolsKeyEnv+`"`)
		if url < 1 || bearer < 1 || a[url-1] != "-c" || a[bearer-1] != "-c" {
			t.Fatalf("resume %q: %q", resume, a)
		}
		if r := slices.Index(a, "resume"); resume != "" && (r < 0 || r < bearer) {
			t.Errorf("resume %q: tool server after resume: %q", resume, a)
		}
		if strings.Contains(strings.Join(a, " "), "shell_environment_policy") {
			t.Errorf("resume %q: codex's shell policy is set: %q", resume, a)
		}
	}
	if a := (codex{}).Args(Turn{Prompt: "hi"}); strings.Contains(strings.Join(a, " "), "mcp_servers") {
		t.Errorf("tool server without Tools: %q", a)
	}
}

// An opencode turn with the tool server gets it as a remote server of the
// run's own config, whose header OpenCode fills from ToolsKeyEnv in its own
// environment ({env:NAME}). Its tools run without asking, each allowed by its
// whole name; control decides each call.
func TestOpencodeToolServer(t *testing.T) {
	turn := Turn{Tools: toolsURL, ToolNames: []string{"call_api", "ask_agent", "*", "a?b", ""}, Writes: Writes{Edit: []string{"/f"}}}
	cfg := runConfig(t, TurnEnv(opencode{}, turn, []string{opencodeConfigEnv + `={"model":"m"}`}))
	server, _ := cfg["mcp"].(map[string]any)[ToolServer].(map[string]any)
	headers, _ := server["headers"].(map[string]any)
	if server["type"] != "remote" || server["url"] != toolsURL || server["oauth"] != false ||
		headers["Authorization"] != "Bearer {env:"+ToolsKeyEnv+"}" {
		t.Errorf("server %v", server)
	}
	perm := cfg["agent"].(map[string]any)[opencodeAgent].(map[string]any)["permission"].(map[string]any)
	// The person's own rules come before these, and OpenCode takes the last
	// that matches (core/src/permission.ts): any rule here that matches a tool
	// of theirs would decide it. path.Match reads * and ? as OpenCode does for
	// names with no slash.
	for tool, want := range map[string]any{
		"agentbus_call_api": "allow", "agentbus_ask_agent": "allow",
		"agentbus_reports_read": nil, "agentbus_call_api_read": nil, "agentbus_other": nil,
		"agentbus_a1b": nil, "agentbus_": nil, "agentbus": nil, "linear_search": nil,
	} {
		var got any
		for rule, effect := range perm {
			if ok, _ := path.Match(rule, tool); ok {
				got = effect
			}
		}
		if got != want {
			t.Errorf("%s: %v, want %v; permission %v", tool, got, want, perm)
		}
	}
	cfg = runConfig(t, TurnEnv(opencode{}, Turn{Writes: turn.Writes}, []string{opencodeConfigEnv + `={"model":"m"}`}))
	if _, ok := cfg["mcp"]; ok {
		t.Errorf("a server without Tools: %v", cfg)
	}
}

// Every harness takes the tool server (0.6.12: an agent reaches AgentBus
// through tools only). claude, codex and opencode read the key from the same
// variable, ToolsKeyEnv; agy, which fills in no variable, reads it from a
// file of the turn's own folder (ToolsFiler), which its args add to its
// workspace. One rule, wired per harness.
func TestToolServerHarnesses(t *testing.T) {
	for _, name := range []string{"claude", "codex", "opencode", "agy"} {
		h, ok := Get(name)
		if !ok || !h.Info().ToolServer {
			t.Errorf("%s: takes no tool server", name)
			continue
		}
		turn := Turn{Tools: toolsURL, ToolsDir: "/turn/tools", Prompt: "hi", Writes: Writes{Edit: []string{"/f"}}}
		wired := strings.Join(append(h.Args(turn), TurnEnv(h, turn, []string{opencodeConfigEnv + `={"model":"m"}`})...), " ")
		if tf, ok := h.(ToolsFiler); ok {
			for _, b := range tf.ToolsFiles(turn, "abt_turnkey") {
				wired += " " + string(b)
			}
			if !strings.Contains(wired, "abt_turnkey") || !strings.Contains(wired, "--add-dir "+turn.ToolsDir) {
				t.Errorf("%s: its tool server file or folder is missing: %s", name, wired)
			}
		} else if !strings.Contains(wired, ToolsKeyEnv) {
			t.Errorf("%s: its tool server does not read %s: %s", name, ToolsKeyEnv, wired)
		}
		// One name on every turn (#763).
		if !regexp.MustCompile(`mcp__agentbus(,|$)|mcp_servers\.agentbus\.|"agentbus":\{`).MatchString(wired) {
			t.Errorf("%s: the tool server is not named agentbus: %s", name, wired)
		}
	}
}

// agy's tool server file names the turn's server, its address and its key,
// at the place in a workspace root agy reads (ToolsFiles); a turn with no
// tool server gets no file and no added folder.
func TestAgyToolsFiles(t *testing.T) {
	turn := Turn{Tools: toolsURL, ToolsDir: "/turn/tools", Prompt: "hi"}
	files := agy{}.ToolsFiles(turn, "abt_k")
	var cfg struct {
		MCPServers map[string]struct {
			ServerURL string            `json:"serverUrl"`
			Headers   map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if len(files) != 1 || json.Unmarshal(files[".agents/mcp_config.json"], &cfg) != nil {
		t.Fatalf("files: %q", files)
	}
	s, ok := cfg.MCPServers[ToolServer]
	if len(cfg.MCPServers) != 1 || !ok || s.ServerURL != toolsURL || s.Headers["Authorization"] != "Bearer abt_k" {
		t.Errorf("config: %+v", cfg)
	}
	if got := (agy{}).ToolsFiles(Turn{Prompt: "hi"}, "abt_k"); got != nil {
		t.Errorf("no tool server: %q", got)
	}
	if slices.Contains(agy{}.Args(Turn{Prompt: "hi", ToolsDir: "/turn/tools"}), "--add-dir") {
		t.Error("--add-dir with no tool server")
	}
}

// claude reads the person's server names from the .claude.json it reads:
// $CLAUDE_CONFIG_DIR's, else $HOME's. Names only, sorted; a missing or
// broken file names none.
func TestClaudeOwnServers(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, ".claude")
	_ = os.MkdirAll(conf, 0o700)
	_ = os.WriteFile(filepath.Join(conf, ".claude.json"), []byte(`{"numStartups":3,"mcpServers":{"posthog":{"command":"x","env":{"K":"v"}},"dune":{"type":"http","url":"http://d"}}}`), 0o600)
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"mcpServers":{"home":{"command":"y"}}}`), 0o600)
	if got := (claude{}).OwnServers([]string{"HOME=" + home, "CLAUDE_CONFIG_DIR=" + conf}, ""); !slices.Equal(got, []string{"dune", "posthog"}) {
		t.Errorf("config dir: %v", got)
	}
	if got := (claude{}).OwnServers([]string{"HOME=" + home}, ""); !slices.Equal(got, []string{"home"}) {
		t.Errorf("home: %v", got)
	}
	_ = os.WriteFile(filepath.Join(conf, ".claude.json"), []byte(`{"mcpServers":`), 0o600)
	if got := (claude{}).OwnServers([]string{"CLAUDE_CONFIG_DIR=" + conf}, ""); len(got) != 0 {
		t.Errorf("broken file: %v", got)
	}
	if got := (claude{}).OwnServers([]string{"CLAUDE_CONFIG_DIR=" + t.TempDir()}, ""); len(got) != 0 {
		t.Errorf("no file: %v", got)
	}
	if got := OwnServers(agy{}, []string{"HOME=" + home}, ""); len(got) != 0 {
		t.Errorf("agy: %v", got)
	}
}

// Every turn loads the person's own servers (no --strict-mcp-config) and may
// call each without asking, beside the tool server; a name Claude Code would
// rewrite gets no rule. Read-only turns retired (B12).
func TestClaudeOwnServersArgs(t *testing.T) {
	own := []string{"dune", "posthog", "my.server"}
	for _, tools := range []string{"", toolsURL} {
		a := claude{}.Args(Turn{Tools: tools, OwnServers: own, Prompt: "hi"})
		allowed := strings.Split(flagValue(a, "--allowedTools"), ",")
		for _, r := range []string{"mcp__dune", "mcp__posthog"} {
			if !slices.Contains(allowed, r) {
				t.Errorf("tools %q: %s not allowed: %q", tools, r, a)
			}
		}
		if strings.Contains(strings.Join(a, " "), "my.server") {
			t.Errorf("tools %q: rule for a rewritten name: %q", tools, a)
		}
		if slices.Contains(a, "--strict-mcp-config") || !slices.Contains(a, "--no-chrome") {
			t.Errorf("tools %q: %q", tools, a)
		}
	}
	// The tool server's own rule is not given twice.
	a := claude{}.Args(Turn{Tools: toolsURL, OwnServers: []string{ToolServer}, Prompt: "hi"})
	if c := strings.Count(flagValue(a, "--allowedTools"), "mcp__agentbus"); c != 1 {
		t.Errorf("mcp__agentbus %d times: %q", c, a)
	}
}

// codex reads the server names of $CODEX_HOME/config.toml, else
// $HOME/.codex/config.toml; names only, sorted.
func TestCodexOwnServers(t *testing.T) {
	home := t.TempDir()
	conf := filepath.Join(home, ".codex")
	_ = os.MkdirAll(conf, 0o700)
	_ = os.WriteFile(filepath.Join(conf, "config.toml"), []byte("model = \"x\"\n[mcp_servers.linear]\nurl = \"http://l\"\n[mcp_servers.dune]\ncommand = \"d\"\n[mcp_servers.dune.env]\nK = \"v\"\n"), 0o600)
	for _, env := range [][]string{{"CODEX_HOME=" + conf}, {"HOME=" + home}} {
		if got := (codex{}).OwnServers(env, ""); !slices.Equal(got, []string{"dune", "linear"}) {
			t.Errorf("%v: %v", env, got)
		}
	}
	if got := (codex{}).OwnServers([]string{"CODEX_HOME=" + t.TempDir()}, ""); len(got) != 0 {
		t.Errorf("no file: %v", got)
	}
}

// Read-only turns retired (B12): no codex turn turns the person's servers off;
// every turn loads them as codex does. Refuse never refuses over a server name.
func TestCodexOwnServersArgs(t *testing.T) {
	own := []string{"dune", "linear"}
	for _, resume := range []string{"", "r-1"} {
		turn := Turn{OwnServers: own, ResumeID: resume, Prompt: "hi"}
		a := codex{}.Args(turn)
		for _, n := range own {
			if slices.Contains(a, "mcp_servers."+n+".enabled=false") {
				t.Errorf("resume %q: %s turned off: %q", resume, n, a)
			}
		}
		if why := (codex{}).Refuse(turn); why != "" {
			t.Errorf("resume %q: refused: %q", resume, why)
		}
	}
	// Even a name that cannot go in a -c key is no longer a refusal.
	bad := Turn{OwnServers: []string{"ok", "my.server"}, Prompt: "hi"}
	if why := (codex{}).Refuse(bad); why != "" {
		t.Errorf("turn with an unsafe server name refused: %q", why)
	}
}

// agy turns allow MCP calls: --settings replaces the person's permissions for
// the run, and headless agy refuses any call no rule allows (measured
// 2026-11-14, research/2026-11-14-use-my-own-tools-design.md). Every turn gets
// the mcp(*) rule, reviews included (read-only retired, B12).
func TestAgyMCPRule(t *testing.T) {
	s := agySettings(Turn{OwnServers: []string{"dune"}, Prompt: "hi"})
	if !strings.Contains(s, "mcp(*)") {
		t.Errorf("mcp(*) not present: %s", s)
	}
}

// Every harness denies, with the tool server, the whole tools its Info says
// another tool replaces (control names them in the turn's tools.listed), and
// keeps them without it, but for those it turns off on every turn
// (Info.AlwaysOff). A tool replaced in one mode only is never denied: the
// gateway refuses it in that mode.
func TestToolsHiddenAreDenied(t *testing.T) {
	for _, h := range All() {
		info := h.Info()
		if len(info.Replacements) == 0 {
			continue
		}
		if !info.ToolServer {
			t.Errorf("%s replaces tools but takes no tool server", info.Name)
		}
		with := deniedTools(h.Args(Turn{Tools: toolsURL, Prompt: "hi"}))
		without := deniedTools(h.Args(Turn{Prompt: "hi"}))
		alwaysOff := offSwitches(t, h, Turn{Prompt: "hi"})
		for _, r := range info.Replacements {
			if r.Tool == "" || r.By == "" || r.Why == "" {
				t.Errorf("%s: replacement %+v lacks a tool, its replacement or why", info.Name, r)
			}
			if msg := replacementValueProblem(r); msg != "" {
				t.Errorf("%s: replacement %+v: %s", info.Name, r, msg)
			}
			if !r.Whole() {
				if slices.Contains(with, r.Tool) {
					t.Errorf("%s: %s replaced in one mode but denied whole: %v", info.Name, r.Tool, with)
				}
				continue
			}
			if !slices.Contains(with, r.Tool) {
				t.Errorf("%s: %s hidden but not denied: %v", info.Name, r.Tool, with)
			}
			if slices.Contains(without, r.Tool) && !slices.Contains(alwaysOff, r.Tool) {
				t.Errorf("%s: %s denied without the tool server: %v", info.Name, r.Tool, without)
			}
		}
	}
	want := []string{"Task", "Agent", "ListAgents", "SendMessage", "Monitor", "TaskOutput", "TaskStop"}
	if got := Hidden((claude{}).Info().Replacements); !slices.Equal(got, want) {
		t.Errorf("claude hides %v, want %v", got, want)
	}
	if got := (codex{}).Info().Replacements; len(got) != 0 {
		t.Errorf("codex replaces %v", got)
	}
}

// Claude Code's Bash with run_in_background true is replaced by run_command,
// and Bash itself stays: the gateway refuses it in that mode only.
func TestClaudeBackgroundReplaced(t *testing.T) {
	var bash []Replacement
	for _, r := range (claude{}).Info().Replacements {
		if r.Tool == "Bash" {
			bash = append(bash, r)
		}
	}
	if len(bash) != 1 || bash[0].Field != "run_in_background" || bash[0].Value != "true" || bash[0].By != "run_command" {
		t.Fatalf("claude's Bash replacements = %+v", bash)
	}
	if got := bash[0].Rule(); got != "Bash run_in_background=true -> run_command" {
		t.Errorf("Rule = %q", got)
	}
	if !strings.Contains(bash[0].Why, "run_command") {
		t.Errorf("Why names no replacement: %q", bash[0].Why)
	}
}

// deniedTools are the tools of an argv's --disallowedTools, by name.
func deniedTools(args []string) []string {
	var out []string
	for i, a := range args {
		if a == "--disallowedTools" && i+1 < len(args) {
			out = append(out, strings.Split(args[i+1], ",")...)
		}
	}
	return out
}

// Every codex turn, with or without the tool server and on resume, runs with
// the person's ChatGPT apps and plugins off, before resume so the resumed turn
// gets them too.
func TestCodexOwnToolsOff(t *testing.T) {
	for _, tools := range []string{"", toolsURL} {
		for _, resume := range []string{"", "r-1"} {
			a := codex{}.Args(Turn{Tools: tools, ResumeID: resume, Prompt: "hi"})
			all := " " + strings.Join(a, " ") + " "
			end := strings.Index(all, " -- ")
			if r := strings.Index(all, " resume "); r >= 0 {
				end = r
			}
			d := strings.Index(all, " --disable apps --disable plugins ")
			if d < 0 || d > end {
				t.Errorf("tools %q resume %q: %q", tools, resume, a)
			}
		}
	}
}

// replacementValueProblem says what is wrong with a replacement's mode: a
// whole tool has no Value, and a mode's Value is JSON text, which the gateway
// compares as a JSON value (a Value that is no JSON would take no call).
func replacementValueProblem(r Replacement) string {
	if r.Whole() {
		if r.Value != "" {
			return "a whole tool with a value"
		}
		return ""
	}
	if !json.Valid([]byte(r.Value)) {
		return "its value is no JSON"
	}
	return ""
}

func TestReplacementValueProblem(t *testing.T) {
	for _, tc := range []struct {
		r   Replacement
		bad bool
	}{
		{Replacement{Tool: "T"}, false},
		{Replacement{Tool: "T", Value: "true"}, true},
		{Replacement{Tool: "T", Field: "f", Value: "true"}, false},
		{Replacement{Tool: "T", Field: "f", Value: `"x"`}, false},
		{Replacement{Tool: "T", Field: "f", Value: "x"}, true},
		{Replacement{Tool: "T", Field: "f", Value: ""}, true},
	} {
		if got := replacementValueProblem(tc.r) != ""; got != tc.bad {
			t.Errorf("%+v: bad %v, want %v", tc.r, got, tc.bad)
		}
	}
}
