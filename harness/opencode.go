package harness

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// opencode is OpenCode (opencode-ai), a command-line agent that works with
// many model providers.
//
// Everything here was read in OpenCode's source at v1.19.6
// (github.com/anomalyco/opencode, packages/opencode/src) and checked live with
// opencode-ai 1.19.6 on 2026-11-21, unless it says otherwise. A turn needs
// opencode 2 or later: Args passes --standalone, which 1.x does not take;
// run and its PWD were checked live with opencode 2.1.1 on 2026-11-24.
type opencode struct{}

func (opencode) Info() Info {
	return Info{
		Name:    "opencode",
		Label:   "OpenCode",
		Product: "OpenCode 2 or later",
		// Args passes --standalone, which 1.x does not take: it prints its
		// usage and exits 1 (seen on opencode 1.19.6, 2026-12-09, #347).
		Oldest: 2,
		// https://opencode.ai/docs/, Install, first tab (curl); read
		// 2026-12-01. The npm package of 1.x is opencode-ai, which is
		// not offered here: Args' --standalone refuses it.
		Install: "curl -fsSL https://opencode.ai/v2/install | bash",
		// No offline sign-in status: OpenCode signs in per model provider,
		// and only its OpenRouter access is offered here, which needs none.
		StatusArgs: nil,
		// Its own subagents (its task tool) are off on every turn, in every
		// mode (his call, 2026-12-02; opencodePermission).
		AlwaysOff: []Off{{Name: "subagents", Kept: true, Note: "OpenCode's own subagents are off, in every mode."}},
		// The run's config is OPENCODE_CONFIG_CONTENT (WireOpenRouter): one
		// set where the service runs could point OpenCode at an endpoint of
		// the person's.
		OwnEndpointEnv: opencodeConfigEnv,
		// Only an OpenRouter key: OpenCode sends it Chat Completions through
		// an @ai-sdk/openai-compatible provider (WireOpenRouter), recorded by
		// adapter/chatcompletions. Its own provider sign-ins (opencode auth)
		// cannot reach the service yet, and it offers no vendor API key.
		// And each provider (Providers), through the same kind of provider
		// of the run's own, at the service's path for it.
		Access: append([]Access{
			{Kind: Subscription, Label: "OpenCode's own login", Disabled: true, Models: []string{}},
			{Kind: OpenRouter, Label: "OpenRouter key", Models: OpenRouterModels, AnyModel: true},
		}, providerAccess()...),
		// Own replay reads Chat Completions (replay.NewChatCompletions): a
		// next turn starts fresh, without --session, and the OpenRouter
		// gateway puts the earlier turn's history in front of each request.
		// run --format json prints an error event, why in error.message,
		// and exits 1 (cli/src/run/noninteractive.ts at 54b4698; opencode
		// 2.1.1, 2026-12-07, a 401 from its provider: type provider.auth).
		ErrorEnd:           &ErrorEnd{When: map[string]any{"type": "error"}, Text: "error.message"},
		Replay:             FormatChatCompletions,
		ReplayOnOpenRouter: true,
		// OpenCode keeps its global config in $XDG_CONFIG_HOME/opencode, and
		// its sessions in $XDG_DATA_HOME/opencode (global/index.ts, through
		// xdg-basedir); a session's home unsets the XDG variables, so both
		// fall back under its HOME. No variable of its own moves the config
		// folder (OPENCODE_CONFIG_DIR adds one; it does not replace it).
		ConfigDir: ".config/opencode",
		// Its state, per session in a wall (StateDir.Session): opencode
		// 2.1.1 keeps it in $XDG_DATA_HOME/opencode (opencode.db with its
		// sessions, permission rules and any login it imported from
		// auth.json; log, repos, snapshots, tool output) and
		// $XDG_STATE_HOME/opencode (its locks), each ~/.local/... when the
		// variable is unset (packages/util/src/global-roots.ts and
		// global.ts, cli/src/database-path.ts, read at v2.1.1 on 2026-12-07).
		// Both folders hold state only: its config is in XDG_CONFIG_HOME, and
		// on a key it has no login file. So a walled turn sets both to the
		// session's own state folder, and the person's opencode.db, which
		// their own opencode trusts, is never written. Its cache is moved
		// already (XDG_CACHE_HOME, run's cacheEnv).
		State: []StateDir{
			{Env: "XDG_DATA_HOME", Default: ".local/share", Paths: []string{"opencode"}, Session: true},
			{Env: "XDG_STATE_HOME", Default: ".local/state", Paths: []string{"opencode"}, Session: true},
		},
		// The tool server comes in as a remote MCP server of the run's own
		// config (TurnEnv), its key read from ToolsKeyEnv.
		ToolServer: true,
	}
}

