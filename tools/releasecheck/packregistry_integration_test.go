//go:build integration

package releasecheck

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pack-registry.sh at a ref packs the registry only when it has every
// package tools/release-packages.txt names, this version reads every file,
// and the tests' copies are the registry's own files. Otherwise it says what
// is wrong and packs nothing. 0.7.2 almost shipped with no integration: the
// GitHub package was in the test data and not in the registry (2026-12-23).
func TestPackRegistry(t *testing.T) {
	// The real agentbus of this checkout does the check. The script starts it
	// with go run in its own root, which here is a scratch folder, so a go on
	// PATH hands that one call to the built binary.
	bin := t.TempDir()
	agentbus := filepath.Join(bin, "agentbus")
	build := exec.Command("go", "build", "-o", agentbus, "./cmd/agentbus")
	build.Dir = filepath.Join("..", "..")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	write(t, filepath.Join(bin, "go"), fmt.Sprintf(`#!/bin/sh
[ "$1 $2 $3 $4" = "run ./cmd/agentbus packages check" ] || { echo "fake go: $*" >&2; exit 2; }
shift 2
exec '%s' "$@"
`, agentbus))
	if err := os.Chmod(filepath.Join(bin, "go"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	github := string(repoFile(t, "packages/testdata/registry/integrations/github.yaml"))
	agent := string(repoFile(t, "packages/testdata/registry/agents/test_plain.yaml"))
	tool := string(repoFile(t, "packages/dist/tools/ask_agent.yaml"))
	automation := `package: morning_read
kind: automation
version: 1
title: Morning read
description: Asks the Scout what happened.
on:
  call: {}
needs:
  agents: [Scout]
steps:
  - id: read
    uses: ask_agent
    with: {agent: Scout, prompt: "What happened?"}
`
	named := func(name string) string {
		return strings.Replace(agent, `"package": "test_plain"`, `"package": "`+name+`"`, 1)
	}
	const (
		gh       = "integrations/github.yaml"
		reviewer = "agents/reviewer.yaml"
		ask      = "tools/ask_agent.yaml"
		morning  = "automations/morning_read.yaml"
	)

	for _, c := range []struct {
		name   string
		change map[string]string // the registry's files: new text, or "" to take one out
		list   string            // the list's text, for one other than the repository's
		from   bool              // pack with --from, a registry of your own
		check  string            // pack, change this file of dist ("" text removes it, "same" changes none), then --check
		want   string            // what it says when it stops; "" when it packs
	}{
		{name: "good"},
		{name: "one missing", change: map[string]string{gh: ""},
			want: "the registry at v9.9.9 lacks packages a release must hold: integration github (tools/release-packages.txt)"},
		{name: "every missing one is named", change: map[string]string{gh: "", reviewer: ""},
			want: "must hold: agent reviewer, integration github ("},
		{name: "unreadable", change: map[string]string{reviewer: strings.Replace(named("reviewer"), "{", `{"not_a_field": 1, `, 1)},
			want: "agents/reviewer.yaml: not_a_field"},
		{name: "unreadable and on no list", change: map[string]string{"agents/extra.yaml": "package: ["},
			want: "agents/extra.yaml: "},
		{name: "a line this release never applies", change: map[string]string{reviewer: strings.Replace(named("reviewer"), "{", `{"needs": {"policy": {"forbid": [{"action": "aplyWorkspace"}]}}, `, 1)},
			want: `agents/reviewer.yaml: warning: needs.policy.forbid[0].action: "aplyWorkspace" is no action`},
		{name: "the tests' copy is older", change: map[string]string{gh: github + "\n# newer\n"},
			want: "packages/testdata/registry/integrations/github.yaml is not the file in the registry at v9.9.9"},
		{name: "a list that names nothing", list: "# none\n", want: "tools/release-packages.txt names no package"},
		{name: "a list line of no kind", list: "integrations github\n", want: "'integrations github' is not a kind and a name"},
		{name: "a list with no last newline", list: "agent absent", want: "must hold: agent absent ("},
		{name: "an automation is packed", change: map[string]string{morning: automation}},
		{name: "an automation of your own registry", change: map[string]string{morning: automation}, from: true},
		{name: "an automation that uses no tool", change: map[string]string{morning: strings.Replace(automation, "uses: ask_agent", "uses: ask_nobody", 1)},
			want: "automations/morning_read.yaml: steps[0].uses"},
		{name: "an automation the release names", list: "automation morning_read", want: "must hold: automation morning_read ("},
		{name: "dist has a changed automation", change: map[string]string{morning: automation}, check: morning, want: "packages/dist is not the registry at v9.9.9"},
		{name: "a registry of your own", change: map[string]string{gh: ""}, from: true},
		{name: "no tool every install serves", change: map[string]string{ask: ""},
			want: "the registry has no tools/ask_agent.yaml, which every install serves"},
		{name: "a registry of your own without it", change: map[string]string{ask: ""}, from: true,
			want: "the registry has no tools/ask_agent.yaml, which every install serves"},
		{name: "a tool whose route is none", change: map[string]string{ask: strings.Replace(tool, "path: /api/v0/turns", "path: /api/v0/tuns", 1)},
			want: "tools/ask_agent.yaml: call.path: the API has no route POST /api/v0/tuns"},
		{name: "dist is the registry", check: "same"},
		{name: "dist has a changed package", check: ask, want: "packages/dist is not the registry at v9.9.9"},
		{name: "dist is of another commit", check: "COMMIT", want: "packages/dist is not the registry at v9.9.9"},
		{name: "dist has one more", check: "tools/more_tools.yaml", want: "packages/dist is not the registry at v9.9.9"},
		{name: "a registry of your own, unreadable", change: map[string]string{reviewer: "package: ["}, from: true,
			want: "agents/reviewer.yaml: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, reg := t.TempDir(), t.TempDir()
			list := c.list
			if list == "" {
				list = string(repoFile(t, "tools/release-packages.txt"))
			}
			write(t, filepath.Join(root, "tools", "pack-registry.sh"), string(repoFile(t, "tools/pack-registry.sh")))
			write(t, filepath.Join(root, "tools", "release-packages.txt"), list)
			write(t, filepath.Join(root, "packages", "default-tools.txt"), string(repoFile(t, "packages/default-tools.txt")))
			write(t, filepath.Join(root, "packages", "testdata", "registry", gh), github)
			// A made-up package has no original to match.
			write(t, filepath.Join(root, "packages", "testdata", "registry", "agents", "test_plain.yaml"), agent)

			files := map[string]string{gh: github, ask: tool, reviewer: named("reviewer"),
				"agents/builder.yaml": named("builder"), "agents/designer.yaml": named("designer")}
			for _, general := range []string{"agy", "claude", "codex", "opencode"} {
				files["agents/"+general+".yaml"] = named(general)
			}
			for _, name := range []string{"run_automation", "run_command"} {
				files["tools/"+name+".yaml"] = string(repoFile(t, "packages/dist/tools/"+name+".yaml"))
			}
			for _, f := range []string{"agents/gap_scout.yaml", "agents/steward.yaml", "automations/daily_prs_issues.yaml", "automations/gap_scan.yaml"} {
				files[f] = string(repoFile(t, "packages/dist/"+f))
			}
			for f, text := range c.change {
				files[f] = text
			}
			write(t, filepath.Join(reg, "README.md"), "a registry\n")
			packed := 0
			for f, text := range files {
				if text != "" {
					write(t, filepath.Join(reg, f), text)
					packed++
				}
			}
			args := []string{filepath.Join(root, "tools", "pack-registry.sh"), "v9.9.9"}
			if c.from {
				args = []string{args[0], "--from", reg}
			} else {
				git(t, reg, "init", "-q")
				git(t, reg, "add", ".")
				git(t, reg, "commit", "-q", "-m", "packages")
				git(t, reg, "tag", "v9.9.9")
				// A branch of the tag's name, with nothing a pack takes.
				git(t, reg, "checkout", "-q", "-b", "v9.9.9")
				git(t, reg, "rm", "-q", "-r", ".")
				git(t, reg, "commit", "-q", "--allow-empty", "-m", "not the release")
				t.Setenv("REGISTRY_REPO", reg)
			}

			if c.check != "" {
				if out, err := run(t, root, args...); err != nil {
					t.Fatalf("the pack: %v\n%s", err, out)
				}
				if c.check != "same" {
					write(t, filepath.Join(root, "packages", "dist", c.check), "changed\n")
				}
				out, err := run(t, root, args[0], "--check", args[1])
				if (err == nil) != (c.want == "") || !strings.Contains(out, c.want) {
					t.Errorf("--check: %v, want %q:\n%s", err, c.want, out)
				}
				return
			}
			out, err := run(t, root, args...)
			got, globErr := filepath.Glob(filepath.Join(root, "packages", "dist", "*", "*"))
			if globErr != nil {
				t.Fatal(globErr)
			}
			if c.want == "" {
				if err != nil || len(got) != packed {
					t.Fatalf("%v, packed %v, want %d packages\n%s", err, got, packed, out)
				}
				return
			}
			if err == nil || !strings.Contains(out, c.want) {
				t.Errorf("%v, want it to stop and say %q:\n%s", err, c.want, out)
			}
			if len(got) != 0 {
				t.Errorf("it packed %v", got)
			}
		})
	}
}
