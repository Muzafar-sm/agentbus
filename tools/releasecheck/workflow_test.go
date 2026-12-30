// Package releasecheck holds the rules of the release workflow
// (.github/workflows/release.yml) as tests. The main one: the job that holds a
// token runs no code, neither the repository's nor anything another job made.
package releasecheck

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type workflow struct {
	Permissions map[string]string `yaml:"permissions"`
	Defaults    map[string]any    `yaml:"defaults"`
	Env         map[string]string `yaml:"env"`
	Jobs        map[string]job    `yaml:"jobs"`
}

type job struct {
	Name        string            `yaml:"name"`
	RunsOn      string            `yaml:"runs-on"`
	If          string            `yaml:"if"`
	Permissions map[string]string `yaml:"permissions"`
	Environment string            `yaml:"environment"`
	Uses        string            `yaml:"uses"`
	Steps       []step            `yaml:"steps"`
}

type step struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

func repoFile(t *testing.T, rel string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func release(t *testing.T) (workflow, map[string]string) {
	t.Helper()
	b := repoFile(t, ".github/workflows/release.yml")
	var w workflow
	if err := yaml.Unmarshal(b, &w); err != nil {
		t.Fatal(err)
	}
	// Each job's own text, to find what it names wherever it names it.
	var raw struct {
		Jobs map[string]any `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(b, &raw); err != nil {
		t.Fatal(err)
	}
	text := map[string]string{}
	for name, j := range raw.Jobs {
		out, err := yaml.Marshal(j)
		if err != nil {
			t.Fatal(err)
		}
		text[name] = string(out)
	}
	return w, text
}

// Only publish may read a secret or write to the repository. Another job may
// hold the read-only github.token only when it is listed in tokenReaders: one
// step, no action, no shell or defaults of its own, actions: read only, and a
// script equal to the one written here. A pattern of "commands that run code"
// cannot be complete (curl | /bin/bash, a custom shell: review of 2026-12-05),
// so the script is pinned, and changing it means changing this test in review.
func TestOnlyPublishHoldsATokenOrWrites(t *testing.T) {
	w, text := release(t)
	if len(w.Permissions) != 0 {
		t.Errorf("the workflow's permissions are %v, want {}", w.Permissions)
	}
	for k := range w.Env {
		if !workflowEnv[k] {
			t.Errorf("the workflow's env sets %s; every job inherits it, so only %v may be set", k, workflowEnv)
		}
	}
	if len(w.Defaults) != 0 {
		t.Errorf("the workflow sets defaults %v; a default shell would run beside a token", w.Defaults)
	}
	for name, j := range w.Jobs {
		if name == "publish" {
			continue
		}
		if strings.Contains(text[name], "secrets.") {
			t.Errorf("job %s names secrets.; only publish may read a secret", name)
		}
		if strings.Contains(text[name], "github.token") || strings.Contains(text[name], "GITHUB_TOKEN") {
			if pinned, ok := tokenReaders[name]; !ok {
				t.Errorf("job %s names a token and is not in tokenReaders; only publish may hold a token beside code", name)
			} else if text[name] != pinned {
				t.Errorf("job %s names a token and differs from its pinned text in tokenReaders:\n%s", name, text[name])
			}
		}
		if j.Environment != "" {
			t.Errorf("job %s uses environment %s; only publish may", name, j.Environment)
		}
		for scope, level := range j.Permissions {
			if level != "read" && level != "none" {
				t.Errorf("job %s has %s: %s; only publish may write", name, scope, level)
			}
		}
	}
	p, ok := w.Jobs["publish"]
	if !ok {
		t.Fatal("no publish job")
	}
	if p.Environment != "release" {
		t.Errorf("publish's environment is %q, want release", p.Environment)
	}
	if len(p.Permissions) != 1 || p.Permissions["contents"] != "write" {
		t.Errorf("publish's permissions are %v, want contents: write only", p.Permissions)
	}
}

// runs matches a step that starts a program or a file.
var runs = regexp.MustCompile(`(^|[\s;|&(])(sh|bash|go|node|npm|npx|tar|unzip|chmod|make|python3?|source)\s|(^|\n|[;|&]\s*)\.\s|\./|\beval\b`)

// tokenReaders are the jobs other than publish that may hold the read-only
// github.token, each pinned as its whole text: every key of the job, so its
// env, container, services, shell and script are all fixed here. Pinning
// fields one by one missed a field each review round (a custom shell, then
// BASH_ENV and service containers, 2026-12-05); the whole job has no field
// left over. Changing the job means changing this test in review.
var tokenReaders = map[string]string{
	// Reads main's CI result for the tag's commit (2026-12-05).
	"gate": `if: github.event_name == 'push'
name: main's CI passed on this commit
needs: tag
permissions:
    actions: read
runs-on: ubuntu-24.04
steps:
    - env:
        GH_TOKEN: ${{ github.token }}
        REPO: ${{ github.repository }}
        SHA: ${{ github.sha }}
      name: Read main's CI result for the tag's commit
      run: |
        runs=$(gh api "repos/$REPO/actions/workflows/ci.yml/runs?branch=main&event=push&status=success&head_sha=$SHA&per_page=100" \
          --jq '[.workflow_runs[] | "\(.status)/\(.conclusion)"] | join(" ")')
        echo "main's CI runs on $SHA: ${runs:-none}"
        case " $runs " in
        *" completed/success "*) echo "main's CI passed on $SHA" ;;
        *) echo "::error::main's CI has no finished, successful run on $SHA. Wait for it to pass on main, then re-run this job."; exit 1 ;;
        esac
`,
}

// workflowEnv lists the only names the workflow's own env may set, since
// every job inherits it: a name such as BASH_ENV would run code beside a token.
var workflowEnv = map[string]bool{"GORELEASER_VERSION": true, "GORELEASER_SHA256": true}

// The job with the tokens has no checkout and no action of ours or of a
// toolchain, and runs nothing it downloaded: the review of 2026-12-02 found
// npm's install scripts beside the tokens, then a handed-over tarball unpacked
// over the checkout and run with go run.
func TestPublishRunsNoCode(t *testing.T) {
	w, _ := release(t)
	allowedUses := regexp.MustCompile(`^actions/download-artifact@[0-9a-f]{40}$`)
	for i, s := range w.Jobs["publish"].Steps {
		if s.Uses != "" && !allowedUses.MatchString(s.Uses) {
			t.Errorf("publish step %d uses %s; it may only download the build's files", i, s.Uses)
		}
		if runs.MatchString(s.Run) {
			t.Errorf("publish step %q runs a program or a file: %q", s.Name, s.Run)
		}
	}
}

// ci.yml's result is what a landing and a release read, so no job of it runs
// on a macOS machine, which GitHub may not have (2026-12-22: jobs cancelled
// after 15 minutes with no test failing). macos.yml holds those. Both use
// GitHub's own machines only: a pull request's code runs on them. The two
// names are the ones a landing waits for.
func TestCIAsksForNoMacMachine(t *testing.T) {
	read := func(f string) workflow {
		var w workflow
		if err := yaml.Unmarshal(repoFile(t, f), &w); err != nil {
			t.Fatal(err)
		}
		return w
	}
	names := map[string]bool{}
	for id, j := range read(".github/workflows/ci.yml").Jobs {
		names[j.Name] = true
		if !regexp.MustCompile(`^ubuntu-(latest|[0-9.]+)$`).MatchString(j.RunsOn) {
			t.Errorf("ci.yml's job %s runs on %q, want GitHub's Ubuntu", id, j.RunsOn)
		}
	}
	for _, n := range []string{"CI (ubuntu-latest)", "Network jail under AppArmor (ubuntu-24.04)"} {
		if !names[n] {
			t.Errorf("ci.yml has no job named %q, which a landing waits for", n)
		}
	}
	mac := 0
	for id, j := range read(".github/workflows/macos.yml").Jobs {
		switch j.RunsOn {
		case "macos-latest":
			mac++
		case "ubuntu-latest":
		default:
			t.Errorf("macos.yml's job %s runs on %q, want one of GitHub's machines", id, j.RunsOn)
		}
		if !strings.Contains(j.Name, "advisory") {
			t.Errorf("macos.yml's job %s is named %q, which does not say it is advisory", id, j.Name)
		}
	}
	if mac != 2 {
		t.Errorf("macos.yml has %d jobs on macOS, want 2: gate-rest and gate-groups", mac)
	}
}

// Every action outside this repository is pinned by a full commit, in every
// workflow and in our own actions.
func TestActionsArePinnedByCommit(t *testing.T) {
	pinned := regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_./-]+@[0-9a-f]{40}$`)
	uses := regexp.MustCompile(`(?m)^\s*(?:-\s+)?uses:\s*(\S+)`)
	for _, f := range []string{
		".github/workflows/release.yml",
		".github/workflows/ci.yml",
		".github/workflows/macos.yml",
		".github/actions/release-prep/action.yml",
	} {
		found := uses.FindAllStringSubmatch(string(repoFile(t, f)), -1)
		if len(found) == 0 {
			t.Errorf("%s uses no action; the test reads the wrong file", f)
		}
		for _, m := range found {
			u := strings.Trim(m[1], `"'`)
			if strings.HasPrefix(u, "./") {
				continue
			}
			if !pinned.MatchString(u) {
				t.Errorf("%s uses %s, not pinned by a full commit", f, u)
			}
		}
	}
}

