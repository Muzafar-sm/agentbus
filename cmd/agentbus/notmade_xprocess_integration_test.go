//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// Across processes, agentbus up and its built-in runner, each a process of its
// own: control marks every turn job of a session it made, and the runner's
// engine decides from that mark alone.
//
//   - A session AgentBus made, whose only turn was a shell line (no resume
//     id), takes its next message on an agent.
//   - That turn's result, delivered by an on into a session first seen from a
//     terminal with no resume id, ends failed with the reason, on the record.
//     Before, it ran with no history and nothing said so.
//   - POST /api/v0/turns on that terminal session queues the turn, which ends
//     failed with the reason. Before, it was 409 and nothing was recorded.
func TestXProcTerminalSessionTurnsEndFailed(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	home := t.TempDir()
	loginFake(t)
	folder := realTemp(t)
	env := append(ownEnv(t).Environ(),
		usedHome(t, home),
		"PATH="+fakeAgentDir(t, "claude")+string(os.PathListSeparator)+ownEnv(t).Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1",
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=",
		"ABTEST_FAKE_STDOUT=done",
	)
	up1 := startUp(t, bin, "up1", "", env)
	addr := up1.addr
	x := &xproc{t: t, bin: bin, serverHome: home, base: "http://" + addr, tok: readToken(t, home)}
	t.Cleanup(func() { waitRunnerGone(t, home, addr) })
	t.Cleanup(func() {
		if t.Failed() {
			for _, f := range []string{"service.log", "runner.log", "runner.out"} {
				b, _ := os.ReadFile(logOf(home, f))
				t.Logf("%s:\n%s", f, b)
			}
		}
	})
	ended := func(turn string) (state, why string) {
		t.Helper()
		waitFor(t, "turn "+turn+" to end", func() bool {
			state, why = x.turnOf(turn)
			return state == "completed" || state == "failed" || state == "canceled"
		})
		return state, why
	}

	// A made session whose only turn is a shell line.
	code, line := x.startTurnX(map[string]any{"agent": "shell", "folder": folder, "prompt": "echo line-ran-first"})
	if code != http.StatusAccepted {
		t.Fatalf("the line: %d %+v", code, line)
	}
	if st, why := ended(line.Turn); st != "completed" {
		t.Fatalf("the line: %s %s", st, why)
	}
	made := line.Session
	_, raw := x.get("/api/v0/sessions/" + made)
	var sv struct {
		Session struct {
			Workspace string `json:"workspace"`
		} `json:"session"`
	}
	if json.Unmarshal(raw, &sv) != nil || sv.Session.Workspace == "" {
		t.Fatalf("the made session's workspace: %s", raw)
	}
	_, raw = x.get("/api/v0/workspaces/" + sv.Session.Workspace)
	var wv struct {
		FolderRef string `json:"folder_ref"`
		Machine   string `json:"machine"`
	}
	if json.Unmarshal(raw, &wv) != nil || wv.FolderRef == "" {
		t.Fatalf("the workspace: %s", raw)
	}

	// A session first seen from a terminal, in the same folder: its own
	// workspace, no session.created, and one claude run with no resume id.
	// It is written to control's record and the runner's, as a real one is
	// in both, with up and its runner stopped (each holds its record's lock).
	up1.stop(t)
	waitRunnerGone(t, home, addr)
	no, exit := false, 0
	now := time.Now().UTC()
	for _, path := range []string{filepath.Join(home, "events.db"), filepath.Join(upRunnerState(home), "events.db")} {
		st, err := store.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range []event.Event{
			{ID: "wc_term", Kind: event.WorkspaceCreated, Time: now, Workspace: "term", Folder: folder, FolderRef: wv.FolderRef, Machine: wv.Machine, Sandbox: &no},
			{ID: "evt_term_1", Kind: event.RunStarted, Time: now, Session: "term", Hold: "hold_term", Harness: "claude", Folder: folder, FolderRef: wv.FolderRef},
			{ID: "evt_term_2", Kind: event.RunEnded, Time: now, Session: "term", Hold: "hold_term", ExitCode: &exit},
		} {
			if _, _, err := st.Append(ev); err != nil {
				t.Fatal(err)
			}
		}
		st.Close()
	}
	startUp(t, bin, "up2", addr, env)

	// Every reply of the made session is delivered into the terminal one.
	if code, raw := x.post("/api/v0/ons", map[string]any{"event": "turn.completed",
		"filter": map[string]any{"session": made}, "session": "term"}); code/100 != 2 {
		t.Fatalf("POST /ons: %d %s", code, raw)
	}
	code, next := x.startTurnX(map[string]any{"session": made, "agent": "claude", "prompt": "what ran?"})
	if code != http.StatusAccepted {
		t.Fatalf("the agent's turn after the line: %d %+v", code, next)
	}
	if st, why := ended(next.Turn); st != "completed" {
		t.Fatalf("the made session's next message: %s %s, want finished", st, why)
	}

	const reason = "it was started from a terminal, not by AgentBus"
	var delivered []hearTurn
	waitFor(t, "the result delivered into the terminal session", func() bool {
		delivered = x.heard("term", next.Turn)
		return len(delivered) > 0
	})
	if st, why := ended(delivered[0].ID); st != "failed" || !strings.Contains(why, reason) {
		t.Fatalf("the result delivered into the terminal session: %s %q, want failed with the reason", st, why)
	}

	code, own := x.startTurnX(map[string]any{"session": "term", "agent": "claude", "prompt": "next"})
	if code != http.StatusAccepted || own.Turn == "" {
		t.Fatalf("POST /turns on the terminal session: %d %+v, want 202", code, own)
	}
	if st, why := ended(own.Turn); st != "failed" || !strings.Contains(why, reason) {
		t.Fatalf("the terminal session's turn: %s %q, want failed with the reason", st, why)
	}
}

