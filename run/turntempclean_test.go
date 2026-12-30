package run

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/store"
)

// ownTestFolder is a new folder of the test's, 0700.
func ownTestFolder(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A cleanup never changes a mode outside the folder it works in: a link
// swapped in for a folder between its listing and its opening is refused
// by the os.Root the cleanup goes through, and the folder it names keeps
// its mode (review P1, 2026-12-21: os.Chmod by path after a walk followed
// the link, and made the outside folder writable).
func TestRemoveInNeverLeavesTheRoot(t *testing.T) {
	base := t.TempDir()
	runner := ownTestFolder(t, base, "runner")
	outside := ownTestFolder(t, base, "outside")
	if err := os.WriteFile(filepath.Join(outside, "keep"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(outside, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(outside, 0o700) })
	turn := ownTestFolder(t, runner, "0badc0de")
	a := ownTestFolder(t, turn, "a")
	if err := os.WriteFile(filepath.Join(a, "f"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{a, turn} { // read-only, as a module cache is
		if err := os.Chmod(d, 0o500); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(turn, "a.old"), 0o700) })
	swapped := false
	removeStep = func(name string) {
		if name != "a" || swapped {
			return
		}
		swapped = true
		// macOS moves a folder only when it may be written.
		_ = os.Chmod(a, 0o700)
		if err := os.Rename(a, filepath.Join(turn, "a.old")); err != nil {
			t.Error(err)
		}
		_ = os.Chmod(filepath.Join(turn, "a.old"), 0o500)
		if err := os.Symlink(outside, a); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(func() { removeStep = func(string) {} })
	r, err := os.OpenRoot(runner)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_ = removeIn(r, "0badc0de", t.Logf)
	if !swapped {
		t.Fatal("the cleanup never opened the read-only folder")
	}
	fi, err := os.Lstat(outside)
	if err != nil || fi.Mode().Perm() != 0o500 {
		t.Errorf("the folder outside the runner's: %v %v, want its mode 0500 kept", fi, err)
	}
	if _, err := os.Lstat(filepath.Join(outside, "keep")); err != nil {
		t.Errorf("the folder outside the runner's lost its file: %v", err)
	}
	if fi, err := os.Lstat(a); err == nil && fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the link in the turn's folder was followed: %v", fi)
	}
}

// Two runners whose data folders get the same short name each get a folder
// of their own (the next name), and neither one's start clears the other's
// live turn temps (review P2, 2026-12-21: with 4 hash bytes shared, each
// runner's start cleared the other's).
func TestTurnTempsOfCollidingRunners(t *testing.T) {
	turnTempsHash = func(string) string { return "01234567" }
	t.Cleanup(func() {
		turnTempsHash = realHash
	})
	root := testTurnTempRoot(t)
	a, b := t.TempDir(), t.TempDir()
	start := func(owner string) *Engine {
		e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, Logf: t.Logf}}
		if _, err := e.openTurnTemps(); err != nil {
			t.Fatal(err)
		}
		e.ClearIdleTemps(nil)
		return e
	}
	ea, eb := start(a), start(b)
	named := rootPathOf(root) // the root as the runner names it
	if ea.TurnTemps() != filepath.Join(named, "01234567") || eb.TurnTemps() != filepath.Join(named, "01234567-1") {
		t.Fatalf("the runners' folders are %s and %s, want 01234567 and 01234567-1", ea.TurnTemps(), eb.TurnTemps())
	}
	if TurnTempsFor(root, b) != eb.TurnTemps() || TurnTempsFor(root, a) != ea.TurnTemps() {
		t.Errorf("TurnTempsFor names %s and %s, not the runners' own", TurnTempsFor(root, a), TurnTempsFor(root, b))
	}
	ta, err := asPath(ea.newTurnTemp("t_a"))
	if err != nil {
		t.Fatal(err)
	}
	// b restarts: a's live turn keeps its temp. b's own turn, booked live
	// by b's engine before the restart and with no process, is b's
	// leftover, which its start clears.
	eb = start(b)
	if _, err := os.Lstat(ta); err != nil {
		t.Errorf("a's live turn's temp went at b's start: %v", err)
	}
	tb, err := asPath(eb.newTurnTemp("t_b"))
	if err != nil {
		t.Fatal(err)
	}
	// a restarts: b's live turn keeps its temp, and a's leftover goes.
	start(a)
	if _, err := os.Lstat(tb); err != nil {
		t.Errorf("b's live turn's temp went at a's start: %v", err)
	}
	if _, err := os.Lstat(ta); err == nil {
		t.Errorf("a's leftover %s is still there after a's start", ta)
	}
	if eb2 := start(b); eb2.TurnTemps() != eb.TurnTemps() {
		t.Errorf("b after a restart has %s, want its own %s again", eb2.TurnTemps(), eb.TurnTemps())
	}
}

