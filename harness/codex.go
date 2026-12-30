package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// codex is the Codex CLI.
type codex struct{}

func (codex) Info() Info {
	return Info{
		Name:    "codex",
		Label:   "Codex",
		Product: "the Codex CLI",
		// https://github.com/openai/codex README, install section; read
		// 2026-12-01. brew install --cask codex is its other line.
		Install: "npm install -g @openai/codex",
		// Answers with network access denied (codex-cli 0.164.0,
		// 2026-11-05, run under a sandbox profile that denies the network).
		StatusArgs: []string{"login", "status"},
		// codex-cli 0.164.0 (codex login --help, 2026-12-03). It keeps the
		// login in $CODEX_HOME/auth.json by default, never the Keychain
		// unless the person set cli_auth_credentials_store (slice 3,
		// 2026-12-02), and renews it itself while in use.
		LoginCommand: "codex login",
		OwnSandbox:   true,
		// Off on every turn, in every mode (Args): its own subagents (his
		// call, 2026-12-02: AgentBus is how agents ask agents), and the
		// person's ChatGPT apps and plugins.
		AlwaysOff: []Off{
			{Name: "subagents", Kept: true, Note: "Codex's own subagents are off, in every mode."},
			{Name: "ChatGPT apps and plugins", Kept: true, Note: "Codex's ChatGPT apps and plugins are off, in every mode."},
		},
		// codex-cli 0.164.0 reads no OPENAI_BASE_URL: with only it set at a
		// local listener, codex called api.openai.com, and with -c
		// openai_base_url too every call went to the -c one (2026-12-01).
		// Older codex read the variable. An openai_base_url in codex's own
		// config.toml is replaced by the run's -c.
		OwnEndpointEnv: "OPENAI_BASE_URL",
		// No model of our own to offer: which ones a ChatGPT sign-in may
		// use is the account's (gpt-5.5 was refused on one, 2026-11-12). A
		// new agent names none, so codex picks its own, and a typed name is
		// tried as it is: a refusal shows the vendor's own words.
		// exec --json, and exec resume --json, end their one turn with
		// turn.completed, or turn.failed (codex-cli 0.164.0, 2026-11-05 and
		// 2026-12-07).
		DoneEnd: DoneEnd{{"type": "turn.completed"}, {"type": "turn.failed"}},
		// exec --json ends a failed turn with turn.failed, why in
		// error.message, after an error line of each try; its stderr holds
		// only "Reading additional input from stdin..." (codex-cli 0.164.0,
		// 2026-12-07, a 401 from its endpoint). A resumed turn prints the
		// same lines (exec resume --json).
		ErrorEnd: &ErrorEnd{When: map[string]any{"type": "turn.failed"}, Text: "error.message"},
		Access:   standardAccess("Codex's own login", []string{}, "OpenAI API key"),
		Replay:   FormatOpenAI,
		// codex on OpenRouter sends its input items without the content
		// kinds codex puts on them for chatgpt.com, which is how the codex
		// format finds the prompt and the context (codex-cli 0.167.0,
		// 2026-11-09).
		ReplayOnOpenRouter: false,
		// codex keeps its config.toml, sign-in, sessions and memories
		// under CODEX_HOME, which must exist.
		ConfigEnv: "CODEX_HOME", ConfigDir: ".codex",
		// A login of the agent's own (Info.HomeLogin): $CODEX_HOME/auth.json
		// in the home's config folder, which codex renews in place. File
		// storage is pinned on every command line of it,
		// cli_auth_credentials_store="file" (learn.chatgpt.com/docs/auth/
		// ci-cd-auth, read 2026-12-21), so a keyring setting in the
		// agent's own config.toml never moves the login out of the home.
		// -c is taken at codex's root, before the subcommand, by exec,
		// login, logout and login status alike (codex --help and codex
		// login --help, 2026-12-21). OpenAI says not to share one file
		// across concurrent jobs; codex renews only when last_refresh is
		// about 8 days old, so no queueing rule until a live test shows a
		// race.
		//
		// Clear: the credentials codex reads from its environment in place
		// of auth.json, read in codex-rs/login/src/auth/manager.rs on main
		// (2026-12-21; codex-cli 0.164.0 installed here):
		// CODEX_ACCESS_TOKEN (read on every load_auth, ahead of the stored
		// login), CODEX_API_KEY (read when the caller enables it, and then
		// ahead of all else), and OPENAI_API_KEY (its read_openai_api_key_
		// from_env helper). learn.chatgpt.com/docs/auth (read the same day)
		// names no other. No Settings: config.toml sets no environment
		// variable of codex's own, -c wins over it, and the turn's provider
		// is the built-in openai, which no config.toml can redefine
		// (codex-cli 0.164.0, 2026-12-21: a config.toml naming
		// [model_providers.openai] does not load, "Built-in providers
		// cannot be overridden"; -c model_provider="openai" wins over a
		// config.toml's own model_provider).
		HomeLogin: &HomeLogin{Login: []string{"login"}, Logout: []string{"logout"},
			Pin:   []string{"-c", `cli_auth_credentials_store="file"`},
			Clear: []string{"CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"},
			Files: []string{".codex/auth.json"}},
		// What codex writes in the real home on a turn, measured with every
		// other home write refused (2026-12-07, codex-cli 0.164.0, srt
		// 0.0.83, macOS 13): without its databases it does not start. Each
		// database's number is its schema's, so a pattern. Left refused, and
		// it works without: tmp (its arg0 aliases, put on the PATH of its
		// later shells), config.toml, AGENTS.md, rules, auth.json, and .tmp*
		// (below, in Expected).
		// All in CODEX_HOME. Refused on purpose, seen in a live check of
		// 0.164.0 in Copy (2026-12-07): queue_*.sqlite*, the thread queue,
		// which a codex outside the wall reads and starts turns from;
		// sessions, the rollouts a later resume outside the wall trusts
		// (session_meta.base_instructions); shell_snapshots, shell code its
		// later shells source; tmp, arg0 aliases put on PATH; memories_*,
		// the memories a codex outside the wall puts in its later prompts;
		// goals_*, the thread goals it puts in continuation prompts; state_*,
		// whose threads.rollout_path picks the history a later resume reads
		// (found in review 2026-12-07, t_3bf32ff75429c2f0). Allowing queue
		// and sessions let a walled turn give a codex outside the wall
		// instructions (t_09c6b42ad3d72648). codex 0.164.0 finished turns in
		// Direct, Copy and Sandbox with all of these refused (live check
		// t_3528ceba0e936fdf, 2026-12-07).
		//
		// Of these, codex cannot start without installation_id and
		// thread-writer-locks, and makes them itself when they are missing:
		// installation_id is opened read, write and create on every start
		// (runtime-agent-instance/src/installation_id.rs, called by
		// app-server/src/in_process.rs: "failed to initialize in-process
		// app-server client"), and thread-writer-locks is made by its thread
		// store ("failed to initialize thread persistence"). Read in codex-rs
		// at rust-v0.179.0 (def35dcf1e9d26e96d542cbe87d9db15d088cb6b); both
		// measured on codex-cli 0.164.0 and 0.179.0 alike, with every other
		// write in CODEX_HOME refused (2026-12-20, Linux). On Linux the wall
		// allows only what is there, so on a machine where codex never ran
		// outside a wall every walled turn failed at start
		// (t_456a96ac89f07f19); the runner makes both (Make). logs_*.sqlite*
		// it starts without. Re-check on each pinned codex.
		State: []StateDir{{Env: "CODEX_HOME", Default: ".codex", Paths: []string{"logs_*.sqlite*",
			"thread-writer-locks", "installation_id"}, Make: []string{"installation_id", "thread-writer-locks/"}}},
		// The writes above that the wall refuses on purpose, as the record
		// labels them (Expected), with models_cache.json, which the record
		// showed it rewrites (2026-12-08 to 12-11).
		//
		// .tmp* was State until 2026-12-16, and a walled turn could replace
		// a folder a codex outside the wall installs plugins from (reported
		// privately 2026-12-14). Read in codex-rs at rust-v0.164.0
		// (6aaac694803004a63c6f393d153c96d22521a6b9): $CODEX_HOME/.tmp is
		// the staging root of its plugins (.tmp/plugins, .tmp/plugins.sha,
		// core-plugins/src/startup_sync.rs), marketplaces
		// (.tmp/marketplaces, installed_marketplaces.rs; .tmp/bundled-
		// marketplaces, marketplace_policy.rs) and git checkouts
		// (git_policy.rs). Its other .tmp names in CODEX_HOME are tempfile
		// 3.27's NamedTempFile::new_in, ".tmp" and six letters or digits
		// (utils/path-utils write_atomically, cloud-config/src/cache.rs),
		// each then renamed onto config.toml or
		// cloud-config-bundle-cache.json, which the wall refuses whatever
		// the temp file's name: a writable .tmp* gave a walled codex
		// nothing.
		Expected: []ExpectedDir{{Env: "CODEX_HOME", Default: ".codex", Paths: []string{"sessions", "state_*", "memories_*", "goals_*",
			"queue_*", "shell_snapshots", "tmp", ".tmp*", "config.toml", "models_cache.json", "AGENTS.md", "rules", "auth.json"},
			Why: "Codex's own files, refused on purpose: config, or files a codex outside the wall trusts. It works without them."}},
		// codex keeps the models its ChatGPT sign-in may use in
		// $CODEX_HOME/models_cache.json, as {"models":[{"slug", "visibility",
		// ...}]}, and hides those whose visibility is "hide" (the cache codex-cli
		// 0.164.0 wrote on this machine, read 2026-11-13, slugs and
		// visibility only). Only the slugs of
		// listed models are read; nothing else of the file or the folder.
		ModelsCache: "models_cache.json", ReadModelsCache: codexModels,
		ToolServer: true,
		// OpenAI's API takes a key as "Authorization: Bearer"
		// (platform.openai.com/docs/api-reference/authentication, read
		// 2026-11-13).
		APIKey: &APIKey{Name: "openai", Label: "OpenAI API key", URL: "https://api.openai.com", Format: FormatOpenAI},
		// Plan usage in reply headers: x-codex-primary-used-percent
		// (0..100), -window-minutes and -reset-at (Unix seconds), and the
		// same for secondary, from codex-rs/codex-api/src/rate_limits.rs at
		// 048431dcbecc510f1879c9421a97220016ecac44, and seen on codex-cli
		// 0.164.0's own login (2026-12-02, research/2026-12-02-slice3-own-
		// login-live-checks.md). `codex login status` names no account, so
		// readings are keyed by machine.
		Plan: &Plan{Windows: []PlanWindow{
			{Name: "primary", Used: "X-Codex-Primary-Used-Percent", Reset: "X-Codex-Primary-Reset-At",
				MinutesHeader: "X-Codex-Primary-Window-Minutes", Scale: 1},
			{Name: "secondary", Used: "X-Codex-Secondary-Used-Percent", Reset: "X-Codex-Secondary-Reset-At",
				MinutesHeader: "X-Codex-Secondary-Window-Minutes", Scale: 1},
		}},
	}
}

