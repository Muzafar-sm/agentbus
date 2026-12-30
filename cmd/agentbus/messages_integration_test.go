//go:build integration

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	engine "github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// Vendor output shapes, as the real agents print them.
const (
	// claude -p --output-format json (Claude Code 2.1.318): one result object.
	// The reply text holds a decoy id, which must not be taken.
	claudeResultA = `{"type":"result","subtype":"success","is_error":false,"result":"REPLY-TEXT-ONE {\"type\":\"result\",\"session_id\":\"decoy\"}","session_id":"11111111-2222-3333-4444-555555555555","total_cost_usd":0.01}` + "\n"
	claudeResultB = `{"type":"result","subtype":"success","is_error":false,"result":"REPLY-TEXT-TWO","session_id":"66666666-7777-8888-9999-000000000000"}` + "\n"
	// codex exec --json (codex-cli 0.164.0, 2026-11-05): thread.started first.
	codexEventsA = `{"type":"thread.started","thread_id":"01a1ac2b-e655-7e32-8970-e75cb41c20ee"}` + "\n" +
		`{"type":"turn.started"}` + "\n" +
		`{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"REPLY-TEXT-CODEX"}}` + "\n" +
		`{"type":"thread.started","thread_id":"not-the-first"}` + "\n"
)

const (
	idA      = "11111111-2222-3333-4444-555555555555"
	idB      = "66666666-7777-8888-9999-000000000000"
	codexIDA = "01a1ac2b-e655-7e32-8970-e75cb41c20ee"
)

