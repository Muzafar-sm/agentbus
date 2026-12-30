//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/testwait"
)

// GET /api/v0/folders/{id}/home-files asks the folder machine's runner which
// usual config files its home holds: names, kinds and sizes, a folder's at
// any depth, never a vendor sign-in, and no job is kept once read.
func TestFolderHomeFiles(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	for p, c := range map[string]string{".claude/settings.json": "{}", ".claude/skills/a/SKILL.md": "abc", ".claude/.credentials.json": "x",
		".codex/auth.json": "x", ".codex/config.toml": "", ".gitconfig": "[user]\n", ".claude.json": `{"mcpServers":{}}`} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, p)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, p), []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The runner's home is the test's own, not the process's HOME.
	e, _ := diffStack(t, stack{permissions: filepath.Join(t.TempDir(), settings.PolicyFile), userHome: home})
	folder := t.TempDir()
	sess := e.newSession(t, folder, false)
	first := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"edit1"}`)

	j := waitEnded(t, e, first.Turn)
	ref := j.Spec.FolderRef
	if ref == "" {
		t.Fatal("the turn names no folder")
	}
	code, out := as(t, e, token, "GET", "/api/v0/folders/"+ref+"/home-files", "")
	if code != 200 {
		t.Fatalf("home-files: %d %s", code, out)
	}
	var got HomeFileList
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	want := []queue.HomeFile{
		{Path: "~/.claude/settings.json", Kind: "file", Size: 2},
		{Path: "~/.claude/skills/", Kind: "folder", Size: 3, Files: 1},
		{Path: "~/.claude.json", Kind: "file", Size: 17, Part: "mcpServers"},
		{Path: "~/.codex/config.toml", Kind: "file", Size: 0},
		{Path: "~/.gitconfig", Kind: "file", Size: 7},
	}
	if got.Folder != ref || got.Machine == "" || len(got.Files) != len(want) {
		t.Fatalf("home-files: %s", out)
	}
	for i := range want {
		if got.Files[i] != want[i] {
			t.Errorf("file %d: %+v, want %+v", i, got.Files[i], want[i])
		}
	}
	if code, _ := as(t, e, token, "GET", "/api/v0/folders/fld_0000000000000000/home-files", ""); code != 404 {
		t.Errorf("an unknown folder: %d", code)
	}
	if js, err := e.q.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindHome}, 100); err != nil || len(js) != 0 {
		t.Errorf("home jobs kept: %d %v", len(js), err)
	}
}

// A machine's runner that answers a home job late is still answered: the
// test's stack waits for what the test does (stackEnv, SetFolderLimit), as a
// loaded machine needs (TestFolderHomeFiles got 504 "did not answer within
// 15 seconds" under load, 2026-12-22). The runner's finish is held, and the
// queue's clock moved past queue.FolderWait, before the answer goes.
func TestFolderHomeFilesSlowRunner(t *testing.T) {
	t.Parallel()
	var hold atomic.Bool
	held, release := make(chan struct{}, 1), make(chan struct{})
	wrap := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hold.Load() && strings.HasPrefix(r.URL.Path, "/api/v0/runner/attempts/") && strings.HasSuffix(r.URL.Path, "/finish") {
				select {
				case held <- struct{}{}:
				default:
				}
				<-release
			}
			h.ServeHTTP(w, r)
		})
	}
	e, _ := diffStack(t, stack{permissions: filepath.Join(t.TempDir(), settings.PolicyFile), userHome: t.TempDir(), wrap: wrap})
	// Registered after the stack, so it runs first: a test that fails
	// before the release frees the held handler, and the stack's server
	// closes at once.
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	sess := e.newSession(t, t.TempDir(), false)
	j := waitEnded(t, e, startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"edit1"}`).Turn)
	hold.Store(true)
	type answer struct {
		code int
		out  string
	}
	got := make(chan answer, 1)
	go func() {
		code, out := as(t, e, token, "GET", "/api/v0/folders/"+j.Spec.FolderRef+"/home-files", "")
		got <- answer{code, out}
	}()
	testwait.Recv(t, "the runner's finish of the home job", held)
	e.away.Add(int64(queue.FolderWait + time.Second))
	if _, err := e.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if a := testwait.Recv(t, "the home files", got); a.code != http.StatusOK {
		t.Fatalf("home-files from a runner that answered late: %d %s", a.code, a.out)
	}
}
