// Package harness says what differs between the programs that run an
// agent's loop, such as Claude Code (claude) and the Codex CLI (codex). Each
// harness is one file of this package and one entry of the registry
// (registry). The rest of the code asks the registry and never names a
// harness itself.
//
// What a harness says: its names, how to probe it, the access it offers, how
// its child reaches the service, the command line of a turn, how to read its
// resume id from its output, and the history format own replay uses for it.
//
// It imports nothing of the module, so every other package may use it
// (cmd/agentbus/layers_test.go).
//
// To add a harness: write <name>.go with a type that implements Harness, add
// it to registry, and add its cases to cmd/agentbus/launch_integration_test.go
// (then -update-launch, and read the golden diff line by line).
package harness

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Access kinds: how a harness reaches its model.
const (
	Subscription = "subscription" // the harness's own sign-in
	OpenRouter   = "openrouter"   // an OpenRouter key, the secret model/openrouter
	API          = "api"          // the vendor's own API key, the secret model/<name> (Info.APIKey)
	None         = "none"         // no model at all: a harness with Info.NoModel
)

// History formats own replay knows (package replay).
const (
	FormatAnthropic       = "anthropic"       // Anthropic Messages, as Claude Code sends them
	FormatOpenAI          = "openai"          // the Responses API, as codex sends it
	FormatChatCompletions = "chatcompletions" // Chat Completions, as OpenCode sends them
	// FormatGemini is the Gemini API's generateContent, as agy sends it. No
	// own replay reads it; it names the API format of agy's APIKey.
	FormatGemini = "gemini"
)

// InstallHint is what to install and how, for a reply: Product, then the
// vendor's command in brackets when there is one.
func (i Info) InstallHint() string {
	if i.Install == "" {
		return i.Product
	}
	return i.Product + " (" + i.Install + ")"
}