// Wire: codex reads its base URL from config, not the environment. -c parses
// the value as TOML, so the quotes make it a string. Measured on codex-cli
// 0.164.0, 2026-11-05. The service routes /backend-api/codex to chatgpt.com.
//
// TODO(trade, 2026-11-05): with this wiring codex first tries a WebSocket,
// the service answers 426, and codex falls back to a POST but prints one
// ERROR line per run. No switch turns that attempt off for the built-in
// openai provider (--disable responses_websockets, prefer_websockets and
// supports_websockets change nothing; the provider cannot be overridden). A
// custom provider with supports_websockets=false removes the line, but codex
// files its sessions under that provider: `codex resume` then hides them and
// refuses to resume one ("model provider agentbus ... is no longer
// configured"). Keeping the person's sessions usable is worth more than the
// line. Revisit if codex gains a per-run switch.
//
// On its own login codex runs in the real home, where the person's
// config.toml may select another model_provider, whose endpoint
// openai_base_url does not move. The turn pins codex's built-in provider
// openai (a reserved id, codex config reference, read 2026-11-08), so every
// call goes through the gateway (review of 0.6.11 slice 5, 2026-12-03).
func (codex) Wire(baseURL string) (env, args []string) {
	return nil, []string{"-c", `model_provider="openai"`, "-c", `openai_base_url="` + baseURL + `/backend-api/codex"`}
}

