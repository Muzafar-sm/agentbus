//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// askedEnv starts control and a runner of folder, saves a direct lead and a
// copy worker, and has the fake agent's turn with prompt "ask someone" add and
// run an automation whose one step asks the worker with prompt asked. A step
// opens its session beside the asking turn, so a copy worker asked from the
// lead's folder gets a copy workspace made for it and marked asked. (An ask
// from the lead itself that names no place gets a scratch of its own.) What the
// lead's calls answer goes to files in out, which stepAskedWork reads. more is set
// in the agent's environment first.
func askedEnv(t *testing.T, folder, asked string, more ...string) (x *xproc, lead, worker, out string) {
	t.Helper()
	x = startServer(t, "claude")
	save := func(name, mode string) string {
		t.Helper()
		agentBody := map[string]any{"name": name, "harness": "claude", "access": "subscription", "mode": mode}
		if agentBody["mode"] == "copy" {
			return x.saveCopyAgent(agentBody) // saved before Copy was retired
		}
		code, raw := x.post("/api/v0/agents", agentBody)
		var a struct {
			ID string `json:"id"`
		}
		if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" {
			t.Fatalf("save %s: %d %s", name, code, raw)
		}
		return a.ID
	}
	lead, worker = save("Lead", "direct"), save("Worker", "copy")
	out = t.TempDir()
	file := "package: ask_one\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\nneeds:\n  agents: [Worker]\non:\n  call: {}\nsteps:\n  - id: ask\n    uses: ask_agent\n    with: {agent: Worker, prompt: " + asked + "}\n"
	added, _ := json.Marshal(map[string]any{"file": file})
	steps, _ := json.Marshal(map[string]any{"ask someone": []any{
		map[string]any{"Post": "/api/v0/automations " + string(added), "Out": filepath.Join(out, "added")},
		map[string]any{"Post": "/api/v0/automations/ask_one/runs {}", "Out": filepath.Join(out, "ran")}}})
	x.setAgentEnv(more...)
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps),
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"asked-life"}`)
	x.addRunner("far", folder)
	waitWallReport(t, x, "far")
	return x, lead, worker, out
}

// askedWork waits for the asker's ask_agent reply in the file out and answers
// the asked turn, session and workspace it names: no workspace for a scratch.
func askedWork(t *testing.T, out string) (turn, session, workspace string) {
	t.Helper()
	var b []byte
	waitFor(t, "the ask", func() bool { var err error; b, err = os.ReadFile(out); return err == nil && len(b) > 0 })
	_, body, _ := strings.Cut(string(b), " ")
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if !strings.HasPrefix(string(b), "200 ") || json.Unmarshal([]byte(body), &env) != nil || env.Result.IsError || len(env.Result.Content) == 0 {
		t.Fatalf("ask_agent: %s", b)
	}
	var r struct{ Turn, Session, Workspace string }
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &r); err != nil || r.Turn == "" || r.Session == "" {
		t.Fatalf("ask_agent output %q: %v", env.Result.Content[0].Text, err)
	}
	return r.Turn, r.Session, r.Workspace
}

type askedWS struct {
	Mode   string     `json:"mode"`
	Asked  bool       `json:"asked"`
	Closed *time.Time `json:"closed"`
	From   *struct {
		Workspace string `json:"workspace"`
	} `json:"from"`
}

func (x *xproc) askedWS(id string) askedWS {
	x.t.Helper()
	code, raw := x.get("/api/v0/workspaces/" + id)
	var w askedWS
	if code != 200 || json.Unmarshal(raw, &w) != nil {
		x.t.Fatalf("workspace %s: %d %s", id, code, raw)
	}
	return w
}

func (x *xproc) waitTurnEnd(turn, want string) {
	x.t.Helper()
	waitFor(x.t, "turn "+turn+" to end "+want, func() bool {
		s := x.turnState(turn)
		if s != "" && s != want && s != "submitted" && s != "working" && s != "queued" {
			_, why := x.turnOf(turn)
			x.t.Fatalf("turn %s ended %s (%s), want %s", turn, s, why, want)
		}
		return s == want
	})
}

// 0.6.15: a direct lead's ask of a copy worker opened in a copy workspace of
// the same folder, made for it and marked asked. Copy is retired (0.7.7): the
// step's ask of a worker saved in Copy mode from the lead's folder is refused
// before anything is made, with the words that say the two ways on, and no
// workspace is made for it.
func TestXProcAskOfACopyWorkerOnAFolderIsRefused(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x, lead, _, _ := askedEnv(t, folder, "do the work")
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": lead, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "ask someone"})
	if code/100 != 2 {
		t.Fatalf("the lead's turn: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")
	var r xRun
	waitFor(t, "the step's run to end", func() bool {
		for _, e := range x.onControl(event.AutomationRunStarted) {
			if e.Automation.Name == "ask_one" {
				r = x.automationRun(e.Automation.Run)
				return r.State != "" && r.State != "running" && r.State != "queued"
			}
		}
		return false
	})
	want := queue.CopyAgentRetired("Worker")
	if r.State != "failed" || len(r.Steps) != 1 || r.Steps[0].Turn != "" || !strings.Contains(r.Steps[0].Error+r.Error, want) {
		t.Fatalf("the run: %+v, want failed with %q and no turn", r, want)
	}
	code, raw := x.get("/api/v0/workspaces")
	if code != 200 || strings.Contains(string(raw), `"mode":"copy"`) {
		t.Fatalf("the workspaces: %d %s, want no copy", code, raw)
	}
	if ents, _ := os.ReadDir(folder); len(ents) != 0 {
		t.Fatalf("the folder holds %d entries, want none", len(ents))
	}
}