// Info is what is fixed about a harness.
type Info struct {
	// Name is the harness as an agent names it, such as claude. It is also
	// the program looked up on PATH.
	Name string
	// Label is its name for a screen and for a transcript, such as Claude
	// Code.
	Label string
	// Product is what to install, for the reply when the program is
	// missing, such as "the Codex CLI".
	Product string
	// Install is the vendor's own install command for a machine with a
	// shell, copied from the vendor's page (the URL and the date it was
	// read are in the harness's file). "" for a harness with nothing to
	// install.
	Install string
	// Program, when set, is the absolute path of the program a turn starts,
	// in place of Name looked up on PATH.
	Program string
	// Oldest is the oldest major version of the program a turn runs on,
	// such as 2 for OpenCode, and Product says it. 0 when a turn runs on
	// any version.
	Oldest int
	// NoModel: the harness is no agent and makes no model call. Its turn's
	// prompt is a shell command line, run as it is: it gets no instructions,
	// no tool server and no turn token, and runs with the runner's own
	// environment and home. Its turn's result is its exit code and the end of
	// its output (stdout and stderr together), and its only access is None.
	NoModel bool
	// OwnSandbox: outside AgentBus's wall it runs every command of a turn in
	// a sandbox of its own (codex's --sandbox, read-only or workspace-write),
	// so a command AgentBus runs for the turn would get more than the turn.
	// Inside the wall (Turn.InWall) that sandbox is off.
	OwnSandbox bool
	// StatusArgs is its own sign-in status command: exit 0 signed in, 1
	// not, unless ReadStatus reads its answer. Its output can name the
	// account: only the fields Plan's Account lists are read, into a one-way
	// key, and what ReadStatus reads; the rest is dropped. A runner runs it
	// on its own probe schedule only (ProbeEvery), never for a request.
	StatusArgs []string
	// StatusTimeout bounds StatusArgs when it needs longer than
	// ProbeTimeout (a command that asks its vendor over the network). Zero:
	// ProbeTimeout.
	StatusTimeout time.Duration
	// ReadStatus, when set, reads StatusArgs' answer in place of the exit
	// code alone: its login, and on a login of yes the plan usage it
	// printed. It keeps nothing of the output but those.
	ReadStatus func(StatusOutput) StatusReading
	// OwnEndpointEnv names the variable the harness reads its endpoint
	// from. A turn never gets the service's own value of it: Wire alone
	// points the agent, so a value set where agentbus started (the Claude
	// desktop app and Cursor set ANTHROPIC_BASE_URL) redirects nothing and
	// refuses nothing (#208).
	OwnEndpointEnv string
	// Access is each way it reaches a model, in the order a form shows them.
	Access []Access
	// Replay is the history format own replay continues its sessions in,
	// or "" when its sessions continue by the vendor's resume only.
	Replay string
	// ReplayOnOpenRouter says own replay knows its requests on OpenRouter
	// too. When false, a turn of it on OpenRouter neither gives nor takes a
	// replayed history: the turn after gets the earlier turns as text.
	ReplayOnOpenRouter bool
	// ConfigEnv names the variable that points the harness at its own
	// config folder, and ConfigDir is that folder's name in a home. A
	// harness that keeps it under HOME with no variable of its own has
	// ConfigEnv empty. A turn
	// in a home of its own (run.Config.Homes) gets HOME and
	// ConfigEnv=<home>/<ConfigDir>, so the harness reads and keeps its
	// settings, memory, plugins and transcripts there only, whatever the
	// runner's own environment says.
	ConfigEnv, ConfigDir string
	// State are the paths the harness writes as it runs: its state, never
	// its config, and never a folder whose files run later outside a wall
	// (hooks, plugins, a program it puts on PATH). Each is in a folder of
	// the person's that a variable may move (StateDir), as the harness
	// reads it. A turn's wall lets every turn write each
	// harness's State, whatever its agent (a Claude turn may run codex
	// exec), and nothing else of the person's (wall.Spec.State). A last
	// part may hold "*" (Codex's logs_*.sqlite*); on Linux that part
	// matches only regular files there when the turn starts. A pattern
	// names files only: a turn may rename a name it matches, so it must
	// match no folder a harness reads, and no Expected path of any harness
	// (TestExpectedIsNotState; Codex's .tmp*, its plugins' staging folder,
	// was one until 2026-12-16). Measured per version in the harness's
	// file, with every other home write refused.
	State []StateDir
	// Expected are the paths of the person's the harness writes as it runs
	// that a wall refuses on purpose (its config, code, or files a copy of
	// it outside the wall trusts), and it works without them. Measured per
	// version in the harness's file, with the State. Each folder is found as
	// a StateDir's is; a Default that is an absolute path is that path. Why
	// says in fixed words why it stays refused. Only the record reads it: a
	// wall.refused that matches is marked expected and kept off the turn's
	// count (run.recordRefused). The wall reads none of it, so a list that
	// drifts gets a label wrong, never a write.
	Expected []ExpectedDir
	// WallHome says the harness runs with HOME at the session's own home in
	// a wall, on any access: on the person's real home it rewrites what
	// runs later outside the wall (agy's bin/agentapi), so no state list
	// could let it work. HomeLinks are files of the person's home, relative
	// to it, linked into that home on a turn on the tool's own login, so the
	// tool reads its login through the link; the wall refuses a write
	// through it, and the person's file stays the one copy. Every such home
	// on macOS also links the person's Library/Keychains, whatever the
	// harness (run's machineHomeLinks), so a login in the Keychain is
	// reached the way it is with the real HOME.
	WallHome  bool
	HomeLinks []string
	// HomeLogin, when set, says the tool can keep a login of its own in an
	// agent's home (DESIGN_login_folders L1, L2): the person signs the agent
	// in by running the vendor's own command with the switch at that home,
	// the line the runner reports (HomeLoginLine), and the tool renews it
	// there itself. AgentBus never reads, copies, writes or renews it. Every
	// harness that offers its own login has one: a turn of an agent whose
	// home is its own runs on the home's login or not at all, never on the
	// person's (run's setUpAgentHome). The switch is ConfigEnv at the home's
	// config folder, or HOME at the home for a harness with no ConfigEnv
	// (HomeSwitch).
	HomeLogin *HomeLogin
	// NoSessionInWall says a turn in a wall saves no session of the harness's
	// own: its Args tell it so. Its run then records no resume id, and the next
	// turn gets the earlier turns as text where own replay does not carry them.
	NoSessionInWall bool
	// ToolServer says the harness takes the tool server for one run
	// (Turn.Tools), its key read from ToolsKeyEnv as every agent's CLI reads
	// it. False: its turns cannot reach AgentBus, since an agent reaches it
	// through tools only (0.6.12); their replies still reach whoever asked.
	ToolServer bool
	// AlwaysOff is what of the harness's own AgentBus turns off on every
	// turn, in every mode (Direct and Copy alike), as data: the
	// harness's Args carries the deny of each one it keeps, and one it
	// cannot keep (Kept false) is said on each of its turns' turn.started
	// (Unkept). No setting changes it. GET /api/v0/harnesses lists it.
	AlwaysOff []Off
	// Replacements are the harness's own tools, or a mode of one, that a
	// turn with the tool server does not get, because an AgentBus tool
	// replaces them. A whole tool (no Field) is hidden: the harness's Args
	// denies it, and control names it in the turn's tools.listed (Hidden).
	// A tool in a mode is refused at the gateway, which reads every tool
	// call, and the refusal names the replacement (gateway/guard.go). The
	// gateway applies any harness's entries alike: it names no tool.
	Replacements []Replacement
	// ModelsCache is a file the unmodified harness writes in its config
	// folder of a session's home (ConfigDir) that lists the models its
	// sign-in may use, and ReadModelsCache reads only their names from it.
	// A runner reads it after each turn, and on each probe in its own home,
	// and reports the names to control (Report.Models). Empty: none.
	ModelsCache     string
	ReadModelsCache func([]byte) []string
	// LoginCommand is the vendor's own command that logs the tool in on a
	// machine, for the sentence a plan turn ends with when its machine's
	// row says it is not logged in, such as "codex login". Empty: the tool
	// is logged in by running it and following its prompts.
	LoginCommand string
	// Keychain names the macOS Keychain items the tool keeps its own login
	// in (slice 3 of 0.6.11, measured 2026-12-02). The wall never hides
	// what a turn needs to reach them: the Keychains folder stays
	// readable, and srt's own profile allows the Keychain's Mach services.
	// Names only: AgentBus never reads an item.
	Keychain []string
	// KeychainOnly says that on macOS the tool keeps its own login in the
	// Keychain items Keychain names and nowhere else, as measured on the
	// version noted in its file: with none of them there it is not logged
	// in. A runner then ends a walled turn on its own login at once, with a
	// sentence that says what to do, before the tool would wait on a sign-in
	// prompt (run's loginMissing). It asks only whether an item exists.
	// False for a tool with another place for its login (Claude Code's file
	// fallback): no item then says nothing.
	KeychainOnly bool
	// KeychainNeeds are files of the home, relative to it, without which
	// the tool does not look in the Keychain at all, item or no item
	// (agy 1.6.1's empty .gemini/antigravity-unified-session). Each is also
	// one of HomeLinks, so a session's home gets the person's own. With
	// KeychainOnly, a home missing one of them reads as not logged in, as
	// a missing item does (run's loginMissing). Only whether each exists is
	// asked; none is read.
	KeychainNeeds []string
	// Leftover is the folder, in control's subscriptions folder, that a
	// Connect before 0.6.11 kept as the tool's home there (agy's): no turn
	// edits it, and AgentBus never removes it. Empty: none.
	Leftover string
	// APIKey is the vendor's API key its access "api" uses: set once in
	// Settings, kept on control, and added by control's relay to the
	// agent's calls. Nil: it offers no access "api".
	APIKey *APIKey
	// ErrorEnd is the line of its stdout that says a run ended in an
	// error, and where in it the harness wrote why: a failed turn's error
	// is that text (ErrorEnd.Read), before any line of its stderr. Nil: it
	// writes none, and the error comes from its stderr alone.
	ErrorEnd *ErrorEnd
	// DoneEnd is the line of its stdout that says the harness ended its
	// turn, well or not (DoneEnd.Read). A run whose child has not exited
	// a short grace after it is ended as its harness ended it (run.DoneGrace),
	// so a child that waits on a process of its own past its turn's end does
	// not hold the turn open. Nil: it writes none, and only the child's exit
	// ends the run.
	DoneEnd DoneEnd
	// Failures are the failures of this harness whose cause is known and
	// that its own error line does not explain (Plain).
	Failures []Failure
	// SignInExpired is the text a failed turn's error line holds when the
	// tool's own sign-in ran out, as the vendor writes it. What the turn
	// then says depends on how it ran, which run/ knows and picks the
	// sentence by (run.signInRanOut); the vendor's line stays in the
	// turn's error_tail. Empty: the harness's text for it is not known.
	SignInExpired string
	// Plan is how its vendor says plan usage, and how its status command
	// names the account (plan.go). Nil: no plan usage is read.
	Plan *Plan
}

// Off is one thing of a harness's own that AgentBus turns off on every turn
// (Info.AlwaysOff).
type Off struct {
	// Name is what is off, in a few plain words, such as "subagents".
	Name string
	// Kept says the harness's Args turns it off. False: the harness has no
	// way to, so its turns run with it on, and each says so (Unkept).
	Kept bool
	// Note is one plain sentence for a screen that names the harness, such
	// as "Claude Code's own subagents are off, in every mode." For one not
	// kept, it is the sentence each turn records.
	Note string
}

