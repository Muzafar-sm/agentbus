//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/workspace/oldcopytest"
)

// TestXProcOldCopyJobsEndAndTouchNothing: jobs of a copy that 0.7.6 queued
// and never ran (an apply, its preview, an update, a discard, a close, a
// put-away), one a runner of it had taken and not started, and one of a kind
// nobody knows, reach a 0.7.7 control and a runner of its own. The copy holds a
// file nobody applied. Each job ends failed and says why. None writes in the person's folder, touches the copy or a stored
// blob, waits for a time or a machine that never comes, or holds up the queue.
func TestXProcOldCopyJobsEndAndTouchNothing(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_WRITE=b.txt=written by the agent\n")
	folder := folderWith(t)
	x.addRunner("laptop", folder)
	root := x.runnerHomes["laptop"]
	f := x.folders()[0]
	direct := x.directWorkspace(f)
	left := &leftByEarlier{copies: []leftCopy{{ref: f.Ref, machine: f.Machine, folder: folder, runnerRoot: root}}}
	x.leaveAsEarlier(left)
	ws := left.copies[0].ws
	x.stopRunner("laptop")

	type oldJob struct {
		name, kind, machine string
		notBefore           any
		taken               bool // a runner had it, and had not started it
	}
	hour := time.Now().Add(time.Hour).UnixNano()
	jobs := []oldJob{
		{"an apply", "apply", f.Machine, nil, false},
		{"a preview", "preview", f.Machine, nil, false},
		{"an update", "update", f.Machine, nil, false},
		{"a discard", "discard", f.Machine, nil, false},
		{"a close", "close", f.Machine, nil, false},
		{"a put-away not yet due", "put_away", f.Machine, hour, false},
		{"an apply of a machine nobody has", "apply", "con_0000000000000000", nil, false},
		{"an apply a runner had taken", "apply", f.Machine, nil, true},
		{"a kind nobody knows", "levitate", f.Machine, nil, false},
	}
	unapplied := filepath.Join(newCopies(root), ws, "applied.txt")
	body := []byte("written in the copy, never applied\n")
	if err := os.WriteFile(unapplied, body, 0o600); err != nil {
		t.Fatal(err)
	}
	controlBlobs := filepath.Join(x.serverHome, "blobs")
	x.whileStopped(func() {
		// What the apply would write: the copy's file, which the folder lacks.
		hash := oldcopytest.Blob(t, controlBlobs, body)
		cs, err := json.Marshal(map[string]any{"space": ws, "checkpoint": "t_0", "base_taken": time.Now().UnixNano(),
			"files": []any{map[string]any{"path": "applied.txt", "now": map[string]any{"sha256": hash, "mode": 0o644, "size": len(body)}}}})
		if err != nil {
			t.Fatal(err)
		}
		to := oldcopytest.Blob(t, controlBlobs, cs)
		db, err := sql.Open("sqlite", filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(`INSERT INTO copies(id, team, runner, kind, folder, repo, base, snapshot, created)
			SELECT ?, team, id, 'copy', ?, '', '', '', 1 FROM runners WHERE removed IS NULL LIMIT 1`, ws, ws); err != nil {
			t.Fatal(err)
		}
		for _, j := range jobs {
			spec, _ := json.Marshal(map[string]any{"workspace": ws, "folder_ref": f.Ref, "machine": j.machine, "apply_to": to, "prompt": ""})
			id, state, attempt := queue.NewID("job_"), queue.Queued, any(nil)
			if j.taken {
				state, attempt = queue.Taken, queue.NewID("t_")
				if _, err := db.Exec(`INSERT INTO attempts(id, job, number, runner, state, lease_until, taken)
					SELECT ?, ?, 1, id, 'taken', ?, 1 FROM runners WHERE removed IS NULL LIMIT 1`, attempt, id, hour); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := db.Exec(`INSERT INTO jobs(id, team, kind, state, attempt, spec, links, request_hash, created, updated, not_before)
				VALUES(?, ?, ?, ?, ?, ?, '{"applies_turn":"t_0000000000000000"}', '', 1, 1, ?)`,
				id, queue.DefaultTeam, j.kind, state, attempt, string(spec), j.notBefore); err != nil {
				t.Fatal(err)
			}
		}
	})
	copies := newCopies(root)
	wasFolder, wasCopies, wasBlobs := treeOf(t, folder), treeOf(t, copies), treeOf(t, controlBlobs)
	x.runRunnerAt(x.base, "laptop", root, folder)

	type ended struct{ kind, state, result string }
	var got []ended
	waitFor(t, "every old job to end", func() bool {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db")+"?mode=ro")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.Query(`SELECT kind, state, COALESCE(result, '') FROM jobs WHERE kind != 'turn' AND created = 1 AND ended IS NOT NULL`)
		if err != nil {
			return false
		}
		defer rows.Close()
		got = nil
		for rows.Next() {
			var e ended
			if err := rows.Scan(&e.kind, &e.state, &e.result); err != nil {
				return false
			}
			got = append(got, e)
		}
		return len(got) == len(jobs)
	})
	for _, e := range got {
		want := "Copy is retired"
		if e.kind == "levitate" {
			want = "does not run jobs of kind"
		}
		if e.state != queue.Failed || !strings.Contains(e.result, want) {
			t.Errorf("an old %s job ended %s %s, want it failed, saying %q", e.kind, e.state, e.result, want)
		}
	}
	sameTree(t, "the person's folder", folder, wasFolder)
	sameTree(t, "the copies", copies, wasCopies)
	sameTree(t, "control's blobs", controlBlobs, wasBlobs)

	// The queue goes on: a turn in the folder itself runs.
	code, raw := x.post("/api/v0/sessions", map[string]any{"workspace": direct})
	var s struct{ Session string }
	if code != http.StatusCreated || json.Unmarshal(raw, &s) != nil {
		t.Fatalf("a session: %d %s", code, raw)
	}
	if state, why := waitEndedState(t, x, lifeTurn(t, x, s.Session, "claude", "write").Turn); state != "completed" {
		t.Errorf("a turn after them ended %s (%q)", state, why)
	}
}