func getAPI(t *testing.T, svc *service, tok, path string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest("GET", "http://"+svc.addr+path, nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// postMessage starts a session's next turn: POST /api/v0/turns with session.
// Every turn names its agent: without one in body, it sends the agent of
// the session's latest turn, as the cockpit's box starts with.
func postMessage(t *testing.T, svc *service, tok, session string, body map[string]any) (int, map[string]any, string) {
	t.Helper()
	return postTurn(t, svc, tok, messageBody(t, svc, session, body))
}

// messageBody is postMessage's turn body: body in session, with the agent of
// the session's latest turn when body names none.
func messageBody(t *testing.T, svc *service, session string, body map[string]any) map[string]any {
	t.Helper()
	with := map[string]any{"session": session}
	if _, named := body["agent"]; !named {
		with["agent"] = lastAgent(t, svc, session)
	}
	for k, v := range body {
		with[k] = v
	}
	return with
}

// postRunning posts the turn body (postTurn) and returns the reply of a turn
// that started: 202, with session and turn, and as base_url the turn's
// gateway, on the built-in runner (turnBase). Any other reply fails the test
// with the reply as sent and what the record holds of the turn, never a panic
// on a missing field.
//
// Started is the turn's state working, or its turn.started in control's
// record: an agent that exits at once can end its turn between two of
// postTurn's reads, so the reply after it left queued may already say how it
// ended (CI, 2026-12-10: 202 "failed" for a fake agent that exits 3). A test
// that needs the turn still running holds its agent (ABTEST_FAKE_WAIT).
func postRunning(t *testing.T, svc *service, tok string, body map[string]any) (map[string]any, string) {
	t.Helper()
	code, out, raw := postTurn(t, svc, tok, body)
	s, _ := out["session"].(string)
	tu, _ := out["turn"].(string)
	if code != http.StatusAccepted || (out["state"] != "working" && !startedOnControl(t, svc.store, s, tu)) {
		t.Fatalf("turn: %d %s, want 202 and the turn started; its record: %q", code, strings.TrimSpace(raw), turnRecord(t, svc.store, s, tu))
	}
	for _, f := range []string{"session", "turn"} {
		if s, _ := out[f].(string); s == "" {
			t.Fatalf("turn reply without %s: %s", f, raw)
		}
	}
	if out["base_url"] != nil {
		t.Fatalf("control's reply names a gateway, which runs on the runner: %s", raw)
	}
	out["base_url"] = turnBase(t, svc, out["session"].(string), out["turn"].(string))
	return out, raw
}

// turnBase is a turn's gateway address, as its agent is given it: on up's
// built-in runner, which serves its agents' gateway (builtin.go).
func turnBase(t *testing.T, svc *service, session, turn string) string {
	t.Helper()
	if svc.inRunner == nil {
		t.Fatal("no built-in runner in this process")
	}
	return "http://" + svc.inRunner.addr + "/s/" + session + "/t/" + turn
}

// postRunRunning is postRun, returning once the turn runs (postRunning).
func postRunRunning(t *testing.T, svc *service, tok string, body map[string]any) (map[string]any, string) {
	t.Helper()
	return postRunning(t, svc, tok, firstTurnBody(t, svc, tok, body))
}

// lastAgent is the agent of session's latest turn, as the record holds it:
// its saved agent, or its harness.
func lastAgent(t *testing.T, svc *service, session string) string {
	t.Helper()
	c, err := svc.store.Continuation(session)
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentID != "" {
		return string(c.AgentID)
	}
	return c.Harness
}

// snapSession is one session of GET /api/v0/sessions, read over HTTP.
func snapSession(t *testing.T, svc *service, tok, id string) map[string]any {
	t.Helper()
	code, raw := getAPI(t, svc, tok, "/api/v0/sessions")
	if code != http.StatusOK {
		t.Fatalf("snapshot %d %s", code, raw)
	}
	var snap struct {
		Sessions []map[string]any `json:"sessions"`
	}
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		t.Fatal(err)
	}
	for _, s := range snap.Sessions {
		if s["id"] == id {
			return s
		}
	}
	t.Fatalf("session %s not in snapshot %s", id, raw)
	return nil
}

func closedEvents(evs []runEvent) []runEvent {
	var out []runEvent
	for _, e := range evs {
		if e.Kind == "run.ended" {
			out = append(out, e)
		}
	}
	return out
}

func waitClosedN(t *testing.T, svc *service, session string, n int) []runEvent {
	t.Helper()
	var c []runEvent
	waitFor(t, "run.ended", func() bool { c = closedEvents(runEvents(t, svc.store, session)); return len(c) >= n })
	return c
}

// startRun runs agent with the fake printing stdout, waits for its record
// and job to end, and returns the session id and base URL. The fake waits for
// a release until the reply says running: one that exits at once can end its
// turn between two of postTurn's polls, and the reply then says finished.
func startRun(t *testing.T, svc *service, tok, agent, stdout string) (string, string) {
	t.Helper()
	return startRunIn(t, svc, tok, agent, stdout)
}

func startRunIn(t *testing.T, svc *service, tok, agent, stdout string) (string, string) {
	t.Helper()
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", stdout)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	release := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	out, _ := postRunRunning(t, svc, tok, map[string]any{"agent": agent, "folder": t.TempDir(), "prompt": "one"})
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")
	id := out["session"].(string)
	waitClosed(t, svc.store, id)
	// run.ended can arrive while the runner's job still holds the workspace.
	// A later turn's ahead counts that job until the public state is completed.
	waitFor(t, "the seed turn's job to end", func() bool {
		code, raw := getAPI(t, svc, tok, "/api/v0/turns/"+out["turn"].(string))
		var reply struct {
			Turn struct {
				State string `json:"state"`
			} `json:"turn"`
		}
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &reply) != nil {
			return false
		}
		if reply.Turn.State == "failed" || reply.Turn.State == "canceled" {
			t.Fatalf("seed turn: %s, want completed", raw)
		}
		return reply.Turn.State == "completed"
	})
	return id, out["base_url"].(string)
}

