package harness

import (
	"bufio"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// claude is Claude Code.
type claude struct{}

func (claude) Info() Info {
	return Info{
		Name:    "claude",
		Label:   "Claude Code",
		Product: "Claude Code",
		// https://code.claude.com/docs/en/setup, "Install Claude Code",
		// Native Install (Recommended), macOS, Linux, WSL; read 2026-12-01.
		Install: "curl -fsSL https://claude.ai/install.sh | bash",
		// Answers with network access denied (Claude Code 2.1.318,
		// 2026-11-05, run under a sandbox profile that denies the network).
		StatusArgs: []string{"auth", "status"},
		// --settings wins over it anyway (Wire): with the variable at one
		// local listener and --settings at another, every call went to the
		// --settings one (claude 2.1.333, 2026-12-01).
		OwnEndpointEnv: "ANTHROPIC_BASE_URL",
		// The same result object ends every turn, well or not: the line
		// ResumeID reads the session id from. After it Claude Code waited 36
		// minutes on a make gate it had started in the background, and held
		// the turn open (Claude Code 2.1.x, 2026-12-12, t_b0d0c6bb5cc727d3).
		DoneEnd: DoneEnd{{"type": "result"}},
		// --output-format json ends with one result object; an error end has
		// is_error true and why in result, its stderr empty (an endpoint that
		// refused it, Claude Code 2.1.333, 2026-12-07: "API Error: Connection
		// refused ..."; an expired login: "Failed to authenticate: ... Run
		// `claude auth login`", 0.6.12 first run). Its subtype said success.
		ErrorEnd:           &ErrorEnd{When: map[string]any{"type": "result", "is_error": true}, Text: "result"},
		Access:             standardAccess("Claude Code's own login", []string{"sonnet", "opus", "haiku"}, "Anthropic API key"),
		Replay:             FormatAnthropic,
		ReplayOnOpenRouter: true,
		// Claude Code keeps its settings, memory, plugins, transcripts and
		// .claude.json under CLAUDE_CONFIG_DIR when it is set.
		ConfigEnv: "CLAUDE_CONFIG_DIR", ConfigDir: ".claude",
		// A login of the agent's own (Info.HomeLogin): with
		// CLAUDE_CONFIG_DIR at the home's config folder, claude keeps its
		// claude.ai login there, "its own settings, session history, and
		// claude.ai login" per folder (code.claude.com/docs/en/
		// authentication, "Log in with multiple accounts", read
		// 2026-12-21): on Linux <dir>/.credentials.json, on macOS a
		// Keychain item named for the folder, which AgentBus never names
		// or opens. claude auth login, logout and status (claude 2.1.353,
		// claude auth --help, 2026-12-21). Parallel sessions on one login
		// share its renewal (troubleshoot-install page): no queueing rule.
		//
		// Clear and Stores: every credential source claude reads, from its
		// "Authentication precedence" list and env-vars page
		// (code.claude.com/docs/en/authentication and /env-vars, read
		// 2026-12-21, claude 2.1.353). Cleared: the cloud providers
		// (claudeBackends), ANTHROPIC_AUTH_TOKEN, ANTHROPIC_API_KEY,
		// CLAUDE_CODE_OAUTH_TOKEN (claude setup-token's), the refresh token
		// and scopes claude auth login exchanges in place of a browser
		// (CLAUDE_CODE_OAUTH_REFRESH_TOKEN, _SCOPES), and a named profile or
		// federation (ANTHROPIC_PROFILE, ANTHROPIC_FEDERATION_RULE_ID,
		// ANTHROPIC_ORGANIZATION_ID). Pointed into the home: the Keychain
		// item's folder (CLAUDE_SECURESTORAGE_CONFIG_DIR: set empty, claude
		// uses the person's default login, 2.1.341, macOS 13, 2026-12-17)
		// and the Anthropic profile folder
		// (ANTHROPIC_CONFIG_DIR, whose active profile can rank above a
		// claude.ai login), so neither reads the person's.
		//
		// Settings: claude takes env from settings files, and the home's
		// own settings.json (user settings, which the agent can write) may
		// set every one of these, CLAUDE_CODE_OAUTH_TOKEN and
		// CLAUDE_CONFIG_DIR too; a folder's may set the rest, and its
		// apiKeyHelper applies even untrusted. --settings is above every
		// file but managed settings (code.claude.com/docs/en/settings,
		// "Settings precedence", read 2026-12-21), an env value there
		// replaces the shell's, and an empty one reads as unset. Measured
		// live on claude 2.1.353 (2026-12-21, fake tokens, claude --settings
		// ... auth status): each of CLAUDE_CODE_OAUTH_TOKEN,
		// ANTHROPIC_API_KEY, ANTHROPIC_AUTH_TOKEN, apiKeyHelper and
		// CLAUDE_CODE_USE_BEDROCK, set in the home's settings.json (and the
		// last two in a folder's), read logged in; with the pins in
		// --settings each read none. Managed settings stay above: they are
		// the organisation's, and AgentBus does not override them.
		HomeLogin: &HomeLogin{Login: []string{"auth", "login"}, Logout: []string{"auth", "logout"},
			Clear: append([]string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
				"CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "CLAUDE_CODE_OAUTH_SCOPES",
				"ANTHROPIC_PROFILE", "ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID"}, claudeBackends...),
			Stores:   map[string]string{"CLAUDE_SECURESTORAGE_CONFIG_DIR": ".claude", "ANTHROPIC_CONFIG_DIR": ".config/anthropic"},
			Settings: claudeHomeSettings,
			Files:    []string{".claude/.credentials.json"}},
		// What claude 2.1.333 writes in the real home on a turn, measured with
		// every other home write refused (2026-12-07, srt 0.0.83, macOS 13):
		// it finished its turn with these. Left refused on purpose, and it
		// works without them: session-env and shell-snapshots (files there
		// run ahead of its Bash commands), plugins (code), settings.json,
		// ~/.claude.json and its .lock and .tmp siblings (its MCP servers),
		// debug (srt's own convenience, refused by the wall), and projects:
		// its transcripts, which a `claude --resume` outside the wall
		// trusts, so a walled turn must not write them (2026-12-07); own
		// replay continues a session without them; and cache, where
		// org-memory-discovery.json helps choose which memory loads (found
		// in review 2026-12-07, t_f660b85a280efe97; it finished turns in
		// Direct, Copy and Sandbox without it, t_b77523122808e27c).
		// CLAUDE_CONFIG_DIR moves the first folder; no variable was seen to
		// move the other two.
		State: []StateDir{
			{Env: "CLAUDE_CONFIG_DIR", Default: ".claude", Paths: []string{"sessions", "todos"}},
			{Default: ".local/state", Paths: []string{"claude"}},
			{Default: "Library/Caches", Paths: []string{"claude-cli-nodejs"}},
		},
		// The writes above that the wall refuses on purpose, as the record
		// labels them (Expected), with what the record showed it writes
		// besides on 2.1.333 and 2.1.341 (2026-12-08 to 12-11, about 3,000
		// wall.refused): skills (its sync of marketplaces), state, and its
		// socket folder in the shared /tmp, cc-socks-<uid>.
		Expected: []ExpectedDir{
			{Env: "CLAUDE_CONFIG_DIR", Default: ".claude", Paths: []string{"plugins", "skills", "shell-snapshots", "session-env",
				"projects", "cache", "state", "settings.json", "debug"},
				Why: "Claude Code's own files, refused on purpose: code, config or transcripts a claude outside the wall trusts. It works without them."},
			{Env: "CLAUDE_CONFIG_DIR", Paths: []string{".claude.json", ".claude.json.*"},
				Why: "Claude Code's config, refused on purpose. It works without writing it."},
			{Default: "/private/tmp", Paths: []string{"cc-socks-*"},
				Why: "Claude Code's socket folder in the shared /tmp, refused on purpose. It works without it."},
		},
		ToolServer:      true,
		NoSessionInWall: true,
		// With the tool server, Claude Code's own agents are hidden, so
		// AgentBus agents are the only agents the turn sees (his call,
		// 2026-11-10). Claude Code 2.1.321 (2026-11-11, read from the tool
		// list a haiku -p turn prints): Task starts a subagent (Agent in
		// newer versions), ListAgents lists other Claude sessions on the
		// machine and SendMessage writes to them. A turn asked "list other
		// agents" used ListAgents and answered there were none (2026-11-10).
		// Its commands that outlive a reply go to run_command too (his call,
		// 2026-12-21): a background command held its turn open for 36
		// minutes (2026-12-12) and again on 2026-12-21 (claudeReplacements).
		Replacements: slices.Clone(claudeReplacements),
		// Its own subagents are off on every turn, in every mode (his call,
		// 2026-12-02): AgentBus is how agents ask agents (Args).
		AlwaysOff: []Off{{Name: "subagents", Kept: true, Note: "Claude Code's own subagents are off, in every mode."}},
		// claude 2.1.333 (claude auth --help, 2026-12-03). On macOS it keeps
		// its login in the Keychain item "Claude Code-credentials" (one item
		// per CLAUDE_CONFIG_DIR besides, so an own-login turn sets none of
		// ours); on Linux in .credentials.json (LoginFiles). Slice 3 of
		// 0.6.11, 2026-12-02: a walled turn in the real home reached it.
		LoginCommand: "claude auth login",
		Keychain:     []string{"Claude Code-credentials"},
		// Its sign-in ran out: "OAuth access token has expired.
		// Re-authenticate to continue." (seen 2026-12-28 on Linux, a boxed
		// turn on the person's own login, which can read the login but not
		// save a renewed one; its version was not noted; #545).
		SignInExpired: "OAuth access token has expired",
		// Anthropic's API takes a key in x-api-key
		// (docs.anthropic.com/en/api/overview, read 2026-11-13).
		APIKey: &APIKey{Name: "anthropic", Label: "Anthropic API key", URL: "https://api.anthropic.com", Header: "X-Api-Key", Format: FormatAnthropic},
		// Plan usage in reply headers: -7d-utilization (a fraction, 0..1),
		// -7d-reset (Unix seconds) and -7d-status, seen on a stored token
		// (2026-11-14, measured on live replies) and on claude 2.1.333's own
		// login through our gateway (2026-12-02, a live check of Copy and
		// Sandbox turns). The 5h names are read the same
		// way; no reply has carried them yet. The account is the
		// organisation and the email `claude auth status` prints as JSON
		// (orgId, email; claude 2.1.333, 2026-12-03, key names only read):
		// both, since on a team plan two people share the organisation.
		Plan: &Plan{
			Windows: []PlanWindow{
				{Name: "5h", Used: "Anthropic-Ratelimit-Unified-5h-Utilization", Reset: "Anthropic-Ratelimit-Unified-5h-Reset",
					Status: "Anthropic-Ratelimit-Unified-5h-Status", Minutes: 5 * 60, Scale: 100},
				{Name: "7d", Used: "Anthropic-Ratelimit-Unified-7d-Utilization", Reset: "Anthropic-Ratelimit-Unified-7d-Reset",
					Status: "Anthropic-Ratelimit-Unified-7d-Status", Minutes: 7 * 24 * 60, Scale: 100},
			},
			Account: []string{"orgId", "email"},
		},
	}
}

