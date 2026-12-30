package runner

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/workspace"
)

// Copy is retired (0.7.7): a turn or a command an older control queued for a copy
// starts nothing. Its job may say so (isolate), or only its workspace's row does:
// a copy's, or the git worktree's an older release made. Each is refused before a
// place is chosen, so none falls through to the person's folder, which the job
// names too. The words name the copy's place only where a copy is there.
func TestNothingRunsForACopy(t *testing.T) {
	const ws = "ws_0123456789abcdef"
	reg, err := folders.Open(filepath.Join(t.TempDir(), "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	write(t, filepath.Join(folder, "a.txt"), "one\n")
	ref, err := reg.Register(folder)
	if err != nil {
		t.Fatal(err)
	}
	spec := queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hi", Workspace: ws, Session: "s_1", FolderRef: ref, Machine: reg.Machine()}
	with := func(f func(*queue.Spec)) queue.Spec {
		s := spec
		f(&s)
		return s
	}
	isolate := with(func(s *queue.Spec) { s.Isolate = true })
	closed := time.Now()
	row := func(kind string) *queue.Workspace { return &queue.Workspace{Kind: kind, Space: ws} }
	for _, c := range []struct {
		name   string
		spec   queue.Spec
		w      *queue.Workspace
		onDisk bool
	}{
		{name: "isolate, by reference", spec: isolate},
		{name: "isolate, by path", spec: with(func(s *queue.Spec) { s.Isolate, s.FolderRef, s.Folder = true, "", folder })},
		{name: "isolate, several folders", spec: with(func(s *queue.Spec) { s.Isolate, s.Folders = true, []workspace.Place{{Name: "a", Ref: ref}} })},
		{name: "isolate, a fork", spec: with(func(s *queue.Spec) { s.Isolate, s.Fork = true, &queue.Fork{Workspace: "ws_fedcba9876543210"} })},
		{name: "isolate, the copy there with no row", spec: isolate, onDisk: true},
		{name: "a copy's row alone", spec: spec, w: row(queue.WorkspaceCopy), onDisk: true},
		{name: "a worktree's row alone", spec: spec, w: row(queue.WorkspaceWorktree), onDisk: true},
		{name: "both, the copy gone from the disk", spec: isolate, w: row(queue.WorkspaceCopy)},
		{name: "both, the copy closed", spec: isolate, w: &queue.Workspace{Kind: queue.WorkspaceCopy, Space: ws, Closed: &closed}, onDisk: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			workdir := filepath.Join(t.TempDir(), "copies")
			if err := os.Mkdir(workdir, 0o700); err != nil {
				t.Fatal(err)
			}
			if c.onDisk {
				write(t, filepath.Join(workdir, ws, "work.txt"), "earlier work\n")
			}
			was := treeOf(t, workdir) + treeOf(t, folder)
			r := &Runner{name: "laptop", cfg: Config{Workdir: workdir, Folders: reg, Logf: t.Logf}}
			const want = queue.CopySessionRetired
			at := &attempt{r: r, job: queue.Job{ID: "j1", Kind: queue.KindTurn, Session: "s_1", Spec: c.spec, Workspace: c.w}}
			if res := r.prepare(at); res == nil || res.Refused != want || res.Status != http.StatusGone {
				t.Fatalf("a turn: %+v, want %q", res, want)
			}
			if at.folder != "" || at.ws != nil {
				t.Fatalf("a refused turn has a place: %q %+v", at.folder, at.ws)
			}
			// An old run_command job (KindExec), which starts its command itself.
			ran := c.spec
			ran.Command = "echo ran > c.txt"
			f, ok := r.execWork(context.Background(), &attempt{r: r, job: queue.Job{ID: "j2", Kind: queue.KindExec, Session: "s_1", Spec: ran, Workspace: c.w}})
			if res, err := queue.ReadResult(f.Result); !ok || err != nil || f.Status != queue.Failed || res.Refused != want {
				t.Fatalf("a command: %+v %+v, want %q", f, res, want)
			}
			if now := treeOf(t, workdir) + treeOf(t, folder); now != was {
				t.Fatalf("something was written:\n%s\nwas:\n%s", now, was)
			}
		})
	}
}

// A folder in one of the runner's copies, named by its path or through a link, is
// no folder to work in, for a turn or a command.
func TestAFolderInACopyIsRefused(t *testing.T) {
	workdir := filepath.Join(t.TempDir(), "copies")
	inside := filepath.Join(workdir, "ws_0123456789abcdef", "sub")
	write(t, filepath.Join(inside, "a.txt"), "one\n")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(inside, link); err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Workdir: workdir, Logf: t.Logf}}
	for _, folder := range []string{inside, link} {
		at := &attempt{r: r, job: queue.Job{ID: "j1", Kind: queue.KindTurn, Spec: queue.Spec{AgentBox: "asker", Folder: folder}}}
		if res := r.prepare(at); res == nil || res.Refused != copyAsFolder {
			t.Errorf("a turn in %s: %+v, want it refused", folder, res)
		}
		f, _ := r.execWork(context.Background(), &attempt{r: r, job: queue.Job{ID: "j2", Kind: queue.KindExec,
			Spec: queue.Spec{Command: "echo ran > c.txt"}, Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder, Folder: folder}}})
		if res, _ := queue.ReadResult(f.Result); res.Refused != copyAsFolder {
			t.Errorf("a command in %s: %+v, want it refused", folder, res)
		}
	}
	if isThere(filepath.Join(inside, "c.txt")) {
		t.Error("the command ran")
	}
}

// A turn that ran in a copy as the runner was updated: its kept end is sent as
// failed, its changes not kept, and its copy is not read.
func TestAKeptEndOfACopyIsNotRead(t *testing.T) {
	f := queue.Finish{Status: queue.Finished, Result: mustJSON(queue.Result{State: "finished"})}
	keptOfCopy(&f, queue.KindTurn, "ws_0123456789abcdef")
	if res, _ := queue.ReadResult(f.Result); f.Status != queue.Failed || f.Reason != ReasonChangesNotKept || res.Error != copyNotRead {
		t.Errorf("it ends %+v %+v", f, res)
	}
}

func entries(t *testing.T, dir string) []string {
	t.Helper()
	list, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var names []string
	for _, e := range list {
		names = append(names, e.Name())
	}
	return names
}