// Wire is never used: OpenCode offers no subscription access (Info).
func (opencode) Wire(string) (env, args []string) { return nil, nil }

// WireAPI is never used: OpenCode offers no access "api" (Info.APIKey).
func (opencode) WireAPI(APIWire) (env, args []string) { return nil, nil }

// opencodeProvider is the id the turn's provider has in OpenCode's config,
// and so the first half of its model's name (agentbus_openrouter/<model>).
const opencodeProvider = "agentbus_openrouter"

// opencodeAgent is the agent a turn runs as (Args' --agent), defined for the
// run in OPENCODE_CONFIG_CONTENT (TurnEnv).
const opencodeAgent = "agentbus"

// opencodeConfigEnv holds the run's config: OpenCode merges it after the
// person's global and project config files (config/config.ts), so it wins
// over them key by key, and nothing is written to a file.
const opencodeConfigEnv = "OPENCODE_CONFIG_CONTENT"

// WireOpenRouter: a provider of the run's own, at the service's OpenRouter
// path, through OpenCode's bundled @ai-sdk/openai-compatible package, which
// sends POST <baseURL>/chat/completions with stream_options.include_usage on
// (provider/provider.ts sets includeUsage for that package). Its key is
// "{env:<KeyEnv>}": OpenCode replaces that with the variable's value when it
// reads the config (config/variable.ts), so the key is in no argument and no
// file. The title agent is off: OpenCode otherwise asks the same model for a
// session title before the turn (session/prompt.ts, ensureTitle, which
// returns when there is no "title" agent), and that call would read as a
// turn of its own. Sharing and its own updates are off for the run.
//
// opencode run takes its project folder from PWD before its working folder;
// run/ sets PWD to the folder every child starts in.
//
// A provider (w.Provider) is wired the same way, as agentbus_<name>, at its
// own path of the service.
func (opencode) WireOpenRouter(w OpenRouterWire) (env, args []string) {
	id, label := opencodeProvider, "OpenRouter"
	if w.Provider != "" {
		id, label = "agentbus_"+w.Provider, w.Label
	}
	cfg := map[string]any{
		"provider": map[string]any{id: map[string]any{
			"npm":     "@ai-sdk/openai-compatible",
			"name":    label,
			"options": map[string]any{"baseURL": w.Base + "/v1", "apiKey": "{env:" + w.KeyEnv + "}"},
			"models":  map[string]any{w.Model: map[string]any{}},
		}},
		"model":      id + "/" + w.Model,
		"agent":      map[string]any{"title": map[string]any{"disable": true}},
		"share":      "disabled",
		"autoupdate": false,
	}
	b, _ := json.Marshal(cfg)
	return []string{opencodeConfigEnv + "=" + string(b)}, nil
}