// Across processes, control and a runner of its own: a session begun in a
// terminal, whose agent gave it a resume id, takes no turn in the box on Claude
// Code or OpenCode, which keep no session of their own in the box: the turn is
// queued and ends failed with the reason, on the record, and its agent never
// runs (#877). The sessions are written to control's record and the runner's,
// as a real one is in both, with both stopped (each holds its record's lock).
func TestXProcTerminalSessionTakesNoBoxedTurn(t *testing.T) {
	t.Parallel()
	folder := realTemp(t)
	// OpenCode's key goes to a vendor no call reaches: the turn ends first.
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("a model call reached the vendor: %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(vendor.Close)
	x := startServerEnv(t, []string{"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, "claude", "opencode")
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(logOf(x.serverHome, "service.log"))
			t.Logf("control's service.log:\n%s", b)
		}
	})
	x.setModelKey("openrouter", testORKey)
	mark := filepath.Join(t.TempDir(), "ran")
	x.setAgentEnv("ABTEST_FAKE_MARK=" + mark)
	x.addRunner("far", folder)
	f := x.folders()[0]
	agents := map[string]string{}
	for _, body := range []map[string]any{
		{"mode": "direct", "name": "BoxedClaude", "harness": "claude", "access": "subscription"},
		{"mode": "direct", "name": "BoxedOpenCode", "harness": "opencode", "access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"},
	} {
		code, raw := x.post("/api/v0/agents", body)
		var a struct{ ID, Box string }
		if code != http.StatusCreated || json.Unmarshal(raw, &a) != nil || a.ID == "" || a.Box == "none" {
			t.Fatalf("save the boxed agent %s: %d %s", body["name"], code, raw)
		}
		agents[body["harness"].(string)] = a.ID
	}

	home := x.runnerHomes["far"]
	_ = x.runnerCmd(t, "far").Process.Signal(syscall.SIGTERM)
	testwait.Recv2(t, "the runner to stop", x.runnerDone["far"])
	no, exit := false, 0
	now := time.Now().UTC()
	x.whileStopped(func() {
		for _, path := range []string{filepath.Join(x.serverHome, "events.db"), filepath.Join(stateOf(home), "events.db")} {
			st, err := store.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			var evs []event.Event
			for _, h := range []string{"claude", "opencode"} {
				// A session from before workspaces had ids of their own is in
				// the workspace of its own id.
				s := "term_" + h
				evs = append(evs,
					event.Event{ID: "wc_" + s, Kind: event.WorkspaceCreated, Time: now, Workspace: s, Folder: folder, FolderRef: f.Ref, Machine: f.Machine, Sandbox: &no},
					event.Event{ID: "evt_a_" + s, Kind: event.RunStarted, Time: now, Session: s, Hold: "hold_" + s, Harness: h, Folder: folder, FolderRef: f.Ref},
					event.Event{ID: "evt_b_" + s, Kind: event.RunEnded, Time: now, Session: s, Hold: "hold_" + s, ExitCode: &exit, ResumeID: "0b5b9a7e-1111-4222-8333-444455556666"})
			}
			for _, ev := range evs {
				if _, _, err := st.Append(ev); err != nil {
					t.Fatal(err)
				}
			}
			st.Close()
		}
	})
	x.runRunnerAt(x.base, "far", home, folder)

	const reason = "this session cannot be continued in the box: it was started from a terminal, not by AgentBus"
	for _, h := range []string{"claude", "opencode"} {
		code, st := x.startTurnX(map[string]any{"session": "term_" + h, "agent": agents[h], "prompt": "next"})
		if code != http.StatusAccepted || st.Turn == "" {
			t.Fatalf("POST /turns on the terminal session of %s: %d %+v, want 202", h, code, st)
		}
		if state, why := waitEndedState(t, x, st.Turn); state != "failed" || !strings.Contains(why, reason) {
			t.Fatalf("a boxed %s turn of a session begun in a terminal: %s %q, want failed with the reason", h, state, why)
		}
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("an agent ran in a session begun in a terminal")
	}
}
