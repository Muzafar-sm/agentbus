package run

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// A command AgentBus runs for a turn never gets more than the turn may do
// (commandLimit), for every harness and both workspace kinds. Each review P1
// of 2026-11-27 is a case (codex in a copy, codex read-only in a direct
// folder). A Copy turn's wall is no limit: its command runs as a shell turn
// that is walled itself (api: shellTurn), and in the wall codex's own sandbox
// is off.
func TestCommandLimit(t *testing.T) {
	edit := harness.Writes{Edit: []string{"/w"}}
	cases := []struct {
		name string
		h    string
		t    harness.Turn
		want string // "" may run, else a word of the refusal
	}{
		{"claude direct, may edit", "claude", harness.Turn{Writes: edit}, ""},
		{"claude direct, no edit folder", "claude", harness.Turn{}, "runs read-only"},
		{"codex direct, may edit", "codex", harness.Turn{Writes: edit}, "own sandbox"},
		{"codex direct, read-only", "codex", harness.Turn{}, "runs read-only"},
		{"opencode direct, may edit", "opencode", harness.Turn{Writes: edit}, ""},
		{"opencode direct, no edit folder", "opencode", harness.Turn{}, "runs read-only"},
		{"agy direct, may edit", "agy", harness.Turn{Writes: edit}, ""},
	}
	for _, h := range harness.All() {
		cases = append(cases, struct {
			name string
			h    string
			t    harness.Turn
			want string
		}{h.Info().Name + " copy", h.Info().Name, harness.Turn{Writes: edit, InWall: true}, ""})
	}
	for _, c := range cases {
		h, ok := harness.Get(c.h)
		if !ok {
			t.Fatalf("no harness %s", c.h)
		}
		got := commandLimit(h, c.t)
		if (c.want == "") != (got == "") || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
