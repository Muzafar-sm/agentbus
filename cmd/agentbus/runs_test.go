package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/settings/settingstest"
)

func postAPI(t *testing.T, svc *service, tok, path string, body []byte) (int, map[string]any, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", "http://"+svc.addr+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), tok) {
		t.Fatal("the token appeared in a reply")
	}
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return resp.StatusCode, out, string(b)
}

func postRun(t *testing.T, svc *service, tok string, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	return postTurn(t, svc, tok, firstTurnBody(t, svc, tok, body))
}

// postTurn posts a turn body and answers the turn's outcome. POST
// /api/v0/turns answers at once. A 202 whose state is queued and whose ahead
// is absent is only the wait for a runner: under load the built-in runner
// can take longer than a test service's 2s, and that answer says nothing
// yet, not whether the turn runs, nor the runner's refusal. So the body
// carries an idempotency_key (a fresh one unless it names its own), and
// postTurn asks again with it, which answers for the same turn and starts
// no second one, until the reply is anything else. A turn queued behind
// jobs in its workspace's lane (ahead set) is an answer. A test of the
// runner-wait answer itself posts with postAPI.
func postTurn(t *testing.T, svc *service, tok string, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	with := map[string]any{"idempotency_key": testKey(t)}
	for k, v := range body {
		with[k] = v
	}
	b, _ := json.Marshal(with)
	var code int
	var out map[string]any
	var raw string
	waitFor(t, "the turn to leave queued", func() bool {
		code, out, raw = postAPI(t, svc, tok, "/api/v0/turns", b)
		// pending: a message offered to the session's running turn as a note
		// (steer), which waits for that turn like a submitted one.
		waiting := out["state"] == "submitted" || out["state"] == "pending"
		return code != http.StatusAccepted || !waiting || out["ahead"] != nil
	})
	return code, out, raw
}

// testKey is a fresh idempotency_key.
func testKey(t *testing.T) string {
	t.Helper()
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "test-" + hex.EncodeToString(b)
}

// turnSuffix makes a test's turn ids its own: the process sweep stops every
// process of this user that carries an ended turn's id (proctag), so two
// tests that start real processes under one fixed id, in packages run side
// by side or in two gates on one machine, would stop each other's. A test
// adds it to each turn id it starts, and a golden masks it out.
func turnSuffix(t *testing.T) string {
	t.Helper()
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "-u" + hex.EncodeToString(b)
}

// firstTurnBody turns a one-call turn body (a folder, no session) into a turn
// body naming a fresh session, running the 3-call flow (POST /workspaces, POST
// /sessions) first. The turn works in the folder itself; the retired read_only
// is dropped. A body that
// already names a session is a continuation and is left unchanged.
func firstTurnBody(t *testing.T, svc *service, tok string, body map[string]any) map[string]any {
	t.Helper()
	folder, hasFolder := body["folder"].(string)
	if _, hasSession := body["session"]; hasSession || !hasFolder {
		return body
	}
	ws := map[string]any{"folder": folder, "mode": "direct"}
	directAgent(t, svc, body["agent"])
	if m, ok := body["machine"]; ok {
		ws["machine"] = m // the folder's machine, where several are online
	}
	session := newSessionOf(t, svc, tok, ws)
	nb := map[string]any{"session": session}
	for k, v := range body {
		switch k {
		case "folder", "folder_ref", "machine", "connector", "read_only":
			// Workspace fields, or retired turn fields: not a turn's.
		default:
			nb[k] = v
		}
	}
	return nb
}