// A clear keeps a turn's folder while the turn is known to run by any
// source the process sweep reads (LiveTurns): here only by its saved tree,
// as an Apple shell of a stopped runner's turn is on macOS, with no tag.
// Once the tree's processes are gone, the folder goes (review P2,
// 2026-12-21: the clear read the tags only).
func TestClearKeepsATurnKnownByItsSavedTree(t *testing.T) {
	trees := t.TempDir()
	table := []proc{{pid: 1, sid: 1}, {pid: 200, ppid: 1, sid: 200, start: 60}}
	standIn(t, &table)
	turn := "t_" + randomHex(8)
	writeSaved(t, trees, turn+".200.60.json", savedFile{V: 1, Turn: turn, Boot: bootID(), Root: savedProc{200, 60}})
	root, owner := testTurnTempRoot(t), t.TempDir()
	start := func() *Engine {
		e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, TreeDir: trees, Logf: t.Logf}}
		if _, err := e.openTurnTemps(); err != nil {
			t.Fatal(err)
		}
		return e
	}
	tmp, err := asPath(start().newTurnTemp(turn))
	if err != nil {
		t.Fatal(err)
	}
	again := start() // the runner restarted: its book of live turns is empty
	again.ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); err != nil {
		t.Fatalf("the temp folder of a turn whose saved tree still runs went: %v", err)
	}
	table = table[:1]
	again.ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); err == nil {
		t.Errorf("the temp folder %s of a turn with nothing running is still there", tmp)
	}
}

// A runner uses the folder it owns under any of its names before a free
// name: with A at <8> and B at <8>-1, A's folder gone when A stopped does
// not move B's next turn to <8> (review P2, 2026-12-21).
func TestOwnedFolderBeforeAFreeName(t *testing.T) {
	turnTempsHash = func(string) string { return "01234567" }
	t.Cleanup(func() { turnTempsHash = realHash })
	root := testTurnTempRoot(t)
	open := func(owner string) *Engine {
		e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, Logf: t.Logf}}
		if _, err := e.openTurnTemps(); err != nil {
			t.Fatal(err)
		}
		return e
	}
	a, b := open(t.TempDir()), open(t.TempDir())
	named := rootPathOf(root) // the root as the runner names it
	if b.TurnTemps() != filepath.Join(named, "01234567-1") {
		t.Fatalf("B's folder is %s, want 01234567-1", b.TurnTemps())
	}
	aDir := a.TurnTemps()
	a.closeTurnTemps() // A stops: its empty folder goes
	if _, err := os.Lstat(aDir); err == nil {
		t.Fatalf("A's folder %s is there after A stopped", aDir)
	}
	tmp, err := asPath(b.newTurnTemp("t_b"))
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(tmp) != filepath.Join(named, "01234567-1") {
		t.Errorf("B's next turn's temp is %s, want in B's own 01234567-1", tmp)
	}
}