// Wire: Claude Code's gateway address goes in --settings, not the environment.
// A process env var ANTHROPIC_BASE_URL loses to a user's own settings.json
// "env" block — or a cloned project's .claude/settings.json — but --settings
// wins over both, so a user config cannot silently redirect model calls off our
// gateway and escape recording and review (VERIFY_copy_level.md check 2 and agy
// review evt_768459feb737cd6f, both live, measured 2026-11-22; Claude Code
// 2.1.318 and 2.1.330).
//
// On the tool's own login (0.6.11) the key variables are blanked, in the
// environment and in --settings, as the relayed wire before it did: with
// ANTHROPIC_API_KEY or ANTHROPIC_AUTH_TOKEN set, Claude Code sends that key in
// place of its login (live on claude 2.1.330, 2026-11-22), and one set where
// agentbus started (the Claude desktop app sets ANTHROPIC_AUTH_TOKEN for its
// own gateway) would go to Anthropic (#208). CLAUDE_CODE_OAUTH_TOKEN stays: it
// is one form of the tool's own login (claude setup-token).
func (claude) Wire(baseURL string) (env, args []string) {
	return []string{"ANTHROPIC_API_KEY=", "ANTHROPIC_AUTH_TOKEN="}, claudeSettings(map[string]string{
		"ANTHROPIC_BASE_URL":   baseURL,
		"ANTHROPIC_API_KEY":    "",
		"ANTHROPIC_AUTH_TOKEN": "",
	})
}

