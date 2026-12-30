//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/settings"
)

// No rule reads a command and no call waits for a person, across control and a
// separate runner. Control starts, with nothing said, on a data folder 0.7.3
// left, whose settings ask before every command, forbid git push and hold the
// Agents may apply switch; a cost cap too. The model then asks to run git push:
// in the folder as it is and in a copy the agent gets the call as the model wrote
// it, so its turn ends well, and the record holds the call and no refusal and no
// approval. A workspace 0.7.3 made as a Sandbox one runs its next turn as Copy,
// in the Copy wall.
func TestXProcNoCommandIsReadAndNoCallWaits(t *testing.T) {
	t.Parallel()
	upstream := bashStreamUpstream(t, func() string { return "git push --force origin main" })
	defer upstream.Close()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + upstream.URL}, "claude")
	x.setAgentEnv("ABTEST_FAKE_CALL=1") // the agent makes one model call
	folder := realTemp(t)
	x.addRunner("far", folder)
	waitWallReport(t, x, "far")
	fs := x.folders()

	in := func() (workspace, session string) {
		t.Helper()
		var sc map[string]any
		code, raw := x.post("/api/v0/workspaces", map[string]any{"folder_ref": folders.Ref(folder), "machine": fs[0].Machine, "mode": "direct"})
		var ws map[string]any
		if code != 201 || json.Unmarshal(raw, &ws) != nil {
			t.Fatalf("a workspace: %d %s", code, raw)
		}
		workspace = ws["workspace"].(string)
		if code, raw := x.post("/api/v0/sessions", map[string]any{"workspace": workspace}); code != 201 || json.Unmarshal(raw, &sc) != nil {
			t.Fatalf("a session in the workspace: %d %s", code, raw)
		}
		return workspace, sc["session"].(string)
	}
	_, direct := in()
	_, inBox := in()
	boxed := boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"})
	sandboxWS := x.copyWorkspaceOf(folders.Ref(folder), fs[0].Machine) // a copy left by a release before 0.7.7

	// What 0.7.3 stored.
	x.whileStopped(func() {
		for _, w := range []struct{ file, q, arg string }{
			{settings.DBFile, `INSERT INTO settings(name, value, updated) VALUES ('permissions', ?, '2026-12-24T00:00:00Z')`,
				`{"allow":[],"ask":["*","tool:*"],"forbid":["git push","tool:edit"],"agent_api.apply":true,"limits.max_cost_usd_per_tree":2.5}`},
			{"events.db", `UPDATE events SET data = json_set(data, '$.mode', 'sandbox') WHERE kind = 'workspace.created' AND json_extract(data, '$.workspace') = ?`, sandboxWS},
		} {
			db, err := sql.Open("sqlite", filepath.Join(x.serverHome, w.file))
			if err != nil {
				t.Fatal(err)
			}
			res, err := db.Exec(w.q, w.arg)
			if err != nil {
				t.Fatal(err)
			}
			if n, _ := res.RowsAffected(); n != 1 {
				t.Fatalf("%s: %d rows", w.file, n)
			}
			db.Close()
		}
	})
	if code, raw := x.get("/api/v0/workspaces/" + sandboxWS); code != 200 || !strings.Contains(string(raw), `"mode":"copy"`) {
		t.Errorf("a workspace made as sandbox: %d %s, want mode copy", code, raw)
	}

	for _, c := range []struct{ name, session, wall string }{
		{"direct", direct, `"wall":{"level":"direct"}`},
		{"in the box", inBox, `"wall":{"level":"copy","engine":"srt"`},
	} {
		code, st := x.startTurnX(map[string]any{"session": c.session, "agent": map[string]string{"direct": "claude", "in the box": boxed}[c.name], "prompt": "do a thing"})
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("%s: a turn: %d %+v", c.name, code, st)
		}
		x.waitTurnEnd(st.Turn, "completed")
		_, raw := x.get("/api/v0/sessions/" + c.session + "/events?limit=200")
		events := string(raw)
		if !strings.Contains(events, `"kind":"tool.requested"`) || !strings.Contains(events, "git push --force") {
			t.Errorf("%s: the record holds no call of the command", c.name)
		}
		for _, kind := range []string{"tool.refused", "approval.requested", "approval.decided", "action.refused"} {
			if strings.Contains(events, `"kind":"`+kind+`"`) {
				t.Errorf("%s: the record holds a %s", c.name, kind)
			}
		}
		if !strings.Contains(events, c.wall) {
			t.Errorf("%s: the turn's start does not record %s", c.name, c.wall)
		}
	}
}

// bashStreamUpstream is a fake vendor that streams an Anthropic reply whose one
// tool call runs the Bash command command returns when the request comes.
func bashStreamUpstream(t *testing.T, command func() string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		input, _ := json.Marshal(map[string]string{"command": command()})
		partial, _ := json.Marshal(string(input))
		stream := "event: message_start\n" +
			`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[],"stop_reason":null,"usage":{"input_tokens":5,"output_tokens":1}}}` + "\n\n" +
			"event: content_block_start\n" +
			`data: {"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Bash","input":{}}}` + "\n\n" +
			"event: content_block_delta\n" +
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":` + string(partial) + `}}` + "\n\n" +
			"event: content_block_stop\n" +
			`data: {"type":"content_block_stop","index":0}` + "\n\n" +
			"event: message_delta\n" +
			`data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":1}}` + "\n\n" +
			"event: message_stop\n" +
			`data: {"type":"message_stop"}` + "\n\n"
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, stream)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}))
}

// xEvent is one event of a session's record, kind and text.
type xEvent struct {
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Exchange string `json:"exchange"`
}

func (x *xproc) events(session string) []xEvent {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions/" + session + "/events")
	if code != 200 {
		x.t.Fatalf("GET events: %d %s", code, b)
	}
	var page struct {
		Events []xEvent `json:"events"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("events: %v: %s", err, b)
	}
	return page.Events
}
