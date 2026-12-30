package harness

import (
	"encoding/json"
	"math"
	"os"
	"strings"
	"time"
)

// agy is the Antigravity CLI, Google's agent harness for Gemini.
//
// Everything here was measured on agy 1.5.5 on 2026-11-11, signed in with a
// Google account, unless it says otherwise.
type agy struct{}

func (agy) Info() Info {
	return Info{
		Name:    "agy",
		Label:   "Antigravity",
		Product: "the Antigravity CLI",
		// https://antigravity.google/docs/getting-started?tab=cli, macOS /
		// Linux; read 2026-12-01.
		Install: "curl -fsSL https://antigravity.google/cli/install.sh | bash",
		// agy usage --json is its status command (readAgyUsage). It asks
		// Google (loadCodeAssist, then retrieveUserQuotaSummary): 6.5 to 6.8
		// seconds signed in, 1.8 signed out, which asks nothing (agy 1.5.25,
		// 2026-12-07), so it gets a longer timeout than --version.
		StatusArgs:    []string{"usage", "--json"},
		StatusTimeout: 12 * time.Second,
		ReadStatus:    readAgyUsage,
		// agy has no switch that turns its own subagents off: a deny rule on
		// invoke_subagent did not stop one. Its turns run, and each says so
		// on its turn.started (his call, 2026-11-13; Unkept).
		AlwaysOff: []Off{{Name: "subagents", Kept: false, Note: AgySubagentsUnkept}},
		// Where agy sends its Code Assist calls (Wire sets it). On a Gemini
		// key agy called GOOGLE_GEMINI_BASE_URL only, never CLOUD_CODE_URL
		// (agy 1.5.21, 2026-12-01, both at local listeners).
		OwnEndpointEnv: "CLOUD_CODE_URL",
		// Only its own Google login on the turn's machine, or a Gemini API
		// key set in Settings (APIKey).
		// It speaks the Gemini format only, so OpenRouter cannot serve it.
		// --output-format json prints one object; an error end has status
		// ERROR and why in error, while its stderr starts with a sign-in URL
		// (agy 1.5.25, 2026-12-07, no login: "authentication failed or timed
		// out").
		ErrorEnd: &ErrorEnd{When: map[string]any{"status": "ERROR"}, Text: "error"},
		Access: []Access{
			// The names agy models listed on its own login (agy 1.6.1,
			// 2026-12-20, macOS 13, the account then in the Keychain):
			// Gemini Helium and Hydrogen, four levels each. The list is the
			// account's, from Google's fetchAvailableModels: that morning
			// another account in the same Keychain item resolved the same
			// alias to "Gemini Neon (High)". AnyModel lets a person name a
			// model this list lacks; agy refuses one the account does not
			// have ("is not recognized as a known model"). Before: the
			// Hydrogen names only (agy 1.5.21, 2026-12-02).
			{Kind: Subscription, Label: "Antigravity's own login", Models: []string{
				"gemini-helium-low", "gemini-helium-medium", "gemini-helium-high", "gemini-helium-xhigh",
				"gemini-4-hydrogen-low", "gemini-4-hydrogen-medium", "gemini-4-hydrogen-high", "gemini-4-hydrogen-xhigh"}, AnyModel: true},
			{Kind: OpenRouter, Label: "OpenRouter key", Disabled: true, Models: []string{}},
			{Kind: API, Label: "Gemini API key", Models: []string{}, AnyModel: true},
		},
		// The Gemini API takes a key in x-goog-api-key
		// (ai.google.dev/api, read 2026-11-13), and agy sends it there
		// (WireAPI).
		APIKey: &APIKey{Name: "gemini", Label: "Gemini API key", URL: "https://generativelanguage.googleapis.com", Header: "X-Goog-Api-Key", Format: FormatGemini},
		// agy keeps its settings, conversations and sign-in under
		// $HOME/.gemini; no variable moves that folder. A home of its own
		// starts signed out (agy then prints a login link and waits).
		ConfigDir: ".gemini",
		// In a wall agy runs in the session's own home: before every
		// command it rewrites ~/.gemini/antigravity-cli/bin/agentapi, which
		// the person's unwalled agy and its scheduled tasks run later, so the
		// real home can never be let to it. With HOME at a home holding a
		// link to the person's login file it works, and that file is never
		// rewritten: a second run reads it still (agy 1.5.25, 2026-12-07,
		// srt 0.0.83, macOS 13; HOME moves agy's whole folder). On macOS
		// since agy 1.5.29 the login is in the Keychain, reached through the
		// home's Keychains link (agyLoginFile). agy 1.6.1 looks there only
		// when the home holds its empty marker (agyUnifiedSession), so that
		// is linked too.
		WallHome:  true,
		HomeLinks: []string{agyLoginFile, agyUnifiedSession},
		// What the record showed agy try in the person's home on 1.5.x
		// (2026-12-08 to 12-11), refused on purpose (Expected): its
		// self-update check, a file in ~/.local/bin, a folder on PATH; and
		// its own folder, when agy runs outside its session's home (from
		// another turn's shell).
		Expected: []ExpectedDir{
			{Default: ".local/bin", Paths: []string{".update_test*"},
				Why: "agy checking whether it can update itself, refused on purpose: no folder on PATH is writable in the wall. It works without it."},
			{Default: ".gemini", Paths: []string{"antigravity-cli"},
				Why: "agy's own folder in the person's home, refused on purpose: a walled agy keeps its files in the session's own home."},
		},
		// agy has no login command: run agy and it asks for a Google
		// sign-in. On macOS it keeps the login in the Keychain item
		// "gemini"; on Linux in a file under ~/.gemini (slice 3 of 0.6.11,
		// 2026-12-02: the unmodified agy passed Google's eligibility check
		// on its own login, walled in Copy). From agy 1.5.29
		// (self-updated 2026-12-11, macOS 13) the Keychain item is the only
		// place: no login file is left under ~/.gemini, so with no item agy
		// is not logged in (KeychainOnly). agy 1.6.1 (2026-12-20, macOS 13)
		// keeps it in the same item, now with account "antigravity-unified",
		// and also writes an empty file, agyUnifiedSession. It looks in the
		// Keychain only when that file is in its home: a walled turn whose
		// home had the Keychains link but not the file logged "You are not
		// logged into Antigravity" at once, never asked the Keychain, and
		// waited 60 s for a browser sign-in. With the file there, as a link
		// to the person's, agy usage logged "authenticated via keyring" and
		// exited 0; agy left the link and the person's file as they were.
		// So a home without it is not logged in either (KeychainNeeds).
		Keychain:      []string{"gemini"},
		KeychainOnly:  true,
		KeychainNeeds: []string{agyUnifiedSession},
		// agy has no login subcommand: run with no arguments it asks for a
		// Google sign-in ("Launch the CLI without arguments to sign in",
		// agy usage signed out, 1.5.25).
		LoginCommand: "agy",
		// A login of the agent's own (Info.HomeLogin), with HOME at the
		// agent's home, its switch, since agy has no ConfigEnv. Measured on
		// a Linux VM, agy 1.6.1, 2026-12-22:
		//
		//   - agy picks its token storage by whether it sees an SSH session.
		//     With SSH_CONNECTION, SSH_CLIENT or SSH_TTY set and not empty
		//     it logs "Using file-based token storage because SSH session
		//     detected"; with them unset or empty it logs "Failed to load
		//     stored token from keyring, falling back to file" and uses a
		//     file. So a sign-in over SSH and a turn without SSH must see
		//     the same: the three are cleared on the turn, the probe and the
		//     line (HomeLoginLine), never set.
		//   - A sign-in run as env -u SSH_CONNECTION -u SSH_CLIENT -u
		//     SSH_TTY DBUS_SESSION_BUS_ADDRESS=disabled: HOME=<home> agy
		//     wrote the login to <home>/.gemini/antigravity-cli/antigravity-
		//     oauth-token-unified (Files), and <home>/.config/antigravity/
		//     credential-user-scope.
		//   - agy usage --json with HOME=<home> then read it (SUCCESS), from
		//     a shell with no SSH variables and from a systemd user service
		//     (the runner's way), with D-Bus on and with it disabled. D-Bus
		//     does not matter for reading, so it is not set.
		//   - A login the person made over SSH in their own home (12-20) was
		//     not read by a run without SSH variables. Cause not known.
		//
		// On macOS (agy 1.6.1, macOS 13.0.1, 2026-12-19, DESIGN_login_
		// folders 6a): with HOME at a new home agy could not reach the login
		// Keychain, timed out saving there after 5 s, and wrote the same
		// file in the home; the person's Keychain item was left as it was.
		// So the home holds nothing of the person's login: no HomeLinks and
		// no Keychains link go into an agent's home.
		//
		// No login subcommand: run with no arguments agy asks for a Google
		// sign-in (LoginCommand). No sign-out command. Clear: the SSH
		// variables, GEMINI_API_KEY, the one credential agy was seen to read
		// from its environment (WireAPI), and the variables Google's own
		// clients read a credential or a Vertex AI project from
		// (GOOGLE_API_KEY, GOOGLE_APPLICATION_CREDENTIALS,
		// GOOGLE_GENAI_USE_VERTEXAI, GOOGLE_CLOUD_PROJECT,
		// GOOGLE_CLOUD_LOCATION). Those are not measured on agy: clearing a
		// variable needs no measurement, since agy runs as it would on a
		// machine that never set it (2026-12-22). Set: D-Bus off
		// (DBUS_SESSION_BUS_ADDRESS=disabled:, as WireKeyModels sets it), so
		// a Linux machine with a keyring never stores the home's login
		// there, where the file check (Files) cannot see it; reading did not
		// need it either way (above).
		HomeLogin: &HomeLogin{
			Clear: []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "GEMINI_API_KEY",
				"GOOGLE_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "GOOGLE_GENAI_USE_VERTEXAI", "GOOGLE_CLOUD_PROJECT", "GOOGLE_CLOUD_LOCATION"},
			Set:   map[string]string{"DBUS_SESSION_BUS_ADDRESS": "disabled:"},
			Files: []string{agyHomeLoginFile}},
		// A Connect before 0.6.11 kept agy's home in control's
		// subscriptions folder under this name. Nothing reads or removes
		// it, and no turn edits it.
		Leftover: "agy-home",
		// Plan usage is the body of its startup call
		// retrieveUserQuotaSummary, buckets of a fraction left (agy 1.5.21,
		// read on its own login 2026-12-02, research/2026-12-02-slice3-own-
		// login-live-checks.md), and the same buckets its status command
		// prints (readAgyUsage). Its status output names no account, so
		// readings are keyed by machine. The gateway records its calls
		// under the gemini adapter's vendor.
		Plan: &Plan{Quota: &PlanQuota{Path: "/v1internal:retrieveUserQuotaSummary", Format: QuotaBuckets}, Vendor: "gemini"},
		// The tool server comes in as an MCP server of a folder of the
		// turn's own, added to its workspace (ToolsFiles, Args).
		ToolServer: true,
	}
}