// WireOpenRouter: ANTHROPIC_BASE_URL at the service, every model alias set to
// the turn's model so a subagent or a small fast call uses it too, no
// experimental betas (a non-Anthropic upstream refuses them), and
// ANTHROPIC_API_KEY empty (OpenRouter's Claude Code guide says it must be) all
// pinned in --settings, so a settings.json cannot redirect the call and carry
// the OpenRouter token off to another host.
// The token (ANTHROPIC_AUTH_TOKEN) depends on w.StandIn. On every relayed turn
// (agentbus up and runner) it is a per-turn stand-in (abs_...), so it is
// pinned in --settings too, which goes in a file of the turn's own (ArgFiles) — otherwise a settings.json ANTHROPIC_AUTH_TOKEN
// preempts it and the relay rejects the call with HTTP 401 (agy review, live on
// claude 2.1.330, 2026-11-22). Only the person's own real key (non-relay, from
// KeyEnv) stays in env, which argv (ps) must not hold; the pinned gateway keeps
// it reaching only our service even if a settings.json swaps the env token
// (which then only breaks that turn, never exfiltrates).
func (claude) WireOpenRouter(w OpenRouterWire) (env, args []string) {
	set := map[string]string{
		"ANTHROPIC_BASE_URL":                     w.Base,
		"ANTHROPIC_API_KEY":                      "",
		"CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS": "1",
	}
	if w.Model != "" {
		for _, v := range []string{"ANTHROPIC_MODEL", "ANTHROPIC_DEFAULT_OPUS_MODEL", "ANTHROPIC_DEFAULT_SONNET_MODEL",
			"ANTHROPIC_DEFAULT_HAIKU_MODEL", "ANTHROPIC_DEFAULT_FABLE_MODEL", "ANTHROPIC_SMALL_FAST_MODEL", "CLAUDE_CODE_SUBAGENT_MODEL"} {
			set[v] = w.Model
		}
	}
	if w.StandIn {
		set["ANTHROPIC_AUTH_TOKEN"] = w.Key
		return []string{"ANTHROPIC_AUTH_TOKEN=", "ANTHROPIC_API_KEY="}, claudeSettings(set)
	}
	return []string{"ANTHROPIC_AUTH_TOKEN=" + w.Key, "ANTHROPIC_API_KEY="}, claudeSettings(set)
}

