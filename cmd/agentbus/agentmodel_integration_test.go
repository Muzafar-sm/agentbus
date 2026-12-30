//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/store"
)

// A session's turns run on its agent as the agent is at each turn (0.6.14):
// editing the agent's model moves the session's next turn to the new model,
// and own replay still gives that turn the session's history. One test per
// replay format: Claude, Codex and OpenCode.

// recordingUpstream is a vendor that answers every request with reply and
// keeps each request's body.
func recordingUpstream(t *testing.T, reply string) (*httptest.Server, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), bodies...)
	}
}

// saveAgentModel saves an agent through the API and answers its id.
func saveAgentModel(t *testing.T, svc *service, tok string, fields map[string]any) string {
	t.Helper()
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", fields)
	id, _ := ag["id"].(string)
	if code != http.StatusCreated || id == "" {
		t.Fatalf("save agent: %d %v", code, ag)
	}
	return id
}

// setAgentModel edits the agent's model, keeping its other fields.
func setAgentModel(t *testing.T, svc *service, tok, id string, fields map[string]any, model string) {
	t.Helper()
	with := map[string]any{"model": model}
	for k, v := range fields {
		if k != "model" {
			with[k] = v
		}
	}
	if code, out := sendAPI(t, svc, tok, "PUT", "/api/v0/agents/"+id, with); code != http.StatusOK || out["model"] != model {
		t.Fatalf("edit agent: %d %v", code, out)
	}
}

// nextTurnNamingNoAgent posts the session's next turn without an agent, as a
// client that leaves the brain to the session's agent does, and waits for it
// to close.
func nextTurnNamingNoAgent(t *testing.T, svc *service, tok, session, prompt string) string {
	t.Helper()
	code, out, raw := postTurn(t, svc, tok, map[string]any{"session": session, "prompt": prompt})
	if code != http.StatusAccepted {
		t.Fatalf("next turn: %d %s", code, raw)
	}
	waitClosedN(t, svc, session, 2)
	return out["turn"].(string)
}