// directAgent makes the saved agent named agent Direct, for a test that runs
// it in a workspace that works in the folder as it is. Since 0.6.15 a
// session's turns are held to its agent's mode, and an agent with none is
// Copy; the tests written before that ran any agent anywhere, as a Direct
// agent still does. A harness named alone, or no saved agents, is left as is.
func directAgent(t *testing.T, svc *service, agent any) {
	t.Helper()
	id, _ := agent.(string)
	if id == "" || svc.saved == nil {
		return
	}
	a, err := svc.saved.Get(ids.AgentID(id))
	if err != nil || a.Mode == settings.ModeDirect {
		return
	}
	desc := a.Description
	if _, err := svc.saved.Update(a.ID, agents.Fields{Name: a.Name, Description: &desc, Harness: a.Harness, Access: a.Access,
		Model: a.Model, KeyEnv: a.KeyEnv, Mode: settings.ModeDirect}); err != nil {
		t.Fatal(err)
	}
}

// newWorkspaceSession creates a workspace that is folder itself and a
// session in it, returning the session id. A first turn now names a session;
// its folder and mode are the workspace's, set by the 3-call flow (POST
// /api/v0/workspaces, POST /api/v0/sessions, then POST /api/v0/turns). A test
// that runs several turns reuses the one session id for each.
func newWorkspaceSession(t *testing.T, svc *service, tok, folder string) string {
	t.Helper()
	return newSessionOf(t, svc, tok, map[string]any{"folder": folder, "mode": "direct"})
}

// newWorkspaceOf creates a workspace from wsBody (folder, or folder_ref +
// connector, plus sandbox) and returns its id, for a test whose workspace is
// not a plain local folder.
//
// A typed folder is checked on its machine first: the request answers 202
// with the check, and the workspace is made once the folder is registered.
// So the body carries an idempotency_key, and the request is sent again
// with it until it answers the workspace (201), as a client does; a machine
// not online yet (503, the built-in runner starting) is waited for too.
func newWorkspaceOf(t *testing.T, svc *service, tok string, wsBody map[string]any) string {
	t.Helper()
	code, out, raw := postWorkspace(t, svc, tok, wsBody)
	ws, _ := out["workspace"].(string)
	if code != http.StatusCreated || ws == "" {
		t.Fatalf("POST /api/v0/workspaces %v: %d %s", wsBody, code, raw)
	}
	return ws
}

// postWorkspace posts a workspace body with an idempotency_key (a fresh one
// unless it names its own), again until the answer is not 202 (the check
// of a typed folder) or 503 (no machine online yet), and answers the last.
func postWorkspace(t *testing.T, svc *service, tok string, wsBody map[string]any) (int, map[string]any, string) {
	t.Helper()
	with := map[string]any{"idempotency_key": testKey(t)}
	for k, v := range wsBody {
		with[k] = v
	}
	b, _ := json.Marshal(with)
	var code int
	var out map[string]any
	var raw string
	waitFor(t, "the workspace made", func() bool {
		code, out, raw = postAPI(t, svc, tok, "/api/v0/workspaces", b)
		return code != http.StatusAccepted && code != http.StatusServiceUnavailable
	})
	return code, out, raw
}

// newSessionOf creates a workspace from wsBody and a session in it, returning
// the session id.
func newSessionOf(t *testing.T, svc *service, tok string, wsBody map[string]any) string {
	t.Helper()
	ws := newWorkspaceOf(t, svc, tok, wsBody)
	b, _ := json.Marshal(map[string]any{"workspace": ws})
	code, out, raw := postAPI(t, svc, tok, "/api/v0/sessions", b)
	sess, _ := out["session"].(string)
	if code != http.StatusCreated || sess == "" {
		t.Fatalf("POST /api/v0/sessions in %s: %d %s", ws, code, raw)
	}
	return sess
}