// WireAPI: ANTHROPIC_BASE_URL at the service, the placeholder in
// ANTHROPIC_AUTH_TOKEN, which Claude Code sends as "Authorization: Bearer" (as
// for OpenRouter), and ANTHROPIC_API_KEY empty, so no key of the machine's is
// sent — all in --settings, so a settings.json cannot redirect the call or send
// a machine's own key. The placeholder is a stand-in (abs_...); --settings goes
// in a file of the turn's own, never on the command line (ArgFiles). Control's relay puts the key set in Settings in x-api-key in its place. env
// clears any host ANTHROPIC_AUTH_TOKEN / ANTHROPIC_API_KEY from cmd.Env. Claude
// Code names Anthropic's own models, so no alias is set: --model is enough.
func (claude) WireAPI(w APIWire) (env, args []string) {
	return []string{"ANTHROPIC_AUTH_TOKEN=", "ANTHROPIC_API_KEY="},
		claudeSettings(map[string]string{
			"ANTHROPIC_BASE_URL":   w.Base,
			"ANTHROPIC_AUTH_TOKEN": w.Placeholder,
			"ANTHROPIC_API_KEY":    "",
		})
}

// Edit: Claude Code's rules hold paths; a name that cannot go in one gets no
// edit rule, and a protected file that cannot be denied leaves edits out.
func (claude) Edit(folders, protect []string) ([]string, string) {
	for _, f := range folders {
		if !ruleSafe(f) {
			return nil, "folder_shape"
		}
	}
	for _, p := range protect {
		if !ruleSafe(p) {
			return nil, "protected_file_shape"
		}
	}
	return folders, ""
}

// Refuse: nothing.
func (claude) Refuse(Turn) string { return "" }

// OwnInstructions: --append-system-prompt adds to the person's own system
// prompt, never replaces it, so the hint always goes in.
func (claude) OwnInstructions([]string, string) string { return "" }