// Failure is one known failure of a harness: an error line that holds Match
// is shown as Say, plain words that say what to do.
type Failure struct {
	Match, Say string
}

// ErrorEnd is how one harness's stdout says a run ended in an error: a JSON
// object on one line whose fields When names hold the values given (a string
// or a bool), and the field Text names holding why, as the harness wrote it.
// A field is named by its path, its keys joined with dots ("error.message").
// Each harness's own shape is data in its file, read by the one Read below.
type ErrorEnd struct {
	When map[string]any
	Text string
}

// Read is why the run ended in an error, when line is e's line: the text at
// e.Text, as the harness wrote it, or ok false. The text is the agent's own
// output: whoever records it cleans and bounds it.
func (e ErrorEnd) Read(line []byte) (text string, ok bool) {
	var v map[string]any
	if json.Unmarshal(line, &v) != nil {
		return "", false
	}
	for path, want := range e.When {
		if got, found := fieldAt(v, path); !found || got != want {
			return "", false
		}
	}
	t, _ := fieldAt(v, e.Text)
	if text, _ = t.(string); strings.TrimSpace(text) == "" {
		return "", false
	}
	return text, true
}

// DoneEnd is how one harness's stdout says its turn is over: a JSON object on
// one line whose fields hold the values one of its shapes gives (a string or
// a bool), each field named by its path, as ErrorEnd's When is.
type DoneEnd []map[string]any

// Read says whether line is one of d's lines.
func (d DoneEnd) Read(line []byte) bool {
	if len(d) == 0 {
		return false
	}
	var v map[string]any
	if json.Unmarshal(line, &v) != nil {
		return false
	}
	for _, shape := range d {
		if len(shape) == 0 {
			continue
		}
		match := true
		for path, want := range shape {
			if got, found := fieldAt(v, path); !found || got != want {
				match = false
				break
			}
		}
		if match {
			return true
		}
	}
	return false
}

// fieldAt is the value at path in v, its keys joined with dots.
func fieldAt(v map[string]any, path string) (any, bool) {
	keys := strings.Split(path, ".")
	for i, k := range keys {
		x, ok := v[k]
		if !ok {
			return nil, false
		}
		if i == len(keys)-1 {
			return x, true
		}
		if v, ok = x.(map[string]any); !ok {
			return nil, false
		}
	}
	return nil, false
}

// Plain is line, the error line of a failed turn of this harness, in plain
// words when it is one of Failures, else as it is. The agent's own line
// stays in the turn's error_tail.
func (i Info) Plain(line string) string {
	for _, f := range i.Failures {
		if strings.Contains(line, f.Match) {
			return f.Say
		}
	}
	return line
}

// APIKey is the vendor API a harness's access "api" reaches with a key: the
// secret model/<Name> of control's secret store.
type APIKey struct {
	// Name is the key's name, the second part of its secret's, such as
	// anthropic (PUT /api/v0/secrets/model/anthropic). One key serves
	// every harness that names it.
	Name string
	// Label is its name for a screen, such as Anthropic API key.
	Label string
	// URL is the vendor's API, which control's relay sends the agent's
	// calls to, such as https://api.anthropic.com.
	URL string
	// Header names the header the key goes in, as it is, such as
	// X-Api-Key. Empty: Authorization, as "Bearer <key>".
	Header string
	// Format is the API format of its calls (FormatAnthropic, FormatOpenAI
	// or FormatGemini): which adapter records them. Control adds the key to
	// the calls that adapter records, and to no other (jobs.Upstream).
	Format string
}

// KeyModelLister is a harness whose --model on an API key takes only the
// names it knows, not every model of its vendor's API, and that lists them
// itself with no sign-in and no call (agy models with the Gemini provider).
// Control runs it unmodified in a clean home of its own for the list of its
// access "api" (models.Lines reads it), in place of the vendor's
// list-models call.
type KeyModelLister interface {
	// WireKeyModels is that run's environment and arguments, with
	// placeholder as the key: the run needs one set, and never gets the
	// person's.
	WireKeyModels(placeholder string) (env, args []string)
}

// Access is one way a harness reaches a model.
type Access struct {
	Kind     string
	Label    string
	Disabled bool     // listed, but no agent can use it yet
	Models   []string // to offer; a new subscription agent names none, an OpenRouter one the first
	AnyModel bool     // any model name is accepted
}

// UsesLogin says an agent on a can use the tool's own login on the machine
// that runs the turn: a is kind Subscription, and not disabled. Every other
// access runs on a key, or reaches no model, so it has no login to check.
func (a Access) UsesLogin() bool { return a.Kind == Subscription && !a.Disabled }

// UsesLogin says some access of info UsesLogin. When none does, the tool
// has no login a person signs in to for AgentBus, as OpenCode on a key.
func UsesLogin(info Info) bool {
	for _, a := range info.Access {
		if a.UsesLogin() {
			return true
		}
	}
	return false
}

// Offers says h can run an agent on access kind, "" being Subscription: it
// lists the kind, and not as disabled.
func Offers(info Info, kind string) bool {
	if kind == "" {
		kind = Subscription
	}
	for _, a := range info.Access {
		if a.Kind == kind {
			return !a.Disabled
		}
	}
	return false
}

// OpenRouterModels are offered first for an OpenRouter agent; any OpenRouter
// model id is accepted. Each one is listed on OpenRouter's /api/v1/models with
// "tools" among its supported parameters, since every harness calls tools.
// GLM 5.3 Flash, MiniMax M3.1 Flash, MiMo V2.6 Flash and Kimi K3.1 Pro are in
// the top ten of openrouter.ai/rankings by tokens in the week through
// 2026-11-20.
var OpenRouterModels = []string{
	"deepseek/deepseek-v4.1-flash",
	"openai/gpt-oss-120b",
	"z-ai/glm-5.3-flash",
	"minimax/minimax-m3.1-flash",
	"xiaomi/mimo-v2.6-flash",
	"moonshotai/kimi-k3.1-pro",
}

// standardAccess is a subscription, an OpenRouter key, and the vendor's API
// key (Info.APIKey), labelled apiLabel.
func standardAccess(subLabel string, subModels []string, apiLabel string) []Access {
	return []Access{
		{Kind: Subscription, Label: subLabel, Models: subModels, AnyModel: true},
		{Kind: OpenRouter, Label: "OpenRouter key", Models: OpenRouterModels, AnyModel: true},
		{Kind: API, Label: apiLabel, Models: []string{}, AnyModel: true},
	}
}

// APIWire is what a turn on the vendor's API key (access "api") needs. The
// child never gets the key: Placeholder is its credential, and control's
// relay swaps the key set in Settings in on the way out.
type APIWire struct {
	// Base is the service's path for the vendor's API under the turn's
	// base URL.
	Base string
	// Placeholder is the child's credential.
	Placeholder string
	// Model is the turn's model, or "".
	Model string
}

