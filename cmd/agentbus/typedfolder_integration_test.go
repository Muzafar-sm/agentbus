//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
)

// A session starts in a folder the person types, on a server with a runner
// started with no -folder: the runner of that machine checks the path and
// registers it, GET /api/v0/folders lists it from then on, and the session
// runs on that machine as one named by reference does. The server keeps no
// path.
func TestTypedFolderOnServer(t *testing.T) {
	t.Parallel()
	bin, bins := built(t), standInDir(t)
	serverHome := t.TempDir()
	sp := startProc(t, bin, serverHome, bins, "server", "-listen", anyPort, "-replay=false")
	c := waitService(t, sp, serverHome)
	folder := personFolder(t)
	// The folder is checked when its workspace is created, before any turn:
	// the request answers 202 with the check, and its retry under the same
	// key the outcome.
	post := func(path string) (int, string) {
		var e struct{ Error string }
		code, _ := c.postWorkspace(map[string]any{"folder": path, "mode": "direct"}, &e)
		return code, e.Error
	}

	// No machine yet: nothing can check the folder.
	var e struct{ Error string }
	if code, _ := c.call("POST", "/api/v0/workspaces", map[string]any{"folder": folder, "mode": "direct"}, &e); code != http.StatusServiceUnavailable || !strings.HasPrefix(e.Error, "no machine is online") {
		t.Fatalf("with no machine: %d %q", code, e.Error)
	}

	connHome := t.TempDir()
	signInRunner(t, c.base, c.token, connHome, "run")
	startProc(t, bin, connHome, bins, "runner", "-server", c.base, "-name", "run", "-replay=false")

	// Each refusal says what is wrong in one sentence. The first waits for
	// the runner to be online.
	missing := filepath.Join(folder, "nope")
	waitFor(t, "the missing folder's refusal", func() bool {
		code, msg := post(missing)
		return code == http.StatusBadRequest && msg == "the folder does not exist on the chosen machine"
	})
	if code, msg := post(filepath.Join(folder, "a.txt")); code != http.StatusBadRequest || msg != "the folder is a file, not a directory" {
		t.Fatalf("a file: %d %q", code, msg)
	}
	// On Linux the runner runs in a user namespace of its own, where the
	// folder's owner reads a folder of mode 000 as agentbus up does; only
	// outside one is such a folder refused.
	if os.Geteuid() != 0 && runtime.GOOS != "linux" {
		locked := t.TempDir()
		os.Chmod(locked, 0o000)
		t.Cleanup(func() { os.Chmod(locked, 0o700) })
		if code, msg := post(locked); code != http.StatusBadRequest || msg != "the folder cannot be read by the user the machine's runner runs as" {
			t.Fatalf("an unreadable folder: %d %q", code, msg)
		}
	}
	if code, msg := post(folder + "x"); code != http.StatusBadRequest || !strings.Contains(msg, "does not exist") {
		t.Fatalf("another missing folder: %d %q", code, msg)
	}
	// A machine named that is not online.
	if code, _ := c.call("POST", "/api/v0/workspaces", map[string]any{"folder": folder,
		"machine": "con_0123456789abcdef", "mode": "direct"}, nil); code != http.StatusServiceUnavailable {
		t.Fatalf("an unknown machine: %d", code)
	}

	// A turn by the typed path, in the folder itself (Copy is retired, so no
	// copy is made of it): it runs on the machine that checked the folder.
	c.turn(map[string]any{"folder": folder, "agent": "claude", "prompt": "p1"})
	if got := fileText(t, filepath.Join(folder, "new.txt")); got != "p1\n" {
		t.Fatalf("the turn by the typed path did not run in the folder: new.txt %q", got)
	}

	// Listed from now on, with the machine that holds it; the missing and
	// refused paths were never registered.
	var fs struct {
		Folders []struct{ Ref, Name, Machine string }
	}
	c.call("GET", "/api/v0/folders", nil, &fs)
	if len(fs.Folders) != 1 || fs.Folders[0].Name != filepath.Base(folder) || !queue.ConnectorShape.MatchString(fs.Folders[0].Machine) {
		t.Fatalf("folders after a typed path: %+v", fs.Folders)
	}
	if s := fileText(t, filepath.Join(stateOf(connHome), "folders.json")); !strings.Contains(s, folder) || strings.Contains(s, missing) {
		t.Fatalf("the runner's folders.json: %s", s)
	}

	// A retry with the same idempotency key gets the same turn, without the
	// folder being checked again: here it has moved away since. The turn names
	// its session; the retry is the same turn in it.
	sess := c.newWorkspaceSession(map[string]any{"folder": folder})
	retry := map[string]any{"session": sess, "agent": "claude", "prompt": "again", "idempotency_key": "typed-1"}
	first := c.turn(retry)
	if err := os.Rename(folder, folder+".moved"); err != nil {
		t.Fatal(err)
	}
	var second struct {
		Turn     string
		Existing bool
	}
	code, out := c.call("POST", "/api/v0/turns", retry, &second)
	if err := os.Rename(folder+".moved", folder); err != nil {
		t.Fatal(err)
	}
	if code != http.StatusAccepted || second.Turn != first.Turn || !second.Existing {
		t.Fatalf("its retry: %d %s, want turn %s again", code, out, first.Turn)
	}
	// The same key with another prompt is another request.
	if code, out := c.call("POST", "/api/v0/turns", merge(retry, map[string]any{"prompt": "different"}), nil); code != http.StatusConflict {
		t.Fatalf("the key with another prompt: %d %s", code, out)
	}

	// With a second machine, a typed folder must name one. The missing
	// path asks without starting a turn while the second one starts.
	run2 := t.TempDir()
	signInRunner(t, c.base, c.token, run2, "run2")
	startProc(t, bin, run2, bins, "runner", "-server", c.base, "-name", "run2", "-replay=false")
	waitFor(t, "the refusal that names both machines", func() bool {
		code, msg := post(missing)
		// The refusal names each machine online, by name and id, and says
		// to pass machine.
		return code == http.StatusBadRequest && strings.HasPrefix(msg, "2 machines are online: ") && strings.Contains(msg, "run2 (con_") &&
			strings.HasSuffix(msg, "; pass machine to say which one holds the folder")
	})
	named := c.turn(map[string]any{"agent": "claude", "folder": folder, "prompt": "named",
		"machine": fs.Folders[0].Machine})
	if named.Turn == "" {
		t.Fatal("a turn naming its machine did not start")
	}

	// The server's queue keeps no path: every job names the folder by its
	// reference, and no file of the queue holds it.
	_ = sp.cmd.Process.Signal(syscall.SIGTERM)
	<-sp.done
	q, err := queuetest.Open(filepath.Join(serverHome, "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	jobs, err := q.List(queue.DefaultTeam, queue.Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]int{}
	for _, j := range jobs {
		kinds[j.Kind]++
		if j.Spec.Folder != "" {
			t.Errorf("job %s (%s) keeps the path %q", j.ID, j.Kind, j.Spec.Folder)
		}
	}
	if kinds[queue.KindFolder] < 5 {
		t.Errorf("folder jobs: %v", kinds)
	}

	// The record holds the folder becoming known: one folder.registered, with
	// its reference and machine and no path, however many folder jobs ran.
	st, err := store.Open(filepath.Join(serverHome, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	recs, err := st.After(0, store.Filter{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var reg []event.Event
	for _, r := range recs {
		var e event.Event
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		// The record keeps no path but the text a turn was given: a turn in
		// the folder itself (Copy is retired) is told where it works.
		if e.Kind != event.ContextAdded && strings.Contains(string(r.Data), folder) {
			t.Errorf("the record's %s holds the folder's path", e.Kind)
		}
		if e.Kind == event.FolderRegistered {
			reg = append(reg, e)
		}
	}
	if len(reg) != 1 {
		t.Fatalf("folder.registered events: %d, want 1", len(reg))
	}
	if reg[0].FolderRef != fs.Folders[0].Ref || reg[0].Machine != fs.Folders[0].Machine {
		t.Fatalf("folder.registered: %+v, want ref %s machine %s", reg[0], fs.Folders[0].Ref, fs.Folders[0].Machine)
	}
	if reg[0].Folder != "" || reg[0].Session != "" {
		t.Fatalf("folder.registered carries a path or a session: %+v", reg[0])
	}
	files, _ := filepath.Glob(filepath.Join(serverHome, "jobs.db*"))
	records, _ := filepath.Glob(filepath.Join(serverHome, "events.db*"))
	if len(files) == 0 || len(records) == 0 {
		t.Fatalf("no queue or record file: %v %v", files, records)
	}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), folder) {
			t.Errorf("%s holds the folder's path", filepath.Base(f))
		}
	}
}