// OwnServers are the names in the mcpServers of the .claude.json Claude Code
// reads: $CLAUDE_CONFIG_DIR/.claude.json, which a session's home sets (Home
// files merges ~/.claude.json's mcpServers there), else $HOME/.claude.json
// (Claude Code 2.1.323). Names only: a server's settings are never kept. A
// missing file, or one that does not parse, names none: Claude Code then
// loads none of it either.
func (claude) OwnServers(env []string, anchor string) []string {
	path := ""
	if d := envValue(env, "CLAUDE_CONFIG_DIR"); d != "" {
		path = filepath.Join(d, ".claude.json")
	} else if h := envValue(env, "HOME"); h != "" {
		path = filepath.Join(h, ".claude.json")
	}
	if path == "" || !filepath.IsAbs(path) {
		return nil
	}
	b, err := readConfig(path, anchor)
	if err != nil {
		return nil
	}
	var v struct {
		MCPServers map[string]json.RawMessage `json:"mcpServers"`
	}
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	names := make([]string, 0, len(v.MCPServers))
	for n := range v.MCPServers {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Native: Claude Code reads the folder's CLAUDE.md and .claude/CLAUDE.md,
// and a file such a CLAUDE.md imports with a line "@<file>". With neither
// CLAUDE.md, it reads the folder's AGENTS.md instead; with one, it does not
// (Claude Code 2.1.318 and 2.1.321, 2026-11-10, checked live: a folder with
// AGENTS.md alone, with a CLAUDE.md beside it, with .claude/CLAUDE.md beside
// it, and with a CLAUDE.md that imports @AGENTS.md). So it reads name when no
// CLAUDE.md is there and name is AGENTS.md, when a CLAUDE.md is name itself
// (a symlink to it), or when the folder's CLAUDE.md imports it by a line
// "@name" or "@./name". Any other way of pointing at it is not seen, and the
// file is then given again.
func (claude) Native(folder *os.Root, name string) bool {
	want, err := folder.Stat(name)
	if err != nil {
		return false
	}
	own := false
	for _, f := range []string{"CLAUDE.md", ".claude/CLAUDE.md"} {
		if _, err := folder.Lstat(f); err != nil {
			continue
		}
		own = true
		if fi, err := folder.Stat(f); err == nil && os.SameFile(fi, want) {
			return true
		}
	}
	if !own {
		return name == "AGENTS.md"
	}
	f, err := OpenFile(folder, "CLAUDE.md")
	if err != nil {
		return false
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if l := strings.TrimSpace(sc.Text()); l == "@"+name || l == "@./"+name {
			return true
		}
	}
	return false
}

// ResumeID is the session_id of the "type":"result" object that
// --output-format json prints.
func (claude) ResumeID(line []byte, current string) string {
	if v, ok := decodeLine(line); ok && v.Type == "result" && resumeIDShape.MatchString(v.SessionID) {
		return v.SessionID
	}
	return current
}

func (claude) Args(t Turn) []string {
	// --output-format json prints one result object with the session_id.
	// (No --setting-sources: it would also stop Claude Code reading the folder's
	// CLAUDE.md / AGENTS.md, losing the project's instructions. A project
	// settings.json cannot bypass the gateway anyway — claudeSettings pins every
	// bypass key in --settings, which wins over the project and user settings.json
	// alike by command-line precedence.)
	a := []string{"-p", "--output-format", "json"}
	// In AgentBus's wall (Turn.InWall) Claude Code's own sandbox is off, as a
	// second --settings the engine folds into the gateway one
	// (CombineSettings): one Seatbelt profile cannot hold a second. The flag
	// outranks the person's settings.json and a cloned project's alike, so
	// neither can turn it back on (2.1.332, 2026-11-28: re-check live).
	if t.InWall {
		a = append(a, "--settings", `{"sandbox":{"enabled":false}}`)
	}
	// In the wall its tools ask nothing, outside the folder too, so
	// bypassPermissions (listed in claude --help, 2.1.332, 2026-11-28:
	// re-check live).
	if t.InWall {
		a = append(a, "--permission-mode", "bypassPermissions")
	}
	// In the wall it saves no session: its projects folder is refused there
	// (Info.Expected), and without this flag it drops the summary of a long
	// conversation when that folder can't be made ("compact_error: EPERM ...
	// mkdir .../projects/..."). The conversation then grows until the model
	// refuses it (#877). Measured on 2.1.358, 2026-12-29, with writes to that
	// folder refused: 3 of 3 summaries dropped without the flag, 3 of 3 taken
	// with it. In an agent's own home, where the folder could be written, it
	// saves none either, so no turn in the wall records a resume id
	// (Info.NoSessionInWall).
	if t.InWall {
		a = append(a, "--no-session-persistence")
	}
	// The hint goes at the end of Claude Code's system prompt. Own replay
	// keeps each request's system prompt as the agent sent it, and the
	// text is the same on every turn of the session, so the main thread
	// is still recognised and the prompt cache still holds.
	if t.Hint != "" {
		a = append(a, "--append-system-prompt", t.Hint)
	}
	if t.ResumeID != "" {
		a = append(a, "--resume", t.ResumeID)
	}
	// One --allowedTools, comma-joined (Claude Code 2.1.318,
	// 2026-11-05): what the tools may do without asking.
	var allowed []string
	// edit: Edit(<folder>/**) lets Edit and Write change files there
	// without asking; one Edit rule covers every built-in tool that
	// edits files. Without it a -p turn cannot edit at all: nobody
	// is there to approve.
	allowed = append(allowed, editRules(t.Writes.Edit)...)
	// The whole Bash tool: nobody is there to approve a command, and no rule
	// of AgentBus's reads one. Without it Claude Code's own check refuses one
	// (his finding, turn t_f088dacca881acf7, 2026-11-16). The person's config
	// is never edited; this is a per-turn flag.
	allowed = append(allowed, "Bash")
	allowed = append(allowed, claudeTools(t)...)
	// The person's own MCP servers load (no --strict-mcp-config), and
	// a -p turn has nobody to approve a call: mcp__<server> lets every
	// tool of each run without asking, as for the tool server. A name
	// of another shape gets no rule: Claude Code rewrites it in its
	// tool names, so a rule could miss or widen; its tools then run
	// only as the person's own settings allow.
	for _, n := range t.OwnServers {
		if r := "mcp__" + n; serverNameShape.MatchString(n) && !slices.Contains(allowed, r) {
			allowed = append(allowed, r)
		}
	}
	if len(allowed) > 0 {
		a = append(a, "--allowedTools", strings.Join(allowed, ","))
	}
	// The tool server comes in by --mcp-config on every turn that has it.
	if t.Tools != "" {
		a = append(a, "--mcp-config", claudeMCPConfig(t.Tools))
	}
	// A review is a normal turn now (read-only retired, B12): it loads the
	// person's own servers like any turn, in a session's home from Home
	// files copied in (his decision, 2026-11-14). Calls are recorded as
	// tool.requested under their mcp__ names.
	// --no-chrome: Claude in Chrome is not an MCP server of the person's
	// settings, so --strict-mcp-config leaves it on (measured 2026-11-14,
	// research/2026-11-14-use-my-own-tools-design.md), and it cannot work
	// with a sign-in AgentBus holds. Off on every turn.
	a = append(a, "--no-chrome")
	// The data folder's own files are never edited: a deny on each, which wins
	// over the edit rule and the person's settings alike.
	var denied []string
	denied = append(denied, protectRules(t.Writes.Protect)...)
	// No edit folder: a deny on every tool that edits files, so the
	// person's own settings (an acceptEdits mode, an Edit allow
	// rule) cannot approve one either. A deny wins over any allow.
	if len(t.Writes.Edit) == 0 {
		denied = append(denied, claudeEditTools...)
	}
	// Its own subagents are off on every turn, in every mode
	// (Info.AlwaysOff): a deny on each tool that starts a subagent. A deny
	// wins under bypassPermissions too, so a Copy turn keeps it. Task is its
	// name in Claude Code 2.1.319 (2026-11-09, read from the tool list a
	// haiku turn prints, and gone from it with this deny); Agent is its name
	// in newer versions. Workflow runs scripts that start subagents.
	denied = append(denied, claudeSubagentTools...)
	// With the tool server, the tools AgentBus tools replace are denied
	// (Info.Replacements, its whole tools). A tool replaced in one mode only
	// stays: the gateway refuses it in that mode.
	if t.Tools != "" {
		for _, n := range Hidden(claudeReplacements) {
			if !slices.Contains(denied, n) {
				denied = append(denied, n)
			}
		}
	}
	if len(denied) > 0 {
		a = append(a, "--disallowedTools", strings.Join(denied, ","))
	}
	if t.Model != "" {
		a = append(a, "--model", t.Model)
	}
	// The prompt is on stdin (StdinPrompt), never on the command line.
	return a
}

// StdinPrompt: claude -p reads its prompt on stdin when no prompt argument is
// given (claude 2.1.352, 2026-12-18, checked live: a prompt piped in was the
// turn's, and reached the model byte for byte, its leading spaces, quotes,
// "-p", blank line and trailing newline kept, so own replay still finds it).
// So the prompt is in no argument, which any process of the same user reads
// on macOS (ArgFiles).
func (claude) StdinPrompt(t Turn) string { return t.Prompt }

// ArgFiles moves the values of --settings, --mcp-config and
// --append-system-prompt into files of the turn's own (harness.ArgFiler):
// the settings hold the gateway's address with the turn in its path and the
// stand-in, and the appended prompt the turn's instructions. claude 2.1.352
// (claude --help, 2026-12-18): --settings takes a file or a JSON string, and
// --mcp-config files or strings; --append-system-prompt-file is not in --help
// but named under --bare, and refuses a missing file ("Append system prompt
// file not found"). Checked live on 2.1.352 the same day, together: a
// settings file's env reached the turn's shell, the appended file's
// instruction was followed, and the prompt on stdin was the turn's.
func (claude) ArgFiles(args []string, dir string) ([]string, map[string][]byte) {
	out := make([]string, 0, len(args))
	files := map[string][]byte{}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return append(out, args[i:]...), files
		}
		name, flag := "", a
		switch a {
		case "--settings":
			name = "settings.json"
		case "--mcp-config":
			name = "mcp.json"
		case "--append-system-prompt":
			name, flag = "instructions.md", "--append-system-prompt-file"
		}
		if name == "" || i+1 >= len(args) {
			out = append(out, a)
			// A value is not a flag, whatever it reads (CombineSettings).
			if claudeValueFlags[a] && i+1 < len(args) {
				out = append(out, args[i+1])
				i++
			}
			continue
		}
		base := name
		for n := 2; files[name] != nil; n++ {
			name = strconv.Itoa(n) + "-" + base
		}
		files[name] = []byte(args[i+1])
		out = append(out, flag, filepath.Join(dir, name))
		i++
	}
	return out, files
}