// A test build of the binary with no root of the test's own has none: its
// walled turns start nowhere, never in the machine's real root (review P3,
// 2026-12-21). A release build has the real root, given a root or not.
func TestTurnTempRootOfATestBuild(t *testing.T) {
	none := func(string) string { return "" }
	if got := turnTempRoot(none, true); got != "" {
		t.Errorf("a test build's root is %q, want none", got)
	}
	if got := turnTempRoot(none, false); got != "/tmp/ab-"+strconv.Itoa(os.Geteuid()) {
		t.Errorf("a release build's root is %q, want /tmp/ab-<uid>", got)
	}
	given := func(k string) string {
		if k == TurnTempRootVar {
			return "/tmp/abtest"
		}
		return ""
	}
	if got := turnTempRoot(given, true); got != "/tmp/abtest" {
		t.Errorf("a test build given a root has %q, want it", got)
	}
	// A release build ignores the variable (review P2, 2026-12-21): no
	// setting of the environment moves its turns' temp folders.
	if got := turnTempRoot(given, false); got != "/tmp/ab-"+strconv.Itoa(os.Geteuid()) {
		t.Errorf("a release build given the test's variable has %q, want the real root", got)
	}
}

// pinnedEngine is an engine with a pinned runner's folder in root for owner.
func pinnedEngine(t *testing.T, root, owner string) *Engine {
	t.Helper()
	e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, Logf: t.Logf}}
	if _, err := e.openTurnTemps(); err != nil {
		t.Fatal(err)
	}
	return e
}

// The engine stops while its folder's name was swapped for a relative link
// to another runner's folder beside it: the owner file goes from the folder
// the engine held, never through the link, and the other runner's owner
// file stays (Agy's case, 2026-12-21: closeTurnTemps removed the owner file
// by a joined path through the link).
func TestCloseTurnTempsThroughALinkedName(t *testing.T) {
	root := testTurnTempRoot(t)
	e := pinnedEngine(t, root, t.TempDir())
	other := pinnedEngine(t, root, t.TempDir())
	mine, theirs := e.TurnTemps(), other.TurnTemps()
	if err := os.Rename(mine, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(theirs), mine); err != nil {
		t.Fatal(err)
	}
	e.closeTurnTemps()
	if _, err := os.Lstat(filepath.Join(theirs, ownerFile)); err != nil {
		t.Errorf("the other runner's owner file went: %v", err)
	}
	if fi, err := os.Lstat(mine); err != nil || fi.Mode()&fs.ModeSymlink == 0 {
		t.Errorf("the link in the runner's name: %v %v, want it left as it is", fi, err)
	}
}

