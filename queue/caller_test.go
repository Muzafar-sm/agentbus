package queue

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// asIDs are the places in f where an exported method of the queue that writes takes its
// caller as an id: a parameter that is a string and named as a caller, or whose keys the
// method asks for. An id is one key of the several a caller may belong to.
func asIDs(f *ast.File) (bad []string) {
	callers := regexp.MustCompile(`^(by|ref|refs|caller|asker|maker|madeBy|askedBy|who)$`)
	asksOf := regexp.MustCompile(`^(live|keysOf|actingKey|keyOfTurn|Live|KeysLive|TurnKeys|MakerOf|PersonBy|AgentBy)$`)
	writes := regexp.MustCompile(`^(tx|Exec|WithLive|\w+By)$`)
	called := func(c *ast.CallExpr) string {
		switch fn := c.Fun.(type) {
		case *ast.Ident:
			return fn.Name
		case *ast.SelectorExpr:
			return fn.Sel.Name
		}
		return ""
	}
	for _, d := range f.Decls {
		fn, is := d.(*ast.FuncDecl)
		if !is || fn.Recv == nil || !fn.Name.IsExported() || types.ExprString(fn.Recv.List[0].Type) != "*Queue" {
			continue
		}
		ids := map[string]bool{} // the string parameters, and whether each is a caller
		for _, p := range fn.Type.Params.List {
			if t := types.ExprString(p.Type); t == "string" || t == "[]string" || t == "...string" {
				for _, n := range p.Names {
					ids[n.Name] = callers.MatchString(n.Name)
				}
			}
		}
		wrote := false
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			c, is := n.(*ast.CallExpr)
			if !is {
				return true
			}
			wrote = wrote || writes.MatchString(called(c))
			if asksOf.MatchString(called(c)) {
				for _, a := range c.Args {
					ast.Inspect(a, func(n ast.Node) bool {
						if s, is := n.(*ast.SelectorExpr); is { // a field of something, not a parameter
							_, plain := s.X.(*ast.Ident)
							return !plain
						}
						if id, is := n.(*ast.Ident); is {
							if _, is := ids[id.Name]; is && id.Name != "team" {
								ids[id.Name] = true
							}
						}
						return true
					})
				}
			}
			return true
		})
		for name, caller := range ids {
			if wrote && caller {
				bad = append(bad, fn.Name.Name+" "+name)
			}
		}
	}
	return bad
}

// Every write of the queue that a caller asks for takes the caller whole, a By or a
// Maker, and never as an id (askerLive).
func TestNoWriteTakesItsCallerAsAnID(t *testing.T) {
	t.Parallel()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	asked := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, w := range asIDs(f) {
			t.Errorf("%s: %s is a caller's id: take a *By or a Maker, and ask askerLive or runsFor", path, w)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, is := n.(*ast.SelectorExpr); is && s.Sel.Name == "askerLive" {
				asked++
			}
			return true
		})
	}
	if asked < 10 {
		t.Errorf("found %d writes that ask of their caller, so the test no longer sees them", asked)
	}
	// It sees each way to forget.
	for src, want := range map[string]int{
		"func (q *Queue) DropBy(team, id, by string) error { return q.tx(f) }":                                                        1,
		"func (q *Queue) Drop(team, id, key string) error { return q.tx(func(tx T) error { return live(tx, team, []string{key}) }) }": 1,
		"func (q *Queue) Drop(refs []string) error { return q.tx(f) }":                                                                1,
		"func (q *Queue) Drop(id, turn string) error { return q.CancelBy(id, AgentBy(Cause{}, id2, turn, x)) }":                       1,
		"func (q *Queue) DropBy(team, id string, by *By) error { return q.tx(f) }":                                                    0,
		"func (q *Queue) Drop(team, turn string) error { return q.tx(f) }":                                                            0,
		"func (q *Queue) Asks(team, ref string) error { return live(q.rd, team, []string{ref}) }":                                     0,
		"func (q *Queue) dropBy(by string) error { return q.tx(f) }":                                                                  0,
	} {
		f, err := parser.ParseFile(token.NewFileSet(), "x.go", "package queue\n"+src, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := asIDs(f); len(got) != want {
			t.Errorf("%s: found %v, want %d", src, got, want)
		}
	}
}
