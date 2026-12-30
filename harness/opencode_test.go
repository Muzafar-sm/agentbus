package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// runConfig is the run's OpenCode config of env, decoded.
func runConfig(t *testing.T, env []string) map[string]any {
	t.Helper()
	v := envValue(env, opencodeConfigEnv)
	var cfg map[string]any
	if err := json.Unmarshal([]byte(v), &cfg); err != nil {
		t.Fatalf("%s is not JSON: %v\n%s", opencodeConfigEnv, err, v)
	}
	return cfg
}

// On OpenRouter, opencode gets a provider of the run's own at the service,
// reading the key from the named variable itself, with the title agent off.
// The key is in no argument and not in the config.
func TestOpencodeWireOpenRouter(t *testing.T) {
	h, ok := Get("opencode")
	if !ok {
		t.Fatal("opencode is not registered")
	}
	env, args := h.WireOpenRouter(OpenRouterWire{Base: "http://127.0.0.1:7/s/s1/t/t_1/openrouter",
		KeyEnv: "OPENROUTER_API_KEY", Key: "sk-or-secret", Model: "z-ai/glm-5.3-flash"})
	if len(args) != 0 {
		t.Errorf("args %q", args)
	}
	if strings.Contains(strings.Join(env, "\n"), "sk-or-secret") {
		t.Error("the key is in the child's config")
	}
	cfg := runConfig(t, env)
	p := cfg["provider"].(map[string]any)[opencodeProvider].(map[string]any)
	opts := p["options"].(map[string]any)
	if p["npm"] != "@ai-sdk/openai-compatible" || opts["baseURL"] != "http://127.0.0.1:7/s/s1/t/t_1/openrouter/v1" ||
		opts["apiKey"] != "{env:OPENROUTER_API_KEY}" {
		t.Errorf("provider %v", p)
	}
	if _, ok := p["models"].(map[string]any)["z-ai/glm-5.3-flash"]; !ok || cfg["model"] != "agentbus_openrouter/z-ai/glm-5.3-flash" {
		t.Errorf("model %v, models %v", cfg["model"], p["models"])
	}
	if title := cfg["agent"].(map[string]any)["title"].(map[string]any); title["disable"] != true {
		t.Errorf("title agent %v", title)
	}
	if cfg["share"] != "disabled" || cfg["autoupdate"] != false {
		t.Errorf("share %v autoupdate %v", cfg["share"], cfg["autoupdate"])
	}
}

// The turn's agent is added to the run's config, the wire's provider and
// title setting kept: every command no allow rule names is refused, "*"
// coming first since OpenCode's last matching rule wins.
// A provider is wired as OpenRouter is, as a provider of its own named
// agentbus_<name>, at the service's path for it.
func TestOpencodeWireProvider(t *testing.T) {
	h, _ := Get("opencode")
	for _, p := range Providers {
		if !Offers(h.Info(), p.Name) {
			t.Errorf("opencode does not offer %s", p.Name)
		}
		env, _ := h.WireOpenRouter(OpenRouterWire{Base: "http://127.0.0.1:7/s/s1/t/t_1" + ProviderPrefix(p.Name),
			KeyEnv: "AGENTBUS_PROVIDER_KEY", Key: "abs_stand-in", StandIn: true, Model: p.Models[0], Provider: p.Name, Label: p.Label})
		cfg := runConfig(t, env)
		id := "agentbus_" + p.Name
		pr, ok := cfg["provider"].(map[string]any)[id].(map[string]any)
		if !ok {
			t.Fatalf("%s: provider %v", p.Name, cfg["provider"])
		}
		opts := pr["options"].(map[string]any)
		if pr["npm"] != "@ai-sdk/openai-compatible" || pr["name"] != p.Label ||
			opts["baseURL"] != "http://127.0.0.1:7/s/s1/t/t_1/p/"+p.Name+"/v1" || opts["apiKey"] != "{env:AGENTBUS_PROVIDER_KEY}" {
			t.Errorf("%s: provider %v", p.Name, pr)
		}
		if cfg["model"] != id+"/"+p.Models[0] {
			t.Errorf("%s: model %v", p.Name, cfg["model"])
		}
		if strings.Contains(strings.Join(env, "\n"), "abs_stand-in") {
			t.Errorf("%s: the placeholder is in the config", p.Name)
		}
	}
	for _, name := range []string{"claude", "codex", "agy"} {
		h, _ := Get(name)
		for _, p := range Providers {
			if Offers(h.Info(), p.Name) {
				t.Errorf("%s offers %s", name, p.Name)
			}
		}
	}
}

func TestOpencodeTurnEnv(t *testing.T) {
	h, _ := Get("opencode")
	env, _ := h.WireOpenRouter(OpenRouterWire{Base: "http://b/openrouter", KeyEnv: "K_KEY", Model: "m"})
	turn := Turn{Writes: Writes{Edit: []string{"/work"}}}
	set := TurnEnv(h, turn, env)
	if len(set) != 1 || !strings.HasPrefix(set[0], opencodeConfigEnv+"=") {
		t.Fatalf("set %q", set)
	}
	raw := strings.TrimPrefix(set[0], opencodeConfigEnv+"=")
	cfg := runConfig(t, set)
	if cfg["model"] != "agentbus_openrouter/m" || cfg["agent"].(map[string]any)["title"] == nil {
		t.Errorf("the wire's config was not kept: %s", raw)
	}
	ag := cfg["agent"].(map[string]any)[opencodeAgent].(map[string]any)
	perm := ag["permission"].(map[string]any)
	if ag["mode"] != "primary" || perm["edit"] != "allow" || perm["task"] != "deny" {
		t.Errorf("agent %v", ag)
	}
	if !strings.Contains(raw, `"bash":{"*":"allow"}`) {
		t.Errorf("a command is not allowed: %s", raw)
	}

	// No edit rule: edits are refused; subagents stay off on every turn.
	cfg = runConfig(t, TurnEnv(h, Turn{}, env))
	perm = cfg["agent"].(map[string]any)[opencodeAgent].(map[string]any)["permission"].(map[string]any)
	if perm["edit"] != "deny" || perm["task"] != "deny" {
		t.Errorf("permission %v", perm)
	}
	// A command starting with a character that sorts before "*" still comes
	// after it.
	b, _ := json.Marshal(orderedRules{"*": "deny", "!x *": "allow", "a *": "allow"})
	if string(b) != `{"*":"deny","!x *":"allow","a *":"allow"}` {
		t.Errorf("ordered %s", b)
	}
}

