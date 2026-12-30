package testwait

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// The calls a test file may not make: each either waits for a span of wall
// time or turns slowness into a failure. Waits go through Until and Recv;
// time a test needs to move comes from a clock it hands the code it tests.
var wallCalls = map[string][]string{
	"time":    {"Sleep", "After", "AfterFunc", "NewTimer", "NewTicker", "Tick", "Since", "Until"},
	"context": {"WithTimeout", "WithDeadline", "WithTimeoutCause", "WithDeadlineCause"},
}

// The methods a test file may not call on any value: a deadline on a
// connection fails a read that was only slow.
var wallMethods = []string{"SetDeadline", "SetReadDeadline", "SetWriteDeadline"}

// wallAllowed counts, per file, the calls above it still makes, with the
// reason. Only the lease entry can fail a right run on a slow machine; it
// says why it is still here. The list only shrinks: a file with more calls fails, and a file with
// fewer fails until its count here is lowered or its entry removed.
var wallAllowed = map[string]int{
	// Slowness the test makes on purpose, as input: a slow link, a slow
	// store, a slow reader. A slower machine only makes it slower.
	"cmd/agentbus/command_integration_test.go": 1, // a link that holds each record 700 ms
	"wall/launch_integration_test.go":          2, // a reader that reads late and slowly
	// A pause that gives the system time to do a wrong thing (deliver twice,
	// wake twice). A slow machine can only hide the wrong thing, never fail a
	// right run. No event marks "the loop ticked again".
	"cmd/agentbus/hearback_xprocess_integration_test.go":   1,
	"cmd/agentbus/reportonce_xprocess_integration_test.go": 1,
	"cmd/agentbus/retry_xprocess_integration_test.go":      2,
	// Two processes' own clocks: no answer for 25 s, past the runner's 20 s
	// and short of control's 30 s lease. Neither clock can be moved from the
	// test yet; the 5 s margin is the one timing risk left on this list.
	"cmd/agentbus/lease_xprocess_integration_test.go": 1,
	// Measures and logs, decides nothing.
	// A lower bound: the take waited at least what it was asked. Slowness
	// only makes it longer.
	"jobs/jobs_test.go": 1,
	// A ratio of two timings of the same text, best of three each: a slow
	// machine slows both.
	"redact/match_integration_test.go": 2,
	// Limits on ways out that must be closed: running out of time is the
	// "no" the test wants, and slowness cannot make it a "yes". The ways
	// that must be open have no limit.
	"netjail/netjail_linux_test.go": 3,
	// Another builder's area (harness/), left as it was.
	"harness/opencode_integration_test.go": 1,
}

// TestNoWallClockWaits holds every test file in the module to the rule in
// the package comment.
func TestNoWallClockWaits(t *testing.T) {
	root := moduleRoot(t)
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			// What Go's own tools skip: _references, .git, testdata.
			if p != root && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if rel == "testwait/rule_test.go" {
			return nil
		}
		for _, f := range wallClockCalls(t, p) {
			found[rel] = append(found[rel], f)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for f := range found {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, f := range files {
		calls := found[f]
		allowed := wallAllowed[f]
		if len(calls) > allowed {
			t.Errorf("%s waits on the wall clock (%d calls, %d allowed): wait with testwait.Until or testwait.Recv, or move time with a clock the test controls:\n\t%s",
				f, len(calls), allowed, strings.Join(calls, "\n\t"))
		}
	}
	for f, n := range wallAllowed {
		if got := len(found[f]); got < n {
			t.Errorf("wallAllowed lets %s make %d wall-clock calls and it makes %d: lower its count, the list only shrinks", f, n, got)
		}
	}
}

// wallClockCalls lists the calls in the file at p that wallCalls and
// wallMethods name, as "line: call".
func wallClockCalls(t *testing.T, p string) []string {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	// The name each forbidden package is imported under in this file.
	names := map[string]string{}
	for _, im := range f.Imports {
		path, _ := strconv.Unquote(im.Path.Value)
		if _, ok := wallCalls[path]; !ok {
			continue
		}
		name := path
		if im.Name != nil {
			name = im.Name.Name
		}
		names[name] = path
	}
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		line := fset.Position(call.Pos()).Line
		if id, ok := sel.X.(*ast.Ident); ok {
			if path, ok := names[id.Name]; ok {
				for _, fn := range wallCalls[path] {
					if sel.Sel.Name == fn {
						out = append(out, strconv.Itoa(line)+": "+id.Name+"."+fn)
					}
				}
				return true
			}
		}
		for _, m := range wallMethods {
			if sel.Sel.Name == m {
				out = append(out, strconv.Itoa(line)+": ."+m)
			}
		}
		// time.Now().Before(x), .After(x) and .Sub(x): a deadline read off
		// the wall clock.
		if inner, ok := sel.X.(*ast.CallExpr); ok && (sel.Sel.Name == "Before" || sel.Sel.Name == "After" || sel.Sel.Name == "Sub") {
			if isel, ok := inner.Fun.(*ast.SelectorExpr); ok && isel.Sel.Name == "Now" {
				if id, ok := isel.X.(*ast.Ident); ok && names[id.Name] == "time" {
					out = append(out, strconv.Itoa(line)+": time.Now()."+sel.Sel.Name)
				}
			}
		}
		return true
	})
	// http.Client{Timeout: ...}: a request that was only slow fails.
	ast.Inspect(f, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if sel, ok := lit.Type.(*ast.SelectorExpr); !ok || sel.Sel.Name != "Client" {
			return true
		}
		for _, e := range lit.Elts {
			if kv, ok := e.(*ast.KeyValueExpr); ok {
				if k, ok := kv.Key.(*ast.Ident); ok && k.Name == "Timeout" {
					out = append(out, strconv.Itoa(fset.Position(kv.Pos()).Line)+": Client.Timeout")
				}
			}
		}
		return true
	})
	return out
}