// startedOf is a turn's turn.started: its model, agent, continuity and
// replay_from.
func startedOf(t *testing.T, svc *service, session, turn string) (model, agent, continuity, from string) {
	t.Helper()
	recs, err := svc.store.After(0, store.Filter{Session: session, Only: true}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, rec := range recs {
		var e struct {
			Kind, Turn, Model, Continuity string
			AgentID                       string `json:"agent_id"`
			ReplayFrom                    string `json:"replay_from"`
		}
		json.Unmarshal(rec.Data, &e)
		if e.Kind == "turn.started" && e.Turn == turn {
			return e.Model, e.AgentID, e.Continuity, e.ReplayFrom
		}
	}
	t.Fatalf("no turn.started of %s", turn)
	return
}

func firstTurnOf(t *testing.T, svc *service, session string) string {
	t.Helper()
	for _, e := range turnEvents(t, svc.store, session) {
		if e.Kind == "turn.started" {
			return e.Turn
		}
	}
	t.Fatalf("no turn in %s", session)
	return ""
}

// checkNewModel checks the second turn ran on the agent's new model, by own
// replay from the first turn, and that the harness was started with it:
// claude and codex take it in --model, opencode in its config.
func checkNewModel(t *testing.T, svc *service, session, first, second, agent, model string, r fakeReport) {
	t.Helper()
	m, a, c, from := startedOf(t, svc, session, second)
	if m != model || a != agent || c != "replay" || from != first {
		t.Errorf("turn 2 ran model %q agent %q continuity %q replay_from %q, want %q, %q, replay from %q", m, a, c, from, model, agent, first)
	}
	// Only what AgentBus hands the harness: its arguments, and opencode's
	// config, never the fake's own variables (which hold the request body).
	got := strings.Join(r.Args, " ")
	if cfg, ok := envValue(r.Env, "OPENCODE_CONFIG_CONTENT"); ok {
		var c struct{ Model string }
		if err := json.Unmarshal([]byte(cfg), &c); err != nil {
			t.Fatal(err)
		}
		got += " config model " + c.Model
	}
	if !strings.Contains(got, "--model "+model) && !strings.HasSuffix(got, "config model agentbus_openrouter/"+model) {
		t.Errorf("turn 2 was not started on %s: %s", model, got)
	}
}

func TestAgentModelChangeKeepsClaudeHistory(t *testing.T) {
	t.Parallel()
	upstream, bodies := recordingUpstream(t, streamedReply)
	home := t.TempDir()
	svc := runServiceWith(t, home, nil, 0, upstream.URL, false)
	tok := readToken(t, home)
	fields := map[string]any{"mode": "direct", "box": "none", "name": "Chief", "harness": "claude", "access": "subscription", "model": "claude-x"}
	agent := saveAgentModel(t, svc, tok, fields)

	ownEnv(t).Setenv("ABTEST_FAKE_BODY", freshClaudeBody("one"))
	session, _ := startRun(t, svc, tok, agent, claudeResultA)
	first := firstTurnOf(t, svc, session)
	setAgentModel(t, svc, tok, agent, fields, "claude-y")

	report := t.TempDir() + "/report"
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	// The harness asks for the model it was started with.
	ownEnv(t).Setenv("ABTEST_FAKE_BODY", strings.Replace(freshClaudeBody("which word?"), `"model":"claude-x"`, `"model":"claude-y"`, 1))
	second := nextTurnNamingNoAgent(t, svc, tok, session, "which word?")
	checkNewModel(t, svc, session, first, second, agent, "claude-y", readReport(t, report))

	sent := bodies()
	if len(sent) != 2 {
		t.Fatalf("upstream got %d requests, want 2", len(sent))
	}
	var req struct {
		Model    string
		Messages []json.RawMessage
	}
	if err := json.Unmarshal([]byte(sent[1]), &req); err != nil {
		t.Fatal(err)
	}
	var fresh struct{ Messages []json.RawMessage }
	json.Unmarshal([]byte(freshClaudeBody("one")), &fresh)
	want := []string{
		string(fresh.Messages[0]),
		`{"role":"system","content":"# Environment\nenv\n\nToday's date is d."}`,
		`{"role":"assistant","content":[{"type":"text","text":"Noted: kiwi.","cache_control":{"type":"ephemeral"}}]}`,
		`{"role":"user","content":"which word?"}`,
	}
	var got []string
	for _, m := range req.Messages {
		got = append(got, string(m))
	}
	if req.Model != "claude-y" || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("turn 2 sent model %q\n%s\nwant claude-y with\n%s", req.Model, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestAgentModelChangeKeepsCodexHistory(t *testing.T) {
	t.Parallel()
	const th1, th2 = "019a0000-0000-7000-8000-0000000000d1", "019a0000-0000-7000-8000-0000000000d2"
	chatgpt, bodies := recordingUpstream(t, codexStream)
	home := t.TempDir()
	svc := runServiceVendors(t, home, nil, 0, "http://127.0.0.1:1", chatgpt.URL, false)
	tok := readToken(t, home)
	fields := map[string]any{"mode": "direct", "box": "none", "name": "Builder", "harness": "codex", "access": "subscription", "model": "gpt-x"}
	agent := saveAgentModel(t, svc, tok, fields)

	ownEnv(t).Setenv("ABTEST_FAKE_CODEX_BODY", freshCodexBody(th1, "one"))
	ownEnv(t).Setenv("ABTEST_FAKE_THREAD", th1)
	session, _ := startRun(t, svc, tok, agent, codexEventsA)
	first := firstTurnOf(t, svc, session)
	setAgentModel(t, svc, tok, agent, fields, "gpt-y")

	ownEnv(t).Setenv("ABTEST_FAKE_CODEX_BODY", strings.Replace(freshCodexBody(th2, "next"), `"model":"gpt-x"`, `"model":"gpt-y"`, 1))
	ownEnv(t).Setenv("ABTEST_FAKE_THREAD", th2)
	report := t.TempDir() + "/report"
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	second := nextTurnNamingNoAgent(t, svc, tok, session, "next")
	checkNewModel(t, svc, session, first, second, agent, "gpt-y", readReport(t, report))

	sent := bodies()
	if len(sent) != 2 {
		t.Fatalf("%d calls reached chatgpt.com, want 2", len(sent))
	}
	var req struct {
		Model string            `json:"model"`
		Input []json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal([]byte(sent[1]), &req); err != nil {
		t.Fatal(err)
	}
	var one struct {
		Input []json.RawMessage `json:"input"`
	}
	json.Unmarshal([]byte(sent[0]), &one)
	// Turn 1's three items and its reply, then the new prompt. Its
	// reasoning item goes: its encrypted content is readable only by the
	// model that wrote it.
	if req.Model != "gpt-y" || len(req.Input) != 5 || string(req.Input[0]) != string(one.Input[0]) ||
		strings.Contains(sent[1], `"encrypted_content"`) || !strings.Contains(string(req.Input[3]), `"ok"`) ||
		!strings.Contains(string(req.Input[4]), `"next"`) {
		t.Errorf("turn 2 sent model %q and %d items: %s", req.Model, len(req.Input), sent[1])
	}
}

func TestAgentModelChangeKeepsOpencodeHistory(t *testing.T) {
	t.Parallel()
	upstream, bodies := recordingUpstream(t, opencodeStreamedReply)
	home := t.TempDir()
	svc := openRouterServiceReplay(t, home, upstream.URL+"/api")
	tok := readToken(t, home)
	fields := map[string]any{"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode", "access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"}
	agent := saveAgentModel(t, svc, tok, fields)

	ownEnv(t).Setenv("ABTEST_FAKE_OPENCODE_BODY", freshOpencodeBody("one"))
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": agent, "folder": t.TempDir(), "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("turn 1: %d %s", code, raw)
	}
	session := out["session"].(string)
	waitClosed(t, svc.store, session)
	first := firstTurnOf(t, svc, session)
	setAgentModel(t, svc, tok, agent, fields, "z-ai/glm-5.4")

	report := t.TempDir() + "/report"
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_OPENCODE_BODY", strings.Replace(freshOpencodeBody("which word?"), `"model":"z-ai/glm-5.3-flash"`, `"model":"z-ai/glm-5.4"`, 1))
	second := nextTurnNamingNoAgent(t, svc, tok, session, "which word?")
	checkNewModel(t, svc, session, first, second, agent, "z-ai/glm-5.4", readReport(t, report))

	sent := bodies()
	if len(sent) != 2 {
		t.Fatalf("upstream got %d requests, want 2", len(sent))
	}
	var req struct {
		Model    string
		Messages []json.RawMessage
	}
	if err := json.Unmarshal([]byte(sent[1]), &req); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"role":"system","content":"You are opencode."}`,
		`{"role":"user","content":"one"}`,
		`{"role":"assistant","content":"Noted: kiwi."}`,
		`{"role":"user","content":"which word?"}`,
	}
	var got []string
	for _, m := range req.Messages {
		got = append(got, string(m))
	}
	if req.Model != "z-ai/glm-5.4" || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("turn 2 sent model %q\n%s\nwant z-ai/glm-5.4 with\n%s", req.Model, strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