func TestHarnessesListsFoundVersionsAndSignIn(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("ABTEST_FAKE_VERSION", "2.1.318 (Claude Code)")
	ownEnv(t).Setenv("ABTEST_FAKE_AUTH_EXIT", "0")
	home := t.TempDir()
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf,
		lookPath: func(name string) (string, error) {
			if name == "claude" {
				return self, nil
			}
			return "", errors.New("not found")
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	tok := readToken(t, home)

	code, raw := getAPI(t, svc, tok, "/api/v0/harnesses")
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, raw)
	}
	var got struct {
		Harnesses []struct {
			Name     string `json:"name"`
			Found    bool   `json:"found"`
			Version  string `json:"version"`
			SignedIn *bool  `json:"signed_in"`
			Disabled bool   `json:"disabled"`
			Access   []struct {
				Kind     string `json:"kind"`
				Disabled bool   `json:"disabled"`
			} `json:"access"`
		} `json:"harnesses"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil || len(got.Harnesses) != 5 {
		t.Fatalf("got %s (%v)", raw, err)
	}
	cl, cx, ag, oc, sh := got.Harnesses[0], got.Harnesses[1], got.Harnesses[2], got.Harnesses[3], got.Harnesses[4]
	// The shell has no model: found at its own program, never on PATH, with
	// access none only.
	if sh.Name != "shell" || !sh.Found || sh.SignedIn != nil || len(sh.Access) != 1 || sh.Access[0].Kind != "none" {
		t.Errorf("shell: %+v", sh)
	}
	// agy is not found here: signed_in is left out.
	if ag.Name != "agy" || ag.Found || ag.SignedIn != nil || len(ag.Access) != 3 || ag.Access[0].Disabled || !ag.Access[1].Disabled || ag.Access[2].Disabled {
		t.Errorf("agy: %+v", ag)
	}
	if cl.Name != "claude" || !cl.Found || cl.Version != "2.1.318" || cl.SignedIn == nil || !*cl.SignedIn {
		t.Errorf("claude: %+v", cl)
	}
	if cx.Name != "codex" || cx.Found || cx.Version != "" || cx.SignedIn != nil {
		t.Errorf("codex: %+v", cx)
	}
	// opencode runs on an OpenRouter key or a provider's (xai): its own
	// sign-in is listed, disabled.
	if oc.Name != "opencode" || oc.Disabled || oc.Found || oc.SignedIn != nil || len(oc.Access) != 3 ||
		oc.Access[0].Kind != "subscription" || !oc.Access[0].Disabled || oc.Access[1].Kind != "openrouter" || oc.Access[1].Disabled ||
		oc.Access[2].Kind != "xai" || oc.Access[2].Disabled {
		t.Errorf("opencode: %+v", oc)
	}
	if len(cl.Access) != 3 || cl.Access[0].Kind != "subscription" || cl.Access[1].Kind != "openrouter" ||
		cl.Access[2].Kind != "api" || cl.Access[2].Disabled || cl.Access[0].Disabled || cl.Access[1].Disabled {
		t.Errorf("claude access: %+v", cl.Access)
	}
	if strings.Contains(raw, self) || strings.Contains(raw, "example.com") {
		t.Fatal("a path or the status output reached the reply")
	}
	// Kept for a minute: a changed version is not seen yet.
	ownEnv(t).Setenv("ABTEST_FAKE_VERSION", "codex-cli 9.9.9")
	if _, raw2 := getAPI(t, svc, tok, "/api/v0/harnesses"); raw2 != raw {
		t.Fatalf("not cached: %s", raw2)
	}
}

func TestRunStoresResumeIDAndNothingElseFromStdout(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	for _, tc := range []struct{ agent, stdout, want string }{
		// A noise line first, and a line of another type with its own
		// session_id after the result. These turns run in no box, so claude
		// saves its session (in one it saves none: the test below).
		{"claude", "warming up\n" + claudeResultA + `{"type":"assistant","session_id":"not-the-result"}` + "\n", idA},
		{"codex", codexEventsA, codexIDA},
		{"claude", "no json here\n", ""},
		// The result's id must be shaped like an id.
		{"claude", `{"type":"result","session_id":"--dangerously-skip-permissions"}` + "\n", ""},
	} {
		id, _ := startRun(t, svc, tok, tc.agent, tc.stdout)
		c := closedEvent(runEvents(t, svc.store, id))
		if c.ResumeID != tc.want {
			t.Errorf("%s: resume_id %q, want %q", tc.agent, c.ResumeID, tc.want)
		}
	}
	recs, err := svc.store.After(0, store.Filter{}, 100000)
	if err != nil || len(recs) == 0 {
		t.Fatal(err)
	}
	for _, r := range recs {
		d := string(r.Data)
		if strings.Contains(d, "REPLY-TEXT") || strings.Contains(d, "decoy") || strings.Contains(d, "warming") ||
			strings.Contains(d, "total_cost_usd") || strings.Contains(d, "not-the-") {
			t.Fatalf("stdout beyond the id was stored: %s", r.Data)
		}
	}
}

func TestRunWithSessionRunsNextTurnInSameSession(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	boxed := map[string]string{}
	for _, h := range []string{"claude", "codex"} {
		code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "name": "Boxed " + h, "harness": h, "access": "subscription"})
		if code != http.StatusCreated {
			t.Fatalf("save the boxed %s: %d %v", h, code, ag)
		}
		boxed[h] = ag["id"].(string)
	}
	for _, tc := range []struct {
		agent, first, firstID string
		readOnly              any
		model                 string
		want                  string // BASE is the session's base URL, ID the first resume id
	}{
		// In the box: no permission rules, so the tool server is on and
		// subagents are allowed, and each harness's own sandbox is off inside
		// AgentBus's wall.
		{"claude", claudeResultA, idA, nil, "haiku",
			"--settings SETTINGS -p --output-format json --permission-mode bypassPermissions --no-session-persistence --append-system-prompt HINT --allowedTools EDIT,Bash,mcp__agentbus --mcp-config MCP --no-chrome --disallowedTools PROTECT,Task,Agent,Workflow,ListAgents,SendMessage,Monitor,TaskOutput,TaskStop --model haiku -- TEXT--next"},
		// Read-only turns retired (B12): read_only is accepted and ignored, so
		// true gets the same normal args as the default.
		{"claude", claudeResultA, idA, true, "haiku",
			"--settings SETTINGS -p --output-format json --permission-mode bypassPermissions --no-session-persistence --append-system-prompt HINT --allowedTools EDIT,Bash,mcp__agentbus --mcp-config MCP --no-chrome --disallowedTools PROTECT,Task,Agent,Workflow,ListAgents,SendMessage,Monitor,TaskOutput,TaskStop --model haiku -- TEXT--next"},
		{"claude", claudeResultA, idA, false, "",
			"--settings SETTINGS -p --output-format json --permission-mode bypassPermissions --no-session-persistence --append-system-prompt HINT --allowedTools EDIT,Bash,mcp__agentbus --mcp-config MCP --no-chrome --disallowedTools PROTECT,Task,Agent,Workflow,ListAgents,SendMessage,Monitor,TaskOutput,TaskStop -- TEXT--next"},
		{"codex", codexEventsA, codexIDA, nil, "",
			codexOwnArgs + ` exec --skip-git-repo-check --sandbox danger-full-access -c developer_instructions=HINT -c mcp_servers.agentbus.url=TOOLS -c mcp_servers.agentbus.bearer_token_env_var="AGENTBUS_TOKEN" -c mcp_servers.agentbus.enabled=true --disable apps --disable plugins -c agents.enabled=false --disable multi_agent --disable multi_agent_v2 resume --json -- ID --next`},
		{"codex", codexEventsA, codexIDA, true, "",
			codexOwnArgs + ` exec --skip-git-repo-check --sandbox danger-full-access -c developer_instructions=HINT -c mcp_servers.agentbus.url=TOOLS -c mcp_servers.agentbus.bearer_token_env_var="AGENTBUS_TOKEN" -c mcp_servers.agentbus.enabled=true --disable apps --disable plugins -c agents.enabled=false --disable multi_agent --disable multi_agent_v2 resume --json -- ID --next`},
		{"codex", codexEventsA, codexIDA, false, "gpt-5.5",
			codexOwnArgs + ` exec --skip-git-repo-check --sandbox danger-full-access -c developer_instructions=HINT -c mcp_servers.agentbus.url=TOOLS -c mcp_servers.agentbus.bearer_token_env_var="AGENTBUS_TOKEN" -c mcp_servers.agentbus.enabled=true --disable apps --disable plugins -c agents.enabled=false --disable multi_agent --disable multi_agent_v2 resume --json --model gpt-5.5 -- ID --next`},
	} {
		name := tc.agent + " read_only " + strings.TrimSpace(strings.ReplaceAll(jsonOf(tc.readOnly), "null", "default"))
		id, base := startRun(t, svc, tok, boxed[tc.agent], tc.first)
		if !snapSession(t, svc, tok, id)["resumable"].(bool) {
			t.Fatalf("%s: a closed run with a resume_id is not resumable", name)
		}
		report := filepath.Join(t.TempDir(), "report")
		ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
		ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", claudeResultB)
		if tc.agent == "codex" {
			ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"thread.started","thread_id":"`+idB+`"}`+"\n")
		}
		ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "4")
		// The agent waits for release, so the turn still runs when the reply is
		// read: a fake that exits at once can end its turn between two of
		// postTurn's polls, and the reply then says failed (CI, 2026-11-27).
		release := filepath.Join(t.TempDir(), "release")
		ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
		body := map[string]any{"prompt": "--next"}
		// read_only was retired (B12): the turn body no longer carries it, so tc.readOnly
		// only labels the case; every case gets the same normal args.
		if tc.model != "" {
			body["model"] = tc.model
		}
		out, raw := postRunning(t, svc, tok, messageBody(t, svc, id, body))
		next, _ := out["turn"].(string)
		session := strings.Split(base, "/t/")[0]
		// existing is true when postRunning had to ask again for the same turn.
		again := ""
		if out["existing"] == true {
			again = `,"existing":true`
		}
		// The reply names the turn's message too (0.6.14): control's id.
		msg, _ := out["message"].(string)
		// And the workspace it runs in, the session's own (0.7.6).
		ws, _ := snapSession(t, svc, tok, id)["workspace"].(string)
		if ws == "" || strings.HasSuffix(base, "/t/"+next) || !strings.HasPrefix(msg, "m_") ||
			strings.TrimSpace(raw) != `{"session":"`+id+`","turn":"`+next+`","workspace":"`+ws+`","state":"working"`+again+`,"message":"`+msg+`"}` ||
			out["base_url"] != session+"/t/"+next {
			t.Fatalf("%s: %s, want 202 with the same id, a new turn, and the session's base URL with it", name, raw)
		}
		base = out["base_url"].(string) // this turn's own
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		closed := waitClosedN(t, svc, id, 2)
		// Claude saves no session in the box, so it leaves no id (#877).
		wantID := idB
		if tc.agent == "claude" {
			wantID = ""
		}
		if c := closed[1]; c.ExitCode == nil || *c.ExitCode != 4 || c.ResumeID != wantID || c.Hold == "" || c.Hold == closed[0].Hold {
			t.Fatalf("%s: second run.ended %+v, want exit 4, resume_id %q, a new hold", name, c, wantID)
		}
		r := readReport(t, report)
		want := strings.ReplaceAll(strings.ReplaceAll(tc.want, "BASE", base), "ID", tc.firstID)
		got := argsOf(t, r.Args, id)
		if tc.agent == "claude" {
			// The earlier turn, as text above the new message.
			from, to := strings.Index(got, "[AgentBus: this conversation's earlier turns"), strings.LastIndex(got, "--next")
			if from < 0 || to < from || !strings.Contains(got[from:to], "the person to Boxed claude ---\none\n") {
				t.Fatalf("%s: args %q do not carry the earlier turn as text", name, got)
			}
			got = got[:from] + "TEXT" + got[to:]
		}
		if got != want {
			t.Errorf("%s: args %q\nwant %q", name, got, want)
		}
		if tc.agent == "claude" {
			// The gateway travels in --settings now, not a process env var.
			if s := settingsArg(r.Args); !strings.Contains(s, `"ANTHROPIC_BASE_URL":"`+base+`"`) {
				t.Errorf("%s: --settings %q, want this turn's gateway %q", name, s, base)
			}
		}
		if strings.Contains(strings.Join(r.Env, "\n")+strings.Join(r.Args, "\n"), tok) {
			t.Fatal("the token reached the child")
		}
		waitEnded(t, svc, next)
		var kinds []string
		for _, e := range runEvents(t, svc.store, id) {
			kinds = append(kinds, e.Kind)
		}
		if got := strings.Join(kinds, " "); got != "session.created session.agent run.started turn.started context.added run.ended "+
			"run.started turn.started context.added run.ended" {
			t.Fatalf("%s: events %s", name, got)
		}
		ownEnv(t).Setenv("ABTEST_FAKE_OUT", "")
		ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")
	}
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestRunWithSessionRefusals(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	waitFirstReport(t, svc)

	// Unknown session.
	if code, _, raw := postMessage(t, svc, tok, "nosuchsession", map[string]any{"agent": "claude", "prompt": "hi"}); code != http.StatusNotFound {
		t.Errorf("unknown session: %d %s, want 404", code, raw)
	}
	// A session seen only through the gateway (pointed at it by hand) has no
	// agent and no resume_id. The runner judges a continuation from its own
	// record (builtin.go), so the session is in both, as one the gateway saw
	// before 0.6.7 is in the runner's copy of control's.
	const byHand = "byhand"
	byHandFolder := t.TempDir()
	sb := false
	for _, st := range []*store.Store{svc.store, svc.inRunner.store} {
		if _, _, err := st.Append(event.Event{ID: "wc_byhand", Kind: event.WorkspaceCreated, Time: time.Now(),
			Workspace: byHand, Folder: byHandFolder, Sandbox: &sb}); err != nil {
			t.Fatal(err)
		}
	}
	// A prior gateway turn with no agent and no resume_id: the session RAN (its
	// turn.started is the continuation signal), so a next turn continues it and
	// is refused because it cannot be resumed -- not misread as a new session for
	// having no agent.
	for _, st := range []*store.Store{svc.store, svc.inRunner.store} {
		if _, _, err := st.Append(event.Event{ID: "evt_byhand", Kind: event.TurnStarted, Time: time.Now(),
			Session: byHand, Turn: "turn_1", Text: "hi", Folder: byHandFolder}); err != nil {
			t.Fatal(err)
		}
	}
	before := svc.store.Last()
	if code, out, raw := postMessage(t, svc, tok, byHand, map[string]any{"agent": "claude", "prompt": "hi"}); code != http.StatusConflict ||
		out["error"] != "this session cannot be continued from here" {
		t.Errorf("hand-pointed session: %d %s, want 409 cannot be continued", code, raw)
	}
	if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
		t.Fatal(err)
	} else {
		// The turn job's end may be recorded (turn.ended), and the agent the
		// session's first turn on an agent gave it (session.agent); nothing
		// else. A turn that cannot start touches no copy, so it records no
		// turn.changed.
		for _, k := range notRunners(evs) {
			if k != "turn.asked" && k != "turn.taken" && k != "turn.ended" && k != "session.agent" {
				t.Errorf("a refused turn stored %s", k)
			}
		}
	}
	// A run whose output named no session, with replay off: the vendor's
	// resume has nothing to carry on from. The session is one AgentBus made,
	// so it is resumable, and its next turn starts with the earlier turns as
	// text (0.6.10: resumable once waited for a resume_id).
	noID, _ := startRun(t, svc, tok, "claude", "plain text\n")
	if !snapSession(t, svc, tok, noID)["resumable"].(bool) {
		t.Error("a session AgentBus made, with no resume_id, is not resumable")
	}
	if code, out, raw := postMessage(t, svc, tok, noID, map[string]any{"prompt": "hi"}); code != http.StatusAccepted {
		t.Errorf("run without resume_id: %d %s, want 202", code, raw)
	} else {
		waitClosedN(t, svc, noID, 2)
		if s := ranStarted(t, svc.store, out["turn"].(string)); s.Continuity != engine.ByTranscript || !strings.Contains(s.Context, "one") {
			t.Errorf("the next turn of a session with no resume_id: continuity %q, context %q", s.Continuity, s.Context)
		}
	}

	// While a turn runs: 409, and not resumable.
	id, _ := startRun(t, svc, tok, "claude", claudeResultA)
	release := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", claudeResultB)
	if code, _, raw := postMessage(t, svc, tok, id, map[string]any{"prompt": "two"}); code != http.StatusAccepted {
		t.Fatalf("second turn: %d %s", code, raw)
	}
	waitFor(t, "the turn's run.started", func() bool { return snapSession(t, svc, tok, id)["open"].(bool) })
	if snapSession(t, svc, tok, id)["resumable"].(bool) {
		t.Error("resumable while a turn runs")
	}
	// A message sent while it runs, for the same agent, is offered to it as a
	// note and waits behind it (pending); the fake agent makes no model call,
	// so it runs next as a turn.
	before = svc.store.Last()
	if code, out, raw := postMessage(t, svc, tok, id, map[string]any{"prompt": "three"}); code != http.StatusAccepted ||
		out["state"] != "pending" || out["steer"] != "offered" || out["ahead"] != float64(1) || out["turn"] == "" || out["base_url"] != nil {
		t.Errorf("while running: %d %s, want 202 pending with ahead 1", code, raw)
	}
	if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
		t.Fatal(err)
	} else {
		for _, k := range notRunners(evs) {
			if k != "turn.asked" && k != "turn.taken" && k != "turn.ended" { // control's own, of no session
				t.Error("a queued turn stored events before its turn started")
			}
		}
	}
	os.WriteFile(release, nil, 0o600)
	waitClosedN(t, svc, id, 3)
	if !snapSession(t, svc, tok, id)["resumable"].(bool) {
		t.Error("not resumable after the turn closed")
	}

	// The first run of a session is still running: the message waits
	// (pending, offered as a note), not refused as "cannot be continued".
	release2 := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release2)
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("run %d %s", code, raw)
	}
	running := out["session"].(string)
	if code, out, raw := postMessage(t, svc, tok, running, map[string]any{"prompt": "x"}); code != http.StatusAccepted ||
		out["state"] != "pending" {
		t.Errorf("first run running: %d %s, want 202 pending", code, raw)
	}
	os.WriteFile(release2, nil, 0o600)
	waitClosedN(t, svc, running, 2)
	waitIdle(t, svc, id)
	waitIdle(t, svc, running)
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")

	// Body refusals, as runs.
	const badPrompt = "prompt must be from 1 byte to 256 KiB, with no NUL byte"
	const badBody = "the body must be one JSON object with prompt, and with agent or session, or with command alone, and optionally folder or folder_ref (and on), report, model and idempotency_key, at most 2 MiB"
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"empty prompt", `{"prompt":""}`, badPrompt},
		{"no prompt", `{"model":"haiku"}`, badPrompt},
		{"NUL", `{"prompt":"a\u0000b"}`, badPrompt},
		{"over 256 KiB", `{"prompt":"` + strings.Repeat("a", 256<<10+1) + `"}`, badPrompt},
		{"model as flag", `{"prompt":"a","model":"--x"}`, "model must match ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$"},
		{"unknown field", `{"prompt":"a","bogus":1}`, badBody},
		{"an agent not saved", `{"prompt":"a","agent":"nobody"}`,
			`agent "nobody" is not a saved agent; GET /api/v0/agents lists them`},
		// A turn's folder opens a new session (0.7.1), so a turn of a
		// session that names one too is refused.
		{"a folder", `{"prompt":"a","folder":"/"}`, "send session, or folder or folder_ref with agent, not both"},
		{"an agent and a folder", `{"prompt":"a","agent":"codex","folder":"/"}`, "send session, or folder or folder_ref with agent, not both"},
		{"read_only retired", `{"prompt":"a","read_only":true}`, badBody},
	} {
		before := svc.store.Last()
		body := tc.body
		if !strings.Contains(body, `"agent"`) {
			body = `{"agent":"claude",` + strings.TrimPrefix(body, "{")
		}
		code, out, raw := postAPI(t, svc, tok, "/api/v0/turns", []byte(`{"session":"`+id+`",`+strings.TrimPrefix(body, "{")))
		if code != http.StatusBadRequest || out["error"] != tc.want {
			t.Errorf("%s: %d %.200s, want 400 %q", tc.name, code, raw, tc.want)
		}
		if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
			t.Fatal(err)
		} else {
			for _, e := range evs {
				if e.Kind != "turn.asked" && e.Kind != "turn.taken" && e.Kind != "turn.ended" && !strings.HasPrefix(string(e.Kind), "runner.") { // as notRunners
					t.Errorf("%s: stored %s", tc.name, e.Data)
				}
			}
		}
	}
	// The session's turns run on its agent, claude: a turn naming another is
	// refused, saying which agent is the session's, and stores nothing.
	last := svc.store.Last()
	if code, out, raw := postAPI(t, svc, tok, "/api/v0/turns", []byte(`{"session":"`+id+`","agent":"codex","prompt":"a"}`)); code != http.StatusConflict ||
		!strings.HasPrefix(out["error"].(string), `this session's agent is "claude"`) {
		t.Errorf("another agent: %d %.200s, want 409 naming the session's agent", code, raw)
	}
	if evs, err := svc.store.After(last, store.Filter{}, 10); err != nil || len(notRunners(evs)) != 0 {
		t.Errorf("another agent: stored %v %v", notRunners(evs), err)
	}
	for _, tc := range []struct{ name, body string }{
		{"not an object", `["a"]`},
		{"session not a string", `{"session":1,"prompt":"a"}`},
	} {
		if code, out, raw := postAPI(t, svc, tok, "/api/v0/turns", []byte(tc.body)); code != http.StatusBadRequest || out["error"] != badBody {
			t.Errorf("%s: %d %.200s, want 400 %q", tc.name, code, raw, badBody)
		}
	}
	// A session sent empty or null is refused: every turn names a session.
	for _, sess := range []string{`""`, `null`} {
		before := svc.store.Last()
		b := `{"session":` + sess + `,"agent":"claude","prompt":"a"}`
		if code, out, raw := postAPI(t, svc, tok, "/api/v0/turns", []byte(b)); code != http.StatusBadRequest ||
			out["error"] != "session is required and must match ^[A-Za-z0-9_-]{1,64}$" {
			t.Errorf("session %s: %d %s, want 400", sess, code, raw)
		}
		if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
			t.Fatal(err)
		} else {
			for _, k := range notRunners(evs) {
				if k != "turn.asked" && k != "turn.taken" && k != "turn.ended" {
					t.Errorf("session %s: stored %s", sess, k)
				}
			}
		}
	}
	// A session id of the wrong shape is refused before the store is read.
	if code, out, raw := postMessage(t, svc, tok, "a/b", map[string]any{"prompt": "a"}); code != http.StatusBadRequest ||
		out["error"] != "session is required and must match ^[A-Za-z0-9_-]{1,64}$" {
		t.Errorf("bad session shape: %d %s, want 400", code, raw)
	}

	// The session's own agent, sent again, is accepted (a turn carries no folder).
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", claudeResultB)
	if code, _, raw := postMessage(t, svc, tok, id, map[string]any{"prompt": "same", "agent": "claude"}); code != http.StatusAccepted {
		t.Fatalf("own agent sent again: %d %s, want 202", code, raw)
	}
	waitClosedN(t, svc, id, 4)
}

