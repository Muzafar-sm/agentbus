package harness

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

// What a turn's command line must not hold: on macOS any process of the same
// user reads another's arguments, and every user does with ps. Each value is
// a marker, so a test finds it wherever it lands.
const (
	argvPrompt  = "zz-prompt-marker"
	argvHint    = "zz-hint-marker"
	argvStandIn = "abs_zz-standin-marker"
	argvKey     = "zz-real-key-marker"
	argvGateway = "zz-gateway-turn-marker"
)

// argvStillExposed is what a harness still puts on its command line, by
// marker name, with where. This list only shrinks: an entry the harness no
// longer exposes fails the test, so it is taken out.
//
//   - codex: the hint as -c developer_instructions (harness/codex.go, Args),
//     and the gateway's address with the turn in its path as -c
//     openai_base_url or a provider's base_url (Wire, WireOpenRouter,
//     WireAPI). codex reads both from flags or config.toml only.
//   - agy: the prompt as --print=<prompt> (harness/agy.go, Args). agy 1.6.0
//     reads stdin only as stream-json, one turn per line.
var argvStillExposed = map[string][]string{
	"codex": {"hint", "gateway"},
	"agy":   {"prompt"},
}

// TestArgvHoldsNoSecretOrPrompt builds each harness's whole command line for a
// turn on each access it offers, as the run does (wire, Args,
// CombineSettings, ArgFiles), and finds no key, stand-in or prompt there. The
// gateway's address and the hint are held to argvStillExposed.
func TestArgvHoldsNoSecretOrPrompt(t *testing.T) {
	base := "http://127.0.0.1:9/s/s1/t/" + argvGateway
	markers := map[string]string{"prompt": argvPrompt, "hint": argvHint, "stand-in": argvStandIn, "key": argvKey, "gateway": argvGateway}
	for _, h := range All() {
		name := h.Info().Name
		if h.Info().NoModel {
			continue // runs a command line someone else wrote
		}
		type wire struct {
			name string
			args []string
		}
		_, sub := h.Wire(base)
		wires := []wire{{"subscription", sub}}
		_, or := h.WireOpenRouter(OpenRouterWire{Base: base, KeyEnv: "OPENROUTER_API_KEY", Key: argvStandIn, StandIn: true, Model: "m"})
		wires = append(wires, wire{"openrouter stand-in", or})
		_, orKey := h.WireOpenRouter(OpenRouterWire{Base: base, KeyEnv: "OPENROUTER_API_KEY", Key: argvKey, Model: "m"})
		wires = append(wires, wire{"openrouter own key", orKey})
		if h.Info().APIKey != nil {
			_, api := h.WireAPI(APIWire{Base: base, Placeholder: argvStandIn, Model: "m"})
			wires = append(wires, wire{"api", api})
		}
		seen := map[string]bool{}
		for _, w := range wires {
			for _, inWall := range []bool{false, true} {
				turn := Turn{Prompt: argvPrompt, Hint: argvHint, ResumeID: "r-1", Model: "m",
					Tools: "http://127.0.0.1:9/api/v0/mcp", ToolsDir: "/turn-dir",
					InWall: inWall}
				all := CombineSettings(h, append(slices.Clone(w.args), h.Args(turn)...))
				if af, ok := h.(ArgFiler); ok {
					var files map[string][]byte
					all, files = af.ArgFiles(all, "/turn-dir")
					for f := range files {
						if !slices.Contains(all, "/turn-dir/"+f) {
							t.Errorf("%s %s: file %s is named by no argument: %q", name, w.name, f, all)
						}
					}
				}
				if in, ok := StdinPrompt(h, turn); ok && in != argvPrompt {
					t.Errorf("%s: stdin %q, want the prompt", name, in)
				}
				line := strings.Join(all, "\x00")
				for m, v := range markers {
					if !strings.Contains(line, v) {
						continue
					}
					seen[m] = true
					if !slices.Contains(argvStillExposed[name], m) {
						t.Errorf("%s %s (wall %t): the %s is on the command line: %q", name, w.name, inWall, m, all)
					}
				}
			}
		}
		for _, m := range argvStillExposed[name] {
			if !seen[m] {
				t.Errorf("%s: argvStillExposed lists the %s, which is no longer on its command line: take it out", name, m)
			}
		}
	}
	for name := range maps.Keys(argvStillExposed) {
		if _, ok := Get(name); !ok {
			t.Errorf("argvStillExposed names %q, which is no harness", name)
		}
	}
}

// TestClaudeArgFiles: every value ArgFiles moves goes to a file under its own
// flag, and a flag's value that reads like one of those flags stays a value.
func TestClaudeArgFiles(t *testing.T) {
	in := []string{"--settings", `{"env":{"A":"1"}}`, "-p", "--append-system-prompt", "--settings",
		"--mcp-config", `{"mcpServers":{}}`, "--model", "--mcp-config", "--settings", `{"sandbox":{}}`}
	out, files := claude{}.ArgFiles(in, "/d")
	want := []string{"--settings", "/d/settings.json", "-p", "--append-system-prompt-file", "/d/instructions.md",
		"--mcp-config", "/d/mcp.json", "--model", "--mcp-config", "--settings", "/d/2-settings.json"}
	if !slices.Equal(out, want) {
		t.Fatalf("args\n got %q\nwant %q", out, want)
	}
	wantFiles := map[string]string{"settings.json": `{"env":{"A":"1"}}`, "instructions.md": "--settings",
		"mcp.json": `{"mcpServers":{}}`, "2-settings.json": `{"sandbox":{}}`}
	if len(files) != len(wantFiles) {
		t.Fatalf("files %q", files)
	}
	for f, v := range wantFiles {
		if string(files[f]) != v {
			t.Errorf("%s = %q, want %q", f, files[f], v)
		}
	}
}
