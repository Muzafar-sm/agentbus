package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// agentbus packages check runs the one check on each file, says ok for each
// good one, names the file and field of each refusal, and exits 1 when any
// is refused.
func TestPackagesCheckCommand(t *testing.T) {
	good := filepath.Join("..", "..", "packages", "testdata", "registry", "agents", "test_lead.yaml")
	var out, errb bytes.Buffer
	if code := runPackages([]string{"check", good}, &out, &errb); code != 0 || !strings.Contains(out.String(), "ok (agent test_lead, version 3)") {
		t.Fatalf("a good file: %d %q %q", code, out.String(), errb.String())
	}
	dir := filepath.Join(t.TempDir(), "agents")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(dir, "test_bad.yaml")
	data, _ := os.ReadFile(good)
	if err := os.WriteFile(bad, []byte(strings.Replace(string(data), "package: test_lead", "package: test_bad\ntoken: x", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := runPackages([]string{"check", good, bad, filepath.Join(dir, "missing.yaml")}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), bad+": token: a package holds no secret") ||
		!strings.Contains(errb.String(), "missing.yaml: cannot be read") ||
		!strings.Contains(errb.String(), "2 of 3 package files refused") {
		t.Fatalf("a bad file: %d %q %q", code, out.String(), errb.String())
	}
	// A choice every create would refuse (#653).
	if err := os.WriteFile(bad, []byte(strings.NewReplacer("package: test_lead", "package: test_bad",
		"enum: [claude, codex]", "enum: [claude, agy]", "access: subscription", "access: openrouter").Replace(string(data))), 0o600); err != nil {
		t.Fatal(err)
	}
	errb.Reset()
	if code := runPackages([]string{"check", bad}, &out, &errb); code != 1 ||
		!strings.Contains(errb.String(), `inputs.properties.harness.enum[1]: "agy" as spec.access: harness agy cannot use access openrouter yet`) {
		t.Fatalf("a choice no create takes: %d %q", code, errb.String())
	}
	// A line that names something unknown is ok, with a warning that names it.
	warn := filepath.Join(dir, "test_warn.yaml")
	doc := `{"package":"test_warn","kind":"agent","version":1,"title":"W","description":"W.","needs":{"policy":{"allow":[{"action":"launchRocket"}]}},"spec":{"name":"W","harness":"claude","access":"subscription","mode":"copy"}}`
	if err := os.WriteFile(warn, []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := runPackages([]string{"check", warn}, &out, &errb); code != 0 || !strings.Contains(out.String(), "ok (agent test_warn") ||
		!strings.Contains(errb.String(), `warning: needs.policy.allow[0].action: "launchRocket" is no action`) {
		t.Fatalf("an unknown action: %d %q %q", code, out.String(), errb.String())
	}
	// A release's pack refuses it: the line would be shown and never applied.
	out.Reset()
	errb.Reset()
	if code := runPackages([]string{"check", "--strict", good, warn}, &out, &errb); code != 1 || strings.Contains(out.String(), "test_warn") ||
		!strings.Contains(errb.String(), "1 of 2 package files refused") {
		t.Fatalf("an unknown action, strict: %d %q %q", code, out.String(), errb.String())
	}
	for _, args := range [][]string{nil, {"check"}, {"check", "--strict"}, {"list", good}} {
		if code := runPackages(args, &out, &errb); code != 2 {
			t.Errorf("%v: %d", args, code)
		}
	}
}
