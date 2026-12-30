package runner

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/workspace"
)

// keyOf is the copy key a test names by its string.
func keyOf(t testing.TB, s string) workspace.CopyKey {
	t.Helper()
	k := workspace.KeyOf(s, "")
	if !k.Named() {
		t.Fatalf("no key has the shape %q", s)
	}
	return k
}

// sessionTouch is what a job of session alone touches.
func sessionTouch(session string) touch {
	return touch{names: []string{stateName, session}}
}

// writeRecord writes a copy's record as its release kept it: space id, and
// key when it is not the id ("" keeps none, as a copy made before keys).
func writeRecord(t testing.TB, copies, id, key string) {
	t.Helper()
	rec := map[string]string{"id": id, "backend": "copy"}
	if key != "" {
		rec["key"] = key
	}
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(copies, ".isolation", id, "space.json")
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// copyAt writes an old copy ws whole: its files, its record, its cache, its temps
// and what a close had set aside, every name last changed at at.
func copyAt(t *testing.T, copies, ws string, at time.Time) {
	t.Helper()
	writeN(t, filepath.Join(copies, ws, "work.txt"), 1000)
	writeRecord(t, copies, ws, "")
	writeN(t, filepath.Join(copies, ".caches", ws, "go-build", "x"), 5000)
	writeN(t, filepath.Join(copies, ".temps", ws, "s", "y"), 5000)
	writeN(t, filepath.Join(copies, ".removing", ws+"-1", "copy", "locked"), 1000)
	ageAll(t, at, copies)
}

// treeOf is every name below dir, with its mode, its change time and its size:
// two readings that are equal say nothing there was touched.
func treeOf(t *testing.T, dir string) string {
	t.Helper()
	var out strings.Builder
	if err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err == nil {
			fmt.Fprintln(&out, p, fi.Mode(), fi.ModTime().UnixNano(), fi.Size())
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return out.String()
}