// The root is replaced by a link to another folder before a sweep's clear:
// nothing in the folder the link names is read or cleared, and the clear
// does nothing (Agy's case, 2026-12-21: the clear opened the runner's
// folder by its path, through the link).
func TestClearAfterTheRootBecameALink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ab")
	owner := t.TempDir()
	e := pinnedEngine(t, root, owner)
	name := filepath.Base(e.TurnTemps())
	// Another folder laid out as the runner's would be, with a leftover.
	elsewhere := filepath.Join(base, "elsewhere")
	left := filepath.Join(elsewhere, name, "0badc0de")
	if err := os.MkdirAll(left, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(elsewhere, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(elsewhere, name, ownerFile), []byte(realOf(owner)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(base, "ab.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, root); err != nil {
		t.Fatal(err)
	}
	e.ClearIdleTemps(nil)
	if _, err := os.Lstat(left); err != nil {
		t.Errorf("the folder the root's link names lost its leftover: %v", err)
	}
	if _, err := asPath(e.newTurnTemp("t_x")); err == nil {
		t.Error("a turn's temp was made with the root a link")
	}
}

// Two turns start at once after the runner's folder was removed (a cleaner
// of /tmp): they pick it once, together, and both get a temp in the same
// one folder of the runner's (Agy's case, 2026-12-21: each picked it, and
// the second, reading the first's owner file before it was written, took
// the next name).
func TestTurnsStartTogetherAfterTheFolderWent(t *testing.T) {
	root := testTurnTempRoot(t)
	e := pinnedEngine(t, root, t.TempDir())
	if err := os.RemoveAll(e.TurnTemps()); err != nil {
		t.Fatal(err)
	}
	const n = 8
	got := make(chan string, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			tmp, err := asPath(e.newTurnTemp("t_" + randomHex(8)))
			if err != nil {
				t.Error(err)
			}
			got <- filepath.Dir(tmp)
		}()
	}
	close(start)
	wg.Wait()
	close(got)
	dirs := map[string]bool{}
	for d := range got {
		dirs[d] = true
	}
	ents, _ := os.ReadDir(root)
	if len(dirs) != 1 || len(ents) != 1 {
		t.Errorf("turns started together got temps in %v; the root holds %v, want one runner's folder", dirs, ents)
	}
}

// When the saved process trees cannot be read, a clear clears nothing: the
// tags alone may miss a live turn (Agy's note, 2026-12-21).
func TestClearSkippedWhenTreesUnreadable(t *testing.T) {
	root := testTurnTempRoot(t)
	trees := filepath.Join(t.TempDir(), "trees")
	if err := os.WriteFile(trees, nil, 0o600); err != nil { // a file: no folder can be read
		t.Fatal(err)
	}
	e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: t.TempDir(), TreeDir: trees, Logf: t.Logf}}
	tmp, err := asPath(e.newTurnTemp("t_x"))
	if err != nil {
		t.Fatal(err)
	}
	again := &Engine{cfg: e.cfg}
	again.ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); err != nil {
		t.Errorf("a leftover went while the saved trees could not be read: %v", err)
	}
}

// run/turntemp.go opens no path but the root's own, and steps down by one
// name at a time: no os call that opens, reads the mode of, removes or
// changes a path, but in the functions given the root's own path; and no
// Root method given a name with a separator in it, or a joined path.
func TestTurnTempNoPaths(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "turntemp.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	osCalls := map[string]bool{"OpenRoot": true, "Lstat": true, "Stat": true, "Remove": true, "RemoveAll": true, "Chmod": true,
		"Mkdir": true, "MkdirAll": true, "ReadFile": true, "WriteFile": true, "ReadDir": true, "Open": true, "OpenFile": true}
	rootsOwn := map[string]bool{"openRootPath": true, "rootUnchanged": true, "TurnTempsFor": true}
	rootCalls := map[string]bool{"OpenRoot": true, "Lstat": true, "Stat": true, "Remove": true, "RemoveAll": true, "Chmod": true,
		"Mkdir": true, "ReadFile": true, "WriteFile": true, "Open": true, "OpenFile": true}
	for _, d := range f.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			at := fset.Position(call.Pos())
			if x, ok := sel.X.(*ast.Ident); ok && x.Name == "os" {
				if osCalls[sel.Sel.Name] && !rootsOwn[fn.Name.Name] {
					t.Errorf("%s: os.%s in %s: only the root's own path is opened (openRootPath, rootUnchanged)", at, sel.Sel.Name, fn.Name.Name)
				}
				return true
			}
			if !rootCalls[sel.Sel.Name] || len(call.Args) == 0 {
				return true
			}
			switch a := call.Args[0].(type) {
			case *ast.BasicLit:
				if strings.Contains(a.Value, "/") {
					t.Errorf("%s: %s given %s: one name at a time", at, sel.Sel.Name, a.Value)
				}
			case *ast.CallExpr:
				if s, ok := a.Fun.(*ast.SelectorExpr); ok && s.Sel.Name == "Join" {
					t.Errorf("%s: %s given a joined path: one name at a time", at, sel.Sel.Name)
				}
			}
			return true
		})
	}
}

