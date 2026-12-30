//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/store"
)

// newestStarted is the turn.started of the session's newest turn.
func newestStarted(t *testing.T, st *store.Store, session string) map[string]any {
	t.Helper()
	recs, err := st.After(0, store.Filter{Session: session, Only: true}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var last map[string]any
	for _, rec := range recs {
		var e map[string]any
		json.Unmarshal(rec.Data, &e)
		if e["kind"] == "turn.started" {
			last = e
		}
	}
	return last
}

// A session's agent may change between its messages: editing it moves the
// session's next turn to its new harness, access and model, in the session's
// folder (0.6.14: a session has one agent, so a switch is an edit of it). On
// the same harness the turn continues the session (by resume here, replay
// being off), with the agent's new access; on another harness it starts
// fresh with the earlier turns as text in front of the person's words, and
// its turn.started keeps both apart. A resume id of another harness is never
// used: that turn gets the transcript too. The record names each turn's
// harness, and every turn names the session's agent.
func TestSwitchAgentPerMessage(t *testing.T) {
	t.Parallel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"x","content":[{"type":"text","text":"forty-two"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	defer up.Close()
	home := t.TempDir()
	svc := openRouterService(t, home, up.URL+"/api")
	tok := readToken(t, home)
	routed := map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"}
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", routed)
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	ds := ag["id"].(string)
	edit := func(fields map[string]any) {
		t.Helper()
		if code, out := sendAPI(t, svc, tok, "PUT", "/api/v0/agents/"+ds, fields); code != http.StatusOK {
			t.Fatalf("edit: %d %v", code, out)
		}
	}
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","session_id":"sess-1"}`+"\n")
	folder := t.TempDir()

	// Turn 1: Claude Code on OpenRouter, one model call.
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ds, "folder": folder, "prompt": "first question"})
	if code != http.StatusAccepted {
		t.Fatalf("turn 1: %d %s", code, raw)
	}
	session := out["session"].(string)
	waitClosedN(t, svc, session, 1)
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "")

	// Each next turn names no agent: it runs on the session's.
	next := func(n int, body map[string]any) (fakeReport, map[string]any) {
		t.Helper()
		os.Remove(report)
		if code, _, raw := postTurn(t, svc, tok, map[string]any{"session": session, "prompt": body["prompt"], "model": body["model"]}); code != http.StatusAccepted {
			t.Fatalf("turn %d: %d %s", n, code, raw)
		}
		waitClosedN(t, svc, session, n)
		return readReport(t, report), newestStarted(t, svc.store, session)
	}
	real := func(p string) string { r, _ := filepath.EvalSymlinks(p); return r }

	// Turn 2: the same harness, now on its subscription. It resumes the
	// session, with no OpenRouter key.
	edit(map[string]any{"name": "DeepSeek", "harness": "claude", "access": "subscription"})
	r, ts := next(2, map[string]any{"prompt": "second"})
	args := strings.Join(r.Args, " ")
	if !strings.Contains(args, "--resume sess-1") || !strings.HasSuffix(args, "-- second") || real(r.Cwd) != real(folder) {
		t.Errorf("turn 2 args %q in %s", args, r.Cwd)
	}
	if v, ok := envValue(r.Env, "ANTHROPIC_AUTH_TOKEN"); ok && v != "" {
		t.Error("turn 2 on the subscription still got the OpenRouter key")
	}
	if ts["agent"] != "claude" || ts["agent_id"] != ds || ts["access"] != "subscription" || ts["continuity"] != "resume" || ts["context"] != nil {
		t.Errorf("turn 2 started %v", ts)
	}

	// Turn 3: another harness. A fresh codex, the earlier turns as text.
	edit(map[string]any{"name": "DeepSeek", "harness": "codex", "access": "subscription"})
	r, ts = next(3, map[string]any{"prompt": "third"})
	args = strings.Join(r.Args, " ")
	last := r.Args[len(r.Args)-1]
	if !strings.Contains(args, "exec") || strings.Contains(args, "resume") || real(r.Cwd) != real(folder) {
		t.Errorf("turn 3 args %q in %s", args, r.Cwd)
	}
	for _, s := range []string{"[AgentBus: this conversation started before you joined it.", "first question", "forty-two", "second"} {
		if !strings.Contains(last, s) {
			t.Errorf("turn 3's prompt lacks %q:\n%s", s, last)
		}
	}
	if !strings.HasSuffix(last, "follows.]\n\nthird") {
		t.Errorf("turn 3's prompt does not end with the person's words: %q", last[max(0, len(last)-80):])
	}
	if ts["agent"] != "codex" || ts["agent_id"] != ds || ts["continuity"] != "transcript" || ts["text"] != "third" ||
		ts["context"] != strings.TrimSuffix(last, "third") {
		t.Errorf("turn 3 started %v", ts)
	}

	// Turn 4: the agent unchanged, so codex again. The only resume id is
	// claude's, so it gets the transcript too.
	r, ts = next(4, map[string]any{"prompt": "fourth"})
	args = strings.Join(r.Args, " ")
	if !strings.Contains(args, "exec") || strings.Contains(args, "resume") || !strings.Contains(r.Args[len(r.Args)-1], "third") {
		t.Errorf("turn 4 args %q", args)
	}
	if ts["agent"] != "codex" || ts["continuity"] != "transcript" {
		t.Errorf("turn 4 started %v", ts)
	}

	// The model: a model sent is that turn's only, and a turn that sends
	// none runs with the agent's model as it is now, here none, so the
	// harness's default.
	edit(map[string]any{"name": "DeepSeek", "harness": "claude", "access": "subscription"})
	r, _ = next(5, map[string]any{"model": "haiku", "prompt": "fifth"})
	if !strings.Contains(strings.Join(r.Args, " "), "--model haiku") {
		t.Errorf("turn 5 args %q", r.Args)
	}
	r, ts = next(6, map[string]any{"prompt": "sixth"})
	if strings.Contains(strings.Join(r.Args, " "), "--model") || ts["model"] != nil {
		t.Errorf("turn 6 args %q, started %v, want the agent's own default", r.Args, ts)
	}

	// The record: each turn the harness it ran, and the session's agent.
	var list struct {
		Turns []struct {
			AgentID string `json:"agent_id"`
			Agent   string `json:"agent"`
		} `json:"turns"`
	}
	if code := callAPI(t, svc, tok, "GET", "/api/v0/turns?session="+session, nil, &list); code != http.StatusOK || len(list.Turns) != 6 ||
		list.Turns[0].Agent != "claude" || list.Turns[2].Agent != "codex" || list.Turns[3].Agent != "codex" || list.Turns[5].Agent != "claude" {
		t.Errorf("turns %d %+v", code, list.Turns)
	}
	for _, tr := range list.Turns {
		if tr.AgentID != ds {
			t.Errorf("a turn names agent %q, want the session's %q", tr.AgentID, ds)
		}
	}
}