// TurnEnv adds the turn's agent to the run's config (WireOpenRouter's
// OPENCODE_CONFIG_CONTENT, read back from env): its permission rules, which
// OpenCode applies after the person's own (agent/agent.ts merges an agent's
// permission last, and the last rule that matches wins), so the person's
// config cannot widen them. "*" deny under bash refuses every command no
// allow rule names; the default ask would be refused too, since opencode run
// refuses whatever asks (cli/cmd/run.ts, permission.asked).
func (opencode) TurnEnv(t Turn, env []string) []string {
	cfg := map[string]any{}
	if v := envValue(env, opencodeConfigEnv); v != "" {
		if json.Unmarshal([]byte(v), &cfg) != nil {
			cfg = map[string]any{}
		}
	}
	agents, _ := cfg["agent"].(map[string]any)
	if agents == nil {
		agents = map[string]any{}
	}
	agents[opencodeAgent] = map[string]any{"mode": "primary", "permission": opencodePermission(t)}
	cfg["agent"] = agents
	// The tool server: a remote MCP server of the run's own config, whose
	// header OpenCode fills from its own environment (ToolsKeyEnv) when it
	// reads the config ({env:NAME}, config/variable.ts; seen in OpenCode
	// 2.1.1's code, 2026-12-05). OAuth is off: a token that
	// ended with its turn answers 401, which is not a sign-in to start.
	// timeout: a call can take longer than OpenCode's own default, 5 seconds
	// (config/mcp.ts). Read in
	// opencode's source at 54b4698 (2026-11-17), for opencode 2.1.1,
	// 2026-12-04: the live check (tools/tools-check.sh) runs it.
	if t.Tools != "" {
		servers, _ := cfg["mcp"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers[ToolServer] = map[string]any{
			"type": "remote", "url": t.Tools, "enabled": true, "oauth": false, "timeout": opencodeToolsTimeout,
			"headers": map[string]string{"Authorization": "Bearer {env:" + ToolsKeyEnv + "}"},
		}
		cfg["mcp"] = servers
	}
	b, _ := json.Marshal(cfg)
	return []string{opencodeConfigEnv + "=" + string(b)}
}

// opencodePermission is the permission of a turn's agent, in OpenCode's
// config shape.
//
//   - bash: allow, every command.
//   - edit: allow with an edit rule (Writes.Edit), else deny. It covers
//     OpenCode's write, edit and apply_patch tools. Outside its folder
//     OpenCode asks (external_directory), which opencode run refuses.
//   - task: deny, on every turn: its own subagents are off in every mode
//     (Info.AlwaysOff).
//   - In AgentBus's wall (Turn.InWall): every action allow, and task as above.
func opencodePermission(t Turn) orderedRules {
	// In the wall the
	// whole map is allow, so no tool asks, which opencode run would refuse
	// (a read of a .env file, a folder outside the copy, a rule of the
	// person's own config for another tool). "*" as a key is every action,
	// as the string form "allow" is (config/normalize.ts, migratePermissions:
	// both become the rule action "*", resource "*"), and an agent's rules
	// come last, where the last match wins. Read in opencode's source at
	// 54b4698 (2026-11-17), for opencode 2.1.1, 2026-11-28: re-check live.
	// Subagents stay off: "task" comes after.
	if t.InWall {
		return orderedRules{"*": "allow", "task": "deny"}
	}
	edit := "deny"
	if len(t.Writes.Edit) > 0 {
		edit = "allow"
	}
	r := orderedRules{"bash": orderedRules{"*": "allow"}, "edit": edit, "task": "deny"}
	// The tool server's tools run without asking: opencode run refuses what
	// asks, and control decides each call by the turn's key. Each is allowed by
	// its whole name (Turn.ToolNames), never by a pattern: OpenCode names a
	// server's tool <server>_<tool> and matches rules on that name alone
	// (core/src/tool/mcp.ts, permission.ts, at 54b4698, read 2026-12-25), so
	// agentbus_* would also allow the tools of a server the person named
	// agentbus_reports, over their own deny or ask: this agent's rules come
	// last, and the last match wins. Two tools with the very same whole name are
	// one tool to OpenCode, and no rule can tell them apart.
	if t.Tools != "" {
		for _, n := range t.ToolNames {
			if opencodeToolName.MatchString(n) {
				r[ToolServer+"_"+n] = "allow"
			}
		}
	}
	return r
}

// opencodeToolName is a tool's name OpenCode keeps as it is (core/src/tool/
// runtime.ts, normalizedName), with nothing its rules read as a wildcard.
var opencodeToolName = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// WantsToolNames: outside the wall, where the tools are allowed one by one
// (opencodePermission). In it every action is allowed.
func (opencode) WantsToolNames(t Turn) bool { return t.Tools != "" && !t.InWall }

// opencodeToolsTimeout is how long OpenCode waits for one tool call, in ms.
const opencodeToolsTimeout = 120000

// orderedRules keeps "*" first when the rules are encoded: OpenCode reads a
// permission's patterns in the order its JSON names them, and the last that
// matches wins, so the catch-all must come before the allows. encoding/json
// sorts a map's keys, and "*" sorts before any letter, but not before every
// character a command may start with, so the order is made explicit.
type orderedRules map[string]any

func (r orderedRules) MarshalJSON() ([]byte, error) {
	var b strings.Builder
	b.WriteString("{")
	write := func(k string, v any) {
		if b.Len() > 1 {
			b.WriteString(",")
		}
		kb, _ := json.Marshal(k)
		vb, _ := json.Marshal(v)
		b.Write(kb)
		b.WriteString(":")
		b.Write(vb)
	}
	if v, ok := r["*"]; ok {
		write("*", v)
	}
	keys := make([]string, 0, len(r))
	for k := range r {
		if k != "*" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		write(k, r[k])
	}
	b.WriteString("}")
	return []byte(b.String()), nil
}

// Refuse: nothing.
func (opencode) Refuse(Turn) string { return "" }

// Edit: OpenCode lets its edit tools change any file of its project, which is
// its folder or, in a git repository, the repository's root (project/
// instance-context.ts, containsPath): a folder below a repository's root
// would let a turn edit the rest of the repository, so it runs without edits.
// Its permission rules hold no absolute path, so a protected file inside the
// folder cannot be kept read only either.
func (opencode) Edit(folders, protect []string) ([]string, string) {
	for _, f := range folders {
		for _, p := range protect {
			if p == f || strings.HasPrefix(p, strings.TrimSuffix(f, "/")+"/") {
				return nil, "data_folder_inside"
			}
		}
		if gitAbove(f) {
			return nil, "opencode_repository_above"
		}
	}
	return folders, ""
}

// gitAbove says a folder above dir, and not dir itself, holds a .git: dir is
// inside a git repository whose root is higher up.
func gitAbove(dir string) bool {
	dir = filepath.Clean(dir)
	if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil || !errors.Is(err, fs.ErrNotExist) {
		return false
	}
	for d := filepath.Dir(dir); ; d = filepath.Dir(d) {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return true
		}
		if filepath.Dir(d) == d {
			return false
		}
	}
}