// Two next turns sent at once: one starts, the other waits behind it
// (pending: offered to the first as a note, which the fake agent never
// takes), and both run, one after the other.
func TestRunWithSessionOneTurnAtATime(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	id, _ := startRun(t, svc, tok, "claude", claudeResultA)
	release := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	var wg sync.WaitGroup
	codes := make([]int, 2)
	queued := make([]bool, 2)
	for i := range codes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var out map[string]any
			codes[i], out, _ = postMessage(t, svc, tok, id, map[string]any{"prompt": "two"})
			queued[i] = out["state"] == "pending"
		}(i)
	}
	wg.Wait()
	if codes[0] != 202 || codes[1] != 202 || queued[0] == queued[1] {
		t.Fatalf("codes %v pending %v, want both 202 and one pending", codes, queued)
	}
	// One turn runs at a time: only one run.started is open now.
	if n := len(closedEvents(runEvents(t, svc.store, id))); n != 1 {
		t.Fatalf("%d run.ended while the second runs, want 1", n)
	}
	os.WriteFile(release, nil, 0o600)
	waitClosedN(t, svc, id, 3)
	if n := len(closedEvents(runEvents(t, svc.store, id))); n != 3 {
		t.Fatalf("%d run.ended, want 3", n)
	}
}

// startedOnControl says control's record holds the turn's turn.started.
func startedOnControl(t *testing.T, st *store.Store, session, turn string) bool {
	t.Helper()
	if session == "" || turn == "" {
		return false
	}
	_, _, found, err := st.TurnText(session, turn)
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// turnRecord is what the record holds of one turn, each event's kind with
// its error and exit code, for a test failure to say why a turn ended as it
// did. No turn.started in it is a turn that never started.
func turnRecord(t *testing.T, st *store.Store, session, turn string) []string {
	t.Helper()
	if session == "" || turn == "" {
		return nil
	}
	recs, err := st.After(0, store.Filter{Session: session, Only: true}, 10000)
	if err != nil {
		return []string{"reading the record: " + err.Error()}
	}
	var out []string
	for _, r := range recs {
		var e struct {
			Turn, Error string
			ErrorTail   string `json:"error_tail"`
			ExitCode    *int   `json:"exit_code"`
		}
		if json.Unmarshal(r.Data, &e) != nil || e.Turn != turn {
			continue
		}
		line := string(r.Kind)
		if e.ExitCode != nil {
			line += fmt.Sprintf(" exit %d", *e.ExitCode)
		}
		if e.Error != "" {
			line += ": " + e.Error
		}
		if e.ErrorTail != "" {
			line += " (tail: " + e.ErrorTail + ")"
		}
		out = append(out, line)
	}
	return out
}
