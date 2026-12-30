//go:build integration

package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
	"github.com/staysup/agentbus/workspace/oldcopytest"
)

// Copy is retired (0.7.7): no turn and no command runs for a session that
// worked in a copy, and AgentBus touches no copy. Control and the runner are
// processes of their own here, on what 0.7.6 left: its record, its queue and
// its copies on disk.

// retiredWords are what every refusal of such a session says.
const retiredWords = queue.CopySessionRetired

// treeOf is every name below dir with its mode, its change time and its bytes:
// two readings that are equal say nothing there was touched.
func treeOf(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		what := fmt.Sprint(fi.Mode(), " ", fi.ModTime().UnixNano())
		if fi.Mode().IsRegular() {
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			sum := sha256.Sum256(b)
			what += " " + hex.EncodeToString(sum[:])
		}
		rel, _ := filepath.Rel(dir, p)
		out[rel] = what
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sameTree fails when dir is not as was.
func sameTree(t *testing.T, what, dir string, was map[string]string) {
	t.Helper()
	now := treeOf(t, dir)
	var diff []string
	for p, w := range was {
		if n, ok := now[p]; !ok {
			diff = append(diff, p+" is gone")
		} else if n != w {
			diff = append(diff, p+" changed")
		}
	}
	for p := range now {
		if _, ok := was[p]; !ok {
			diff = append(diff, p+" is new")
		}
	}
	if len(diff) > 0 {
		slices.Sort(diff)
		t.Errorf("%s: %d names are not as they were: %s", what, len(diff), strings.Join(diff[:min(len(diff), 6)], "; "))
	}
}

// stopRunner stops the runner name and waits until it is gone.
func (x *xproc) stopRunner(name string) {
	x.t.Helper()
	_ = x.runnerCmds[name].Process.Signal(syscall.SIGTERM)
	testwait.Recv2(x.t, "the runner "+name+" to stop", x.runnerDone[name])
}

// TestXProcJobsQueuedForACopyNeverRun: jobs 0.7.6 queued for a copy reach a
// 0.7.7 control and runner. Each way in: a turn whose job says isolate, one whose
// workspace's row alone says a copy or a worktree, a command by each, and an old
// run_command job. None starts anything: not in the person's folder, and not in
// the copy.
func TestXProcJobsQueuedForACopyNeverRun(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_WRITE=b.txt=written by the agent\n")
	folder := folderWith(t)
	x.addRunner("laptop", folder)
	root := x.runnerHomes["laptop"]
	f := x.folders()[0]
	direct := x.directWorkspace(f)

	cases := []struct {
		name, agent, prompt string
		isolate             bool
		row                 string // the kind of the workspace's row, "" for none
		exec                bool   // an old run_command job
		ws                  string
		start               turnStart
	}{
		{name: "a job that says isolate", agent: "claude", prompt: "write", isolate: true},
		{name: "a job that says isolate, with its row", agent: "claude", prompt: "write", isolate: true, row: "copy"},
		{name: "a row alone, of a copy", agent: "claude", prompt: "write", row: "copy"},
		{name: "a row alone, of a worktree", agent: "claude", prompt: "write", row: "worktree"},
		{name: "a command that says isolate", agent: "shell", prompt: "echo ran > c.txt", isolate: true},
		{name: "a command with a row alone", agent: "shell", prompt: "echo ran > c.txt", row: "copy"},
		{name: "a command with a worktree's row alone", agent: "shell", prompt: "echo ran > c.txt", row: "worktree"},
		{name: "an old run_command job", agent: "shell", prompt: "echo ran > c.txt", row: "copy", exec: true},
	}
	// With no runner here, each waits in the queue.
	x.stopRunner("laptop")
	left := &leftByEarlier{}
	for i := range cases {
		code, raw := x.post("/api/v0/sessions", map[string]any{"workspace": direct})
		var s struct{ Session string }
		if code != http.StatusCreated || json.Unmarshal(raw, &s) != nil {
			t.Fatalf("a session: %d %s", code, raw)
		}
		cases[i].start = lifeTurn(t, x, s.Session, cases[i].agent, cases[i].prompt)
		left.copies = append(left.copies, leftCopy{ref: f.Ref, machine: f.Machine, folder: folder, runnerRoot: root})
	}
	x.leaveAsEarlier(left)
	// The queue as 0.7.6 left it: each turn is of its copy workspace.
	x.whileStopped(func() {
		db, err := sql.Open("sqlite", filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		must := func(q string, args ...any) {
			t.Helper()
			res, err := db.Exec(q, args...)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("%s: %d rows", q, n)
			}
		}
		for i := range cases {
			c := &cases[i]
			c.ws = left.copies[i].ws
			must(`UPDATE jobs SET spec = json_set(spec, '$.workspace', ?) WHERE turn = ?`, c.ws, c.start.Turn)
			if c.isolate {
				must(`UPDATE jobs SET spec = json_set(spec, '$.isolate', json('true')) WHERE turn = ?`, c.start.Turn)
			}
			if c.row != "" {
				must(`INSERT INTO copies(id, team, runner, kind, folder, repo, base, snapshot, created)
					SELECT ?, team, id, ?, ?, '', '', '', 1 FROM runners WHERE removed IS NULL LIMIT 1`, c.ws, c.row, c.ws)
			}
			if c.exec {
				must(`UPDATE jobs SET kind = 'exec', spec = json_set(spec, '$.command', ?) WHERE turn = ?`, c.prompt, c.start.Turn)
			}
		}
	})
	copies := newCopies(root)
	wasFolder, wasCopies := treeOf(t, folder), treeOf(t, copies)

	x.runRunnerAt(x.base, "laptop", root, folder)
	for _, c := range cases {
		if c.exec {
			// No turn to read: its job's end is read from the queue below.
			continue
		}
		state, why := waitEndedState(t, x, c.start.Turn)
		if state != "failed" || !strings.Contains(why, retiredWords) {
			t.Errorf("%s: it ended %s (%q), want failed with the retired session's words and its session", c.name, state, why)
		}
	}
	sameTree(t, "the person's folder", folder, wasFolder)
	sameTree(t, "the copies", copies, wasCopies)

	// The old run_command job ended too, refused.
	var state, result string
	waitFor(t, "the old command job to end", func() bool {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db")+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		err = db.QueryRow(`SELECT state, COALESCE(result, '') FROM jobs WHERE kind = 'exec' AND ended IS NOT NULL`).Scan(&state, &result)
		return err == nil
	})
	if state != queue.Failed || !strings.Contains(result, retiredWords) {
		t.Errorf("the old command job: %s %s, want it failed with the words", state, result)
	}
	sameTree(t, "the person's folder", folder, wasFolder)
	sameTree(t, "the copies", copies, wasCopies)
}

// directWorkspace is a workspace on f as it is.
func (x *xproc) directWorkspace(f xFolder) string {
	x.t.Helper()
	code, raw := x.post("/api/v0/workspaces", map[string]any{"folder_ref": f.Ref, "machine": f.Machine, "mode": "direct"})
	var w struct{ Workspace string }
	if code/100 != 2 || json.Unmarshal(raw, &w) != nil || w.Workspace == "" {
		x.t.Fatalf("a direct workspace: %d %s", code, raw)
	}
	return w.Workspace
}

// TestXProcAnOldCopyIsNeverTouched: a copy 0.7.6 left, with its record, its
// temps, its cache and what a close had set aside, is the same to the byte
// after a runner's start, a tight disk, days without use, its session's
// archive, and a stop. So are control's blobs and the runner's own, which hold
// what old changes were made of.
func TestXProcAnOldCopyIsNeverTouched(t *testing.T) {
	t.Parallel()
	folder := folderWith(t)
	d := startDiskRunner(t, []string{folder})
	x := d.x
	f := x.folders()[0]
	left := &leftByEarlier{copies: []leftCopy{{ref: f.Ref, machine: f.Machine, folder: folder, runnerRoot: d.real}}}
	x.leaveAsEarlier(left)
	ws := left.copies[0].ws
	session := left.copies[0].session

	copies := newCopies(d.real)
	ownBlobs, controlBlobs := filepath.Join(stateOf(d.real), "blob-cache"), filepath.Join(x.serverHome, "blobs")
	x.stopRunner("far")
	x.whileStopped(func() {
		for _, p := range []string{
			filepath.Join(copies, ws, "work.txt"),
			filepath.Join(copies, ".temps", ws, "s_1", "left.txt"),
			filepath.Join(copies, ".caches", ws, "go-build", "ab"),
			filepath.Join(copies, ".removing", ws+"-1", "copy", "locked.txt"),
		} {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, make([]byte, 64<<10), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, dir := range []string{ownBlobs, controlBlobs} {
			oldcopytest.Blob(t, dir, []byte("what an old change was made of"))
		}
		// Nothing here was used for days.
		old := time.Now().Add(-72 * time.Hour)
		for _, dir := range []string{copies, ownBlobs, controlBlobs} {
			var all []string
			_ = filepath.WalkDir(dir, func(p string, _ fs.DirEntry, err error) error {
				if err == nil {
					all = append(all, p)
				}
				return nil
			})
			for i := len(all) - 1; i >= 0; i-- {
				if err := os.Chtimes(all[i], old, old); err != nil {
					t.Fatal(err)
				}
			}
		}
	})
	was, wasOwn, wasControl := treeOf(t, copies), treeOf(t, ownBlobs), treeOf(t, controlBlobs)
	same := func(when string) {
		t.Helper()
		sameTree(t, "the copies after "+when, copies, was)
		sameTree(t, "the runner's blobs after "+when, ownBlobs, wasOwn)
		sameTree(t, "control's blobs after "+when, controlBlobs, wasControl)
	}

	d.cmd = x.runRunnerAt(x.base, "far", d.real, folder)
	ok := waitStorage(t, x, "far", "a first walk", func(s *xStorage) bool {
		return s.State == "ok" && s.Bytes > 0
	})
	same("a start")

	d.setFree(tightFree(t, ok))
	waitStorage(t, x, "far", "tight", func(s *xStorage) bool { return s.State == "tight" })
	// One more walk under the tight mark, so its clearing has run.
	d.setFree(tightFree(t, ok) - 1<<20)
	want := strconv.FormatInt(tightFree(t, ok)-1<<20, 10)
	waitStorage(t, x, "far", "a second tight walk of "+want, func(s *xStorage) bool {
		return s.State == "tight" && strconv.FormatInt(s.DiskFree, 10) == want
	})
	same("a tight disk")

	d.setFree(plenty)
	lifeArchive(t, x, session, true)
	waitFor(t, "the archive's removal", func() bool {
		for _, e := range x.onControl(event.FilesRemoved) {
			if e.Session == session {
				if e.Removed == nil || e.Removed.Copy || e.Removed.Error != "" {
					t.Errorf("files.removed: %+v, want no copy taken and no error", e.Removed)
				}
				return true
			}
		}
		return false
	})
	same("an archive")

	x.stopRunner("far")
	same("a stop")
}