// A turn's tools folder is made in its temp folder from the runner's held
// folder, never by the runner's folder's path: with the root replaced by a
// link after the turn's temp was made, the tools folder is refused and
// nothing is written where the link leads (2026-12-21: toolsPlace opened
// <root>/<8> by its path, through a link at the root).
func TestToolsFolderRefusedWithTheRootALink(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ab")
	e := pinnedEngine(t, root, t.TempDir())
	own, err := e.newTurnTemp("t_x")
	if err != nil {
		t.Fatal(err)
	}
	tmp := own.path
	at := toolsPlace{base: filepath.Dir(tmp), sub: own.name, held: own.open}
	// Another folder laid out as the runner's, with the turn's folder.
	elsewhere := filepath.Join(base, "elsewhere")
	target := filepath.Join(elsewhere, filepath.Base(e.TurnTemps()), filepath.Base(tmp))
	if err := os.MkdirAll(target, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(base, "ab.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, root); err != nil {
		t.Fatal(err)
	}
	if f, err := newToolsFolder(at); err == nil {
		t.Errorf("the turn's tools folder was made at %s with the root a link", f.path())
	}
	if left, _ := os.ReadDir(target); len(left) != 0 {
		t.Errorf("the link's target holds %v", left)
	}
}

// Every opener of a folder under a turn's temp folder goes from the held
// runner's folder (openUnder): openSub is called by openUnder only, and
// every toolsPlace, toolsFolder or cfgPlace that names a sub (a turn's temp
// folder) carries held. The run package's own files are read.
func TestTurnTempFoldersOpenHeld(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	if err != nil {
		t.Fatal(err)
	}
	places := map[string]bool{"toolsPlace": true, "toolsFolder": true, "cfgPlace": true}
	for _, pkg := range pkgs {
		for name, f := range pkg.Files {
			for _, d := range f.Decls {
				fn, _ := d.(*ast.FuncDecl)
				ast.Inspect(d, func(n ast.Node) bool {
					switch n := n.(type) {
					case *ast.CallExpr:
						if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "openSub" && (fn == nil || fn.Name.Name != "openUnder") {
							t.Errorf("%s: openSub called outside openUnder", fset.Position(n.Pos()))
						}
					case *ast.CompositeLit:
						id, ok := n.Type.(*ast.Ident)
						if !ok || !places[id.Name] {
							return true
						}
						keys := map[string]bool{}
						for _, el := range n.Elts {
							if kv, ok := el.(*ast.KeyValueExpr); ok {
								if k, ok := kv.Key.(*ast.Ident); ok {
									keys[k.Name] = true
								}
							}
						}
						if keys["sub"] && !keys["held"] {
							t.Errorf("%s: a %s names a sub without held (%s)", fset.Position(n.Pos()), id.Name, name)
						}
					}
					return true
				})
			}
		}
	}
}

// The pick of the runner's folder runs under the pin's lock, from its mkdir
// to its owner file: a second turn's pick cannot read a new folder before
// it names its owner, and take the next name (Agy's case, 2026-12-21). A
// hook at that step checks the lock, so this holds without timing.
func TestPickHoldsThePinsLock(t *testing.T) {
	root := testTurnTempRoot(t)
	e := pinnedEngine(t, root, t.TempDir())
	if err := os.RemoveAll(e.TurnTemps()); err != nil {
		t.Fatal(err)
	}
	reached := false
	pickStep = func() {
		reached = true
		if e.temps.mu.TryLock() {
			e.temps.mu.Unlock()
			t.Error("the runner's folder was picked without the pin's lock")
		}
	}
	t.Cleanup(func() { pickStep = func() {} })
	if _, err := asPath(e.newTurnTemp("t_x")); err != nil {
		t.Fatal(err)
	}
	if !reached {
		t.Fatal("the pick made no new folder")
	}
}

// asPath is a new turn temp's path, its handles left open as a running
// turn's are (a test that drops the engine stands for a crash).
func asPath(o *ownTemp, err error) (string, error) {
	return o.pathOf(), err
}

// A turn's temp opened at its start stays the turn's: with the root
// removed and picked again mid-turn (a cleaner of /tmp, then another
// turn), the turn's tools folder is not made in the new folder, and its
// own folder is not made again there (review P2, 2026-12-21: openUnder
// re-pinned and made both in the new folder, away from the turn's TMPDIR).
func TestTurnsToolsFolderNotInANewPin(t *testing.T) {
	root := testTurnTempRoot(t)
	e := pinnedEngine(t, root, t.TempDir())
	own, err := e.newTurnTemp("t_x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.endTurnTemp(own) })
	if err := os.RemoveAll(root); err != nil {
		t.Fatal(err)
	}
	if _, err := e.openTurnTemps(); err != nil { // a later turn picks it again
		t.Fatal(err)
	}
	at := toolsPlace{base: filepath.Dir(own.path), sub: own.name, held: own.open}
	if f, err := newToolsFolder(at); err == nil {
		t.Errorf("the tools folder was made at %s with the turn's folder gone", f.path())
	}
	if ents, _ := os.ReadDir(e.TurnTemps()); len(ents) != 1 || ents[0].Name() != ownerFile {
		t.Errorf("the new runner's folder holds %v, want its owner file only", ents)
	}
}

// The root replaced while a turn runs: the turn's end removes its own
// folder, through the handle it opened at its start, and the folder pinned
// since is untouched (review P2, 2026-12-21: the end went through the new
// pin, cleaned it, and left the turn's own folder behind).
func TestTurnsEndRemovesItsOwnFolderAfterARepin(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "ab")
	e := pinnedEngine(t, root, t.TempDir())
	own, err := e.newTurnTemp("t_x")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root, filepath.Join(base, "ab.old")); err != nil {
		t.Fatal(err)
	}
	if _, err := e.openTurnTemps(); err != nil { // picked again: a new root
		t.Fatal(err)
	}
	// The new pin holds a folder of the same name as the turn's.
	same := filepath.Join(e.TurnTemps(), own.name)
	if err := os.Mkdir(same, 0o700); err != nil {
		t.Fatal(err)
	}
	e.endTurnTemp(own)
	old := filepath.Join(base, "ab.old", filepath.Base(filepath.Dir(own.path)), own.name)
	if _, err := os.Lstat(old); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the turn's own folder %s is left after its end: %v", old, err)
	}
	if _, err := os.Lstat(same); err != nil {
		t.Errorf("the new pin's folder of the same name went at the turn's end: %v", err)
	}
}