// ToolsFiles: agy refuses mcpServers in --settings and reads MCP servers
// from mcp_config.json files only: ~/.gemini/config (the person's own,
// never written) and <root>/.agents of each root of its workspace, the
// folders --add-dir adds included. So a turn's server goes in
// <Turn.ToolsDir>/.agents/mcp_config.json, and Args adds that folder.
// agy 1.5.25, 2026-12-06, against a local listener with a scratch home: it
// started the servers of both a working folder's and an --add-dir folder's
// .agents/mcp_config.json (server/discover, initialize, tools/list), and sent
// a header as written, with no variable filled in ($V, ${V}, ${env:V},
// {env:V} and {{V}} each went out as typed), so the key is in the file.
func (agy) ToolsFiles(t Turn, key string) map[string][]byte {
	if t.Tools == "" {
		return nil
	}
	b, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{
		ToolServer: map[string]any{"serverUrl": t.Tools, "headers": map[string]string{"Authorization": "Bearer " + key}},
	}})
	return map[string][]byte{agyToolsConfig: b}
}

// agyLoginFile is agy's own login, relative to the home (agy 1.5.25,
// 2026-12-07). On macOS agy 1.5.29 keeps no such file: its login moved to
// the Keychain item "gemini" (seen 2026-12-11), which a walled agy reaches
// through the Keychains link every such home gets (run's machineHomeLinks).
// The link stays for Linux, where agy with no Secret Service keeps its login
// in this file (research 2026-11-11), and a person who has no file gets no
// link.
const agyLoginFile = ".gemini/antigravity-cli/antigravity-oauth-token"

