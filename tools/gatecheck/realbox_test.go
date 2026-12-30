package gatecheck

// The tests that need the real box, and the one list of them: the
// Makefile's REAL_BOX, which ci.yml's wall job runs with srt and
// AGENTBUS_WALL_REQUIRED=1 (tools/ci-realbox.sh). Every other part of the
// gate has no srt, and those tests skip there. 2026-12-28: cmd/agentbus's
// three TestXProcRealWall* skipped on the wall's problem without reading
// AGENTBUS_WALL_REQUIRED, ran nowhere with srt, and one had been wrong on
// Linux for a while.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// requiredVar is the variable that turns a real-box test's skip into a failure.
const requiredVar = "AGENTBUS_WALL_REQUIRED"

// boxEntry is one entry of REAL_BOX: a package as the Makefile names it
// ("./wall"), and the -run pattern of its tests that run ("" for all).
type boxEntry struct{ pkg, run string }

// realBox reads REAL_BOX from the Makefile's text.
func realBox(makefile string) ([]boxEntry, error) {
	m := regexp.MustCompile(`(?m)^REAL_BOX := (.*)$`).FindStringSubmatch(makefile)
	if m == nil {
		return nil, fmt.Errorf("the Makefile sets no REAL_BOX")
	}
	var out []boxEntry
	for _, f := range strings.Fields(m[1]) {
		pkg, run, _ := strings.Cut(f, "=")
		if !strings.HasPrefix(pkg, "./") {
			return nil, fmt.Errorf("REAL_BOX entry %q: want ./package or ./package=pattern", f)
		}
		out = append(out, boxEntry{pkg, run})
	}
	return out, nil
}

// boxTest is a top-level test of a package's folder and what it does with
// the real box.
type boxTest struct {
	dir, name string
	reads     bool // reaches a read of AGENTBUS_WALL_REQUIRED
}

// boxFinding is a function that skips with words that name srt but reads no
// AGENTBUS_WALL_REQUIRED: where srt is missing it passes in silence.
type boxFinding struct{ dir, fn string }

// scanBox reads the Go files of one folder (every build tag, the test files
// too) and answers its top-level tests, whether each reaches a read of
// AGENTBUS_WALL_REQUIRED through the folder's own functions, and the
// functions that skip naming srt without reading it. A call is matched by
// its function's or method's name alone, so a test that might reach the
// read counts as one that does.
func scanBox(dir string, files map[string]*ast.File) ([]boxTest, []boxFinding) {
	type fn struct {
		name    string
		test    bool // a top-level TestXxx of a _test.go file
		reads   bool // in its body, or through a call
		own     bool // in its own body
		srtSkip bool
		calls   map[string]bool
	}
	var fns []*fn
	byName := map[string][]*fn{}
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, d := range files[name].Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			f := &fn{name: fd.Name.Name, calls: map[string]bool{},
				test: fd.Recv == nil && strings.HasSuffix(name, "_test.go") && strings.HasPrefix(fd.Name.Name, "Test")}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BasicLit:
					if s, err := strconv.Unquote(n.Value); n.Kind == token.STRING && err == nil && s == requiredVar {
						f.reads, f.own = true, true
					}
				case *ast.CallExpr:
					switch c := n.Fun.(type) {
					case *ast.Ident:
						f.calls[c.Name] = true
					case *ast.SelectorExpr:
						f.calls[c.Sel.Name] = true
						if strings.HasPrefix(c.Sel.Name, "Skip") {
							for _, a := range n.Args {
								if l, ok := a.(*ast.BasicLit); ok && l.Kind == token.STRING && strings.Contains(l.Value, "srt") {
									f.srtSkip = true
								}
							}
						}
					}
				}
				return true
			})
			fns = append(fns, f)
			byName[f.name] = append(byName[f.name], f)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, f := range fns {
			if f.reads {
				continue
			}
			for c := range f.calls {
				if slices.ContainsFunc(byName[c], func(g *fn) bool { return g.reads }) {
					f.reads, changed = true, true
					break
				}
			}
		}
	}
	var tests []boxTest
	var findings []boxFinding
	for _, f := range fns {
		if f.test {
			tests = append(tests, boxTest{dir: dir, name: f.name, reads: f.reads})
		}
		// The function that skips must read the variable itself: a caller's
		// read does not stop its skip.
		if f.srtSkip && !f.own {
			findings = append(findings, boxFinding{dir, f.name})
		}
	}
	return tests, findings
}

