package harness

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// Every entry that keeps a login in an agent's home has the switch, a
// status command and the vendor's own sign-in and sign-out; codex pins file
// storage on its command line (DESIGN_login_folders 4), claude and agy pin
// nothing. agy's switch is HOME, and its sign-in is agy itself, with no
// arguments and no sign-out (2026-12-22, agy 1.6.1).
func TestHomeLoginIsData(t *testing.T) {
	for _, h := range registry {
		i := h.Info()
		if i.HomeLogin == nil {
			continue
		}
		if len(i.StatusArgs) == 0 || len(i.HomeLogin.Files) == 0 {
			t.Errorf("%s: a home login needs StatusArgs and Files", i.Name)
		}
		if i.ConfigEnv != "" && (len(i.HomeLogin.Login) == 0 || len(i.HomeLogin.Logout) == 0) {
			t.Errorf("%s: a home login with a config switch has Login and Logout", i.Name)
		}
	}
	want := map[string][]string{
		"claude": nil,
		"codex":  {"-c", `cli_auth_credentials_store="file"`},
		"agy":    nil,
	}
	for name, pin := range want {
		h, _ := Get(name)
		hl := h.Info().HomeLogin
		if hl == nil || !slices.Equal(hl.Pin, pin) {
			t.Errorf("%s: home login %+v, want pin %q", name, hl, pin)
		}
	}
	agy, _ := Get("agy")
	if hl := agy.Info().HomeLogin; len(hl.Login) != 0 || len(hl.Logout) != 0 || !slices.Equal(HomeEnv(agy.Info(), "/h"), []string{"HOME=/h"}) {
		t.Errorf("agy's home login: %+v, switch %q", hl, HomeEnv(agy.Info(), "/h"))
	}
	codex, _ := Get("codex")
	if got := HomeCommand(codex.Info(), "/h", []string{"login"}); !slices.Equal(got, []string{"-c", `cli_auth_credentials_store="file"`, "login"}) {
		t.Errorf("codex's sign-in: %q", got)
	}
}

// claudeSources are the credential sources Claude Code's docs name
// (code.claude.com/docs/en/authentication, "Authentication precedence",
// and /env-vars, read 2026-12-21, claude 2.1.353), each with what a command
// on a home's login must see: "" for a variable that selects another
// credential, and the folder in the home "/h" for one that names where a
// credential is kept. Named here, not read from the harness's data, so a
// source left out of the data fails.
var claudeSources = map[string]string{
	"CLAUDE_CONFIG_DIR": "/h/.claude", "CLAUDE_SECURESTORAGE_CONFIG_DIR": "/h/.claude", "ANTHROPIC_CONFIG_DIR": "/h/.config/anthropic",
	"ANTHROPIC_AUTH_TOKEN": "", "ANTHROPIC_API_KEY": "", "CLAUDE_CODE_OAUTH_TOKEN": "",
	"CLAUDE_CODE_OAUTH_REFRESH_TOKEN": "", "CLAUDE_CODE_OAUTH_SCOPES": "",
	"ANTHROPIC_PROFILE": "", "ANTHROPIC_FEDERATION_RULE_ID": "", "ANTHROPIC_ORGANIZATION_ID": "",
	"CLAUDE_CODE_USE_BEDROCK": "", "CLAUDE_CODE_USE_VERTEX": "", "CLAUDE_CODE_USE_FOUNDRY": "",
	"CLAUDE_CODE_USE_MANTLE": "", "CLAUDE_CODE_USE_ANTHROPIC_AWS": "", "CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD": "",
}

// codexSources are codex's (codex-rs/login/src/auth/manager.rs on main,
// read 2026-12-21, codex-cli 0.164.0).
var codexSources = map[string]string{
	"CODEX_HOME": "/h/.codex", "CODEX_ACCESS_TOKEN": "", "CODEX_API_KEY": "", "OPENAI_API_KEY": "",
}

// agySources are agy's (Linux VM, agy 1.6.1, 2026-12-22): HOME is its
// switch, so the folder variables under it go; any SSH variable moves its
// token storage; GEMINI_API_KEY is the key it takes (WireAPI).
var agySources = map[string]string{
	"HOME": "/h", "XDG_CONFIG_HOME": "", "XDG_DATA_HOME": "", "XDG_STATE_HOME": "", "XDG_CACHE_HOME": "",
	"SSH_CONNECTION": "", "SSH_CLIENT": "", "SSH_TTY": "", "GEMINI_API_KEY": "",
	// Finding 3 (2026-12-22): Google's own credential variables, cleared
	// with no measurement; finding 2: D-Bus off, so no Linux keyring.
	"GOOGLE_API_KEY": "", "GOOGLE_APPLICATION_CREDENTIALS": "", "GOOGLE_GENAI_USE_VERTEXAI": "",
	"GOOGLE_CLOUD_PROJECT": "", "GOOGLE_CLOUD_LOCATION": "", "DBUS_SESSION_BUS_ADDRESS": "disabled:",
}