// openRouterProvider is the id codex files the turn's provider under. The ids
// openai, ollama and lmstudio are reserved (codex config reference, read
// 2026-11-08).
const openRouterProvider = "agentbus_openrouter"

// WireOpenRouter: a provider of its own, set by -c flags for this run only,
// reading the key from the named variable itself. supports_websockets=false:
// codex then posts at once, with no WebSocket try the service would refuse.
func (codex) WireOpenRouter(w OpenRouterWire) (env, args []string) {
	p := "model_providers." + openRouterProvider + "."
	return nil, []string{
		"-c", "model_provider=" + openRouterProvider,
		"-c", p + `name="OpenRouter"`,
		"-c", p + `base_url="` + w.Base + `/v1"`,
		"-c", p + `env_key="` + w.KeyEnv + `"`,
		"-c", p + `wire_api="responses"`,
		"-c", p + "supports_websockets=false",
	}
}

// codexModels are the slugs of the models codex's models_cache.json lists
// ("visibility": "list"; one hidden there is not offered).
func codexModels(b []byte) []string {
	var v struct {
		Models []struct {
			Slug       string `json:"slug"`
			Visibility string `json:"visibility"`
		} `json:"models"`
	}
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	var out []string
	for _, m := range v.Models {
		if m.Slug != "" && m.Visibility != "hide" {
			out = append(out, m.Slug)
		}
	}
	return out
}