// OpenRouterWire is what an OpenRouter turn's child needs.
type OpenRouterWire struct {
	// Base is the service's OpenRouter path under the turn's base URL.
	Base string
	// KeyEnv names the variable that holds the key; Key is its value.
	KeyEnv, Key string
	// StandIn says Key is a per-turn stand-in (abs_...), not a real secret, so
	// it is safe in argv and control's relay swaps the real key in. True on
	// every relayed turn (agentbus up and runner); false only when the turn
	// carries the person's own real OpenRouter key from KeyEnv.
	StandIn bool
	// Model is the turn's model, or "".
	Model string
	// Provider names the provider (Providers) when the endpoint is not
	// OpenRouter's, and Label is its name for the person; both empty for
	// OpenRouter. Only a harness that offers providers reads them.
	Provider, Label string
}

// Writes is what one turn may change: the files under each folder of Edit,
// never the files of Protect.
type Writes struct {
	// Edit is the turn's folder, and its real path when that differs, when
	// edit = "session". Empty: the turn edits nothing without asking.
	Edit []string
	// Protect are the data folder's own files: the policy, the
	// instructions, the saved agents and the tokens. No turn edits them.
	Protect []string
}

// Turn is what one turn's command line is built from.
type Turn struct {
	// Hint, when not empty, goes in as an instruction of the harness's own,
	// never inside the prompt.
	Hint string
	// ResumeID, when not empty, continues that vendor conversation.
	ResumeID string
	Model    string
	Writes   Writes
	// Tools, when not empty, is the address of the turn's tool server:
	// control's POST /api/v0/mcp, which serves the API as agentbus MCP tools.
	// The harness's client sends the turn's key from
	// its own environment (ToolsKeyEnv), so the key is in no argument.
	// Never a settings file of the person's.
	Tools string
	// ToolNames are the names of the tools that server lists for the turn, as
	// control says them just before the agent starts. Set with Tools for a
	// ToolNamer that wants them only.
	ToolNames []string
	// ToolsDir is a folder of this turn's own, outside the person's folder
	// and the copy, that holds the files a ToolsFiler harness reads its
	// tool server from (ToolsFiles). Set with Tools for a ToolsFiler only.
	ToolsDir string
	// OwnServers are the names of the person's own MCP servers in the home
	// the turn runs in (OwnServers): what Home files copied into a session's
	// home, or this user's own on a runner that gives sessions no home. Every
	// turn loads them and may call them, reviews included (read-only retired,
	// B12). Names only: never a server's settings, which may hold a token.
	OwnServers []string
	// InWall says AgentBus's own wall (package wall) holds every process of
	// the turn. The harness's own sandbox is
	// off, since macOS cannot build one Seatbelt sandbox inside another
	// ("sandbox_apply: Operation not permitted", measured 2026-11-11 on macOS
	// 13.0.1) and a nested bwrap weakens the outer one on Linux. Its own
	// permission checks are off too, outside the folder as well: nobody is
	// there to answer one, and the wall is the limit. Outside the wall the
	// harness keeps both, with every command allowed.
	InWall bool
	// Access is how the turn's agent reaches its model: "" or
	// Subscription, OpenRouter or API. A harness whose flags differ by
	// access reads it (agy's provider).
	Access string
	// Prompt is always last, after "--" or joined to its flag with "=", so
	// it is never read as a flag; or, for a harness that reads it on stdin
	// (StdinPrompter), on no command line at all.
	Prompt string
}

// Replacement is one of a harness's own tools, or the tool in one mode, that
// an AgentBus tool replaces on a turn with the tool server (Info.Replacements).
type Replacement struct {
	// Tool is the harness's tool, by its exact name in a tool call.
	Tool string
	// Field and Value are the mode: the call's input field, and its value as
	// JSON text (true, "x", 3), compared as JSON values. No Field: the whole
	// tool, hidden.
	Field, Value string
	// By is the AgentBus tool that replaces it, such as run_command.
	By string
	// Why says in fixed words what to do instead, for the model to read in
	// the refusal and for the record.
	Why string
}

// Whole says the replacement takes the whole tool, in every mode: it is
// hidden, not refused call by call.
func (r Replacement) Whole() bool { return r.Field == "" }

// Rule names the replacement in the record, as a refusal's rule: the tool,
// its mode when it has one, and the tool that replaces it, such as
// "Bash run_in_background=true -> run_command".
func (r Replacement) Rule() string {
	s := r.Tool
	if !r.Whole() {
		s += " " + r.Field + "=" + r.Value
	}
	return s + " -> " + r.By
}

// Hidden are the whole tools of rs, by name, in order: the tools a harness's
// Args denies on a turn with the tool server.
func Hidden(rs []Replacement) []string {
	var out []string
	for _, r := range rs {
		if r.Whole() && !slices.Contains(out, r.Tool) {
			out = append(out, r.Tool)
		}
	}
	return out
}

// ToolServer is the tool server's name in every harness, on every turn, runner
// and machine: its tools read mcp__agentbus__call_api in claude and
// agentbus_call_api in OpenCode. One plain name keeps the tools the same bytes
// from one turn to the next and across restarts, which the prompt cache and the
// session's history need (#763: a name made from a key of the runner's changed
// at each restart, and the model called tools under the old one). The name is
// AgentBus's own; one that only starts with it is the person's, and their rules
// for it stand (opencodePermission). When the person's config has a server under
// it too, Claude Code 2.1.358, codex-cli 0.164.0 and opencode
// 2.1.1 use ours (checked 2026-12-25 with a local listener; for claude and
// opencode the folder's config too). codex does not start when theirs is a
// command, and says so. agy is not checked: it asks for its sign-in first. What
// a call may do is the turn's key to say, never the name.
const ToolServer = "agentbus"

// Harness is one program that runs an agent's loop.
type Harness interface {
	Info() Info
	// Wire is how a subscription turn's child reaches the service at
	// baseURL: what goes into its environment, and the arguments that go
	// before the turn's own.
	Wire(baseURL string) (env, args []string)
	// WireOpenRouter is the same for a turn on an OpenRouter key.
	WireOpenRouter(w OpenRouterWire) (env, args []string)
	// WireAPI is the same for a turn on the vendor's API key (Info.APIKey).
	// Only for a harness with an APIKey.
	WireAPI(w APIWire) (env, args []string)
	// Edit is the edit folders a turn may get, from the turn's folder (and
	// its real path) and the files it must never edit. Empty, with why for
	// the service log, when edits must be left out.
	Edit(folders, protect []string) (edit []string, why string)
	// OwnInstructions says, with a reason for the service log, that a
	// turn's hint is left out: the person set this harness's instructions
	// themselves, or the harness has no place for them. env is the child's
	// environment.
	OwnInstructions(env []string, folder string) (why string)
	// Native says the harness reads the file name of the turn's folder by
	// itself, as instructions, so a turn is not given it again. folder is
	// the turn's folder; nothing outside it is read.
	Native(folder *os.Root, name string) bool
	// Args is the turn's command line, after the wire's arguments.
	Args(t Turn) []string
	// ResumeID reads one line of the child's stdout and returns the resume
	// id so far: current, or the id that line names.
	ResumeID(line []byte, current string) string
	// Refuse says why turn t cannot run on this harness, in words fit for
	// the person, or "". Nothing is started or stored for a refused turn.
	Refuse(t Turn) string
}

