package harness

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// settingsEnv parses the "env" block of a --settings argument. Empty if none.
func settingsEnv(t *testing.T, args []string) map[string]string {
	t.Helper()
	for i := 0; i+1 < len(args); i++ {
		if args[i] != "--settings" {
			continue
		}
		var v struct {
			Env map[string]string `json:"env"`
		}
		if err := json.Unmarshal([]byte(args[i+1]), &v); err != nil {
			t.Fatalf("--settings is not JSON: %v (%q)", err, args[i+1])
		}
		return v.Env
	}
	return nil
}

// envVal is the value of name= in a process-env slice, and whether it was set.
func envVal(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, _ := strings.Cut(kv, "="); k == name {
			return v, true
		}
	}
	return "", false
}

// The gateway address must reach Claude Code through --settings, never a
// non-empty process env var: a user's own settings.json "env" block, or a
// cloned project's .claude/settings.json, overrides an env var and would
// redirect every model call off our gateway, past recording and review
// (VERIFY_copy_level.md check 2; agy review live on claude 2.1.330, 2026-11-22).
// This holds on EVERY access path — a bypass left on one is the whole bypass.
func TestClaudeWireAllPathsPinGatewayInSettings(t *testing.T) {
	const base = "http://127.0.0.1:8787/s/s1/t/t_1"
	for _, c := range []struct {
		name   string
		wire   func() (env, args []string)
		secret string // an env key that must stay in env, never argv
	}{
		{"Wire", func() ([]string, []string) { return claude{}.Wire(base) }, ""},
		{"WireAPI", func() ([]string, []string) { return claude{}.WireAPI(APIWire{Base: base, Placeholder: "abs_standin"}) }, ""},
		{"WireOpenRouter", func() ([]string, []string) {
			return claude{}.WireOpenRouter(OpenRouterWire{Base: base, Key: "sk-real-key"})
		}, "ANTHROPIC_AUTH_TOKEN"},
	} {
		env, args := c.wire()
		if v, ok := envVal(env, "ANTHROPIC_BASE_URL"); ok && v != "" {
			t.Errorf("%s: gateway in a non-empty env var %q; settings.json would override it", c.name, v)
		}
		if got := settingsEnv(t, args)["ANTHROPIC_BASE_URL"]; got != base {
			t.Errorf("%s: --settings gateway %q, want %q", c.name, got, base)
		}
		// A real OpenRouter key must not reach argv (ps-readable); it stays in env.
		if c.secret != "" {
			if _, inSettings := settingsEnv(t, args)[c.secret]; inSettings {
				t.Errorf("%s: %s is in --settings argv, want it only in env (a real key is ps-readable)", c.name, c.secret)
			}
			if v, ok := envVal(env, c.secret); !ok || v == "" {
				t.Errorf("%s: %s not carried in env (%q, %v)", c.name, c.secret, v, ok)
			}
		}
	}
}

// Every relayed credential path (WireAPI, and WireOpenRouter when the key is a
// per-turn stand-in) pins its stand-in auth token in --settings and clears it in
// env, so a settings.json ANTHROPIC_AUTH_TOKEN cannot preempt it (which makes
// the relay reject the call with 401). Model aliases ride in --settings too.
func TestClaudeRelayedCredsPinnedInSettings(t *testing.T) {
	const base = "http://127.0.0.1:8787/s/s1/t/t_1"
	const standin = "abs_standin"

	apiEnv, apiArgs := claude{}.WireAPI(APIWire{Base: base, Placeholder: standin})
	if s := settingsEnv(t, apiArgs); s["ANTHROPIC_AUTH_TOKEN"] != standin || s["ANTHROPIC_API_KEY"] != "" {
		t.Errorf("WireAPI --settings auth=%q api_key=%q, want stand-in and empty api key", s["ANTHROPIC_AUTH_TOKEN"], s["ANTHROPIC_API_KEY"])
	}
	if v, ok := envVal(apiEnv, "ANTHROPIC_AUTH_TOKEN"); !ok || v != "" {
		t.Errorf("WireAPI env ANTHROPIC_AUTH_TOKEN=%q (set %v), want cleared", v, ok)
	}

	// Relayed OpenRouter: stand-in in --settings, env cleared, model aliases pinned.
	orEnv, orArgs := claude{}.WireOpenRouter(OpenRouterWire{Base: base, Key: standin, StandIn: true, Model: "m/x"})
	s := settingsEnv(t, orArgs)
	if s["ANTHROPIC_AUTH_TOKEN"] != standin {
		t.Errorf("relayed WireOpenRouter --settings auth=%q, want the stand-in (else settings.json preempts it, 401)", s["ANTHROPIC_AUTH_TOKEN"])
	}
	if s["ANTHROPIC_MODEL"] != "m/x" || s["CLAUDE_CODE_SUBAGENT_MODEL"] != "m/x" {
		t.Errorf("relayed WireOpenRouter model aliases not pinned in --settings: %q / %q", s["ANTHROPIC_MODEL"], s["CLAUDE_CODE_SUBAGENT_MODEL"])
	}
	if v, ok := envVal(orEnv, "ANTHROPIC_AUTH_TOKEN"); !ok || v != "" {
		t.Errorf("relayed WireOpenRouter env ANTHROPIC_AUTH_TOKEN=%q (set %v), want cleared", v, ok)
	}
}