// apiProvider is the id codex files a turn on the OpenAI API key under.
const apiProvider = "agentbus_openai"

// codexAPIEnv holds the placeholder of a turn on the OpenAI API key.
const codexAPIEnv = "AGENTBUS_OPENAI_TOKEN"

// WireAPI: a provider of its own for this run, at the service's path for
// OpenAI's API, reading the placeholder from codexAPIEnv as its key, which
// codex sends as the bearer; control's relay swaps the key set in Settings
// in. Named "OpenAI", as codex's own provider is: codex then sends the
// request it sends chatgpt.com (codex-cli 0.164.0, 2026-11-10).
func (codex) WireAPI(w APIWire) (env, args []string) {
	p := "model_providers." + apiProvider + "."
	return []string{codexAPIEnv + "=" + w.Placeholder}, []string{
		"-c", "model_provider=" + apiProvider,
		"-c", p + `name="OpenAI"`,
		"-c", p + `base_url="` + w.Base + `/v1"`,
		"-c", p + `env_key="` + codexAPIEnv + `"`,
		"-c", p + `wire_api="responses"`,
		"-c", p + "supports_websockets=false",
	}
}

// Refuse: a walled turn whose folder codex may not edit (Edit: it holds a file of
// AgentBus's own) does not start. Codex keeps edits off only with its own
// read-only sandbox, which cannot start inside AgentBus's wall.
func (codex) Refuse(t Turn) string {
	if t.InWall && len(t.Writes.Edit) == 0 {
		return codexWalledNoEdit
	}
	return ""
}

// codexWalledNoEdit is why a walled codex turn that may not edit is refused.
const codexWalledNoEdit = "codex cannot run here: the folder holds AgentBus's own data folder, and codex cannot keep those files unedited inside AgentBus's wall; work in another folder, or use claude, opencode or agy"