// Unkept is what a turn of h runs with on though AgentBus turns it off
// everywhere: the Note of each of its Info.AlwaysOff not kept, or none. The
// turn records them on its turn.started.
func Unkept(h Harness) []string {
	var out []string
	for _, o := range h.Info().AlwaysOff {
		if !o.Kept {
			out = append(out, o.Note)
		}
	}
	return out
}

// LoginFiler is a harness that keeps its own login in files. A turn on a key
// (its access is not the tool's own login) runs walled with them hidden, so
// the agent reaches its model only through control's stand-in. A turn on the
// tool's own login reads them, as the tool does in a terminal. env is the
// child's environment, which locates the files.
type LoginFiler interface {
	LoginFiles(env []string) []string
}

// LoginFiles are h's own login files (LoginFiler), or none.
func LoginFiles(h Harness, env []string) []string {
	if l, ok := h.(LoginFiler); ok {
		return l.LoginFiles(env)
	}
	return nil
}

// SettingsCombiner is a harness whose child takes more than one --settings
// argument that must be folded into one. Claude Code is the case: the gateway
// env block (from Wire) and a walled turn's sandbox-off block (from Args)
// arrive as separate --settings, and two --settings flags are not relied on to
// merge.
type SettingsCombiner interface {
	CombineSettings(args []string) []string
}

// CombineSettings folds h's repeated --settings into one (SettingsCombiner), or
// returns args unchanged.
func CombineSettings(h Harness, args []string) []string {
	if c, ok := h.(SettingsCombiner); ok {
		return c.CombineSettings(args)
	}
	return args
}

// TurnEnver is a harness that takes some of a turn's settings in its child's
// environment, where no flag of its own can carry them (opencode's run config).
// TurnEnv is given the turn and the child's environment so far, the wire's
// among it, and returns the variables to set, each NAME=value, which replace
// any of the same name.
type TurnEnver interface {
	TurnEnv(t Turn, env []string) []string
}

// TurnEnv is what h sets in the child's environment for t (TurnEnver), or
// none.
func TurnEnv(h Harness, t Turn, env []string) []string {
	if e, ok := h.(TurnEnver); ok {
		return e.TurnEnv(t, env)
	}
	return nil
}

// ToolNamer is a harness that lets the tool server's tools run without asking
// by each one's name, because its rules cannot name one server (opencode).
// WantsToolNames says turn t needs them: the run then asks control for the
// turn's list (Turn.ToolNames) and sets TurnEnv again with it.
type ToolNamer interface {
	WantsToolNames(t Turn) bool
}

// WantsToolNames says h needs Turn.ToolNames for t (ToolNamer).
func WantsToolNames(h Harness, t Turn) bool {
	n, ok := h.(ToolNamer)
	return ok && n.WantsToolNames(t)
}

// StdinPrompter is a harness that reads a turn's prompt on its stdin, not on
// its command line, where its own parsing would change it (opencode).
// StdinPrompt is what the child reads there: all of it, then the end of the
// file. Args then carries no prompt.
type StdinPrompter interface {
	StdinPrompt(t Turn) string
}

// StdinPrompt is what h's child reads on its stdin for t (StdinPrompter),
// and whether it reads anything there. A harness that is not one reads an
// empty stdin.
func StdinPrompt(h Harness, t Turn) (string, bool) {
	if s, ok := h.(StdinPrompter); ok {
		return s.StdinPrompt(t), true
	}
	return "", false
}

// ArgFiler is a harness whose command line would carry values no other
// process may read: on macOS any process of the same user reads another's
// arguments, and every user does with ps. ArgFiles returns args with each such
// value replaced by the path of a file in dir, and the files to write there
// (names relative to dir). The run makes dir for the turn alone, where every
// other turn's wall hides it, writes each file 0600, and removes dir when the
// turn ends. args is the whole command line after the program, the wire's
// arguments first. A harness that is one also takes its prompt on stdin
// (StdinPrompter), so no prompt is on its command line either.
type ArgFiler interface {
	ArgFiles(args []string, dir string) (out []string, files map[string][]byte)
}

// ToolsKeyEnv is the variable that holds a turn's key in every agent's CLI
// environment, whatever the CLI: one rule for every agent (his call,
// 2026-12-05). Each harness's client reads it there for the tool server;
// how is the harness's own wiring (Args, TurnEnv), never another rule. The
// key is the turn's own, has the turn's rights only, and stops working when
// the turn ends. A shell the agent starts inherits it; a way in with no key
// a shell can read is a question for later (0.6.14).
const ToolsKeyEnv = "AGENTBUS_TOKEN"

// URLEnv is the variable that holds control's address in every agent's CLI
// environment, beside its key (ToolsKeyEnv): the address the turn's runner
// reaches control at, which its tool server is under too (his answer,
// 2026-12-21). A path the API hands a turn, such as an integration's
// remote, is joined to it. It is never plain http to a host off this
// machine, since the key goes with every call there (run.TurnURL).
const URLEnv = "AGENTBUS_URL"

// ToolsFiler is a harness whose CLI reads the tool server from a config file
// only, with no way to fill the key in from its environment (agy). The run
// makes Turn.ToolsDir for the turn, writes the files ToolsFiles returns there
// (paths relative to it, mode 0600), points the CLI at the folder through
// Args, and removes the folder when the turn's process exits. key is the
// turn's own key (ToolsKeyEnv), which the CLI's environment holds too: the
// file gives a shell the agent starts nothing it could not already read.
type ToolsFiler interface {
	ToolsFiles(t Turn, key string) map[string][]byte
}

// ServerLister is a harness that reads the person's own MCP servers from the
// home its child runs in, env being the child's environment. anchor, when
// not empty, is the agent's own home the turn runs in (readConfig).
type ServerLister interface {
	OwnServers(env []string, anchor string) []string
}

// OwnServers is the names of the MCP servers h finds in the home of env
// (ServerLister), sorted, or none.
func OwnServers(h Harness, env []string, anchor string) []string {
	if l, ok := h.(ServerLister); ok {
		return l.OwnServers(env, anchor)
	}
	return nil
}

// maxConfigRead is the most of a config file read from an agent's home.
const maxConfigRead = 4 << 20