// agyHomeLoginFile is where agy 1.6.1 keeps a login it stores in a file,
// relative to its home (Linux, 2026-12-22; macOS when the Keychain is out
// of reach, 2026-12-19). Never read: only whether it is a regular file.
const agyHomeLoginFile = ".gemini/antigravity-cli/antigravity-oauth-token-unified"

// agyUnifiedSession is the empty file agy 1.6.1 writes in its home when it
// logs in (2026-12-20, macOS 13), and without which it never looks in the
// Keychain (Info.KeychainNeeds). It holds nothing: the login stays in the
// Keychain item. A session's home gets a link to the person's file
// (HomeLinks), so it has the file exactly when the person's home does.
const agyUnifiedSession = ".gemini/antigravity-unified-session"

// agyToolsConfig is where in a workspace root agy reads MCP servers.
const agyToolsConfig = ".agents/mcp_config.json"

// Wire: agy sends every Code Assist call, model calls included, to
// CLOUD_CODE_URL when it is set, else to https://daily-cloudcode-pa.googleapis.com.
// GOOGLE_GEMINI_BASE_URL is for a Gemini API key only (agy 1.5.0,
// 2026-11-04). The service routes /v1internal: to that host (cmd/agentbus).
func (agy) Wire(baseURL string) (env, args []string) {
	return []string{"CLOUD_CODE_URL=" + baseURL}, nil
}

