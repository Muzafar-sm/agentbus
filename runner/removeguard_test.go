package runner

import (
	"go/ast"
	gobuild "go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Every removal the runner makes on its own goes through reclaimDisk, and one
// path alone removes a home (homePath): a remove job, which names the archive
// or the agent's removal control recorded. A home can hold a conversation the
// record cannot rebuild, so the runner never works out by itself that one may
// go. The check reads the runner's code as the compiler does (go/types), so an
// import alias, a method of *os.Root, a function value, a syscall or a helper
// cannot hide a removal (Agy's review, 12-22, P2: the earlier check matched
// "os" by name and os.Remove and os.RemoveAll only).
//
// removeAllowed are the functions that may reach a removal or a rename,
// each with its reason; the list only shrinks. A function that reaches one,
// itself or through another function of the package not on the list, fails.
var removeAllowed = map[string]string{
	"clearCache":       "the one function's agents' caches: reclaimCache and reclaimAgentCache alone use it, each holding the cache",
	"reclaimLog":       "the one function's logs",
	"reclaimTurnTemps": "the one function's turns' temp folders",
	"reclaimRecorded":  "the one function's removed agent's home, on a decision control recorded",
	"reclaimHome":      "the one function's archived session's home, on a decision control recorded",
	"reclaimScratch":   "the one function's archived session's scratch, on a decision control recorded",
	"dropEmptyScratch": "a refused turn's scratch when nothing is in it: os.Remove takes no folder that holds anything",
	// Not a removal of the runner's own choosing:
	"dropOutbox":   "the runner's own outbox file once control holds it",
	"unkeep":       "the runner's own record of a kept attempt",
	"SaveIdentity": "the runner's own temp file of its identity",
	// The runner's own files, written whole to a temp name and renamed
	// into place, so a reader never sees half of one:
	"keep":       "the runner's own record of a kept attempt, renamed into place",
	"saveOutbox": "the runner's own outbox file, renamed into place",
	"saveState":  "the runner's own state file, renamed into place",
	"markRan":    "the runner's own record of a turn's place, renamed into place",
}

// homePath is the one path to a home's removal, each name with the only
// functions that may use it, up to the job loop: a decision reaches
// reclaimHome and RemoveAgentHome only from a remove job. The engine's two
// removals are in homeRemovals.
var homePath = map[string][]string{
	"reclaimHome":     {"reclaimRecorded"},
	"reclaimScratch":  {"reclaimRecorded"},
	"reclaimRecorded": {"reclaimDisk"},
	"clearCache":      {"reclaimAgentCache", "reclaimCache"},
	"kindRecorded":    {"reclaimDisk", "removeWork"},
	"recorded":        {"removeWork"},
	"removeWork":      {"work"},
}

// homeRemovals are the engine's removals of a home, each with the one
// function that may call it.
var homeRemovals = map[string]string{"RemoveHome": "reclaimHome", "RemoveAgentHome": "reclaimRecorded"}

// engineAllowed are the run.Engine methods runner code may use. A new one
// is added here with its reason, after checking it removes nothing the
// runner must not.
var engineAllowed = map[string]string{
	"Start":           "a turn job starts its turn",
	"Stop":            "a turn job stops its turn when control cancels it",
	"Interrupt":       "a turn job interrupts its turn when control asks",
	"WallNote":        "the words a turn's refused call is told",
	"Models":          "the models the runner reports",
	"ReadOwnModels":   "the models the runner reports",
	"UserHome":        "a home job reads the machine user's home",
	"HomeFolders":     "where the homes are, to measure and probe them",
	"HomeMade":        "whether the runner made a home, to measure and probe it",
	"MarkSignedIn":    "the probe notes an agent home's sign-in",
	"HoldsOwnLogin":   "the probe reads whether an agent home holds its own login",
	"UnlinkPerson":    "the probe removes links to the person's login from an agent home: symbolic links only, by name through an os.Root at the home, never a file, a folder, a home or a link's target (run.AgentHomes.UnlinkPerson)",
	"SavedTrees":      "the sweep reads the saved process trees",
	"TreeDir":         "the sweep reads where a turn's process tree is saved",
	"TurnTempBytes":   "the walk measures the turns' temp folders",
	"SessionHome":     "where an archived session's home is, to measure it",
	"AgentHome":       "where a removed agent's home is, to measure it",
	"RemoveHome":      "reclaimHome alone (homeRemovals), on an archive control recorded",
	"RemoveAgentHome": "reclaimRecorded alone (homeRemovals), on an agent's removal control recorded",
	"ClearIdleTemps":  "reclaimTurnTemps, the one function's turns' temp folders; a removal, so the funnel alone calls it",
}

func TestOnlyReclaimRemoves(t *testing.T) {
	g := removeGraph(t, ".", "github.com/staysup/agentbus/runner")
	used := map[string]bool{}
	for _, f := range g.reaching() {
		if _, ok := removeAllowed[f]; ok {
			used[f] = true
			continue
		}
		t.Errorf("%s reaches %s: a removal of the runner's own goes through reclaimDisk", f, g.why(f))
	}
	for fn, why := range removeAllowed {
		if !used[fn] {
			t.Errorf("allowed %s (%s) removes nothing: take it off the list", fn, why)
		}
	}
	seen := map[string]bool{}
	for _, m := range g.engine {
		seen[m.method] = true
		if _, ok := engineAllowed[m.method]; !ok {
			t.Errorf("%s uses run.Engine.%s, which is not on engineAllowed", m.at, m.method)
		}
	}
	for m := range engineAllowed {
		if !seen[m] {
			t.Errorf("engineAllowed lists %s, which no runner code uses: remove it", m)
		}
	}
	for _, why := range offHomePath(g) {
		t.Error(why)
	}
	for name := range homePath {
		if len(g.users(name)) == 0 {
			t.Errorf("homePath lists %s, which no runner code uses: remove it", name)
		}
	}
}

// offHomePath is every use of a home's removal, or of a step to it, outside
// the one path a recorded decision takes.
func offHomePath(g *graph) []string {
	var out []string
	for _, m := range g.engine {
		if by, ok := homeRemovals[m.method]; ok && !strings.HasSuffix(m.at, " "+by) {
			out = append(out, m.at+" uses run.Engine."+m.method+": only "+by+" removes a home, on a decision control recorded")
		}
	}
	for name, may := range homePath {
		for _, u := range g.users(name) {
			if !slices.Contains(may, u) {
				out = append(out, u+" uses "+name+": only "+strings.Join(may, " and ")+" may, on a remove job")
			}
		}
	}
	sort.Strings(out)
	return out
}

// users are the package's functions and variables that use name.
func (g *graph) users(name string) []string {
	var out []string
	for n, es := range g.edges {
		if slices.Contains(es, name) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// The guard refuses every other way to a home's removal: a fixture removes
// homes itself, builds a decision of its own, and hands one to the funnel.
func TestHomePathRefusesAnyOther(t *testing.T) {
	g := removeGraph(t, filepath.Join("testdata", "removeguard"), "example.com/removeguard")
	got := strings.Join(offHomePath(g), "\n")
	for _, want := range []string{"engineRemoveHome uses run.Engine.RemoveHome", "engineRemoveAgentHome uses run.Engine.RemoveAgentHome",
		"idleHome uses kindRecorded", "idleHome uses recorded", "idleHome uses reclaimRecorded"} {
		if !strings.Contains(got, want) {
			t.Errorf("the guard let this through: %s\n%s", want, got)
		}
	}
}

// The check sees every shape the earlier one missed: a fixture does each,
// and each must be found.
func TestOnlyReclaimRemovesSeesEveryShape(t *testing.T) {
	g := removeGraph(t, filepath.Join("testdata", "removeguard"), "example.com/removeguard")
	got := map[string]bool{}
	for _, f := range g.reaching() {
		got[f] = true
	}
	for _, want := range []string{
		"rootRemove", "rootRemoveAll", "rootRename", // *os.Root
		"osRename",                    // os.Rename
		"aliasRemove",                 // os under another name
		"funcValue",                   // os.RemoveAll as a value, called later
		"syscallUnlink", "unixUnlink", // syscall and x/sys/unix
		"viaInterface",          // a Remove through an interface
		"helper", "callsHelper", // a helper of the package, and its caller
		"varHelper", "callsVarHelper", // a package-level func value
		"engineRemoveHome", "engineRemoveAgentHome", // run.Engine's homes
	} {
		if !got[want] {
			t.Errorf("the check missed %s", want)
		}
	}
	if got["clean"] {
		t.Errorf("the check flagged clean, which removes nothing: %s", g.why("clean"))
	}
	methods := map[string]bool{}
	for _, m := range g.engine {
		methods[m.method] = true
	}
	for _, want := range []string{"RemoveHome", "HomeFolders"} {
		if !methods[want] {
			t.Errorf("the check missed run.Engine.%s", want)
		}
	}
}

// graph is what a package's functions reach: each package-level function or
// variable (a method by its name alone), the removals it uses itself, and
// the package's own functions and variables it uses.
type graph struct {
	direct map[string][]string // node: removals it uses itself, as "pos call"
	edges  map[string][]string // node: the package's nodes it uses
	engine []engineUse
}

type engineUse struct{ at, method string }

// reaching is every node that uses a removal, itself or through nodes of
// the package not on removeAllowed, sorted.
func (g *graph) reaching() []string {
	memo := map[string]int{} // 0 unknown, 1 visiting, 2 no, 3 yes
	var reach func(n string) bool
	reach = func(n string) bool {
		switch memo[n] {
		case 1, 2:
			return false
		case 3:
			return true
		}
		memo[n] = 1
		yes := len(g.direct[n]) > 0
		for _, m := range g.edges[n] {
			if _, ok := removeAllowed[m]; ok {
				continue
			}
			if reach(m) {
				yes = true
			}
		}
		if yes {
			memo[n] = 3
		} else {
			memo[n] = 2
		}
		return yes
	}
	var out []string
	for n := range g.nodes() {
		if reach(n) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (g *graph) nodes() map[string]bool {
	out := map[string]bool{}
	for n := range g.direct {
		out[n] = true
	}
	for n := range g.edges {
		out[n] = true
	}
	return out
}

// why names what n reaches: its own removals, or the first node it uses
// that reaches one.
func (g *graph) why(n string) string {
	if d := g.direct[n]; len(d) > 0 {
		return strings.Join(d, ", ")
	}
	reaching := g.reaching()
	for _, m := range g.edges[n] {
		if _, ok := removeAllowed[m]; !ok && slices.Contains(reaching, m) {
			return "a removal through " + m
		}
	}
	return "a removal"
}

// removeGraph type-checks the package in dir (as path), as built for linux
// and for darwin, and answers its graph. It sets go/build's Default for each
// system, so its tests do not run in parallel.
func removeGraph(t *testing.T, dir, path string) *graph {
	t.Helper()
	g := &graph{direct: map[string][]string{}, edges: map[string][]string{}}
	saved := gobuild.Default
	if gobuild.Default.GOROOT == "" {
		// A test binary may not know its GOROOT; the go command does.
		out, err := exec.Command("go", "env", "GOROOT").Output()
		if err != nil {
			t.Skipf("no go command to find the standard library: %v", err)
		}
		gobuild.Default.GOROOT = strings.TrimSpace(string(out))
	}
	defer func() { gobuild.Default = saved }()
	seenEngine := map[engineUse]bool{}
	for _, goos := range []string{"linux", "darwin"} {
		gobuild.Default.GOOS = goos
		gobuild.Default.CgoEnabled = false
		fset := token.NewFileSet()
		bp, err := gobuild.Default.ImportDir(dir, 0)
		if err != nil {
			t.Fatalf("%s for %s: %v", dir, goos, err)
		}
		var files []*ast.File
		for _, name := range bp.GoFiles {
			f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files = append(files, f)
		}
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}, Defs: map[*ast.Ident]types.Object{}, Selections: map[*ast.SelectorExpr]*types.Selection{}}
		conf := types.Config{Importer: importer.ForCompiler(fset, "source", nil)}
		pkg, err := conf.Check(path, fset, files, info)
		if err != nil {
			t.Fatalf("type-check %s for %s: %v", path, goos, err)
		}
		for _, f := range files {
			for _, d := range f.Decls {
				// A func-valued field compared with nil is read, not
				// called: if s.SweepBlobCache != nil removes nothing.
				nilChecked := map[*ast.Ident]bool{}
				ast.Inspect(d, func(n ast.Node) bool {
					b, ok := n.(*ast.BinaryExpr)
					if !ok || (b.Op != token.EQL && b.Op != token.NEQ) {
						return true
					}
					for _, side := range [][2]ast.Expr{{b.X, b.Y}, {b.Y, b.X}} {
						if id, ok := side[1].(*ast.Ident); !ok || id.Name != "nil" {
							continue
						}
						switch e := side[0].(type) {
						case *ast.SelectorExpr:
							nilChecked[e.Sel] = true
						case *ast.Ident:
							nilChecked[e] = true
						}
					}
					return true
				})
				for _, node := range nodesOf(d, info) {
					ast.Inspect(node.body, func(n ast.Node) bool {
						id, ok := n.(*ast.Ident)
						if !ok {
							return true
						}
						o := info.Uses[id]
						if o == nil {
							return true
						}
						at := fset.Position(id.Pos())
						pos := filepath.Base(at.Filename) + ":" + strconv.Itoa(at.Line)
						if m, ok := engineMethod(o); ok {
							u := engineUse{at: pos + " " + node.name, method: m}
							if !seenEngine[u] {
								seenEngine[u] = true
								g.engine = append(g.engine, u)
							}
						}
						if nilChecked[id] {
							return true
						}
						if name, ok := removal(o); ok {
							g.direct[node.name] = appendNew(g.direct[node.name], pos+" "+name)
							return true
						}
						if o.Pkg() == pkg && o.Parent() == pkg.Scope() || isMethodOf(o, pkg) {
							if _, ok := g.edges[node.name]; !ok {
								g.edges[node.name] = nil
							}
							if o.Name() != node.name {
								g.edges[node.name] = appendNew(g.edges[node.name], o.Name())
							}
						}
						return true
					})
				}
			}
		}
	}
	return g
}

// declNode is a package-level function or variable and the code it holds.
type declNode struct {
	name string
	body ast.Node
}

// nodesOf are the package-level functions and variables d declares, each
// with its code: a function's body, a variable's initial value.
func nodesOf(d ast.Decl, info *types.Info) []declNode {
	switch d := d.(type) {
	case *ast.FuncDecl:
		if d.Body == nil {
			return nil
		}
		return []declNode{{name: d.Name.Name, body: d.Body}}
	case *ast.GenDecl:
		var out []declNode
		for _, s := range d.Specs {
			vs, ok := s.(*ast.ValueSpec)
			if !ok {
				continue
			}
			for i, n := range vs.Names {
				if i < len(vs.Values) {
					out = append(out, declNode{name: n.Name, body: vs.Values[i]})
				} else if len(vs.Values) == 1 {
					out = append(out, declNode{name: n.Name, body: vs.Values[0]})
				}
			}
		}
		return out
	}
	return nil
}

// isMethodOf says o is a method declared in pkg.
func isMethodOf(o types.Object, pkg *types.Package) bool {
	fn, ok := o.(*types.Func)
	if !ok || fn.Pkg() != pkg {
		return false
	}
	sig, _ := fn.Type().(*types.Signature)
	return sig != nil && sig.Recv() != nil
}

// engineMethod is the name of a run.Engine method o is.
func engineMethod(o types.Object) (string, bool) {
	fn, ok := o.(*types.Func)
	if !ok {
		return "", false
	}
	sig, _ := fn.Type().(*types.Signature)
	if sig == nil || sig.Recv() == nil {
		return "", false
	}
	rt := sig.Recv().Type()
	if p, ok := rt.(*types.Pointer); ok {
		rt = p.Elem()
	}
	n, ok := rt.(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return "", false
	}
	if n.Obj().Pkg().Path() == "github.com/staysup/agentbus/run" && n.Obj().Name() == "Engine" {
		return fn.Name(), true
	}
	return "", false
}

// removal names what o is when it removes or renames a file: os's
// functions and *os.Root's methods that do, syscall's and x/sys/unix's
// unlink, rmdir and rename calls, a method of an interface named so,
// owndirs' clears and removes, and run.Engine's RemoveHome, RemoveAgentHome and
// ClearIdleTemps (called or passed on; a check against nil is neither).
func removal(o types.Object) (string, bool) {
	name := o.Name()
	if _, ok := o.(*types.Var); ok {
		return "", false
	}
	fn, ok := o.(*types.Func)
	if !ok || fn.Pkg() == nil {
		return "", false
	}
	sig, _ := fn.Type().(*types.Signature)
	var recv types.Type
	if sig != nil && sig.Recv() != nil {
		recv = sig.Recv().Type()
		if p, ok := recv.(*types.Pointer); ok {
			recv = p.Elem()
		}
	}
	p := fn.Pkg().Path()
	renames := name == "Remove" || name == "RemoveAll" || name == "Rename"
	switch {
	case p == "os" && renames:
		return "os." + name, true
	case p == "syscall" || p == "golang.org/x/sys/unix":
		for _, pre := range []string{"Unlink", "Rmdir", "Rename"} {
			if strings.HasPrefix(name, pre) {
				return filepath.Base(p) + "." + name, true
			}
		}
	case p == "github.com/staysup/agentbus/runner/owndirs" && recv == nil:
		if strings.HasPrefix(name, "Clear") || strings.HasPrefix(name, "Remove") {
			return "owndirs." + name, true
		}
	case name == "RemoveHome" || name == "RemoveAgentHome" || name == "ClearIdleTemps":
		return name, true
	}
	if recv != nil && renames {
		if _, ok := recv.Underlying().(*types.Interface); ok {
			return "interface " + name, true
		}
	}
	return "", false
}

func appendNew(s []string, v string) []string {
	if slices.Contains(s, v) {
		return s
	}
	return append(s, v)
}