// A process table that cannot be read is no tree running: loadTrees says
// so, and a clear clears nothing that round (review P3, 2026-12-21).
func TestClearSkippedWhenTheProcessTableFails(t *testing.T) {
	trees := t.TempDir()
	turn := "t_" + randomHex(8)
	writeSaved(t, trees, turn+".200.60.json", savedFile{V: 1, Turn: turn, Boot: bootID(), Root: savedProc{200, 60}})
	old := procTable
	procTable = func(int64) ([]proc, error) { return nil, errors.New("no table") }
	t.Cleanup(func() { procTable = old })
	if _, err := loadTrees(trees, nil, t.Logf); err == nil {
		t.Error("loadTrees with no process table: no error")
	}
	root, owner := testTurnTempRoot(t), t.TempDir()
	e := &Engine{cfg: Config{TurnTempRoot: root, TurnTempOwner: owner, TreeDir: trees, Logf: t.Logf}}
	tmp, err := asPath(e.newTurnTemp(turn))
	if err != nil {
		t.Fatal(err)
	}
	(&Engine{cfg: e.cfg}).ClearIdleTemps(nil)
	if _, err := os.Lstat(tmp); err != nil {
		t.Errorf("a turn's folder went while the process table could not be read: %v", err)
	}
}

// A folder a clear could not remove counts no bytes freed (review P3,
// 2026-12-21): only what went is counted.
func TestClearCountsOnlyWhatWent(t *testing.T) {
	root := testTurnTempRoot(t)
	e := pinnedEngine(t, root, t.TempDir())
	left := filepath.Join(e.TurnTemps(), "0badc0de")
	if err := os.MkdirAll(filepath.Join(left, "locked", "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(left, "locked", "inner", "f"), make([]byte, 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	// A folder that cannot be emptied at once, and whose parent is made
	// read-only again while the clear opens it up.
	if err := os.Chmod(filepath.Join(left, "locked"), 0o500); err != nil {
		t.Fatal(err)
	}
	was := removeStep
	removeStep = func(name string) {
		if name == "inner" {
			_ = os.Chmod(left, 0o500)
		}
	}
	t.Cleanup(func() {
		removeStep = was
		_ = os.Chmod(left, 0o700)
		_ = os.Chmod(filepath.Join(left, "locked"), 0o700)
	})
	n := e.ClearIdleTemps(func(fi fs.FileInfo) (int64, bool) { return 1, true })
	if _, err := os.Lstat(left); err != nil {
		t.Fatalf("the folder went: %v; the test needs one that cannot", err)
	}
	if n != 0 {
		t.Errorf("a clear that removed nothing counted %d freed", n)
	}
}

// A root that is itself a link, even to a 0700 folder of the runner's own
// user, is refused through New: only its parent is resolved (rootPathOf),
// so the root check still sees the link, and nothing is made or cleared in
// its target (review P1, 2026-12-22: resolving the root whole let a link
// another user made at /tmp/ab-<uid> through).
func TestNewRefusesARootThatIsALink(t *testing.T) {
	base := realTemp(t)
	target := filepath.Join(base, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(target, "kept")
	if err := os.Mkdir(left, 0o700); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(base, "ab")
	if err := os.Symlink(target, root); err != nil {
		t.Fatal(err)
	}
	e := newTempEngine(t, root)
	if e.TurnTemps() != "" {
		t.Errorf("a root that is a link was pinned: %s", e.TurnTemps())
	}
	if _, err := e.newTurnTemp("t_x"); err == nil {
		t.Error("a turn's temp was made in a root that is a link")
	}
	if ents, _ := os.ReadDir(target); len(ents) != 1 || ents[0].Name() != "kept" {
		t.Errorf("the link's target holds %v, want only what was there", ents)
	}
}

// A root whose parent is a link, through New: the turn's TMPDIR, the
// runner's folder and TurnTempsFor all name the parent's real path, with
// the root's own name as given.
func TestNewNamesTheRootByItsParentsRealPath(t *testing.T) {
	base := realTemp(t)
	if err := os.Mkdir(filepath.Join(base, "real"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(base, "link")); err != nil {
		t.Fatal(err)
	}
	e := newTempEngine(t, filepath.Join(base, "link", "ab"))
	own, err := e.newTurnTemp("t_x")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.endTurnTemp(own) })
	if want := filepath.Join(base, "real", "ab", filepath.Base(e.TurnTemps()), own.name); own.path != want {
		t.Errorf("the turn's TMPDIR is %s, want %s", own.path, want)
	}
	if got := TurnTempsFor(filepath.Join(base, "link", "ab"), e.cfg.TurnTempOwner); got != e.TurnTemps() {
		t.Errorf("TurnTempsFor names %s, the runner %s", got, e.TurnTemps())
	}
}

// newTempEngine is an engine made by New with root as its root of turns'
// temp folders.
func newTempEngine(t *testing.T, root string) *Engine {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e, err := New(Config{TurnTempRoot: root, TurnTempOwner: realTemp(t), Store: st, BaseURL: "http://127.0.0.1:1", Logf: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.StopAll)
	return e
}