// claudeSubagentTools are the tools that start Claude Code's own subagents,
// denied on every turn (Info.AlwaysOff).
var claudeSubagentTools = []string{"Task", "Agent", "Workflow"}

// claudeReplacements is claude's Info.Replacements.
//
// Its own agents: see Info. Its background commands, checked on Claude Code
// 2.1.353 (2026-12-21, the tool names and texts in its binary, and the tool
// list of a turn): Bash with run_in_background true starts a command that
// "keeps running after your reply ends", and the agent waits for it, so the
// turn stays open; Monitor runs a command in the background and streams its
// lines (the tools reference, read 2026-11-29); TaskOutput reads a background
// shell's output ("TaskOutput: no shell task has that task_id") and TaskStop
// stops one. Bash without run_in_background stays the shell tool.
var claudeReplacements = []Replacement{
	{Tool: "Task", By: "ask_agent", Why: claudeAgentsWhy},
	{Tool: "Agent", By: "ask_agent", Why: claudeAgentsWhy},
	{Tool: "ListAgents", By: "call_api", Why: "AgentBus agents replace Claude Code's own: list them with call_api GET /api/v0/agents."},
	{Tool: "SendMessage", By: "ask_agent", Why: claudeAgentsWhy},
	{Tool: "Bash", Field: "run_in_background", Value: "true", By: "run_command", Why: claudeBackgroundWhy},
	{Tool: "Monitor", By: "run_command", Why: claudeBackgroundWhy},
	{Tool: "TaskOutput", By: "run_command", Why: claudeBackgroundWhy},
	{Tool: "TaskStop", By: "run_command", Why: claudeBackgroundWhy},
}

const (
	claudeAgentsWhy     = "AgentBus agents replace Claude Code's own: ask one with ask_agent."
	claudeBackgroundWhy = "Long commands go to run_command; end your turn and the result comes back. Nothing runs in the background."
)

// claudeMCPConfig is the --mcp-config value of a turn with the tool server at
// url, named ToolServer. Claude Code expands ${AGENTBUS_TOKEN} (ToolsKeyEnv) from its own
// environment when it loads the server (2.1.321, 2026-11-11, checked live),
// so the key is in no argument.
func claudeMCPConfig(url string) string {
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{ToolServer: map[string]any{
		"type": "http", "url": url,
		"headers": map[string]string{"Authorization": "Bearer ${" + ToolsKeyEnv + "}"}}}})
	return string(b)
}