// Round 1, P1 (2026-12-21): a command on a home's login gets every
// credential source at the value AgentBus gives it, whatever the
// environment held: a selector removed, a store pointed into the home.
func TestHomeLoginEnvHoldsOnlyThePins(t *testing.T) {
	for name, want := range map[string]map[string]string{"claude": claudeSources, "codex": codexSources, "agy": agySources} {
		h, _ := Get(name)
		env := []string{"PATH=/bin"}
		for k := range want {
			env = append(env, k+"=inherited")
		}
		got := HomeLoginEnv(h.Info(), "/h", env)
		if !slices.Contains(got, "PATH=/bin") {
			t.Errorf("%s: PATH went", name)
		}
		for k, v := range want {
			gv, ok := envSetOf(got, k)
			switch {
			case v == "" && ok:
				t.Errorf("%s: the command got %s=%q", name, k, gv)
			case v != "" && gv != v:
				t.Errorf("%s: %s=%q, want %q", name, k, gv, v)
			}
		}
	}
}

// Round 2, finding 1 (2026-12-21): claude takes env from settings files
// the agent (its home's settings.json) or its folder can write, so every
// pin is also in the turn's own --settings, the layer above them, with the
// two settings that run a command for a credential off. codex's files set
// no variable of its own, so it has no settings layer to pin.
func TestHomeLoginPinsInTheSettingsLayer(t *testing.T) {
	claude, _ := Get("claude")
	argv := HomeCommand(claude.Info(), "/h", []string{"auth", "status"})
	i := slices.Index(argv, "--settings")
	if i < 0 || i+1 >= len(argv) || !slices.Equal(argv[len(argv)-2:], []string{"auth", "status"}) {
		t.Fatalf("claude's home command %q has no --settings before its own arguments", argv)
	}
	var set struct {
		Env                 map[string]string `json:"env"`
		APIKeyHelper        *string           `json:"apiKeyHelper"`
		CustomHeadersHelper *string           `json:"customHeadersHelper"`
	}
	if err := json.Unmarshal([]byte(argv[i+1]), &set); err != nil {
		t.Fatal(err)
	}
	for k, v := range claudeSources {
		if gv, ok := set.Env[k]; !ok || gv != v {
			t.Errorf("--settings env %s=%q (set %v), want %q", k, gv, ok, v)
		}
	}
	if set.APIKeyHelper == nil || *set.APIKeyHelper != "" || set.CustomHeadersHelper == nil || *set.CustomHeadersHelper != "" {
		t.Errorf("the credential helpers are not off: %s", argv[i+1])
	}
	codex, _ := Get("codex")
	if codex.Info().HomeLogin.Settings != nil {
		t.Error("codex has a settings layer: pin it, and say why")
	}
}

// A turn's --settings blocks join their env blocks key by key: the wire's
// gateway URL stays beside a home login's pins.
func TestCombineSettingsJoinsEnv(t *testing.T) {
	claude, _ := Get("claude")
	got := CombineSettings(claude, []string{"--settings", `{"env":{"ANTHROPIC_BASE_URL":"http://gw","ANTHROPIC_API_KEY":""},"apiKeyHelper":""}`,
		"--settings", `{"env":{"CLAUDE_CODE_OAUTH_TOKEN":""},"customHeadersHelper":""}`, "-p"})
	var set struct {
		Env map[string]string `json:"env"`
	}
	if len(got) != 3 || got[0] != "--settings" || json.Unmarshal([]byte(got[1]), &set) != nil {
		t.Fatalf("%q", got)
	}
	if set.Env["ANTHROPIC_BASE_URL"] != "http://gw" || len(set.Env) != 3 || !strings.Contains(got[1], `"customHeadersHelper":""`) {
		t.Errorf("joined %s", got[1])
	}
}

// envSetOf is the value of name in env, and whether it is there.
func envSetOf(env []string, name string) (string, bool) {
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == name {
			return v, true
		}
	}
	return "", false
}