// WireAPI: the Gemini API at the service, with the placeholder as
// GEMINI_API_KEY; the turn's --settings names the gemini provider
// (agySettings). agy 1.5.8 so set, with a scratch HOME and no sign-in, sent
// POST $GOOGLE_GEMINI_BASE_URL/v1beta/models/<model>:streamGenerateContent?alt=sse
// with the key in X-Goog-Api-Key and nothing in Authorization, and asked no
// sign-in (2026-11-13, against a local listener, with a fake key). Control's
// relay swaps the key set in Settings in for the placeholder, so the child
// never holds it, and no Keychain or login is involved.
func (agy) WireAPI(w APIWire) (env, args []string) {
	return []string{"GOOGLE_GEMINI_BASE_URL=" + w.Base, "GEMINI_API_KEY=" + w.Placeholder}, nil
}

// WireKeyModels: agy on a Gemini API key takes as --model only the models
// it knows, not the Gemini API's catalogue: "gemini-2.5-flash-preview-tts",
// from that catalogue, was refused with "invalid model selection ... is not
// recognized as a known model or custom model in settings" and its own list,
// before any call (agy 1.5.9, 2026-11-14, his own run). agy models, with
// the gemini provider in --settings (before the subcommand: "models
// --settings" is refused) and any GEMINI_API_KEY, prints that list as
// "slug<TAB>label" lines, such as gemini-3.8-flash-low<TAB>Gemini 3.8 Flash
// (Low), with no sign-in and no call: a local listener as
// GOOGLE_GEMINI_BASE_URL got nothing, and a turn so set took both the slug
// and the label as --model (agy 1.5.9, 2026-11-14, a scratch HOME and a
// placeholder key). With no GEMINI_API_KEY it lists nothing. The base URL
// is a loopback port nothing listens on, so a later agy that did ask the
// API could send the placeholder nowhere.
func (agy) WireKeyModels(placeholder string) (env, args []string) {
	return []string{"GEMINI_API_KEY=" + placeholder, "GOOGLE_GEMINI_BASE_URL=http://127.0.0.1:9", "DBUS_SESSION_BUS_ADDRESS=disabled:"},
		[]string{"--settings", `{"modelProvider":"gemini"}`, "models"}
}

// WireOpenRouter is never used: agy offers no OpenRouter access (Info).
func (agy) WireOpenRouter(OpenRouterWire) (env, args []string) { return nil, nil }

