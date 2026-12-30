//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// #764 across processes: control (agentbus server) and a runner (agentbus
// runner) are separate processes, and one read of a turn's calls on control
// says why its first call failed, that the harness then went on with another
// model and other tools, and what the runner's replay left out of the
// request. Both ways a call goes: on the tool's own login the runner records
// it, and on an OpenRouter key control's relay does, from the runner's header
// (gateway.EditedHeader). A request id the vendor sends in a header only is
// nowhere.
func TestXProcOneReadSaysWhyCallsFailed(t *testing.T) {
	t.Parallel()
	for _, access := range []string{"subscription", "openrouter"} {
		t.Run(access, func(t *testing.T) {
			t.Parallel()
			oneReadSaysWhy(t, access)
		})
	}
}

func oneReadSaysWhy(t *testing.T, access string) {
	const why = "Tool definitions/code execution functions cannot be mixed with other content"
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if r.Header.Get("X-Agentbus-Edited") != "" {
			t.Error("the vendor got AgentBus's own header")
		}
		w.Header().Set("Request-Id", "req_ofTheHeaderOnly")
		if strings.Contains(string(b), "and then?") && strings.Contains(string(b), `"model":"claude-x"`) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"`+why+`"},"request_id":"req_ofTheBody"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, streamedReply)
	}))
	t.Cleanup(vendor.Close)
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + vendor.URL, "AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, "claude")
	announcing := strings.Replace(xFresh(), `}]}],"tools"`, `},{"type":"tool_addition","tool":{"name":"mcp_x"}}],"output_config":{"effort":"low"}}],"tools"`, 1)
	second := strings.NewReplacer(`"model":"claude-x"`, `"model":"claude-y"`, `"name":"Bash"`, `"name":"Shell"`).Replace(xFresh())
	if !strings.Contains(announcing, "tool_addition") || !strings.Contains(second, "Shell") {
		t.Fatal("the fixtures changed")
	}
	bodies, _ := json.Marshal(map[string][]string{"first with the beta": {announcing}, "and then?": {xFresh(), second}})
	x.setAgentEnv("ABTEST_FAKE_BODIES="+string(bodies), "ABTEST_FAKE_BETA=oauth-2025-04-20,per-turn-control-2026-07-01,inline-tools-2026-09-15")
	agent := map[string]any{"mode": "direct", "box": "none", "name": "Caller", "harness": "claude", "access": access}
	if access == "openrouter" {
		agent["model"], agent["key_env"] = "claude-x", "AB_TEST_OR_KEY"
		x.setModelKey("openrouter", "sk-or-v1-FAKE-CONTROL-KEY-0123456789")
	}
	x.addRunner("far", t.TempDir())
	fs := x.folders()
	code, raw := x.post("/api/v0/agents", agent)
	var ag struct{ ID string }
	if code/100 != 2 || json.Unmarshal(raw, &ag) != nil {
		t.Fatalf("the agent: %d %s", code, raw)
	}
	run := func(body map[string]any) (session, turn string) {
		body["agent"] = ag.ID
		code, st := x.startTurnX(body)
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("start: %d %+v", code, st)
		}
		waitFor(t, "the turn completed", func() bool { return x.turnState(st.Turn) == "completed" })
		return st.Session, st.Turn
	}
	session, _ := run(map[string]any{"prompt": "first with the beta", "folder_ref": fs[0].Ref, "machine": fs[0].Machine})
	_, turn := run(map[string]any{"prompt": "and then?", "session": session})

	_, raw = x.get("/api/v0/turns/" + turn + "/calls")
	t.Logf("GET /api/v0/turns/{id}/calls: %s", raw)
	var p struct {
		Calls []struct {
			Exchange, Model, Error string
			Status                 int
			ErrorType              string `json:"error_type"`
			RequestID              string `json:"request_id"`
			Changed                json.RawMessage
			ReplayChanged          json.RawMessage `json:"replay_changed"`
		}
	}
	if err := json.Unmarshal(raw, &p); err != nil || len(p.Calls) != 2 {
		t.Fatalf("%v: %s", err, raw)
	}
	const left = `{"announcements_dropped":1,"efforts_dropped":1}`
	if c := p.Calls[0]; c.Status != 400 || c.Error != why || c.ErrorType != "invalid_request_error" || c.RequestID != "req_ofTheBody" ||
		c.Changed != nil || string(c.ReplayChanged) != left {
		t.Errorf("the refused call: %s", raw)
	}
	if c := p.Calls[1]; c.Status != 200 || c.Error != "" || string(c.ReplayChanged) != left ||
		string(c.Changed) != `{"model":{"from":"claude-x","to":"claude-y"},"tools":{"added":["Shell"],"removed":["Bash"]}}` {
		t.Errorf("the call after it: %s", raw)
	}
	var one struct {
		Turn struct {
			FailedCalls json.RawMessage `json:"failed_calls"`
		}
	}
	_, b := x.get("/api/v0/turns/" + turn)
	x0 := p.Calls[0].Exchange
	if want := `[{"error":"` + why + `","status":400,"count":1,"first":"` + x0 + `","last":"` + x0 + `"}]`; json.Unmarshal(b, &one) != nil || string(one.Turn.FailedCalls) != want {
		t.Errorf("failed_calls %s, want %s", one.Turn.FailedCalls, want)
	}
	if _, evs := x.get("/api/v0/sessions/" + session + "/events"); strings.Contains(string(evs), "ofTheHeaderOnly") {
		t.Error("the record holds a header's value")
	}
}
