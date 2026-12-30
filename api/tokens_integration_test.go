//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// childEnv starts an API whose turns run a shell that writes its environment
// to <dir>/env-<n> and waits for <dir>/release to exist. Session "other" has a
// stored call, x-other, and a turn.
func childEnv(t *testing.T) (*env, string) {
	t.Helper()
	dir := t.TempDir()
	script := `n=0; while [ -e "$D/env-$n" ]; do n=$((n+1)); done; ` + copyTools("tools-$n") + `env > "$D/env-$n.tmp"; mv "$D/env-$n.tmp" "$D/env-$n"; ` +
		holdUntil(`$D/release`)
	wire := func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		// The service's own environment, as the real Wire passes it, with
		// the main token in it as a person might have exported it.
		return run.Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"},
			Env: []string{"PATH=/usr/bin:/bin", "D=" + dir, "AGENTBUS_TOKEN=" + token, "ANTHROPIC_BASE_URL=" + baseURL}}, nil
	}
	e := stackEnv(t, stack{wire: wire})
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "release"), nil, 0o600) })
	st := e.store
	now := time.Now().UTC()
	for _, e := range []event.Event{
		{ID: "o1", Kind: event.TurnStarted, Time: now, Session: "other", Turn: "t_other", Text: "secret plans"},
		{ID: "o2", Kind: event.ModelRequested, Time: now, Session: "other", Turn: "t_other", Exchange: "x-other"},
	} {
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.KeepCall(body.Call{Exchange: "x-other", Session: "other", Vendor: "anthropic", Time: now,
		Request: body.Request{Top: json.RawMessage(`{}`), Pieces: []body.Piece{{Kind: body.Message, Label: "user",
			JSON: json.RawMessage(`{"role":"user","content":"secret plans"}`)}}}}); err != nil {
		t.Fatal(err)
	}
	return e, dir
}

// childVars waits for the n-th child's environment and returns its
// variables.
func childVars(t *testing.T, dir string, n int) map[string]string {
	t.Helper()
	p := filepath.Join(dir, "env-"+string(rune('0'+n)))
	var b []byte
	testwait.Until(t, fmt.Sprintf("child %d to write its environment", n), func() bool {
		var err error
		b, err = os.ReadFile(p)
		return err == nil
	})
	if strings.Contains(string(b), token) {
		t.Fatal("the main token reached the child")
	}
	vars := map[string]string{}
	for _, kv := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		k, v, _ := strings.Cut(kv, "=")
		vars[k] = v
	}
	noTurnVars(t, vars)
	return vars
}

// noTurnVars fails when a turn's environment holds a variable AgentBus gave a
// turn before 0.6.12 but its key (harness.ToolsKeyEnv, which every agent's
// CLI gets), or lacks control's address beside it (harness.URLEnv, since
// 2026-12-21: these tests' control listens on loopback, so plain http): an
// agent reaches AgentBus through tools, and joins a path such as an
// integration's remote to that address.
func noTurnVars(t *testing.T, vars map[string]string) {
	t.Helper()
	if u := vars[harness.URLEnv]; vars[harness.ToolsKeyEnv] != "" && !strings.HasPrefix(u, "http://127.0.0.1:") {
		t.Errorf("the turn's %s is %q, want control's loopback address", harness.URLEnv, u)
	}
	for _, k := range []string{"AGENTBUS_ASKED_BY_SESSION", "AGENTBUS_ASKED_BY_TURN"} {
		if _, ok := vars[k]; ok {
			t.Errorf("the turn's environment holds %s", k)
		}
	}
	if strings.Contains(vars["PATH"], "agentbus") {
		t.Errorf("the turn's PATH holds a folder of AgentBus's: %s", vars["PATH"])
	}
}

// argsDump is shell that writes a fake agent's arguments to dest, a line
// each, and after each that names a file of the turn's own (harness.ArgFiler)
// that file's content, which the turn removes when it ends: the instructions
// a claude turn is given are in such a file.
func argsDump(dest string) string {
	return `for a_ do printf '%s\n' "$a_"; case $a_ in */agentbus-tools-*) [ -f "$a_" ] && cat "$a_" && echo;; esac; done > ` + dest + `; `
}

// copyTools is shell that writes a claude turn's --mcp-config, the turn's own
// tool server config, to $D/<name> with ${AGENTBUS_TOKEN} filled in from its
// environment, as Claude Code fills it: a fake agent's record of how it
// reaches AgentBus. The flag names a file of the turn's own
// (harness.ArgFiler), read while the turn runs.
func copyTools(name string) string {
	return `q_=; for a_ do [ "$q_" = --mcp-config ] && sed "s/\${AGENTBUS_TOKEN}/$AGENTBUS_TOKEN/" "$a_" > "$D/` + name + `"; q_=$a_; done; `
}