// OwnServers are the names of the mcp_servers of codex's own config.toml in
// the home the turn runs in: $CODEX_HOME/config.toml, which a session's home
// sets (Home files copies ~/.codex/config.toml there), else
// $HOME/.codex/config.toml. Names only: a server's settings are never kept.
// A project's .codex/config.toml is not read here. A missing file, or one
// that does not parse, names none: codex then cannot start on it either.
func (codex) OwnServers(env []string, anchor string) []string {
	dir := envValue(env, "CODEX_HOME")
	if dir == "" {
		if h := envValue(env, "HOME"); h != "" {
			dir = filepath.Join(h, ".codex")
		}
	}
	if dir == "" || !filepath.IsAbs(dir) {
		return nil
	}
	b, err := readConfig(filepath.Join(dir, "config.toml"), anchor)
	if err != nil {
		return nil
	}
	var v struct {
		MCPServers map[string]toml.Primitive `toml:"mcp_servers"`
	}
	if _, err := toml.Decode(string(b), &v); err != nil {
		return nil
	}
	names := make([]string, 0, len(v.MCPServers))
	for n := range v.MCPServers {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Edit: codex's sandbox takes its folder as it is, so any name works; what it
// cannot do is keep a protected file inside it read-only. A folder holding a
// protected file runs codex read-only.
func (codex) Edit(folders, protect []string) ([]string, string) {
	for _, p := range protect {
		for _, f := range folders {
			if p == f || strings.HasPrefix(p, strings.TrimSuffix(f, "/")+"/") {
				return nil, "data_folder_inside"
			}
		}
	}
	return folders, ""
}

// Native: codex reads the AGENTS.md of its folder by itself, into the
// context of every turn.
func (codex) Native(_ *os.Root, name string) bool { return name == "AGENTS.md" }

// ResumeID is the thread_id of the first "type":"thread.started" line that
// --json prints.
func (codex) ResumeID(line []byte, current string) string {
	if current != "" {
		return current
	}
	if v, ok := decodeLine(line); ok && v.Type == "thread.started" && resumeIDShape.MatchString(v.ThreadID) {
		return v.ThreadID
	}
	return current
}

func (codex) Args(t Turn) []string {
	a := []string{"exec", "--skip-git-repo-check"}
	if t.ResumeID == "" {
		// --json prints events as lines; the first is thread.started
		// with the thread_id (codex-cli 0.164.0, 2026-11-05).
		a = append(a, "--json")
	}
	// The sandbox is always named, so a turn gets what it may edit
	// and not codex's own default, which for `codex exec` is read-only
	// (acceptance soak, 2026-11-06: every turn that could write but was
	// named read-only could not). `codex exec resume` takes no --sandbox of
	// its own. Given to exec before resume it reaches the resumed turn: the
	// turn's recorded sandbox policy follows it (codex-cli 0.164.0,
	// 2026-11-05).
	// workspace-write only with an edit folder: a
	// folder codex could not be kept out of the data folder's files
	// in, runs read-only (Edit).
	write := len(t.Writes.Edit) > 0
	switch {
	case t.InWall:
		// Inside AgentBus's wall codex's own sandbox
		// cannot be built: every command would exit 71 (codex-cli 0.164.0,
		// 2026-11-11). The wall is the boundary (codex-cli 0.167.0,
		// 2026-11-28: re-check live). Codex's only edit check is that
		// sandbox, so a walled turn that may not edit is refused (Refuse).
		a = append(a, "--sandbox", "danger-full-access")
	default:
		a = append(a, "--sandbox", codexSandbox(!write))
	}
	// The hint as codex's developer_instructions, which codex puts in a
	// developer message of the context before the prompt; own replay
	// keeps it from the session's first turn.
	if t.Hint != "" {
		a = append(a, "-c", "developer_instructions="+tomlString(t.Hint))
	}
	// The tool server, for this run only: a Streamable HTTP server whose
	// bearer codex reads from its own environment (ToolsKeyEnv), so the key
	// is in no argument (bearer_token_env_var, codex-cli 0.164.0,
	// 2026-11-11, checked live). enabled: -c joins the person's own entry of the
	// name, and one they switched off would switch ours off (2026-12-25).
	if t.Tools != "" {
		p := "mcp_servers." + ToolServer + "."
		a = append(a, "-c", p+"url="+tomlString(t.Tools), "-c", p+"bearer_token_env_var="+tomlString(ToolsKeyEnv), "-c", p+"enabled=true")
	}
	// A turn that may write may also reach the network, as Claude Code
	// can under typical settings: the person's decision, 2026-11-06. Per
	// turn, on the command line; ~/.codex/config.toml is never edited.
	if write && !t.InWall {
		a = append(a, codexNetwork()...)
	}
	// Its own subagents are off on every turn, in every mode
	// (Info.AlwaysOff): both of codex's multi-agent features off for this
	// run. multi_agent is on by default, multi_agent_v2 off, and either
	// lets a turn spawn agents (codex-cli 0.167.0, 2026-11-09, `codex
	// features list`). Before resume, it reaches the resumed turn as
	// --sandbox does. agents.enabled=false too: with it on (the default) a
	// model may still be given its multi-agent tools with both features
	// off. OpenClaw's bounded Codex turns set all three (_references/openclaw
	// bounded-turn.ts, 8d1e59c, 2026-11-22); codex-cli 0.164.0 takes it
	// (2026-12-03, codex -c agents.enabled=false features list).
	// The person's own ChatGPT apps and plugins are off on every turn: a
	// signed-in turn, read-only too, got 54 app tools (mcp__codex_apps),
	// remote writes among them, and ~22k more input tokens (codex-cli
	// 0.167.0, 2026-11-14, research/2026-11-14-use-my-own-tools-design.md).
	// Both are stable features, on by default (`codex features list`).
	a = append(a, "--disable", "apps", "--disable", "plugins")
	// Read-only turns retired in 0.6 (B12): a review loads the person's own
	// MCP servers like any turn, as codex does, rather than turning each off
	// for the run.
	a = append(a, "-c", "agents.enabled=false", "--disable", "multi_agent", "--disable", "multi_agent_v2")
	if t.ResumeID != "" {
		a = append(a, "resume", "--json")
	}
	if t.Model != "" {
		a = append(a, "--model", t.Model)
	}
	a = append(a, "--")
	if t.ResumeID != "" {
		// After "--" too, so an id can never be read as a flag.
		a = append(a, t.ResumeID)
	}
	// "-": the prompt is on stdin (StdinPrompt), never on the command line,
	// which on macOS any process of the same user reads, and every user with
	// ps. codex exec reads it there for "-" (codex-cli 0.164.0, 2026-12-18,
	// checked live: a prompt piped in was answered), and so does exec resume
	// (its --help, the same version and day; not yet seen live).
	return append(a, "-")
}

// StdinPrompt: the prompt, which codex exec reads on stdin for the "-" that
// Args ends with.
func (codex) StdinPrompt(t Turn) string { return t.Prompt }

// OwnInstructions says the person set codex's developer_instructions
// themselves, in $CODEX_HOME/config.toml (~/.codex by default, read from env,
// the child's environment) or in a .codex/config.toml of the folder or any
// folder above it: codex reads a project's config from its root down to the
// folder it runs in (codex-cli 0.164.0, 2026-11-07, found in review). Every
// folder above is checked, so a file codex would skip still leaves the hint
// out, which keeps the person's setting either way. A -c value
// would replace theirs, so a turn then gets no hint: their own setting wins.
// A top-level key is a line naming it before the first table header; nothing
// else of the file is read, and the file is never written.
func (codex) OwnInstructions(env []string, folder string) string {
	if codexOwnInstructions(env, folder) {
		return "codex_developer_instructions_set"
	}
	return ""
}

func codexOwnInstructions(env []string, folder string) bool {
	return slices.ContainsFunc(codexConfigs(env, folder), func(f string) bool { return topLevelKey(f, "developer_instructions") })
}

// codexConfigs are the config.toml files codex reads for a turn in folder,
// with env its environment: $CODEX_HOME/config.toml (~/.codex by default),
// then the .codex/config.toml of the folder and of every folder above it.
func codexConfigs(env []string, folder string) []string {
	var out []string
	var home, codexHome string
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "HOME":
			home = v
		case "CODEX_HOME":
			codexHome = v
		}
	}
	if codexHome == "" && home != "" {
		codexHome = filepath.Join(home, ".codex")
	}
	// A relative CODEX_HOME is read by codex from its own working folder,
	// the turn's folder, not from the service's (found in review).
	if codexHome != "" && !filepath.IsAbs(codexHome) {
		codexHome = filepath.Join(folder, codexHome)
	}
	if codexHome != "" {
		out = append(out, filepath.Join(codexHome, "config.toml"))
	}
	// Both the folder as given and its real path: codex walks the physical
	// parents of a folder reached through a symlink (found in review).
	starts := []string{filepath.Clean(folder)}
	if real, err := filepath.EvalSymlinks(folder); err == nil && real != starts[0] {
		starts = append(starts, real)
	}
	for _, start := range starts {
		for dir := start; ; dir = filepath.Dir(dir) {
			out = append(out, filepath.Join(dir, ".codex", "config.toml"))
			if filepath.Dir(dir) == dir {
				break
			}
		}
	}
	return out
}

