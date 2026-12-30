//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// startAgentEnv is control and a separate runner on a folder, with a Direct
// lead whose turn "ask someone" calls start_agent on a worker saved in
// workerMode. It starts the lead's turn and answers it and the file the
// tool's answer goes to.
func startAgentEnv(t *testing.T, workerMode string) (x *xproc, st turnStart, worker, out, folder string) {
	t.Helper()
	folder = t.TempDir()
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
	lead := save("Lead", "direct")
	worker = save("Worker", workerMode)
	out = filepath.Join(t.TempDir(), "mcp-out")
	call, _ := json.Marshal(map[string]any{"name": "start_agent", "arguments": map[string]any{"agent": worker, "prompt": "do the work"}})
	x.setAgentEnv("ABTEST_FAKE_MCP_PROMPT=ask someone", "ABTEST_FAKE_MCP="+string(call), "ABTEST_FAKE_MCP_OUT="+out,
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"start-agent"}`)
	x.addRunner("far", folder)
	waitWallReport(t, x, "far")
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": lead, "folder_ref": fs[0].Ref, "machine": fs[0].Machine, "prompt": "ask someone"})
	if code/100 != 2 {
		t.Fatalf("the lead's turn: %d %+v", code, st)
	}
	return x, st, worker, out, folder
}

// start_agent across processes (control and a separate runner): a Direct
// lead started a Copy worker in one tool call, in a new copy of the lead's
// folder. Copy is retired (0.7.7): the call is refused with the words that
// say the way on, before anything is made, and no copy workspace is.
func TestXProcStartAgentRunsInANewCopyAndReportsBack(t *testing.T) {
	t.Parallel()
	x, st, _, out, _ := startAgentEnv(t, "copy")
	var b []byte
	waitFor(t, "the start_agent answer", func() bool { var err error; b, err = os.ReadFile(out); return err == nil && len(b) > 0 })
	// The words as they reach the tool's answer, quoted twice over: the part
	// after the agent's name.
	_, want, _ := strings.Cut(queue.CopyAgentRetired("Worker"), `"Worker"`)
	if !strings.Contains(string(b), `"isError":true`) || !strings.Contains(string(b), want) {
		t.Fatalf("start_agent of a Copy worker on a folder: %s, want a refusal with %q", b, want)
	}
	x.waitTurnEnd(st.Turn, "completed")
	if code, raw := x.get("/api/v0/workspaces"); code != 200 || strings.Contains(string(raw), `"mode":"copy"`) {
		t.Fatalf("the workspaces: %d %s, want no copy", code, raw)
	}
}

// start_agent of a Direct worker: it runs in a session of its own, not the
// lead's, in the folder itself, and its result comes back to the lead's
// session as a later turn, because the lead's turn opened the worker's
// session inside the call.
func TestXProcStartAgentReportsBack(t *testing.T) {
	t.Parallel()
	x, st, _, out, _ := startAgentEnv(t, "direct")
	turn, session, ws := askedWork(t, out)
	if session == st.Session {
		t.Fatal("start_agent ran in the lead's own session")
	}
	if w := x.askedWS(ws); w.Mode != "direct" || w.Asked || w.From != nil {
		t.Fatalf("the started agent's workspace: %+v, want the folder's direct one", w)
	}
	x.waitTurnEnd(turn, "completed")
	// Counted once the result turn has ended: a turn a runner has taken but
	// not yet started can be missing from one read of the list.
	waitFor(t, "the started agent's result in the lead's session, ended", func() bool {
		got := x.heard(st.Session, turn)
		return len(got) > 0 && got[0].State != "submitted" && got[0].State != "working"
	})
	if got := x.heard(st.Session, turn); len(got) != 1 {
		t.Fatalf("the lead heard the started agent %d times, want once: %+v", len(got), got)
	}
}