// checkBox answers the problems of the list against the tests of the
// module: a test that reaches the read and that no entry runs; a test that
// skips naming srt without reading the variable; an entry whose package
// has no such test, or whose pattern selects none of them, or another test
// as well.
func checkBox(entries []boxEntry, tests []boxTest, findings []boxFinding) []string {
	var problems []string
	for _, f := range findings {
		problems = append(problems, fmt.Sprintf("%s: %s skips naming srt but reads no %s, so it skips in silence where the box is required", f.dir, f.fn, requiredVar))
	}
	runs := func(e boxEntry, tc boxTest) (bool, error) {
		if "./"+tc.dir != e.pkg {
			return false, nil
		}
		if e.run == "" {
			return true, nil
		}
		re, err := regexp.Compile(e.run)
		if err != nil {
			return false, err
		}
		return re.MatchString(tc.name), nil
	}
	for _, e := range entries {
		boxed, other := 0, []string{}
		for _, tc := range tests {
			ok, err := runs(e, tc)
			if err != nil {
				return append(problems, fmt.Sprintf("REAL_BOX %s=%s: %v", e.pkg, e.run, err))
			}
			switch {
			case ok && tc.reads:
				boxed++
			case ok && e.run != "":
				other = append(other, tc.name)
			}
		}
		if boxed == 0 {
			problems = append(problems, fmt.Sprintf("REAL_BOX names %s %q, which runs no test that reads %s", e.pkg, e.run, requiredVar))
		}
		for _, name := range other {
			problems = append(problems, fmt.Sprintf("REAL_BOX's %s=%s selects %s, which does not read %s: a pattern names real-box tests only", e.pkg, e.run, name, requiredVar))
		}
	}
	for _, tc := range tests {
		if !tc.reads {
			continue
		}
		in := false
		for _, e := range entries {
			if ok, _ := runs(e, tc); ok {
				in = true
			}
		}
		if !in {
			problems = append(problems, fmt.Sprintf("%s %s reads %s, and no entry of the Makefile's REAL_BOX runs it, so it runs nowhere with srt", tc.dir, tc.name, requiredVar))
		}
	}
	return problems
}

