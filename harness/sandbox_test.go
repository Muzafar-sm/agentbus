package harness

import (
	"slices"
	"strings"
	"testing"
)

// In AgentBus's wall (Turn.InWall) a harness's own sandbox and its own
// permission checks are off: the wall is the limit, and nobody is there to
// answer a check. Outside it both stay as the harness has them, so a turn with
// no box is not also freed of its harness's own limits. Codex keeps edits off
// only with its own sandbox, which cannot start in the wall, so there it
// refuses a turn that may not edit rather than run it.
func TestOwnChecksOffOnlyInTheWall(t *testing.T) {
	off := map[string][]string{
		"claude": {"bypassPermissions", `{"sandbox":{"enabled":false}}`},
		"codex":  {"danger-full-access"},
		"agy":    {"--dangerously-skip-permissions"},
	}
	for name, words := range off {
		h, _ := Get(name)
		for _, inWall := range []bool{true, false} {
			a := h.Args(Turn{InWall: inWall, Writes: Writes{Edit: []string{"/f"}}, Prompt: "p"})
			for _, w := range words {
				if slices.Contains(a, w) != inWall {
					t.Errorf("%s, in the wall %v: %q in %q", name, inWall, w, a)
				}
			}
			if name == "agy" {
				if slices.Contains(a, "--sandbox") {
					t.Errorf("agy's own sandbox is asked for: %q", a)
				}
				if free, _, _ := agySettingsOf(t, a); free != inWall {
					t.Errorf("agy, in the wall %v: allowNonWorkspaceAccess %v", inWall, free)
				}
			}
		}
	}
}

// A turn with no edit folder keeps the harness's own denies of its edit tools,
// or, for codex in the wall, does not start.
func TestNoEditFolder(t *testing.T) {
	for _, inWall := range []bool{true, false} {
		turn := Turn{InWall: inWall, Prompt: "p"}
		a := claude{}.Args(turn)
		i := slices.Index(a, "--disallowedTools")
		if i < 0 {
			t.Fatal("no --disallowedTools")
		}
		denied := strings.Split(a[i+1], ",")
		for _, tool := range claudeEditTools {
			if !slices.Contains(denied, tool) {
				t.Errorf("in the wall %v: claude's %s is not denied: %q", inWall, tool, denied)
			}
		}
		if _, _, deny := agySettingsOf(t, agy{}.Args(turn)); !slices.Contains(deny, "write_file(*)") {
			t.Errorf("in the wall %v: agy denies %q, want write_file(*)", inWall, deny)
		}
		if why := (codex{}).Refuse(turn); (why == codexWalledNoEdit) != inWall {
			t.Errorf("in the wall %v: codex refuses %q", inWall, why)
		}
	}
	for _, h := range All() {
		for _, inWall := range []bool{true, false} {
			if why := h.Refuse(Turn{InWall: inWall, Writes: Writes{Edit: []string{"/f"}}, Prompt: "p"}); why != "" {
				t.Errorf("%s, in the wall %v: a turn that may edit is refused: %s", h.Info().Name, inWall, why)
			}
		}
	}
}
