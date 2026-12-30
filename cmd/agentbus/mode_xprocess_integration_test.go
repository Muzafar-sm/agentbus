//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/testwait"
)

// What a remote turn may do is its agent's key's lines, and its place only where
// its edits land, with control and the runner two processes: a key that forbids
// permissions makes no key, each turn reads the other's session, and a turn in a
// scratch makes no workspace.
func TestXProcModeReachesTheRemoteTurn(t *testing.T) {
	t.Parallel()
	x := startServer(t, "claude")
	report, release := filepath.Join(t.TempDir(), "report"), filepath.Join(t.TempDir(), "release")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", t.TempDir())
	fs := x.folders()

	// as calls control's API with a turn's token, as its agent's tools do.
	as := func(tok, method, path string, body ...string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, x.base+path, strings.NewReader(strings.Join(append(body, "{}")[:1], "")))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// turn starts a held turn on the far runner and answers its session, its
	// workspace and its token, once the agent has it.
	turn := func(agent string, inFolder bool) (session, workspace, tok string) {
		t.Helper()
		os.Remove(report)
		os.Remove(release)
		body := map[string]any{"agent": agent, "prompt": "hello"}
		if inFolder {
			body["folder_ref"], body["machine"] = fs[0].Ref, fs[0].Machine
		}
		code, st := x.startTurnX(body)
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("start turn: %d %+v", code, st)
		}
		var rep fakeReport
		testwait.Until(t, "the turn's tool server report", func() bool {
			raw, err := os.ReadFile(report)
			return err == nil && json.Unmarshal(raw, &rep) == nil && rep.ToolsToken != ""
		})
		code, raw := x.get("/api/v0/sessions/" + st.Session)
		var view struct {
			Session struct {
				Workspace string `json:"workspace"`
				Mode      string `json:"mode"`
			} `json:"session"`
		}
		if code != 200 || json.Unmarshal(raw, &view) != nil || (view.Session.Workspace == "") == inFolder {
			t.Fatalf("the session: %d %s", code, raw)
		}
		return st.Session, view.Session.Workspace, rep.ToolsToken
	}
	// end lets the held turn go and waits for its run.ended on control.
	end := func(session string) {
		t.Helper()
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		testwait.Until(t, "the turn's run.ended on control", func() bool {
			code, raw := x.get("/api/v0/sessions/" + session + "/events")
			var page struct{ Events []event.Event }
			if code != 200 || json.Unmarshal(raw, &page) != nil {
				return false
			}
			for _, e := range page.Events {
				if e.Kind == event.RunEnded {
					return true
				}
			}
			return false
		})
	}

	builder, lead := saveAgentOf(t, x, "Builder", "boxed"), saveAgentOf(t, x, "Lead", "direct")
	directSession, _, directTok := turn(lead, true)
	end(directSession)

	// A turn in a scratch reads another session, and makes no workspace.
	scratchSession, _, scratchTok := turn(builder, false)
	line := keyOfAgent(t, x, builder) + " forbid permissions"
	if code, out := as(scratchTok, "POST", "/api/v0/keys", `{"name":"mine"}`); code != 403 || !strings.Contains(out, line) {
		t.Fatalf("a key made by a key that forbids it: %d %s, want 403 by %q", code, out, line)
	}
	if code, out := as(scratchTok, "GET", "/api/v0/sessions/"+directSession); code != 200 {
		t.Fatalf("the turn in a scratch reads the other session: %d %s", code, out)
	}
	if code, out := as(scratchTok, "POST", "/api/v0/workspaces", `{"folder_ref":"`+fs[0].Ref+`","mode":"direct"}`); code != 403 || !strings.Contains(out, "has no workspace") {
		t.Fatalf("the turn in a scratch makes a workspace: %d %s, want 403", code, out)
	}
	end(scratchSession)
	if code, _ := as(directTok, "GET", "/api/v0/sessions/"+scratchSession); code != 401 {
		t.Fatalf("the ended turn's token: %d, want 401", code)
	}
	again, _, tok := turn(lead, true)
	if code, out := as(tok, "GET", "/api/v0/sessions/"+scratchSession); code != 200 {
		t.Fatalf("the Direct turn reads the scratch's session: %d %s", code, out)
	}
	end(again)
}