// A Copy turn's two --settings (the gateway env from Wire, the sandbox from
// Args) are folded into one, keeping both top-level keys and taking the first's
// place. A turn with one --settings is unchanged.
func TestClaudeCombineSettings(t *testing.T) {
	// Two --settings: merged into one carrying both env and sandbox.
	in := []string{"--settings", `{"env":{"ANTHROPIC_BASE_URL":"gw"}}`, "-p", "--model", "haiku",
		"--settings", `{"sandbox":{"enabled":true}}`, "--", "hi"}
	got := claude{}.CombineSettings(in)
	if got[0] != "--settings" {
		t.Fatalf("merged --settings not first: %q", got)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(got[1]), &v); err != nil {
		t.Fatalf("merged value not JSON: %v", err)
	}
	if _, ok := v["env"]; !ok {
		t.Errorf("merged lost env: %q", got[1])
	}
	if _, ok := v["sandbox"]; !ok {
		t.Errorf("merged lost sandbox: %q", got[1])
	}
	if rest := strings.Join(got[2:], " "); rest != "-p --model haiku -- hi" {
		t.Errorf("rest reordered or dropped: %q", rest)
	}
	if n := strings.Count(strings.Join(got, "\x00"), "--settings"); n != 1 {
		t.Errorf("want exactly one --settings, got %d", n)
	}
	// One --settings: unchanged.
	one := []string{"--settings", `{"env":{"X":"1"}}`, "-p", "--", "hi"}
	if g := (claude{}).CombineSettings(one); !slices.Equal(g, one) {
		t.Errorf("single --settings changed: %q", g)
	}
	// A flag VALUE equal to "--settings" (a hint, a tool rule, the prompt) must
	// not be read as a flag: counting it would leave two real --settings and make
	// claude drop the gateway one (live, claude 2.1.330). Here the only real
	// --settings is the gateway's; the poison value is --append-system-prompt's.
	poison := []string{"--settings", `{"env":{"ANTHROPIC_BASE_URL":"gw"}}`, "--append-system-prompt", "--settings",
		"--allowedTools", "Bash", "--", "--settings"}
	if g := (claude{}).CombineSettings(poison); !slices.Equal(g, poison) {
		t.Errorf("a flag value of --settings poisoned the merge: %q", g)
	}
}

// --settings pins the settings a real home's (or a cloned repo's) settings.json
// could use to route a call off our gateway or override the sign-in: the
// alternate-backend switches, custom headers, and apiKeyHelper (all measured
// live on claude 2.1.330). This holds on every claude turn (personal runner).
func TestClaudeSettingsPinBypassVectors(t *testing.T) {
	// IPv6 loopback listener: its exact host:port must be exempted (a "::1"
	// token does not match "[::1]:8787" in claude's NO_PROXY).
	_, args := claude{}.Wire("http://[::1]:8787/s/s1/t/t_1")
	env := settingsEnv(t, args)
	// Every alternate-backend / header / socket switch is pinned empty.
	for _, k := range claudePinnedEnv {
		if v, ok := env[k]; !ok || v != "" {
			t.Errorf("--settings env %s = %q (set %v), want pinned empty (settings.json could route off the gateway)", k, v, ok)
		}
	}
	for _, k := range []string{"NO_PROXY", "no_proxy"} {
		v := env[k]
		for _, want := range []string{"127.0.0.1", "[::1]:8787"} {
			if !strings.Contains(","+v+",", ","+want+",") {
				t.Errorf("--settings env %s = %q, want it to exempt loopback %q", k, v, want)
			}
		}
	}
	// A non-loopback gateway (a LAN/Tailscale -listen IP) is also exempted: there
	// is no whole-process wall any more, so it is reached directly, not through a
	// settings.json proxy that could not reach it.
	_, lan := claude{}.Wire("http://192.168.1.2:8787/s/s1/t/t_1")
	if np := settingsEnv(t, lan)["NO_PROXY"]; !strings.Contains(","+np+",", ",192.168.1.2:8787,") {
		t.Errorf("NO_PROXY %q does not exempt the LAN gateway; a settings.json proxy would divert it", np)
	}
	var full map[string]any
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--settings" {
			if err := json.Unmarshal([]byte(args[i+1]), &full); err != nil {
				t.Fatalf("--settings not JSON: %v", err)
			}
		}
	}
	if full["apiKeyHelper"] != "" {
		t.Errorf("--settings apiKeyHelper = %v, want \"\" (a settings.json helper would preempt the stand-in)", full["apiKeyHelper"])
	}
}