// The line a runner reports for a home is the tool's own sign-in, in the
// environment a turn on the home's login gets (2026-12-22): every pin at
// nothing removed with env -u, Clear first in the entry's order, then the
// switch and the other pins set, then the tool and its pin, quoted for a
// shell. Else a sign-in over SSH would keep agy's login where its turns do
// not look.
func TestHomeLoginLine(t *testing.T) {
	claude, _ := Get("claude")
	codex, _ := Get("codex")
	agy, _ := Get("agy")
	claudeUnset := "env -u ANTHROPIC_AUTH_TOKEN -u ANTHROPIC_API_KEY -u CLAUDE_CODE_OAUTH_TOKEN -u CLAUDE_CODE_OAUTH_REFRESH_TOKEN -u CLAUDE_CODE_OAUTH_SCOPES" +
		" -u ANTHROPIC_PROFILE -u ANTHROPIC_FEDERATION_RULE_ID -u ANTHROPIC_ORGANIZATION_ID" +
		" -u CLAUDE_CODE_USE_BEDROCK -u CLAUDE_CODE_USE_VERTEX -u CLAUDE_CODE_USE_FOUNDRY -u CLAUDE_CODE_USE_MANTLE" +
		" -u CLAUDE_CODE_USE_ANTHROPIC_AWS -u CLAUDE_CODE_USE_ANTHROPIC_GOOGLE_CLOUD -u CLAUDE_CODE_USE_GATEWAY "
	for _, c := range []struct {
		info       Info
		home, want string
	}{
		// claude's --settings is its settings-layer pins, as on its turn and
		// probe (TestHomeLoginLineIsTheProbesCommand checks the value).
		{claude.Info(), "/r/homes/a_1", claudeUnset + "CLAUDE_CONFIG_DIR=/r/homes/a_1/.claude ANTHROPIC_CONFIG_DIR=/r/homes/a_1/.config/anthropic" +
			" CLAUDE_SECURESTORAGE_CONFIG_DIR=/r/homes/a_1/.claude claude --settings '{"},
		{codex.Info(), "/r/homes/a_1", `env -u CODEX_ACCESS_TOKEN -u CODEX_API_KEY -u OPENAI_API_KEY CODEX_HOME=/r/homes/a_1/.codex codex -c 'cli_auth_credentials_store="file"' login`},
		{claude.Info(), "/r/my homes/a_1", claudeUnset + "CLAUDE_CONFIG_DIR='/r/my homes/a_1/.claude' ANTHROPIC_CONFIG_DIR='/r/my homes/a_1/.config/anthropic'" +
			" CLAUDE_SECURESTORAGE_CONFIG_DIR='/r/my homes/a_1/.claude' claude --settings '{"},
		{agy.Info(), "/r/homes/a_1", "env -u SSH_CONNECTION -u SSH_CLIENT -u SSH_TTY -u GEMINI_API_KEY" +
			" -u GOOGLE_API_KEY -u GOOGLE_APPLICATION_CREDENTIALS -u GOOGLE_GENAI_USE_VERTEXAI -u GOOGLE_CLOUD_PROJECT -u GOOGLE_CLOUD_LOCATION" +
			" -u XDG_CACHE_HOME -u XDG_CONFIG_HOME -u XDG_DATA_HOME -u XDG_STATE_HOME HOME=/r/homes/a_1 DBUS_SESSION_BUS_ADDRESS=disabled: agy"},
	} {
		got := HomeLoginLine(c.info, c.home)
		if c.info.Name == "claude" {
			if !strings.HasPrefix(got, c.want) || !strings.HasSuffix(got, "}}' auth login") {
				t.Errorf("claude: %s, want it to start %s and end with its sign-in", got, c.want)
			}
			continue
		}
		if got != c.want {
			t.Errorf("%s: %s, want %s", c.info.Name, got, c.want)
		}
	}
}

// The agent's home holds nothing of the person's login, and a turn there runs
// on the home's own login or not at all (#852). Held as data: every harness
// that offers its own login can keep one in an agent's home, and one with a
// switch of its own has no HomeLinks, since HOME never moves there.
func TestHomeLoginHarnessLinksNothingIntoTheHome(t *testing.T) {
	for _, h := range registry {
		i := h.Info()
		if Offers(i, Subscription) && i.HomeLogin == nil {
			t.Errorf("%s offers its own login but keeps none in an agent's home: an agent with home agent could never run on it", i.Name)
		}
		if i.HomeLogin != nil && i.ConfigEnv != "" && len(i.HomeLinks) > 0 {
			t.Errorf("%s keeps a login in an agent's home but would link the person's files there", i.Name)
		}
	}
}