// toolsOf waits for the tool server config a fake agent copied to path and
// returns its token and the tool server's address.
func toolsOf(t *testing.T, path string) (tok, url string) {
	t.Helper()
	// The fake agent writes this config before it renames its environment
	// file into place, and every caller waits for that file first.
	var b []byte
	testwait.Until(t, "the tool server config at "+path, func() bool {
		var err error
		b, err = os.ReadFile(path)
		return err == nil
	})
	var cfg struct {
		MCPServers map[string]struct {
			URL     string            `json:"url"`
			Headers map[string]string `json:"headers"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatalf("the tool server config: %v", err)
	}
	// One server, under its one name.
	for name, s := range cfg.MCPServers {
		if len(cfg.MCPServers) != 1 || name != "agentbus" {
			t.Fatalf("the tool server config names %v", cfg.MCPServers)
		}
		return strings.TrimPrefix(s.Headers["Authorization"], "Bearer "), s.URL
	}
	t.Fatalf("no tool server in the config at %s", path)
	return "", ""
}

// childToken waits for the n-th child's tool server config and returns its
// token.
func childToken(t *testing.T, dir string, n int) string {
	t.Helper()
	childVars(t, dir, n)
	tok, _ := toolsOf(t, filepath.Join(dir, "tools-"+string(rune('0'+n))))
	return tok
}

func startTurn(t *testing.T, e *env, body string) Started {
	t.Helper()
	resp, out := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(body)))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /turns: %d %s", resp.StatusCode, out)
	}
	var s Started
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// as sends a request with tok in place of the main token.
func as(t *testing.T, e *env, tok, method, path, body string) (int, string) {
	t.Helper()
	var rd *strings.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	var r *http.Request
	if rd != nil {
		r = e.req(t, method, path, rd)
	} else {
		r = e.req(t, method, path, nil)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	resp, out := do(t, r)
	noToken(t, resp, out)
	if strings.Contains(out, tok) {
		t.Fatalf("%s %s: the turn token is in the reply", method, path)
	}
	return resp.StatusCode, out
}

func waitRunEnded(t *testing.T, st *store.Store, session string) {
	t.Helper()
	testwait.Until(t, "run.ended", func() bool {
		recs, err := st.After(0, store.Filter{Session: session, Only: true}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Kind == event.RunEnded {
				return true
			}
		}
		return false
	})
}

// A turn's child gets its own token and the service's address. The token reads
// its own session on the read routes and nothing else, and stops working once
// the turn's run.ended is written. The main token is unaffected.
func TestTurnToken(t *testing.T) {
	t.Parallel()
	e, dir := childEnv(t)
	withAgents(t, e)
	// Its turn works in a scratch, in a box, and the key it acts with changes no
	// permissions and reaches no session named other.
	held := saveWorker(t, e, `{"name":"Held","harness":"claude","access":"subscription","mode":"direct","policy":{"forbid":[{"action":"permissions"},{"action":"applyWorkspace"},{"action":"read","on":"Session::other"},{"action":"write","on":"Session::other"}]}}`)
	s := startTurn(t, e, fmt.Sprintf(`{"agent":%q,"prompt":"the first needle"}`, held.ID))
	vars := childVars(t, dir, 0)
	tok, url := toolsOf(t, filepath.Join(dir, "tools-0"))
	if url != e.srv.URL+"/api/v0/mcp" || !strings.HasPrefix(tok, "abr_") {
		t.Fatalf("the tool server %q, a token of %d bytes", url, len(tok))
	}
	if vars["ANTHROPIC_BASE_URL"] != e.srv.URL+"/s/"+s.Session+"/t/"+s.Turn {
		t.Errorf("child ANTHROPIC_BASE_URL %q", vars["ANTHROPIC_BASE_URL"])
	}

	// A stored call of the turn's own session.
	if _, _, err := e.store.Append(event.Event{ID: "m1", Kind: event.ModelRequested, Time: time.Now(), Session: s.Session, Turn: s.Turn, Exchange: "x-own"}); err != nil {
		t.Fatal(err)
	}
	if err := e.store.KeepCall(body.Call{Exchange: "x-own", Session: s.Session, Vendor: "anthropic", Time: time.Now(),
		Request: body.Request{Top: json.RawMessage(`{}`), Pieces: []body.Piece{{Kind: body.Message, Label: "user",
			JSON: json.RawMessage(`{"role":"user","content":"the first needle"}`)}}}}); err != nil {
		t.Fatal(err)
	}

	own, other := s.Session, "other"
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/api/v0/turns", "", 200},
		{"GET", "/api/v0/turns?session=" + own, "", 200},
		{"GET", "/api/v0/turns?session=" + other, "", 403},
		// The query's shape is 400 for every token (O2.3 review P2), before
		// its key is asked.
		{"GET", "/api/v0/turns?session=" + own + "&session=" + other, "", 400},
		{"GET", "/api/v0/turns/" + s.Turn, "", 200},
		{"GET", "/api/v0/turns/t_other", "", 403},
		{"GET", "/api/v0/turns/t_other?session=" + other, "", 403},
		{"GET", "/api/v0/turns/t_none", "", 404},
		{"GET", "/api/v0/turns/t_other/record", "", 403},
		{"GET", "/api/v0/sessions/" + own + "/events?turn=" + s.Turn, "", 200},
		{"GET", "/api/v0/sessions/" + other + "/events?turn=t_other", "", 403},
		{"GET", "/api/v0/sessions/" + own, "", 200},
		{"GET", "/api/v0/sessions/" + other, "", 403},
		{"GET", "/api/v0/sessions/" + own + "/events", "", 200},
		{"GET", "/api/v0/sessions/" + other + "/events", "", 403},
		{"GET", "/api/v0/sessions/" + own + "/search?q=needle", "", 200},
		{"GET", "/api/v0/sessions/" + other + "/search?q=secret", "", 403},
		{"GET", "/api/v0/turns/" + s.Turn + "/calls/x-own", "", 200},
		{"GET", "/api/v0/turns/" + s.Turn + "/calls/x-own/pieces/0", "", 200},
		{"GET", "/api/v0/turns/t_other/calls/x-other", "", 403},
		{"GET", "/api/v0/turns/t_other/calls/x-other/pieces/0", "", 403},
		// A call of another turn is not this turn's.
		{"GET", "/api/v0/turns/" + s.Turn + "/calls/x-other", "", 404},
		{"GET", "/api/v0/turns/" + s.Turn + "/calls/x-none/pieces/0", "", 404},
		{"GET", "/api/v0/openapi.json", "", 200},
		{"GET", "/docs/llms.txt", "", 200},
		// What its key lets it do, and the limits that hold.
		// Continuing its own session and stopping its own turn are allowed too
		// (TestAskTokenContinuesTheAskedSession, TestTurnTokenReadsWhatItsKeyMay);
		// they are left out here so this turn runs to its end.
		{"POST", "/api/v0/turns", `{"agent":"claude","session":"` + other + `","prompt":"again"}`, 403},
		{"POST", "/api/v0/events", `{"kind":"x.a.b","session":"` + own + `","text":"hi"}`, 201},
		{"POST", "/api/v0/events", `{"kind":"x.a.b","session":"` + other + `","text":"hi"}`, 403},
		{"GET", "/api/v0/sessions", "", 200},
		{"GET", "/api/v0/events?session=" + other, "", 403},
		{"GET", "/api/v0/version", "", 200},
		// Limit 3: it never changes its own brakes.
		{"POST", "/api/v0/agents", `{"harness":"claude","access":"subscription","name":"x","mode":"direct"}`, 403},
		// It archives no session, its own included (turnArchiveRefused).
		{"PATCH", "/api/v0/sessions/" + own, `{"archived":true}`, 403},
		{"PATCH", "/api/v0/sessions/" + other, `{"archived":true}`, 403},
		// It lists the workspaces its key may read. It makes none: this one
		// runs in a scratch (workspace_grant_integration_test.go). It opens a session
		// in its own workspace (the default) or one its session made, never in
		// another (0.6.6: it was silently its own before, which would have run a
		// builder in the wrong place).
		{"GET", "/api/v0/workspaces", "", 200},
		{"POST", "/api/v0/workspaces", `{"folder":"/tmp"}`, 400},
		{"POST", "/api/v0/workspaces", `{"folder":"/tmp","mode":"direct"}`, 403},
		{"POST", "/api/v0/sessions", `{"workspace":"ws_0123456789abcdef"}`, 403},
		{"POST", "/api/v0/sessions", `{}`, 201},
		// Gone from the API.
		{"GET", "/api/v0/jobs", "", 404},
		// Reads that hold no session's data.
		{"GET", "/api/v0/agents", "", 200},
		{"GET", "/api/v0/harnesses", "", 200},
	} {
		code, out := as(t, e, tok, tc.method, tc.path, tc.body)
		if code != tc.want {
			t.Errorf("turn token %s %s: %d %s, want %d", tc.method, tc.path, code, out, tc.want)
		}
		if strings.Contains(out, "secret plans") {
			t.Errorf("turn token %s %s: another session's text in the reply", tc.method, tc.path)
		}
	}
	// Without session, GET /turns lists the token's own session only.
	_, out := as(t, e, tok, "GET", "/api/v0/turns", "")
	var list TurnList
	if err := json.Unmarshal([]byte(out), &list); err != nil || len(list.Turns) != 1 || list.Turns[0].Session != own {
		t.Errorf("GET /turns with a turn token: %s", out)
	}
	// The main token still reads everything, with or without a turn running.
	for _, p := range []string{"/api/v0/sessions", "/api/v0/turns?session=other", "/api/v0/turns/t_other", "/api/v0/turns/t_other/calls/x-other/pieces/0", "/api/v0/sessions/other/search?q=secret"} {
		if resp, out := do(t, e.req(t, "GET", p, nil)); resp.StatusCode != 200 {
			t.Errorf("main token GET %s: %d %s", p, resp.StatusCode, out)
		}
	}

	// The session's next turn gets a token of its own.
	os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
	waitRunEnded(t, e.store, own)
	// Nothing above stopped the turn: it ended by itself.
	if end, err := e.store.TurnEnd(own, s.Turn); err != nil || end.Stopped || end.ExitCode == nil || *end.ExitCode != 0 {
		t.Errorf("the turn after a turn token's stop: %+v %v, want exit 0, not stopped", end, err)
	}
	// The 401 says the token ended with its turn.
	if code, out := as(t, e, tok, "GET", "/api/v0/sessions/"+own+"/events", ""); code != http.StatusUnauthorized || !strings.Contains(out, turnTokenEnded) {
		t.Fatalf("the token after run.ended: %d %s, want 401 that says it ended", code, out)
	}
	os.Remove(filepath.Join(dir, "release"))
	s2 := startTurn(t, e, fmt.Sprintf(`{"agent":%q,"prompt":"second"}`, held.ID))
	tok2 := childToken(t, dir, 1)
	if tok2 == "" || tok2 == tok {
		t.Fatal("the second turn did not get a new token")
	}
	if code, _ := as(t, e, tok2, "GET", "/api/v0/sessions/"+s2.Session+"/events", ""); code != 200 {
		t.Errorf("the second turn's token: %d", code)
	}
	if code, _ := as(t, e, tok2, "GET", "/api/v0/sessions/"+own+"/events", ""); code != 200 {
		t.Errorf("the second turn's token on the first turn's session: %d, want 200", code)
	}
	if code, _ := as(t, e, tok, "GET", "/api/v0/sessions/"+own+"/events", ""); code != 401 {
		t.Errorf("the first token while a second turn runs: %d, want 401", code)
	}
}

// A turn's token is control's (0.6.15: the engine's own token retired), and
// it stops working once the turn's run.ended is stored: once the child has
// exited and its output is in, or the output grace ran out. A process the
// child left behind that holds its output open keeps neither the turn open
// nor the token working past that grace.
func TestTurnTokenEndsAtRunEndedNotPipeClose(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The child leaves a process behind that holds its output open until
	// the test lets it go.
	script := `(` + holdUntil(`$D/release`) + `) & ` + copyTools("tools-0") + `env > "$D/env-0.tmp"; mv "$D/env-0.tmp" "$D/env-0"; exit 0`
	e := stackEnv(t, stack{outputGrace: 50 * time.Millisecond, wire: func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		return run.Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"}, Env: []string{"PATH=/usr/bin:/bin", "D=" + dir}}, nil
	}})
	releaseAllAtEnd(t, dir)
	sess := e.newSession(t, t.TempDir(), false)
	s := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"x"}`)
	tok := childToken(t, dir, 0)
	if !strings.HasPrefix(tok, "abr_") {
		t.Fatalf("the turn's token is not control's: %d bytes", len(tok))
	}
	// The left-behind process still holds the output: run.ended is stored
	// once the grace runs out, and the token ends with it.
	waitRunEnded(t, e.store, s.Session)
	if code, out := as(t, e, tok, "GET", "/api/v0/sessions/"+s.Session+"/events", ""); code != http.StatusUnauthorized || !strings.Contains(out, turnTokenEnded) {
		t.Fatalf("the token after run.ended: %d %s, want 401 that says it ended", code, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "release")); err == nil {
		t.Fatal("the left-behind process was let go; the test no longer holds the pipes open")
	}
	os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
}