// OwnInstructions: OpenCode has no flag or setting that adds to its system
// prompt for one run: an agent's prompt replaces OpenCode's own, and its
// instructions setting takes files. What it reads by itself is the AGENTS.md
// of its folder (Native). A turn's hint is left out.
func (opencode) OwnInstructions([]string, string) string { return "opencode_no_instruction_flag" }

// Native: OpenCode reads the first of AGENTS.md, CLAUDE.md and CONTEXT.md it
// finds from its folder up (session/instruction.ts); AGENTS.md comes first.
func (opencode) Native(_ *os.Root, name string) bool { return name == "AGENTS.md" }

// opencodeSessionShape is an OpenCode session id: "ses_", 12 hex digits of
// time and 14 base62 characters (id/id.ts).
var opencodeSessionShape = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// ResumeID is the sessionID of the lines --format json prints: every one
// carries it, with its type (cli/cmd/run.ts, emit).
func (opencode) ResumeID(line []byte, current string) string {
	if current != "" {
		return current
	}
	var v struct {
		Type      string `json:"type"`
		SessionID string `json:"sessionID"`
	}
	if json.Unmarshal(line, &v) == nil && v.Type != "" && opencodeSessionShape.MatchString(v.SessionID) {
		return v.SessionID
	}
	return current
}

// Args: opencode run, its events as JSON lines, as the run's own agent
// (TurnEnv). The model is the run's config's (WireOpenRouter). The prompt
// is on stdin (StdinPrompt), never on the command line.
//
// --standalone: since opencode 2, run hands the turn to a background service
// shared by every opencode of the user, on one fixed port, started with
// whatever config its first caller had (cli/src/commands/commands.ts,
// services/standalone.ts, opencode 54b4698). The run's config and the
// service's path for its calls would not reach it: seen live with opencode
// 2.1.1 on 2026-11-24, a turn failed with "Agent not found: \"agentbus\"". A
// standalone run starts a private server of its own, which inherits the
// run's environment and folder, and ends with it.
func (opencode) Args(t Turn) []string {
	a := []string{"run", "--standalone", "--format", "json", "--agent", opencodeAgent}
	if t.ResumeID != "" {
		a = append(a, "--session", t.ResumeID)
	}
	return a
}

// StdinPrompt: the prompt, as opencode run reads it when no message argument
// is given: stdin in full, byte for byte (cli/src/run/run.ts, readStdin,
// opencode 54b4698).
//
// Not as an argument. opencode 2.1.1 changes a message given after "--"
// (seen 2026-12-09, a real opencode 2.1.1 against a local stub server):
// "hello" reached the model as "hello hello", and "count to three" as
// "\"count to three\" \"count to three\"". Without "--" it is quoted once
// when it holds a space, and one that starts with "-" is read as a flag. So
// the model read every prompt twice, and own replay never found the turn's
// prompt in its requests, so it never knew the turn's main thread: no call
// was given a note, and the next turn continued by opencode's own resume
// (live, 2026-12-09: a steer to turn t_9521bc69b6b7c5f3 reached none of its
// 61 calls).
func (opencode) StdinPrompt(t Turn) string { return t.Prompt }