// Edit: agy's permission rules hold paths, as Claude Code's do; a name that
// cannot go in one gets no edit rule.
func (agy) Edit(folders, protect []string) ([]string, string) {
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

// OwnInstructions: agy has no flag or setting that adds to its system prompt
// for one run. What it reads as instructions are rule files: the AGENTS.md
// and GEMINI.md of its folder (Native) and of ~/.gemini. Writing either would
// change the person's own files, so a turn's hint is left out.
func (agy) OwnInstructions([]string, string) string { return "agy_no_instruction_flag" }

// Native: agy reads the AGENTS.md and the GEMINI.md of its working folder,
// git repository or not, into its system prompt as user rules (checked live
// with a marker in each, read back from the request).
func (agy) Native(_ *os.Root, name string) bool { return name == "AGENTS.md" || name == "GEMINI.md" }

// ResumeID is the conversation_id of the one JSON object --output-format json
// prints when the turn ends, with its status.
func (agy) ResumeID(line []byte, current string) string {
	if v, ok := decodeLine(line); ok && v.Status != "" && resumeIDShape.MatchString(v.ConversationID) {
		return v.ConversationID
	}
	return current
}

// Refuse: nothing.
func (agy) Refuse(Turn) string { return "" }

// AgySubagentsUnkept is what each agy turn records on its turn.started
// (Info.AlwaysOff, Unkept).
const AgySubagentsUnkept = "Antigravity cannot turn its own subagents off, so they stay on."

func (agy) Args(t Turn) []string {
	a := []string{"--output-format", "json", "--settings", agySettings(t)}
	// In AgentBus's wall its checks are off:
	// every tool call is approved, outside the copy too (--dangerously-
	// skip-permissions, listed in agy --help, 1.5.18, 2026-11-28: re-check
	// live). agy has no sandbox of its
	// own to turn off in the wall: AgentBus never passes --sandbox.
	if t.InWall {
		a = append(a, "--dangerously-skip-permissions")
	}
	if t.ResumeID != "" {
		a = append(a, "--conversation", t.ResumeID)
	}
	if t.Model != "" {
		a = append(a, "--model", t.Model)
	}
	// The turn's tool server (ToolsFiles).
	if t.Tools != "" && t.ToolsDir != "" {
		a = append(a, "--add-dir", t.ToolsDir)
	}
	// agy takes no argument after its flags (a stray one is an error), so
	// the prompt is --print's value, joined with "=": it can never be read
	// as a flag, and -p alone would take the next flag as its prompt.
	return append(a, "--print="+t.Prompt)
}

// agySettings is the --settings value of a turn: settings.json keys for this
// run only, never saved. Its "permissions" replaces the person's own for the
// run (checked live: with an empty allow list, a command their settings
// allow was refused), so the turn gets exactly these rules. Headless agy
// refuses any tool call no rule allows, and a deny rule wins over an allow.
//
//   - read_file(<folder>), write_file(<folder>), edit_file(<folder>): that
//     folder and everything under it, and not a folder whose name only
//     starts the same (checked: <folder>2 was refused).
//   - command(<cmd>): the command and any arguments after it.
//   - write_file(*), edit_file(*), command(*): every one.
//
// allowNonWorkspaceAccess false: outside its folder, agy reads only what a
// read_file rule allows.
func agySettings(t Turn) string {
	allow := []string{}
	var deny []string
	// Every turn may call the MCP servers the person copied into the
	// session's home (Home files), and the turn's tool server (ToolsFiles),
	// whose calls control decides. Read-only turns retired in
	// 0.6 (B12): a review runs like any turn, so it gets the mcp rule too.
	allow = append(allow, "mcp(*)")
	for _, f := range t.Writes.Edit {
		allow = append(allow, "write_file("+f+")", "edit_file("+f+")")
	}
	allow = append(allow, "command(*)")
	for _, p := range t.Writes.Protect {
		deny = append(deny, "write_file("+p+")", "edit_file("+p+")")
	}
	// A turn with no edit folder may still not write its folder.
	if len(t.Writes.Edit) == 0 {
		deny = append(deny, "write_file(*)", "edit_file(*)")
	}
	perm := map[string][]string{"allow": allow}
	if len(deny) > 0 {
		perm["deny"] = deny
	}
	// With its checks off (in the wall) agy reads and writes outside its
	// folder too, as the wall allows.
	v := map[string]any{"allowNonWorkspaceAccess": t.InWall, "permissions": perm}
	if t.Access == API {
		// The Gemini API, with the key in GEMINI_API_KEY (WireAPI):
		// "Set modelProvider: \"gemini\" in settings.json, export
		// GEMINI_API_KEY" (agy's changelog). Set for this run only, so the
		// person's own settings never change.
		v["modelProvider"] = "gemini"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// readAgyUsage reads agy usage --json. Each shape below was seen on agy
// 1.5.25, 2026-12-07, and has a test of its exact text (agy_test.go):
//
//   - Signed in: exit 0, and on stdout one JSON object whose
//     command.data.groups[].buckets[] each have an id ("gemini-weekly"), a
//     window ("weekly"), remaining_fraction (0.9496623873710632) and
//     reset_time ("2026-12-13T22:51:26Z"). It names no account. Login yes,
//     with a reading per bucket.
//   - Signed out: exit 1, stdout empty, stderr "Error: Please sign in to
//     view account usage. Launch the CLI without arguments to sign in."
//     (a home with no sign-in; no network call). Login no.
//   - Not eligible: exit 1, stderr "Error: Eligibility check failed: " and
//     Google's reason, then "Please verify your account in your browser to
//     continue:" and a link (Google's loadCodeAssist reply with
//     ineligibleTiers, as a local listener served it). The reason Google
//     gave a blocked account was "Your current account is not eligible for
//     Antigravity, because it is not currently available in your location."
//     (agy turns, 2026-12-06). Login ineligible.
//   - A failed eligibility call says "Error: Eligibility check failed:
//     request failed with empty body (code 404)" and exit 1: that says
//     nothing of the login, so it reads unknown, as does any other end.
func readAgyUsage(o StatusOutput) StatusReading {
	switch {
	case o.Code == 0:
		return StatusReading{Login: LoginYes, Plan: agyUsagePlan(o.Stdout)}
	case o.Code != 1:
		return StatusReading{Login: LoginUnknown}
	case strings.Contains(o.Stderr, "Please sign in"):
		return StatusReading{Login: LoginNo}
	}
	lower := strings.ToLower(o.Stderr)
	if strings.Contains(lower, "eligibility check failed:") &&
		(strings.Contains(lower, "not eligible") || strings.Contains(lower, "verify your account")) {
		return StatusReading{Login: LoginIneligible}
	}
	return StatusReading{Login: LoginUnknown}
}

// agyUsagePlan is the buckets of agy usage --json's stdout as readings:
// UsedPercent is (1 - remaining_fraction) * 100, rounded, as the gateway
// reads the same buckets from retrieveUserQuotaSummary (gateway/plan.go),
// and the window is the bucket's id, as the gateway names it (bucketId).
// A bucket with no id or no fraction is left out; nothing else of the
// output is kept.
func agyUsagePlan(stdout string) []PlanReading {
	var v struct {
		Command struct {
			Data struct {
				Groups []struct {
					Buckets []struct {
						ID                string   `json:"id"`
						Window            string   `json:"window"`
						RemainingFraction *float64 `json:"remaining_fraction"`
						ResetTime         string   `json:"reset_time"`
					} `json:"buckets"`
				} `json:"groups"`
			} `json:"data"`
		} `json:"command"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &v) != nil {
		return nil
	}
	var out []PlanReading
	for _, g := range v.Command.Data.Groups {
		for _, b := range g.Buckets {
			if b.ID == "" || len(b.ID) > 64 || b.RemainingFraction == nil || math.IsNaN(*b.RemainingFraction) {
				continue
			}
			rem := min(max(*b.RemainingFraction, 0), 1)
			p := PlanReading{Window: b.ID, WindowMinutes: agyWindowMinutes(b.Window, b.ID), UsedPercent: math.Round((1 - rem) * 100)}
			if t, err := time.Parse(time.RFC3339Nano, b.ResetTime); err == nil {
				u := t.UTC()
				p.ResetsAt = &u
			}
			out = append(out, p)
		}
	}
	return out
}

// agyWindowMinutes is a bucket's length: its window, else its id's suffix,
// as the gateway reads bucket ids. 0 when neither says.
func agyWindowMinutes(window, id string) int {
	switch {
	case window == "weekly" || strings.HasSuffix(id, "-weekly"):
		return 10080
	case window == "5h" || strings.HasSuffix(id, "-5h"):
		return 300
	}
	return 0
}