func TestOpencodeArgs(t *testing.T) {
	h, _ := Get("opencode")
	// The prompt is on stdin, never an argument: opencode 2.1.1 changes a
	// message argument (StdinPrompt).
	if got, want := h.Args(Turn{Prompt: "hi", Model: "m"}), []string{"run", "--standalone", "--format", "json", "--agent", "agentbus"}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	id := "ses_19a7c2e4f5b6Ab3dE4fG5hI6jK"
	if got, want := h.Args(Turn{Prompt: "-p", ResumeID: id}), []string{"run", "--standalone", "--format", "json", "--agent", "agentbus", "--session", id}; !slices.Equal(got, want) {
		t.Errorf("args %q, want %q", got, want)
	}
	for _, p := range []string{"hi", "-p", "count to 30\n\"one\" per line"} {
		if got, ok := StdinPrompt(h, Turn{Prompt: p}); !ok || got != p {
			t.Errorf("stdin %q %t, want %q", got, ok, p)
		}
	}
}

// The resume id is the sessionID every --format json line carries.
func TestOpencodeResumeID(t *testing.T) {
	h, _ := Get("opencode")
	id := "ses_19a7c2e4f5b6Ab3dE4fG5hI6jK"
	for _, tc := range []struct {
		line, current, want string
	}{
		{`{"type":"step_start","timestamp":1,"sessionID":"` + id + `","part":{}}`, "", id},
		{`{"type":"text","sessionID":"ses_other"}`, id, id},
		{`{"type":"text","sessionID":"ses_short"}`, "", ""},
		{`{"type":"text","sessionID":"--help"}`, "", ""},
		{`{"sessionID":"` + id + `"}`, "", ""},
		{`not json ` + id, "", ""},
	} {
		if got := h.ResumeID([]byte(tc.line), tc.current); got != tc.want {
			t.Errorf("%s (current %q): %q, want %q", tc.line, tc.current, got, tc.want)
		}
	}
}

// A folder is edited only where OpenCode's project is the folder itself: a
// git repository whose root is above it, or a protected file inside it, runs
// the turn without edits.
func TestOpencodeEdit(t *testing.T) {
	h, _ := Get("opencode")
	root := t.TempDir()
	plain := filepath.Join(root, "plain")
	repo := filepath.Join(root, "repo")
	sub := filepath.Join(repo, "sub")
	for _, d := range []string{plain, filepath.Join(repo, ".git"), sub} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		folder, protect, why string
	}{
		{plain, "/elsewhere/policy.toml", ""},
		{repo, "/elsewhere/policy.toml", ""},
		{sub, "/elsewhere/policy.toml", "opencode_repository_above"},
		{plain, filepath.Join(plain, "policy.toml"), "data_folder_inside"},
	} {
		edit, why := h.Edit([]string{tc.folder}, []string{tc.protect})
		if why != tc.why || (why == "") != (len(edit) == 1) {
			t.Errorf("%s: edit %q why %q, want why %q", tc.folder, edit, why, tc.why)
		}
	}
}

// opencode reads its folder's AGENTS.md by itself; a turn's hint has no
// place in it.
func TestOpencodeContext(t *testing.T) {
	h, _ := Get("opencode")
	if !h.Native(nil, "AGENTS.md") || h.Native(nil, "CLAUDE.md") {
		t.Error("Native")
	}
	if h.OwnInstructions(nil, "/f") == "" {
		t.Error("a hint would be given")
	}
	if !h.Info().ToolServer || h.Info().Replay != FormatChatCompletions || !h.Info().ReplayOnOpenRouter ||
		harnessOffers(h, Subscription) || harnessOffers(h, API) || !harnessOffers(h, OpenRouter) {
		t.Errorf("info %+v", h.Info())
	}
}

func harnessOffers(h Harness, kind string) bool { return Offers(h.Info(), kind) }

// In the wall the whole permission map is allow, catch-all first, so no tool
// asks, and subagents stay off on every turn: the last rule that matches wins.
// Outside it every command is allowed, and edits only with an edit folder.
func TestOpencodePermission(t *testing.T) {
	for _, c := range []struct {
		turn Turn
		want string
	}{
		{Turn{InWall: true}, `{"*":"allow","task":"deny"}`},
		{Turn{InWall: true, Writes: Writes{Edit: []string{"/x"}}}, `{"*":"allow","task":"deny"}`},
		{Turn{Writes: Writes{Edit: []string{"/x"}}}, `{"bash":{"*":"allow"},"edit":"allow","task":"deny"}`},
		{Turn{}, `{"bash":{"*":"allow"},"edit":"deny","task":"deny"}`},
	} {
		b, err := json.Marshal(opencodePermission(c.turn))
		if err != nil || string(b) != c.want {
			t.Errorf("%+v: %s %v, want %s", c.turn, b, err, c.want)
		}
	}
}