// An agent whose program is not on the service's PATH is refused with 400, a
// reply that names the agent and how to install it, a line in service.log,
// and nothing stored in the session's record (turn.ended is control's
// reactor trigger, keyed on the turn and session-less, so it is not a session
// event). Neither the reply nor the log quotes PATH.
func TestRunMissingAgentIsRefused(t *testing.T) {
	t.Parallel()
	const mark = "/Users/PATH-MARK/bin"
	for _, tc := range []struct{ agent, product string }{
		{"claude", "Install Claude Code (curl -fsSL https://claude.ai/install.sh | bash) and run claude once to sign in"},
		{"codex", "Install the Codex CLI (npm install -g @openai/codex) and run codex once to sign in"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			ownEnv(t).Setenv("PATH", mark+":"+os.Getenv("PATH"))
			ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
			ownEnv(t).Setenv("OPENAI_BASE_URL", "")
			home := t.TempDir()
			loginFake(t)
			svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL(upstream),
				chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, getenv: ownEnv(t).Getenv,
				lookPath: func(string) (string, error) { return "", exec.ErrNotFound }})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(svc.stop)
			tok := readToken(t, home)
			sess := newWorkspaceSession(t, svc, tok, t.TempDir())
			code, out, raw := postRun(t, svc, tok, map[string]any{"session": sess, "agent": tc.agent, "prompt": "hi"})
			msg, _ := out["error"].(string)
			if code != http.StatusBadRequest ||
				!strings.HasPrefix(msg, "agent "+tc.agent+" cannot start: the program "+tc.agent+" is not on the service's PATH.") ||
				!strings.Contains(msg, tc.product) || strings.Contains(raw, "PATH-MARK") {
				t.Fatalf("%d %s, want 400 naming the agent, its program and how to install it", code, raw)
			}
			// The refused turn stores nothing in its session's record but the
			// agent it asked for, which the session's first turn on an agent
			// gives it: the session.created and the session.agent remain.
			if evs := storedEvents(t, svc.store); len(evs) != 2 || evs[0].Kind != "session.created" || evs[1].Kind != "session.agent" {
				t.Fatalf("events %+v, want only the session.created and session.agent", evs)
			}
			log := waitLog(t, home, "run.refused agent="+tc.agent+" program="+tc.agent+" reason=not_on_path")
			if strings.Contains(log, "PATH-MARK") {
				t.Fatalf("service.log quotes PATH:\n%s", log)
			}
		})
	}
}

// A run whose child cannot start (an executable whose interpreter is missing
// passes lookup but fails to start) left its session registered with no
// closing event. run.started is written before the child starts, so it
// must be closed, with the reason.
func TestRunThatCannotStartIsClosed(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	bad := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bad, []byte("#!/nonexistent/interpreter\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL(upstream),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, getenv: ownEnv(t).Getenv,
		lookPath: func(string) (string, error) { return bad, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	tok := readToken(t, home)
	// Direct: in a Copy workspace the wall's launcher is the child that
	// starts, and the harness's failure ends the turn when it exits.
	sess := newWorkspaceSession(t, svc, tok, t.TempDir())
	code, _, _ := postRun(t, svc, tok, map[string]any{"session": sess, "agent": "claude", "prompt": "hi"})
	if code < 500 {
		t.Fatalf("status %d, want a server error for a child that cannot start", code)
	}
	evs := storedEvents(t, svc.store)
	if len(evs) != 6 || evs[0].Kind != "session.created" || evs[1].Kind != "session.agent" || evs[2].Kind != "run.started" || evs[3].Kind != "turn.started" || evs[4].Kind != "context.added" ||
		evs[5].Kind != "run.ended" || evs[2].Hold == "" || evs[5].Hold != evs[2].Hold || evs[5].Error == "" {
		t.Fatalf("events %+v, want session.created, session.agent, run.started, turn.started, context.added, then its run.ended with the reason", evs)
	}
	if snap, err := svc.store.Snapshot(); err != nil || len(snap.Sessions) != 1 || snap.Sessions[0].Open {
		t.Fatalf("snapshot %+v, %v; want one closed session", snap.Sessions, err)
	}
}

// seedPolicy stores values, the changed keys as a JSON object by dotted name,
// in the settings database of home, a data folder no service has started on
// yet.
func seedPolicy(t *testing.T, home, values string) {
	t.Helper()
	db, err := settings.Open(home, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settingstest.Set(t, filepath.Join(home, settings.DBFile), values)
}