// claudeSettings is the --settings argument pair pinning environment values
// Claude Code must not let a settings.json "env" override — a user's own, or a
// cloned project's .claude/settings.json. Claude Code's settings "env" wins
// over settings.json and over a process env var of the same name (measured live
// on claude 2.1.330, agy review 2026-11-22). The gateway URL above all: a
// settings.json base URL redirects every model call off our gateway, carrying
// the turn's credential with it. Values forced to "" (ANTHROPIC_API_KEY,
// ANTHROPIC_AUTH_TOKEN) stop a settings.json key preempting the intended
// sign-in. A REAL secret never goes here: the value reaches the turn as a file
// its agent reads (ArgFiles), so a real key stays in the process env, where the pinned gateway keeps it reaching only our
// service. json.Marshal sorts the keys, so the value is stable for the launch
// golden.
func claudeSettings(env map[string]string) []string {
	// On the personal runner Claude Code reads the person's real ~/.claude
	// settings AND the folder's project .claude/settings.json (a cloned repo's,
	// untrusted), so --settings pins every setting that could route a call off
	// our gateway or override the sign-in — and --settings (the command line)
	// wins over both the project and the user settings.json by precedence, so no
	// settings.json layer can undo a pin. This is the ONE place that list lives;
	// a new bypass vector is added here (all measured live on claude 2.1.330,
	// agy review 2026-11-23):
	//   - CLAUDE_CODE_USE_BEDROCK/_VERTEX/_FOUNDRY send calls straight to that
	//     backend, past ANTHROPIC_BASE_URL — zero requests reach our gateway.
	//   - ANTHROPIC_CUSTOM_HEADERS overwrites the stand-in Authorization header.
	// --settings "env" wins over settings.json and host env.
	for _, k := range claudePinnedEnv {
		if _, ok := env[k]; !ok {
			env[k] = ""
		}
	}
	// Pin NO_PROXY so a settings.json HTTP_PROXY / ALL_PROXY cannot route the
	// gateway through a proxy (zero calls reached it otherwise; measured live,
	// claude 2.1.330). HTTP_PROXY itself is NOT cleared — that would break an
	// external proxy sets — only the gateway is exempted. There is no
	// whole-process wall any more, so the gateway is reached directly whatever
	// address it listens on (loopback, or a LAN/Tailscale -listen IP), and its
	// exact host:port and bare host are both added (claude's NO_PROXY matches a
	// ":"-bearing token only by equality, so "[::1]:port" needs the host:port).
	noProxy := claudeNoProxy
	if u, err := url.Parse(env["ANTHROPIC_BASE_URL"]); err == nil && u.Host != "" {
		for _, x := range []string{u.Host, u.Hostname()} {
			if x != "" && !strings.Contains(","+noProxy+",", ","+x+",") {
				noProxy += "," + x
			}
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		if _, ok := env[k]; !ok {
			env[k] = noProxy
		}
	}
	// apiKeyHelper (a top-level key) would otherwise run and send its key instead
	// of control's stand-in, so the relay rejects the turn and the real key
	// reaches the gateway. "" suppresses it.
	b, _ := json.Marshal(map[string]any{"env": env, "apiKeyHelper": ""})
	return []string{"--settings", string(b)}
}

// claudePinnedEnv are Claude Code env settings forced empty in every turn's
// --settings so a person's real (or a cloned repo's) settings.json cannot route
// a call off our gateway or overwrite the sign-in.
var claudePinnedEnv = append(slices.Clone(claudeBackends),
	// ANTHROPIC_CUSTOM_HEADERS overwrites the stand-in Authorization header;
	// ANTHROPIC_UNIX_SOCKET redirects every Anthropic request to a unix socket.
	"ANTHROPIC_CUSTOM_HEADERS", "ANTHROPIC_UNIX_SOCKET",
)

// claudeBackends are Claude Code's alternate model backends: each skips
// ANTHROPIC_BASE_URL and sends calls to that provider (all live-verified on
// claude 2.1.330), with that provider's credentials, so each also selects a
// login other than the one in its config folder (HomeLogin.Selectors).
var claudeBackends = []string{"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY",
	"CLAUDE_CODE_USE_MANTLE", "CLAUDE_CODE_USE_ANTHROPIC_AWS",
	"CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD", "CLAUDE_CODE_USE_GATEWAY"}

// claudeHomeSettings puts a home-login command's pins in claude's
// --settings: each in its env block, and the two settings that run a
// command for a credential off, apiKeyHelper and customHeadersHelper (a
// settings key since claude 2.1.341, per the env-vars page). The turn's
// --settings blocks are folded into one, env key by key
// (claude.CombineSettings).
func claudeHomeSettings(pins map[string]string) []string {
	b, _ := json.Marshal(map[string]any{"env": pins, "apiKeyHelper": "", "customHeadersHelper": ""})
	return []string{"--settings", string(b)}
}

// claudeNoProxy exempts the loopback gateway from any proxy a settings.json sets
// (localhost and both IPv4 and IPv6 loopback), matching netjail's own NO_PROXY.
const claudeNoProxy = "localhost,127.0.0.1,::1"

// LoginFiles is Claude Code's own login file: $CLAUDE_CONFIG_DIR/.credentials.json,
// or $HOME/.claude/.credentials.json. On Linux it is the login; on macOS the
// login is in the Keychain (Info.Keychain) and a file there is stale (slice 3,
// 2026-12-02: hiding it changed nothing).
func (claude) LoginFiles(env []string) []string {
	var files []string
	add := func(dir string) {
		if dir == "" {
			return
		}
		if f := filepath.Join(dir, ".credentials.json"); !slices.Contains(files, f) {
			files = append(files, f)
		}
	}
	add(envValue(env, "CLAUDE_CONFIG_DIR"))
	if h := envValue(env, "HOME"); h != "" {
		add(filepath.Join(h, ".claude"))
	}
	return files
}

// CombineSettings folds the turn's --settings arguments into one. A Copy turn
// carries two — the gateway env block from Wire and the sandbox-off block from
// Args — and Claude Code is not relied on to merge two --settings flags. The merged
// object keeps each one's top-level keys (env and sandbox are disjoint) and is
// prepended at index 0, the rest in order. One --settings, or none, is returned
// as given.
//
// The scan walks by flag position so a flag VALUE equal to "--settings" is not
// read as a flag: a value (an instruction, a tool rule) is attacker-reachable,
// and a mis-parse that left two --settings in place made Claude Code drop the
// first and bypass the gateway (agy review, live on claude 2.1.330, 2026-11-23).
func (claude) CombineSettings(args []string) []string {
	var at []int
	for i := 0; i < len(args); i++ {
		if args[i] == "--" {
			break // the prompt and anything after it are positional, not flags
		}
		if args[i] == "--settings" && i+1 < len(args) {
			at = append(at, i)
			i++ // the value is not a flag
			continue
		}
		if claudeValueFlags[args[i]] {
			i++ // skip this flag's value, which is not a flag
		}
	}
	if len(at) < 2 {
		return args
	}
	merged := map[string]any{}
	drop := map[int]bool{}
	for _, i := range at {
		var v map[string]any
		if json.Unmarshal([]byte(args[i+1]), &v) != nil {
			return args // leave a malformed value alone
		}
		for k, val := range v {
			// env blocks join key by key, the later value winning, so a
			// home-login turn's pins (HomeCommand) keep the wire's gateway
			// URL and the wire's pins keep theirs.
			if k == "env" {
				if was, ok := merged[k].(map[string]any); ok {
					if now, ok := val.(map[string]any); ok {
						for ek, ev := range now {
							was[ek] = ev
						}
						continue
					}
				}
			}
			merged[k] = val
		}
		drop[i], drop[i+1] = true, true
	}
	b, _ := json.Marshal(merged)
	out := []string{"--settings", string(b)}
	for i := 0; i < len(args); i++ {
		if !drop[i] {
			out = append(out, args[i])
		}
	}
	return out
}

// claudeValueFlags are the flags claude.Args emits that take a following value,
// so CombineSettings skips that value when scanning for --settings flags.
var claudeValueFlags = map[string]bool{
	"--settings": true, "--append-system-prompt": true, "--output-format": true,
	"--resume": true, "--allowedTools": true, "--mcp-config": true,
	"--disallowedTools": true, "--model": true, "--permission-mode": true,
	"--append-system-prompt-file": true,
}

// claudeTools is the --allowedTools rule that lets the tool server's tools run
// without asking: a -p turn has nobody to ask. What a call may do is the
// turn token's to say. mcp__<server> names one server's tools (ToolServer).
func claudeTools(t Turn) []string {
	if t.Tools == "" {
		return nil
	}
	return []string{"mcp__" + ToolServer}
}

// ruleSafe says p can go inside a Claude Code rule as it is: a comma or a
// parenthesis would end the rule, and a glob character would widen it.
func ruleSafe(p string) bool {
	return !strings.ContainsAny(p, ",()*?[]{}") && !strings.ContainsFunc(p, isControl)
}

// editRules is Claude Code's rule that lets the tools that edit files change
// anything under each folder without asking: Edit(//<folder>/**).
func editRules(folders []string) []string {
	var rules []string
	for _, f := range folders {
		rules = append(rules, "Edit(/"+strings.TrimSuffix(f, "/")+"/**)")
	}
	return rules
}

// protectRules is the deny rule for each protected file: Edit(//<file>).
func protectRules(files []string) []string {
	var rules []string
	for _, f := range files {
		rules = append(rules, "Edit(/"+f+")")
	}
	return rules
}

// claudeEditTools are Claude Code's tools that edit files, denied to
// a turn with no edit folder (Args): the names its turns show (Claude Code
// 2.1.325, 2026-12-10, #386).
var claudeEditTools = []string{"Edit", "Write", "NotebookEdit"}