// moduleBox scans every folder of the module under root but those Go's
// tools skip (_ and . folders, testdata) and the build output.
func moduleBox(t *testing.T, root string) ([]boxTest, []boxFinding) {
	t.Helper()
	dirs := map[string]map[string]*ast.File{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			n := d.Name()
			if p != root && (strings.HasPrefix(n, "_") || strings.HasPrefix(n, ".") || n == "testdata" || n == "node_modules" || n == "build") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		rel = filepath.ToSlash(rel)
		if dirs[rel] == nil {
			dirs[rel] = map[string]*ast.File{}
		}
		dirs[rel][filepath.Base(p)] = f
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var tests []boxTest
	var findings []boxFinding
	for dir, files := range dirs {
		tc, f := scanBox(dir, files)
		tests, findings = append(tests, tc...), append(findings, f...)
	}
	return tests, findings
}

// Every test that reads AGENTBUS_WALL_REQUIRED is in the Makefile's
// REAL_BOX, which ci.yml's wall job runs with srt; a test that skips naming
// srt reads it; and REAL_BOX names nothing else.
func TestEveryRealBoxTestIsListed(t *testing.T) {
	root := filepath.Join("..", "..")
	entries, err := realBox(read(t, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	tests, findings := moduleBox(t, root)
	n := 0
	for _, tc := range tests {
		if tc.reads {
			n++
		}
	}
	if n == 0 {
		t.Fatalf("no test of the module reads %s: the scan is broken", requiredVar)
	}
	t.Logf("%d tests read %s", n, requiredVar)
	for _, p := range checkBox(entries, tests, findings) {
		t.Error(p)
	}
}

// The check finds each way a real-box test is left out: one that reads the
// variable in no entry (also through a helper), one that skips naming srt
// with no read, a pattern that selects nothing or another test, and a
// package with none.
func TestCheckBoxFindsWhatIsLeftOut(t *testing.T) {
	src := `package p
import ("os"; "testing")
func need(t *testing.T) {
	if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" { t.Fatal("no srt") }
	t.Skip("srt is missing")
}
func TestDirect(t *testing.T) { _ = os.Getenv("AGENTBUS_WALL_REQUIRED") }
func TestHelped(t *testing.T) { need(t) }
func TestSilent(t *testing.T) { t.Skipf("srt cannot run here (%v)", 1) }
func TestPlain(t *testing.T) {}
`
	f, err := parser.ParseFile(token.NewFileSet(), "p_test.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	tests, findings := scanBox("p", map[string]*ast.File{"p_test.go": f})
	reads := map[string]bool{}
	for _, tc := range tests {
		reads[tc.name] = tc.reads
	}
	if !reads["TestDirect"] || !reads["TestHelped"] || reads["TestSilent"] || reads["TestPlain"] {
		t.Fatalf("reads = %v", reads)
	}
	for name, c := range map[string]struct {
		entries []boxEntry
		want    []string
	}{
		"whole":      {[]boxEntry{{"./p", ""}}, []string{"TestSilent skips naming srt"}},
		"pattern":    {[]boxEntry{{"./p", "^Test(Direct|Helped)$"}}, []string{"TestSilent skips naming srt"}},
		"left out":   {[]boxEntry{{"./p", "^TestDirect$"}}, []string{"TestSilent skips naming srt", "p TestHelped reads"}},
		"none":       {nil, []string{"TestSilent skips naming srt", "p TestDirect reads", "p TestHelped reads"}},
		"too wide":   {[]boxEntry{{"./p", "^Test"}}, []string{"TestSilent skips naming srt", "selects TestSilent", "selects TestPlain"}},
		"stale":      {[]boxEntry{{"./p", ""}, {"./p", "^TestGone$"}}, []string{"TestSilent skips naming srt", `runs no test`}},
		"other pkg":  {[]boxEntry{{"./p", ""}, {"./q", ""}}, []string{"TestSilent skips naming srt", "./q"}},
		"no finding": {[]boxEntry{{"./p", ""}}, nil},
	} {
		fs := findings
		if name == "no finding" {
			fs = nil
		}
		got := checkBox(c.entries, tests, fs)
		if len(got) != len(c.want) {
			t.Errorf("%s: %d problems, want %d:\n%s", name, len(got), len(c.want), strings.Join(got, "\n"))
			continue
		}
		for _, w := range c.want {
			if !slices.ContainsFunc(got, func(g string) bool { return strings.Contains(g, w) }) {
				t.Errorf("%s: no problem says %q:\n%s", name, w, strings.Join(got, "\n"))
			}
		}
	}
}

// ci.yml's wall job runs the list, through tools/ci-realbox.sh with
// AGENTBUS_WALL_REQUIRED=1, in a step that cannot pass when it fails, and
// names no test binary of its own beside it: the list is the Makefile's.
func TestCIRunsTheRealBoxList(t *testing.T) {
	var w struct {
		Jobs map[string]struct {
			Continue any `yaml:"continue-on-error"`
			Steps    []struct {
				If       string            `yaml:"if"`
				Run      string            `yaml:"run"`
				Env      map[string]string `yaml:"env"`
				Continue any               `yaml:"continue-on-error"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal([]byte(read(t, ".github/workflows/ci.yml")), &w); err != nil {
		t.Fatal(err)
	}
	job, ok := w.Jobs["ubuntu-wall"]
	if !ok {
		t.Fatal("ci.yml has no job ubuntu-wall")
	}
	if job.Continue != nil {
		t.Error("ubuntu-wall may pass when a step fails")
	}
	n := 0
	for _, s := range job.Steps {
		if strings.Contains(s.Run, "walled.test") || strings.Contains(s.Run, "go test") {
			t.Errorf("ubuntu-wall runs tests of its own, beside the Makefile's REAL_BOX: %q", s.Run)
		}
		if strings.TrimSpace(s.Run) != "sh tools/ci-realbox.sh" {
			continue
		}
		n++
		if s.Env[requiredVar] != "1" || s.Continue != nil || s.If != "" {
			t.Errorf("ubuntu-wall's real-box step: env %v, if %q, continue-on-error %v; want %s=1 and neither", s.Env, s.If, s.Continue, requiredVar)
		}
	}
	if n != 1 {
		t.Errorf("ubuntu-wall runs sh tools/ci-realbox.sh in %d steps, want 1", n)
	}
	sh := read(t, "tools/ci-realbox.sh")
	for _, want := range []string{"make -s --no-print-directory real-box-list", "no tests to run", "--- SKIP"} {
		if !strings.Contains(sh, want) {
			t.Errorf("tools/ci-realbox.sh does not have %q", want)
		}
	}
	if !strings.Contains(read(t, "Makefile"), "\nreal-box-list:\n\t@printf '%s\\n' $(REAL_BOX)\n") {
		t.Error("make real-box-list does not print REAL_BOX")
	}
}