// topLevelKey says a TOML file sets key before its first table header. A
// missing or unreadable file sets nothing.
func topLevelKey(path, key string) bool {
	b, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			return false
		}
		k, _, ok := strings.Cut(line, "=")
		if ok && strings.Trim(strings.TrimSpace(k), `"'`) == key {
			return true
		}
	}
	return false
}

// tomlString quotes s as a TOML basic string, for a codex -c value, which
// codex reads as TOML. A JSON string is one: TOML takes the same escapes,
// \uXXXX among them.
func tomlString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// codexSandbox is the value of codex's --sandbox for a turn: read-only when
// read_only is true, else workspace-write, which lets codex write in the
// turn's folder (and its temporary folders) and nowhere else (codex-cli
// 0.164.0, `codex exec --help`). danger-full-access is used only inside
// AgentBus's wall (Turn.InWall).
func codexSandbox(readOnly bool) string {
	if readOnly {
		return "read-only"
	}
	return "workspace-write"
}

// codexNetwork turns on network access in codex's workspace-write sandbox,
// which has it off by default. Without it a codex turn could not reach the
// service with its turn token: curl exited 7 (acceptance soak, 2026-11-06,
// item 2). The key is the [sandbox_workspace_write] table's network_access
// (codex-cli 0.164.0). A read-only sandbox (edit = "none") never gets it.
func codexNetwork() []string {
	return []string{"-c", "sandbox_workspace_write.network_access=true"}
}