// readConfig reads path, a harness's config file. Below anchor, an agent's
// own home, which a walled turn writes, it is looked up in a root opened on
// anchor, so a link there never leads out of the home (to another agent's),
// and read only when it is a regular file, which opens at once (a named pipe
// is refused, never waited on), up to maxConfigRead bytes (review
// t_8d5610b311967422 P1). The home's own top is in the runner's folder,
// which no turn writes. Elsewhere (the person's own home) it is read as
// before.
func readConfig(path, anchor string) ([]byte, error) {
	if anchor == "" {
		return os.ReadFile(path)
	}
	rel, err := filepath.Rel(anchor, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errNotRegular
	}
	r, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	f, err := OpenFile(r, rel)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigRead+1))
	if err != nil || len(b) > maxConfigRead {
		return nil, errNotRegular
	}
	return b, nil
}

// serverNameShape is a server name that goes into a rule or a dotted config
// key as it is: no character there could end it or widen it.
var serverNameShape = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// envValue is the value of key in env, or "".
func envValue(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// registry is every harness turns can start, in the order they are listed.
var registry = []Harness{claude{}, codex{}, agy{}, opencode{}, shell{}}

// planned are harnesses listed as coming, which no agent can use yet. None
// is listed now: opencode, the one that was, can run.
var planned = []Info{}

// Get returns the harness turns can start under name.
func Get(name string) (Harness, bool) {
	for _, h := range registry {
		if h.Info().Name == name {
			return h, true
		}
	}
	return nil, false
}

// All is every harness turns can start, in the order they are listed.
func All() []Harness { return registry }

// StateDir is one folder a harness keeps state in, and the paths in it it
// writes. Env is the variable the harness reads the folder from (CODEX_HOME,
// XDG_DATA_HOME), or "" when none moves it; Default is the folder, relative
// to HOME, when Env is unset, empty or not an absolute path. Every
// variable a harness reads for the folder is named, so a person who sets
// one keeps their state writable (found in review 2026-12-07:
// t_be441d7bc08a9c3d, CODEX_HOME; t_45380dd238dd5747, XDG_DATA_HOME).
//
// Session says the folder holds only the harness's state, never its login
// or config, so a walled turn of the harness keeps it in a folder of the
// session's own: Env is set to that folder (SessionStateEnv), the wall lets
// the turn write it whole, and nothing of the person's is written for it.
// His rule (2026-12-07): a tool's state goes to a folder per session,
// through the variable the tool itself reads; its login and config stay
// where they are. A Session folder needs an Env, and is not in State.
//
// Make are the entries of Paths the harness cannot start without, which
// the runner makes, empty, when they are missing and their folder is there,
// before it builds a walled turn's wall (StateMade). A name that ends in
// "/" is a folder. On Linux the wall can only allow a path that is there
// when it is built, and the folder that holds it is not writable, so the
// harness could never make it itself (codex on a machine where it never ran
// outside a wall, 2026-12-20, t_456a96ac89f07f19). No pattern: a name made
// for one schema would be wrong for the next.
type StateDir struct {
	Env, Default string
	Paths        []string
	Session      bool
	Make         []string
}

// ExpectedDir is one folder of paths a wall refuses a harness on purpose
// (Info.Expected): Env, Default and Paths as a StateDir's, with Why, in
// fixed words, why the wall refuses them. A Paths entry may hold "*" in any
// part, and matches what is below it too.
type ExpectedDir struct {
	Env, Default string
	Paths        []string
	Why          string
}

// ExpectedPath is one path a wall refuses on purpose: Rel below Root, as
// ExpectedDir found it in one environment, and why.
type ExpectedPath struct{ Root, Rel, Why string }

// Expected is every harness's Expected, as each environment of envs names
// its folders (the turn's own, whose HOME may be the session's, and the
// runner's), each once: a turn of one harness runs others (a Claude turn may
// run codex exec), so every list counts.
func Expected(envs ...[]string) []ExpectedPath {
	var out []ExpectedPath
	seen := map[ExpectedPath]bool{}
	for _, env := range envs {
		home := envValue(env, "HOME")
		for _, h := range registry {
			for _, d := range h.Info().Expected {
				root, below := "", ""
				switch {
				case filepath.IsAbs(d.Default):
					root = d.Default
				case d.Env != "" && filepath.IsAbs(envValue(env, d.Env)):
					root = envValue(env, d.Env)
				case filepath.IsAbs(home):
					root, below = home, d.Default
				}
				if root == "" {
					continue
				}
				for _, rel := range d.Paths {
					p := ExpectedPath{Root: root, Rel: filepath.Join(below, rel), Why: d.Why}
					if !seen[p] {
						seen[p] = true
						out = append(out, p)
					}
				}
			}
		}
	}
	return out
}

// Match says path is p's or below it, root as given: each part of p's Rel
// matches its part of path by filepath.Match.
func (p ExpectedPath) Match(root, path string) bool {
	rest, ok := strings.CutPrefix(path, strings.TrimSuffix(root, "/")+"/")
	if !ok {
		return false
	}
	want, got := strings.Split(p.Rel, "/"), strings.Split(rest, "/")
	if len(got) < len(want) {
		return false
	}
	for i, w := range want {
		if ok, err := filepath.Match(w, got[i]); err != nil || !ok {
			return false
		}
	}
	return true
}

// SessionStateEnv points each of info's Session state folders at a folder
// of dir, the session's own state folder: Env set to dir joined with
// Default, so the layout below it is the one the harness keeps under HOME.
// It is set on the turn's environment, which every command the agent runs
// inherits too.
func SessionStateEnv(info Info, dir string) []string {
	var env []string
	for _, d := range info.State {
		if d.Session && d.Env != "" {
			env = append(env, d.Env+"="+filepath.Join(dir, d.Default))
		}
	}
	return env
}

// StatePath is one path a walled turn may write outside its own folders:
// Rel, below Root. Root is an anchor the person chose, HOME or a variable's
// value, never a folder below one, so a link anywhere in Rel, the default
// folder included, is checked (wall.Rooted).
type StatePath struct{ Root, Rel string }

// State is every harness's State, each once, in the order listed: what a
// walled turn may write of the person's. env is the runner's environment:
// each folder is its Env's value there, as Root, else Default below env's
// HOME, with HOME as Root. A folder env does not name is left out.
func State(env []string) []StatePath {
	return statePaths(env, func(d StateDir) []string { return d.Paths })
}

// StateMade is every harness's Make (StateDir.Make), each once, its Root
// and Rel as State finds them, a folder's Rel ending in "/".
func StateMade(env []string) []StatePath {
	return statePaths(env, func(d StateDir) []string { return d.Make })
}

// statePaths is State, with each folder's paths taken by paths.
func statePaths(env []string, paths func(StateDir) []string) []StatePath {
	var out []StatePath
	seen := map[StatePath]bool{}
	home := envValue(env, "HOME")
	for _, h := range registry {
		for _, d := range h.Info().State {
			if d.Session {
				continue
			}
			root, below := "", ""
			if d.Env != "" {
				if v := envValue(env, d.Env); filepath.IsAbs(v) {
					root = v
				}
			}
			if root == "" && home != "" {
				root, below = home, d.Default
			}
			if root == "" {
				continue
			}
			for _, rel := range paths(d) {
				p := StatePath{Root: root, Rel: filepath.Join(below, rel)}
				if strings.HasSuffix(rel, "/") {
					p.Rel += "/"
				}
				if !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
		}
	}
	return out
}

// StateOutside is State(env) without info's own State folders that its
// ConfigEnv moves: a turn of that harness in its agent's own home keeps its
// config and state there, and writes none of the person's config folder for
// it (DESIGN_packages 16.5). The other harnesses' State stays, for a tool the
// turn starts that reads the person's folder.
func StateOutside(env []string, info Info) []StatePath {
	all := State(env)
	if info.ConfigEnv == "" {
		return all
	}
	own := State(nil)[:0:0]
	home := envValue(env, "HOME")
	for _, d := range info.State {
		if d.Session || d.Env != info.ConfigEnv {
			continue
		}
		root, below := "", ""
		if v := envValue(env, d.Env); filepath.IsAbs(v) {
			root = v
		} else if home != "" {
			root, below = home, d.Default
		}
		for _, rel := range d.Paths {
			own = append(own, StatePath{Root: root, Rel: filepath.Join(below, rel)})
		}
	}
	return slices.DeleteFunc(all, func(p StatePath) bool { return slices.Contains(own, p) })
}

// InConfig says rel, a path below a home, is in some harness's config
// folder (Info.ConfigDir), or is that folder. home_files never fill an
// agent's own home's config (DESIGN_packages 16.3).
//
// It ignores case: on a disk that does (macOS's default), ~/.CONFIG is
// ~/.config (found in review 2026-12-17). On one that does not, it leaves
// out a few more files than it must, never fewer.
func InConfig(rel string) bool {
	rel = strings.ToLower(filepath.Clean(rel))
	for _, h := range registry {
		d := strings.ToLower(h.Info().ConfigDir)
		if d != "" && (rel == d || strings.HasPrefix(rel, d+"/")) {
			return true
		}
	}
	return false
}

// Names is the name of each harness of All.
func Names() []string {
	out := make([]string, len(registry))
	for i, h := range registry {
		out[i] = h.Info().Name
	}
	return out
}

// NameList is Names for a sentence: "claude or codex".
func NameList() string { return joinNames(Names()) }

// AgentNames is the name of each harness an agent can be saved on: every one
// of All but a harness with no model (Info.NoModel), which a turn names and
// no agent is saved on.
func AgentNames() []string {
	var out []string
	for _, h := range registry {
		if i := h.Info(); !i.NoModel {
			out = append(out, i.Name)
		}
	}
	return out
}

// AgentNameList is AgentNames for a sentence, as NameList is Names.
func AgentNameList() string { return joinNames(AgentNames()) }

// joinNames is the join NameList makes, so its shapes can be checked without
// changing the registry: "a", "a or b", "a, b or c".
func joinNames(n []string) string {
	if len(n) < 2 {
		return strings.Join(n, "")
	}
	return strings.Join(n[:len(n)-1], ", ") + " or " + n[len(n)-1]
}

// Planned are the harnesses listed as coming, which no agent can use yet.
func Planned() []Info { return planned }

// PlannedList is Planned's names for a sentence, as NameList does for the
// registry: "gemini", or "gemini or goose" once a second is planned; "" while
// none is.
func PlannedList() string {
	n := make([]string, len(planned))
	for i, p := range planned {
		n[i] = p.Name
	}
	return joinNames(n)
}

// resumeIDShape is the shape of a vendor's resume id: it is only ever an
// argument after "--" or of --resume, and never starts with a dash.
var resumeIDShape = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// stdoutLine is the fields of a JSON line of a child's stdout that name a
// resume id. Each line is decoded whole, so text inside a reply cannot pose
// as the id.
type stdoutLine struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id"`
	ThreadID  string `json:"thread_id"`
	// agy's: the conversation and the turn's status.
	ConversationID string `json:"conversation_id"`
	Status         string `json:"status"`
}

func decodeLine(line []byte) (stdoutLine, bool) {
	var v stdoutLine
	return v, json.Unmarshal(line, &v) == nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// OpenFile opens the file name of folder for reading, if it is a regular
// file. It never waits: a named pipe there opens at once and is refused, as
// any other file that is not a regular one is.
func OpenFile(folder *os.Root, name string) (*os.File, error) {
	f, err := folder.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, errNotRegular
	}
	return f, nil
}

var errNotRegular = errors.New("harness: not a regular file")

// HomeLogin is how a tool keeps a login of its own in an agent's home
// (Info.HomeLogin): the vendor's own commands, run with the tool's switch
// at the home (HomeSwitch).
type HomeLogin struct {
	// Login and Logout are the arguments of the vendor's own sign-in and
	// sign-out commands, such as auth login. Login is empty for a tool
	// whose sign-in is the program run with no arguments (agy); Logout is
	// empty for a tool with no sign-out command. The status command is
	// Info.StatusArgs.
	Login, Logout []string
	// Pin are arguments that go before every other argument of every
	// command run on a home's login: the turn, the status probe, the
	// sign-in and the sign-out. On the command line, so the agent cannot
	// change them in its own config (codex's file storage).
	Pin []string
	// Clear are every environment variable that makes the tool use another
	// credential than the login in its config folder: an API key, a token,
	// another account's profile, a cloud provider. Stores are the variables
	// that name where the tool looks for a stored credential, each with the
	// folder in the home it is pointed at. Both measured per version and
	// cited in the harness's file. With the switch they are the whole of
	// what a command on a home's login may take a credential from
	// (HomeLoginPins): every one is set by AgentBus, Clear ones to nothing,
	// in each layer that could set it (HomeLoginEnv, Settings).
	Clear  []string
	Stores map[string]string
	// Set are variables a command on a home's login gets at a fixed value,
	// each NAME to its value, whatever the environment held: a switch the
	// tool reads to choose where it keeps the login (agy's D-Bus session
	// bus, off, so a Linux keyring never holds it). Pinned as Clear is.
	Set map[string]string
	// Settings, when the tool reads environment variables from settings
	// files the agent or its folder can write (claude's env blocks), is the
	// arguments that put pins in the highest of those layers AgentBus
	// controls, the command line, so no file below it can set one back.
	// Nil for a tool whose files cannot (codex: -c wins over config.toml,
	// and its built-in openai provider cannot be redefined).
	Settings func(pins map[string]string) []string
	// Files are where the tool keeps the home's login, relative to the
	// home, where it is a file (codex's .codex/auth.json; claude's
	// .claude/.credentials.json on Linux). A regular file there says the
	// home holds a login of its own; it is never read. A login the tool
	// keeps elsewhere (claude's Keychain item on macOS) is known by the
	// runner's record that its probe once read the home signed in
	// (run.AgentHomes.MarkSignedIn).
	Files []string
}

// HomeSwitch is the variable that points info's tool at an agent's home,
// and its value: ConfigEnv at <home>/<ConfigDir>, or, for a harness with no
// ConfigEnv, HOME at home, which moves every folder the tool keeps under
// it. ok is false for a harness with no HomeLogin.
func HomeSwitch(info Info, home string) (name, value string, ok bool) {
	switch {
	case info.HomeLogin == nil:
		return "", "", false
	case info.ConfigEnv != "":
		return info.ConfigEnv, filepath.Join(home, info.ConfigDir), true
	}
	return "HOME", home, true
}

// HomeVars are the variables that point a program at a folder of the
// user's home. A command with HOME moved to another home goes without
// them, so each falls back under its HOME (run's turns in a home of their
// own, and HomeLoginPins for a HOME switch).
var HomeVars = []string{"HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"}

// HomeEnv is the switch that points info's tool at an agent's home
// (HomeSwitch), as NAME=value. Nil for a harness with no HomeLogin.
func HomeEnv(info Info, home string) []string {
	name, value, ok := HomeSwitch(info, home)
	if !ok {
		return nil
	}
	return []string{name + "=" + value}
}

// HomeCommand is the argv after the program of a command of info on the
// login in the agent home home, before args: its Pin, then the pins of
// HomeLoginPins in the tool's settings layer (HomeLogin.Settings). The
// turn and the probe both start theirs with it. The line the person runs
// (HomeLoginLine) carries the switch and Pin only.
func HomeCommand(info Info, home string, args []string) []string {
	if info.HomeLogin == nil {
		return slices.Clone(args)
	}
	out := slices.Clone(info.HomeLogin.Pin)
	if info.HomeLogin.Settings != nil {
		out = append(out, info.HomeLogin.Settings(HomeLoginPins(info, home))...)
	}
	return append(out, args...)
}

// HomeLoginLine is the one shell line the person runs on the runner's
// machine to sign the agent home home in to info's tool: the tool's own,
// unmodified sign-in, started as a turn and the probe on the home's login
// start theirs. Its environment is homeLoginVars, the one source of
// HomeLoginEnv: every pin at nothing removed with env -u (the Clear ones
// first, in the entry's order), then the switch and every other pin set.
// Its arguments are HomeCommand's with Login as the subcommand, so the
// settings-layer pins (claude's --settings) are on it too. Such as
//
//	env -u CODEX_ACCESS_TOKEN -u CODEX_API_KEY -u OPENAI_API_KEY CODEX_HOME=/x/.codex codex -c 'cli_auth_credentials_store="file"' login
//	env -u SSH_CONNECTION ... HOME=/x DBUS_SESSION_BUS_ADDRESS=disabled: agy
//
// So a sign-in run where a variable of the person's shell would move the
// login (agy over SSH) stores it where the turns look. The runner reports
// it for each agent home (queue.HomeLogin.Line); AgentBus runs no sign-in
// itself. Each word is quoted for a POSIX shell where it needs to be. ""
// for a harness with no HomeLogin.
func HomeLoginLine(info Info, home string) string {
	unset, set := homeLoginVars(info, home)
	if set == nil {
		return ""
	}
	words := []string{"env"}
	for _, k := range unset {
		words = append(words, "-u", k)
	}
	for _, kv := range set {
		k, v, _ := strings.Cut(kv, "=")
		words = append(words, k+"="+shellWord(v))
	}
	words = append(words, shellWord(info.Name))
	for _, a := range HomeCommand(info, home, info.HomeLogin.Login) {
		words = append(words, shellWord(a))
	}
	return strings.Join(words, " ")
}

// homeLoginVars is what a command of info on the login in the agent home
// home does to its environment, from HomeLoginPins: unset, the variables
// it removes (Clear in the entry's order, then the others sorted), and
// set, NAME=value for each it sets (the switch first, then sorted). Nil set
// for a harness with no HomeLogin.
func homeLoginVars(info Info, home string) (unset, set []string) {
	name, value, ok := HomeSwitch(info, home)
	if !ok {
		return nil, nil
	}
	pins := HomeLoginPins(info, home)
	unset = slices.Clone(info.HomeLogin.Clear)
	var rest, others []string
	for k, v := range pins {
		switch {
		case v == "" && !slices.Contains(unset, k):
			rest = append(rest, k)
		case v != "" && k != name:
			others = append(others, k+"="+v)
		}
	}
	slices.Sort(rest)
	slices.Sort(others)
	return append(unset, rest...), append([]string{name + "=" + value}, others...)
}

// shellWord is w as one word of a POSIX shell: as it is when it holds only
// letters, digits and -_./:=@%+, else in single quotes.
func shellWord(w string) string {
	if w != "" && strings.Trim(w, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_./:=@%+") == "" {
		return w
	}
	return "'" + strings.ReplaceAll(w, "'", `'\''`) + "'"
}

// HomeLoginPins is every credential source a command of info on the login
// in the agent home home may see, each with the value AgentBus gives it:
// the switch at the home (HomeSwitch), each Stores variable at its folder
// in the home, each Set variable at its value, and each Clear variable,
// and, for a HOME switch, each other of HomeVars, at nothing. The one list:
// the turn and the probe take their environment
// (HomeLoginEnv) and their settings layer (HomeCommand) from it, so what
// the two layers hold cannot drift apart. Nil for a harness with no
// HomeLogin.
func HomeLoginPins(info Info, home string) map[string]string {
	name, value, ok := HomeSwitch(info, home)
	if !ok {
		return nil
	}
	pins := map[string]string{name: value}
	if name == "HOME" {
		for _, k := range HomeVars {
			if k != name {
				pins[k] = ""
			}
		}
	}
	for k, rel := range info.HomeLogin.Stores {
		pins[k] = filepath.Join(home, rel)
	}
	for k, v := range info.HomeLogin.Set {
		pins[k] = v
	}
	for _, k := range info.HomeLogin.Clear {
		pins[k] = ""
	}
	return pins
}

// HomeLoginEnv is env for a command of info on the login in the agent home
// home, with every pin of HomeLoginPins in place of what env held: a pin
// at nothing is removed, any other set.
func HomeLoginEnv(info Info, home string, env []string) []string {
	unset, set := homeLoginVars(info, home)
	return withEnv(slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(unset, k)
	}), set)
}