// goreleaser is fetched by its asset and checked against a sum kept here.
func TestGoreleaserIsPinnedBySum(t *testing.T) {
	w, text := release(t)
	if !regexp.MustCompile(`^v\d+\.\d+\.\d+$`).MatchString(w.Env["GORELEASER_VERSION"]) {
		t.Errorf("GORELEASER_VERSION is %q, want an exact version", w.Env["GORELEASER_VERSION"])
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(w.Env["GORELEASER_SHA256"]) {
		t.Errorf("GORELEASER_SHA256 is %q, want a sha256", w.Env["GORELEASER_SHA256"])
	}
	if !strings.Contains(text["build"], `sha256sum -c`) {
		t.Error("the build job does not check goreleaser's sum")
	}
}

// goreleaser takes the pushed tag as the version, so another tag on the same
// commit (an rc, say) is never the one published.
func TestBuildNamesThePushedTag(t *testing.T) {
	w, _ := release(t)
	for _, s := range w.Jobs["build"].Steps {
		if regexp.MustCompile(`goreleaser"? release`).MatchString(s.Run) {
			if s.Env["GORELEASER_CURRENT_TAG"] != "${{ needs.tag.outputs.tag }}" {
				t.Errorf("goreleaser runs with GORELEASER_CURRENT_TAG %q", s.Env["GORELEASER_CURRENT_TAG"])
			}
			if !strings.Contains(s.Run, "--skip=before,publish") {
				t.Errorf("goreleaser may publish from the build job: %q", s.Run)
			}
			return
		}
	}
	t.Error("the build job has no goreleaser release step")
}

// Publish waits for the tag check, the gate and the build.
func TestPublishNeedsTheGate(t *testing.T) {
	// Only publish's needs: the other jobs name one job, as a string.
	var raw struct {
		Jobs map[string]yaml.Node `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(repoFile(t, ".github/workflows/release.yml"), &raw); err != nil {
		t.Fatal(err)
	}
	var p struct {
		Needs []string `yaml:"needs"`
	}
	node := raw.Jobs["publish"]
	if err := node.Decode(&p); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"tag", "gate", "build"} {
		found := false
		for _, have := range p.Needs {
			found = found || have == n
		}
		if !found {
			t.Errorf("publish does not need %s (needs %v)", n, p.Needs)
		}
	}
}

// A dry run (workflow_dispatch) builds only: the gate and publish run on a
// tag push alone.
func TestDryRunPublishesNothing(t *testing.T) {
	w, _ := release(t)
	for _, name := range []string{"gate", "publish"} {
		if got := w.Jobs[name].If; got != "github.event_name == 'push'" {
			t.Errorf("job %s runs if %q, want only on a tag push", name, got)
		}
	}
}

// The registry's packages are committed in packages/dist, and
// tools/pack-registry.sh --check compares them with the registry in every run,
// a release and a dry run alike, before goreleaser builds the binary that
// embeds them.
// No condition and no continue-on-error may let a run go on without it. A dry
// run packs the cockpit's main too: with the last tag's, no trial build held
// the pages the release would ship (2026-12-24).
func TestBuildChecksTheRegistryEveryRun(t *testing.T) {
	type step = map[string]any
	var w struct {
		Jobs map[string]struct {
			If    string `yaml:"if"`
			Steps []step `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(repoFile(t, ".github/workflows/release.yml"), &w); err != nil {
		t.Fatal(err)
	}
	var prep struct {
		Runs struct {
			Steps []step `yaml:"steps"`
		} `yaml:"runs"`
	}
	if err := yaml.Unmarshal(repoFile(t, ".github/actions/release-prep/action.yml"), &prep); err != nil {
		t.Fatal(err)
	}
	// find is where the one step whose key holds text is; it must always run.
	find := func(steps []step, key, text string) int {
		t.Helper()
		at := -1
		for i, s := range steps {
			if v, _ := s[key].(string); strings.Contains(v, text) {
				if at >= 0 {
					t.Fatalf("two steps have %q", text)
				}
				at = i
			}
		}
		if at < 0 {
			t.Fatalf("no step has %q", text)
		}
		for _, k := range []string{"if", "continue-on-error"} {
			if v, ok := steps[at][k]; ok {
				t.Errorf("the step with %q has %s: %v; it must run, and stop the build when it fails", text, k, v)
			}
		}
		return at
	}
	build := w.Jobs["build"]
	if build.If != "" {
		t.Errorf("the build job runs if %q, want always", build.If)
	}
	p := find(build.Steps, "uses", "./.github/actions/release-prep")
	if g := find(build.Steps, "run", `goreleaser" release`); g < p {
		t.Error("goreleaser runs before the packages are packed")
	}
	with, _ := build.Steps[p]["with"].(map[string]any)
	for _, k := range []string{"registry", "cockpit"} {
		if with[k] != "${{ needs.tag.outputs.snapshot == 'true' && 'main' || needs.tag.outputs.tag }}" {
			t.Errorf("release-prep packs the %s at %v, want main for a dry run and the tag for a release", k, with[k])
		}
	}
	c := prep.Runs.Steps[find(prep.Runs.Steps, "run", "pack-cockpit.sh")]
	if env, _ := c["env"].(map[string]any); c["run"] != `sh tools/pack-cockpit.sh "$REF"` || env["REF"] != "${{ inputs.cockpit }}" {
		t.Errorf("release-prep packs the cockpit with %v and %v, want the ref it was given and nothing else", c["run"], env)
	}
	s := prep.Runs.Steps[find(prep.Runs.Steps, "run", "pack-registry.sh")]
	if env, _ := s["env"].(map[string]any); s["run"] != `sh tools/pack-registry.sh --check "$REF"` || env["REF"] != "${{ inputs.registry }}" {
		t.Errorf("release-prep checks the registry with %v and %v, want the ref it was given and nothing else", s["run"], env)
	}
}