// moduleRoot is the folder holding go.mod, above this package.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		up := filepath.Dir(dir)
		if up == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = up
	}
}

// portAllowed counts, per file, the helpers TestNoPortReservation still
// finds there, with the reason. Empty since freeAddr went
// (cmd/agentbus/roles_integration_test.go): every service a test starts
// listens on a port the kernel picks and says which. The list only
// shrinks: a file with more fails, and a file with fewer fails until its
// count here is lowered or its entry removed.
var portAllowed = map[string]int{}

// TestNoPortReservation holds every test file in the module to one rule: a
// test never hands a process a port it chose. A helper that opens a
// listener, closes it and returns its address hands out a port that is free
// for a moment only: another test, or the kernel's next pick for anyone,
// can take it before the process binds it, and the test then fails to
// start its service or talks to another test's (freeAddr, flaky in
// TestTypedFolderOnServer, TestOneMachineFilesPinned and
// TestSessionRunsOnItsFolderMachine through 12-18). The process listens on
// :0 and reports its address instead; a restart reuses the port the first
// process held.
func TestNoPortReservation(t *testing.T) {
	root := moduleRoot(t)
	found := map[string][]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			if p != root && (strings.HasPrefix(name, "_") || strings.HasPrefix(name, ".") || name == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if rel == "testwait/rule_test.go" {
			return nil
		}
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, p, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		found[rel] = append(found[rel], portReservations(fset, f)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	for f, hs := range found {
		if len(hs) > 0 {
			files = append(files, f)
		}
	}
	sort.Strings(files)
	for _, f := range files {
		if hs := found[f]; len(hs) > portAllowed[f] {
			t.Errorf("%s hands out a port it reserved and released (%d helpers, %d allowed): start the process on 127.0.0.1:0 and read the address it reports:\n\t%s",
				f, len(hs), portAllowed[f], strings.Join(hs, "\n\t"))
		}
	}
	for f, n := range portAllowed {
		if got := len(found[f]); got < n {
			t.Errorf("portAllowed lets %s keep %d port reservations and it has %d: lower its count, the list only shrinks", f, n, got)
		}
	}
}

// portReservations lists, as "line: name", each function in f (a
// declaration or a function literal) that assigns a Listen call's result to
// a name, closes that name in its own body (directly or by defer), and
// returns an expression that reads the name's Addr.
func portReservations(fset *token.FileSet, f *ast.File) []string {
	var out []string
	check := func(name string, pos token.Pos, body *ast.BlockStmt) {
		if body == nil {
			return
		}
		listeners := map[string]bool{}
		closed := map[string]bool{}
		returned := map[string]bool{}
		// Only this function's own statements: a nested function literal is
		// checked on its own, and a Close in a t.Cleanup is no release.
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.AssignStmt:
				for i, r := range n.Rhs {
					call, ok := r.(*ast.CallExpr)
					if !ok || !isListen(call) || len(n.Lhs) == 0 {
						continue
					}
					if len(n.Rhs) > 1 && i < len(n.Lhs) {
						if id, ok := n.Lhs[i].(*ast.Ident); ok {
							listeners[id.Name] = true
						}
					} else if id, ok := n.Lhs[0].(*ast.Ident); ok {
						listeners[id.Name] = true
					}
				}
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Close" && len(n.Args) == 0 {
					if id, ok := sel.X.(*ast.Ident); ok {
						closed[id.Name] = true
					}
				}
			case *ast.ReturnStmt:
				for _, r := range n.Results {
					ast.Inspect(r, func(m ast.Node) bool {
						if sel, ok := m.(*ast.SelectorExpr); ok && sel.Sel.Name == "Addr" {
							if id, ok := sel.X.(*ast.Ident); ok {
								returned[id.Name] = true
							}
						}
						return true
					})
				}
			}
			return true
		})
		for ln := range listeners {
			if closed[ln] && returned[ln] {
				out = append(out, strconv.Itoa(fset.Position(pos).Line)+": "+name)
				return
			}
		}
	}
	ast.Inspect(f, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			check(n.Name.Name, n.Pos(), n.Body)
		case *ast.FuncLit:
			check("func literal", n.Pos(), n.Body)
		}
		return true
	})
	sort.Strings(out)
	return out
}

// isListen says whether call is a Listen of any package or value (net.Listen,
// net.ListenTCP, a ListenConfig's Listen): what opens a listener.
func isListen(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && strings.HasPrefix(sel.Sel.Name, "Listen")
}

// The check itself must see a reservation: freeAddr as it was, and the same
// shape in a function literal. A listener closed in a cleanup, or kept open,
// is no reservation.
func TestNoPortReservationSeesFreeAddr(t *testing.T) {
	src := `package p
func freeAddr(t *testing.T) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}
var port = func() int { l, _ := net.Listen("tcp", ":0"); l.Close(); return l.Addr().(*net.TCPAddr).Port }
func held(t *testing.T) string {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	t.Cleanup(func() { ln.Close() })
	return ln.Addr().String()
}
`
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p_test.go", src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(portReservations(fset, f), "; ")
	if want := "10: func literal; 2: freeAddr"; got != want {
		t.Fatalf("found %q, want %q", got, want)
	}
}
