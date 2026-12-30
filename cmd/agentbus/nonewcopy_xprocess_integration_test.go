//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/agents/agentstest"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/workspace/oldcopytest"
)

// leftByEarlier is what a release before 0.7.7 left, for a test of how it goes
// on once Copy is retired: copy workspaces and agents saved in Copy mode.
type leftByEarlier struct {
	// copies are the copy workspaces to record, each of a folder on a
	// machine, and the runner folder whose runner holds its copy.
	copies []leftCopy
	// copyAgents are saved agents to save in Copy mode.
	copyAgents []ids.AgentID
}

type leftCopy struct {
	ref, machine, folder, runnerRoot string
	asked                            bool // made for an asked agent (ask_agent)
	// recordOnly leaves the workspace's record and no copy: a Copy
	// workspace whose first turn has not run.
	recordOnly bool
	ws         string // filled in: the workspace's id
	// session is filled in: a session of the workspace, opened then.
	session string
}

// leaveAsEarlier writes what an earlier release left, while control is
// stopped (whileStopped), where that release wrote it: each copy workspace's
// workspace.created in control's record, each agent's row in Copy mode in its
// jobs.db (agentstest), and each copy in its runner's folder, as that
// runner left it (oldcopytest). Control's start then reads them as after an upgrade.
func (x *xproc) leaveAsEarlier(left *leftByEarlier) {
	t := x.t
	t.Helper()
	x.whileStopped(func() {
		st, err := store.Open(filepath.Join(x.serverHome, "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		yes := true
		for i := range left.copies {
			c := &left.copies[i]
			c.ws = queue.NewID("ws_")
			made := event.Event{ID: "wc_" + c.ws, Kind: event.WorkspaceCreated, Time: time.Now().UTC(),
				Workspace: c.ws, FolderRef: c.ref, Machine: c.machine, Sandbox: &yes, Mode: store.ModeCopy, Asked: c.asked}
			if _, _, err := st.Append(made); err != nil {
				t.Fatal(err)
			}
			c.session = queue.NewID("s_")
			if _, _, err := st.Append(event.Event{ID: "sc_" + c.session, Kind: event.SessionCreated, Time: made.Time, Session: c.session, Workspace: c.ws}); err != nil {
				t.Fatal(err)
			}
			if !c.recordOnly {
				oldcopytest.Make(t, newCopies(c.runnerRoot), c.ws, oldcopytest.Folder{Path: c.folder, Ref: c.ref})
			}
		}
		if len(left.copyAgents) == 0 {
			return
		}
		q, err := queue.Open(filepath.Join(x.serverHome, "jobs.db"), nil, ids.OwnerID(st.Owner()))
		if err != nil {
			t.Fatal(err)
		}
		defer q.Close()
		saved, err := agents.Open(q, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, id := range left.copyAgents {
			_, saved = agentstest.SavedCopy(t, q, saved, id)
		}
	})
}

// TestXProcNoNewCopyAnExistingOneTakesNoTurns: control and a runner of its own, as
// after an upgrade to 0.7.7 from a release that left a copy and an agent saved
// in Copy mode. Control's start says nothing of either. No new copy is made: a workspace of
// mode copy, a session of the Copy agent on the folder. The copy that exists
// takes no more turns, and it and the person's folder stay as they were.
func TestXProcNoNewCopyAnExistingOneTakesNoTurns(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_WRITE=b.txt=two\n", "ABTEST_FAKE_WRITE_PROMPT=write")
	folder := folderWith(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	x.addRunner("laptop", folder)
	f := x.folders()[0]
	code, raw := x.post("/api/v0/agents", map[string]any{"name": "Copier", "harness": "claude", "access": "subscription", "mode": "direct"})
	var copier struct{ ID ids.AgentID }
	if code != http.StatusCreated || json.Unmarshal(raw, &copier) != nil {
		t.Fatalf("the agent: %d %s", code, raw)
	}
	left := &leftByEarlier{copies: []leftCopy{{ref: f.Ref, machine: f.Machine, folder: folder, runnerRoot: x.runnerHomes["laptop"]}},
		copyAgents: []ids.AgentID{copier.ID}}
	x.leaveAsEarlier(left)
	ws := left.copies[0].ws
	if log := x.logText(); strings.Contains(log, "Copy") || strings.Contains(log, "copies.left") {
		t.Errorf("control's start speaks of what is past:\n%s", log)
	}

	// No new copy, by the API or by a Copy agent on the folder; nothing made.
	workspaces := func() int {
		code, raw := x.get("/api/v0/workspaces")
		var l struct{ Workspaces []json.RawMessage }
		if code != 200 || json.Unmarshal(raw, &l) != nil {
			t.Fatalf("workspaces: %d %s", code, raw)
		}
		return len(l.Workspaces)
	}
	before := workspaces()
	if code, raw := x.post("/api/v0/workspaces", map[string]any{"folder_ref": f.Ref, "machine": f.Machine, "mode": "copy"}); code != http.StatusBadRequest {
		t.Fatalf("a copy workspace: %d %s, want 400", code, raw)
	}
	code, raw = x.post("/api/v0/turns", map[string]any{"agent": string(copier.ID), "folder_ref": f.Ref, "on": f.Machine, "prompt": "write", "idempotency_key": "k-copier"})
	if code != http.StatusGone || !strings.Contains(string(raw), "was saved in Copy mode, and Copy is retired") {
		t.Fatalf("the Copy agent on the folder: %d %s, want 410", code, raw)
	}
	if n := workspaces(); n != before {
		t.Fatalf("a refusal made %d workspaces", n-before)
	}

	// The copy that exists takes no more turns, on a direct agent or on the Copy
	// one, and it and the folder stay as they were.
	copied := filepath.Join(newCopies(x.runnerHomes["laptop"]), ws)
	wasFolder, wasCopy := treeOf(t, folder), treeOf(t, copied)
	code, raw = x.post("/api/v0/sessions", map[string]any{"workspace": ws})
	if code != http.StatusGone || !strings.Contains(string(raw), "Copy is retired") {
		t.Fatalf("a new session in the copy: %d %s, want 410", code, raw)
	}
	for _, agent := range []string{"claude", string(copier.ID)} {
		code, raw = x.post("/api/v0/turns", map[string]any{"session": left.copies[0].session, "agent": agent, "prompt": "write"})
		if code != http.StatusGone || !strings.Contains(string(raw), retiredWords) {
			t.Fatalf("a turn of %s in the copy: %d %s, want 410", agent, code, raw)
		}
	}
	sameTree(t, "the person's folder", folder, wasFolder)
	sameTree(t, "the copy", copied, wasCopy)
}

// folderOn is the runner folder of the runner of machine, and the path of the
// folder ref there, read from that runner's folders (read only).
func (x *xproc) folderOn(machine, ref string) (root, folder string) {
	t := x.t
	t.Helper()
	roots := append([]string(nil), x.copyRoots...)
	for _, home := range x.runnerHomes {
		roots = append(roots, home)
	}
	if x.control != nil {
		for _, kv := range x.control.env {
			if v, ok := strings.CutPrefix(kv, runnerHomeEnv+"="); ok {
				roots = append(roots, v)
			}
		}
	}
	roots = append(roots, upRunnerRoot(x.serverHome))
	for _, home := range roots {
		b, err := os.ReadFile(filepath.Join(stateOf(home), "folders.json"))
		if err != nil {
			continue
		}
		var f struct {
			Machine string `json:"machine"`
			Folders map[string]struct {
				Path string `json:"path"`
			} `json:"folders"`
		}
		if json.Unmarshal(b, &f) != nil || f.Machine != machine {
			continue
		}
		if e, ok := f.Folders[ref]; ok {
			return home, e.Path
		}
	}
	t.Fatalf("folderOn: no runner of the test holds %s on %s", ref, machine)
	return "", ""
}

// saveCopyAgent saves body, an agent's body with "mode": "copy", as an agent
// saved in Copy mode by a release before 0.7.7: saved direct, then rewritten
// while control is stopped (leaveAsEarlier). Copy is retired, so POST
// /api/v0/agents saves none. It answers the agent's id.
func (x *xproc) saveCopyAgent(body map[string]any) string {
	t := x.t
	t.Helper()
	direct := map[string]any{}
	for k, v := range body {
		direct[k] = v
	}
	if direct["mode"] != "copy" {
		t.Fatalf("saveCopyAgent: %v names no mode copy", body)
	}
	direct["mode"] = "direct"
	if direct["policy"] == nil && direct["from"] == nil {
		// Made with no lines of its own, a copy agent's key forbade these.
		direct["policy"] = map[string]any{"forbid": []map[string]string{{"action": "permissions"}, {"action": "applyWorkspace"}}}
	}
	code, raw := x.post("/api/v0/agents", direct)
	var ag struct{ ID ids.AgentID }
	if code != http.StatusCreated || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("saveCopyAgent %v: %d %s", body, code, raw)
	}
	x.leaveAsEarlier(&leftByEarlier{copyAgents: []ids.AgentID{ag.ID}})
	return string(ag.ID)
}

// copyWorkspaceOf is a copy workspace of the folder ref on machine that
// exists already (existingCopy), for a test that made one with POST
// /api/v0/workspaces before Copy was retired.
func (x *xproc) copyWorkspaceOf(ref, machine string) string {
	x.t.Helper()
	root, folder := x.folderOn(machine, ref)
	left := &leftByEarlier{copies: []leftCopy{{ref: ref, machine: machine, folder: folder, runnerRoot: root}}}
	x.leaveAsEarlier(left)
	return left.copies[0].ws
}