// In AgentBus's wall (a Copy turn) Claude Code's own sandbox is off, by a
// --settings that the person's settings.json and a project's cannot undo, and
// folds into the gateway's one. Outside the wall Claude Code gets no sandbox
// setting of AgentBus's at all.
func TestClaudeWalledSandboxOff(t *testing.T) {
	var c claude
	args := c.Args(Turn{InWall: true, Prompt: "hi"})
	i := slices.Index(args, "--settings")
	if i < 0 || args[i+1] != `{"sandbox":{"enabled":false}}` {
		t.Fatalf("a walled turn's args %q do not turn Claude Code's sandbox off", args)
	}
	_, wire := c.Wire("http://127.0.0.1:1/s/s/t/t")
	all := c.CombineSettings(append(wire, args...))
	if n := strings.Count(strings.Join(all, "\x00"), "--settings"); n != 1 {
		t.Fatalf("%d --settings after folding, want 1: %q", n, all)
	}
	var merged map[string]any
	if err := json.Unmarshal([]byte(all[slices.Index(all, "--settings")+1]), &merged); err != nil {
		t.Fatal(err)
	}
	if sb, _ := merged["sandbox"].(map[string]any); sb["enabled"] != false || merged["env"] == nil {
		t.Fatalf("folded settings %v, want the gateway env and the sandbox off", merged)
	}
	if slices.Contains(c.Args(Turn{Prompt: "hi"}), "--settings") {
		t.Fatal("a turn outside the wall got a --settings of its own")
	}
}

// In the wall Claude Code saves no session, or it drops each summary of a long
// conversation: the wall refuses its projects folder (#877). Outside the wall
// it saves them as it always has.
func TestClaudeWalledSavesNoSession(t *testing.T) {
	const flag = "--no-session-persistence"
	var c claude
	for _, turn := range []Turn{{Prompt: "hi"}, {Prompt: "hi", ResumeID: "r-1"}} {
		if slices.Contains(c.Args(turn), flag) {
			t.Errorf("a turn outside the wall got %s (resume %q)", flag, turn.ResumeID)
		}
		turn.InWall = true
		if !slices.Contains(c.Args(turn), flag) {
			t.Errorf("a walled turn has no %s (resume %q)", flag, turn.ResumeID)
		}
	}
}

// The own-login path clears ANTHROPIC_API_KEY and ANTHROPIC_AUTH_TOKEN, in
// --settings and in the process env, so neither a settings.json key nor one
// set where agentbus started (#208: the Claude desktop app sets
// ANTHROPIC_AUTH_TOKEN for its own gateway) is sent in place of the tool's own
// login. CLAUDE_CODE_OAUTH_TOKEN, one form of that login, is left as it is.
func TestClaudeWireOwnLoginClearsKeys(t *testing.T) {
	const base = "http://127.0.0.1:8787/s/s1/t/t_1"
	env, args := claude{}.Wire(base)
	s := settingsEnv(t, args)
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN"} {
		if v, ok := s[k]; !ok || v != "" {
			t.Errorf("--settings %s = %q (set %v), want cleared", k, v, ok)
		}
		if v, ok := envVal(env, k); !ok || v != "" {
			t.Errorf("env %s = %q (set %v), want cleared", k, v, ok)
		}
	}
	if _, ok := s["CLAUDE_CODE_OAUTH_TOKEN"]; ok {
		t.Error("--settings sets CLAUDE_CODE_OAUTH_TOKEN, the tool's own login")
	}
	if _, ok := envVal(env, "CLAUDE_CODE_OAUTH_TOKEN"); ok {
		t.Error("env sets CLAUDE_CODE_OAUTH_TOKEN, the tool's own login")
	}
}

// The session id claude's result line names, and only one shaped like an id. A
// turn outside the box records it (run's resumeOf).
func TestClaudeResumeID(t *testing.T) {
	h, _ := Get("claude")
	const id = "0b5b9a7e-1111-4222-8333-444455556666"
	for _, tc := range []struct{ line, want string }{
		{`{"type":"result","session_id":"` + id + `"}`, id},
		{`{"type":"assistant","session_id":"not-the-result"}`, "keep"},
		{`{"type":"result","session_id":"--dangerously-skip-permissions"}`, "keep"},
		{"no json here", "keep"},
	} {
		if got := h.ResumeID([]byte(tc.line), "keep"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.line, got, tc.want)
		}
	}
}
