package workspace

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// A copy key is made in few places, each named here with why: KeyOf from a
// job's workspace and session. A new place fails this test; the list only shrinks.
func TestCopyKeyIsBuiltInTwoPlaces(t *testing.T) {
	allowed := map[string]map[string]string{
		"KeyOf": {
			"queue/queue.go":      "queue.CopyKey, the same rule for control's copies table",
			"runner/lifecycle.go": "copyKeyOf: a job's copy",
		},
	}
	used := map[string]bool{}
	fset := token.NewFileSet()
	root := ".."
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); p != root && (strings.HasPrefix(n, "_") || strings.HasPrefix(n, ".") || n == "testdata") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, "workspace/") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			return err
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "workspace" {
				return true
			}
			fn := sel.Sel.Name
			files, watched := allowed[fn]
			if !watched {
				return true
			}
			if _, ok := files[rel]; !ok {
				t.Errorf("%s: %s builds a copy key in a place not listed", fset.Position(sel.Pos()), fn)
				return true
			}
			used[fn+" "+rel] = true
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for fn, files := range allowed {
		for rel, why := range files {
			if !used[fn+" "+rel] {
				t.Errorf("%s in %s (%s) is used no more: take it off the list", fn, rel, why)
			}
		}
	}
}
