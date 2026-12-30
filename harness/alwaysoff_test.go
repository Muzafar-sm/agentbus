package harness

import (
	"slices"
	"strings"
	"testing"
)

// offSwitches is what of h's own a turn's launch turns off: claude's denied
// subagent tools, codex's disabled features, opencode's task rule. A
// harness not listed turns nothing off.
func offSwitches(t *testing.T, h Harness, turn Turn) []string {
	t.Helper()
	a := h.Args(turn)
	var out []string
	switch h.Info().Name {
	case "claude":
		for _, n := range strings.Split(flagValue(a, "--disallowedTools"), ",") {
			if slices.Contains(claudeSubagentTools, n) {
				out = append(out, n)
			}
		}
	case "codex":
		for i, s := range a {
			if (s == "--disable" || s == "-c" && strings.HasPrefix(a[min(i+1, len(a)-1)], "agents.")) && i+1 < len(a) {
				out = append(out, a[i+1])
			}
		}
	case "opencode":
		env, _ := h.WireOpenRouter(OpenRouterWire{Base: "http://b/openrouter", KeyEnv: "K_KEY", Model: "m"})
		cfg := runConfig(t, TurnEnv(h, turn, env))
		perm := cfg["agent"].(map[string]any)[opencodeAgent].(map[string]any)["permission"].(map[string]any)
		if v, ok := perm["task"]; ok {
			out = append(out, "task="+v.(string))
		}
	}
	return out
}

// A turn of each harness carries the same deny list in the wall and out of it,
// its own subagents among it. A harness turns something off on
// its command line exactly when its registry entry says it keeps it, and
// one it cannot keep is what its turns record (Unkept).
func TestAlwaysOffEveryMode(t *testing.T) {
	want := map[string][]string{
		"claude":   {"Task", "Agent", "Workflow"},
		"codex":    {"apps", "plugins", "agents.enabled=false", "multi_agent", "multi_agent_v2"},
		"opencode": {"task=deny"},
	}
	modes := map[string]Turn{
		"no wall": {},
		"wall":    {InWall: true},
	}
	for _, h := range All() {
		info := h.Info()
		kept, unkept := 0, 0
		for _, o := range info.AlwaysOff {
			if o.Name == "" || o.Note == "" {
				t.Errorf("%s: an always-off entry without a name or a note: %+v", info.Name, o)
			}
			if o.Kept {
				kept++
			} else {
				unkept++
			}
		}
		if (kept > 0) != (len(want[info.Name]) > 0) {
			t.Errorf("%s: %d kept always-off entries, but its launch turns off %q", info.Name, kept, want[info.Name])
		}
		if len(Unkept(h)) != unkept {
			t.Errorf("%s: unkept %q, want %d sentences", info.Name, Unkept(h), unkept)
		}
		for mode, base := range modes {
			turn := base
			turn.Prompt = "hi"
			if got := offSwitches(t, h, turn); !slices.Equal(got, want[info.Name]) {
				t.Errorf("%s, %s: off %q, want %q", info.Name, mode, got, want[info.Name])
			}
		}
	}
}
