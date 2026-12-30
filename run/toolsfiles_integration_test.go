//go:build integration

package run

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A turn's tool server file holds its token, so it goes where no other
// turn's wall reads it (reported privately 2026-12-17): a Direct turn's in
// the runner's ToolsFiles, which every wall hides whole, never the shared
// temp folder; a walled turn's in its own temp folder, which its
// wall opens and every other wall hides. A Direct turn on an engine with no
// ToolsFiles does not start.
func TestToolsFilesGoWhereNoOtherTurnReads(t *testing.T) {
	tmp := realDir(t)
	t.Setenv("TMPDIR", tmp)
	for _, copied := range []bool{false, true} {
		d := t.TempDir()
		var walls []Wall
		e, data := toolsEngine(t, d, &walls)
		req := Request{Harness: "agy", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL}
		if copied {
			req.Boxed, req.Cache = true, filepath.Join(realDir(t), "cache")
		}
		turn, err := e.Start(req)
		if err != nil {
			t.Fatalf("copy=%v: %v", copied, err)
		}
		<-turn.Done()
		args, _ := os.ReadFile(filepath.Join(d, "args"))
		dir := ""
		lines := strings.Split(string(args), "\n")
		for i, a := range lines {
			if a == "--add-dir" && i+1 < len(lines) {
				dir = lines[i+1]
			}
		}
		if b, _ := os.ReadFile(filepath.Join(d, "tools")); !strings.Contains(string(b), testTurnKey) {
			t.Fatalf("copy=%v: the agent read no tool server file with its token from %q", copied, dir)
		}
		want := filepath.Join(data, "tools") + string(filepath.Separator)
		if copied {
			want = turn.temp + string(filepath.Separator)
		}
		if !strings.HasPrefix(dir, want) {
			t.Errorf("copy=%v: the tool server folder %s is not in %s", copied, dir, want)
		}
		if strings.HasPrefix(dir, tmp) && !strings.HasPrefix(dir, e.TurnTemps()+string(filepath.Separator)) {
			t.Errorf("copy=%v: the tool server folder %s is in the shared temp folder", copied, dir)
		}
		if copied && (len(walls) != 1 || !keeps(walls[0].Keep, dir)) {
			t.Errorf("the walled turn's own folders %v do not hold its tool server folder %s", walls, dir)
		}
	}
	// With no ToolsFiles, a Direct agy turn does not start.
	d := t.TempDir()
	var walls []Wall
	e, _ := toolsEngine(t, d, &walls)
	e.cfg.ToolsFiles = ""
	if _, err := e.Start(Request{Harness: "agy", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL}); err == nil {
		t.Fatal("a Direct agy turn started with no folder for its tool server file")
	}
}

// keeps says p is in one of dirs.
func keeps(dirs []string, p string) bool {
	for _, k := range dirs {
		if strings.HasPrefix(p, k+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
