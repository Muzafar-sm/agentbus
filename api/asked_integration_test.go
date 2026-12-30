//go:build integration

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// askEnv starts an API whose turns run a shell. Each turn writes its
// environment to <dir>/env-<prompt> and its working folder to
// <dir>/pwd-<prompt>, then waits for <dir>/release-<prompt>. A prompt
// "quick", and a review, end at once; a delivered result ("[AgentBus notice: ...") is written to
// <dir>/delivered-<pid> and ends at once. Every turn prints a resume id.
func askEnv(t *testing.T) (*env, string) {
	t.Helper()
	return askEnvWith(t, "")
}

// askEnvWith is askEnv with permissions.toml at perm ("" for none).
func askEnvWith(t *testing.T, perm string) (*env, string) {
	t.Helper()
	dir := t.TempDir()
	// The fake waits for its release, or for the test's end.
	script := `p=$(cat); echo '{"type":"result","session_id":"sid-'$$'"}'; ` +
		`case "$p" in "[AgentBus notice: "*) printf '%s' "$p" > "$D/delivered-$$"; exit 0;; quick|"Review PR"*) exit 0;; esac; ` +
		argsDump(`"$D/args-$p"`) + copyTools("tools-$p") + `env > "$D/env-$p.tmp"; pwd > "$D/pwd-$p.tmp"; mv "$D/pwd-$p.tmp" "$D/pwd-$p"; mv "$D/env-$p.tmp" "$D/env-$p"; ` +
		holdUntil(`$D/release-$p`)
	wire := func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		return run.Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"},
			Env: []string{"PATH=/usr/bin:/bin", "D=" + dir, "ANTHROPIC_BASE_URL=" + baseURL}}, nil
	}
	e := stackEnv(t, stack{wire: wire, permissions: perm})
	releaseAllAtEnd(t, dir)
	return e, dir
}

// firstTurn runs the three calls a first turn now needs (POST /workspaces, POST
// /sessions, POST /turns) and returns the started turn, for an integration test
// that used one-call POST /turns with a folder. It works in the folder itself.
func (e *env) firstTurn(t *testing.T, folder, agent, prompt string) Started {
	t.Helper()
	sess := e.newSession(t, folder, false)
	return startTurn(t, e, fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":%q}`, sess, agent, prompt))
}

// tokenOf waits for the turn with this prompt and returns its token, from
// the tool server config the fake agent copied: its environment holds none.
func tokenOf(t *testing.T, dir, prompt string) string {
	t.Helper()
	p := filepath.Join(dir, "env-"+prompt)
	var b []byte
	testwait.Until(t, "turn "+prompt+" to write its environment", func() bool {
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
	if tok, _ := toolsOf(t, filepath.Join(dir, "tools-"+prompt)); tok != "" {
		return tok
	}
	t.Fatalf("turn %q has no token", prompt)
	return ""
}

func release(dir, prompt string) { os.WriteFile(filepath.Join(dir, "release-"+prompt), nil, 0o600) }

// pwdOf waits for the working folder the turn of prompt wrote. A fake agent
// writes it to a .tmp file and renames it, so the file appears whole: written
// in place, it exists empty until the shell writes the folder, and a read in
// between returns "" (seen on Ubuntu CI, 2026-11-26).
func pwdOf(t *testing.T, dir, prompt string) string {
	t.Helper()
	p := filepath.Join(dir, "pwd-"+prompt)
	var b []byte
	testwait.Until(t, "turn "+prompt+" to write its working folder", func() bool {
		var err error
		b, err = os.ReadFile(p)
		return err == nil
	})
	return strings.TrimSpace(string(b))
}

// gitRepo is a folder in a git repo with one commit.
func gitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-q", "-m", "first"}} {
		if args[0] == "add" {
			os.WriteFile(filepath.Join(dir, "app.txt"), []byte("one\n"), 0o600)
		}
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	real, _ := filepath.EvalSymlinks(dir)
	return real
}

// deliverUntil runs the delivery loop, as agentbus up does every second,
// until the session has want delivered-result turns, and returns them.
// waitAskedTurn waits for an asked session's one turn to be stored, which under
// (d) happens when a runner starts it, after startTurn returned it queued.
func waitAskedTurn(t *testing.T, e *env, session string) store.Turn {
	t.Helper()
	var turn store.Turn
	testwait.Until(t, "asked session "+session+" to store a turn", func() bool {
		list, err := e.store.Turns(store.TurnQuery{Session: session, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(list.Turns) >= 1 {
			turn = list.Turns[0]
			return true
		}
		return false
	})
	return turn
}

// recordReader reads the record's events of a kind for an on over a session,
// as agentbus up's control loop does (cmd/agentbus, recordEvents).
func recordReader(st *store.Store) queue.RecordReader {
	return func(kind string, after int64, limit int) ([]queue.RecordEvent, error) {
		evs, err := st.EventsOfKind(kind, after, limit)
		if err != nil {
			return nil, err
		}
		out := make([]queue.RecordEvent, len(evs))
		for i, e := range evs {
			out[i] = queue.RecordEvent{ID: e.ID, Seq: e.Seq, Time: e.Time, Workspace: e.Workspace, Turn: e.Turn, Session: e.Session}
		}
		return out, nil
	}
}

// deliverUntil waits until session holds want delivered results.
func deliverUntil(t *testing.T, e *env, session string, want int) []store.Turn {
	t.Helper()
	// A delivery follows a chain of turns (the asker ends, the asked turn
	// runs and ends, the on fires, the reply turn starts): each pass runs
	// the sweep once, and the wait has no limit.
	var got []store.Turn
	testwait.Until(t, fmt.Sprintf("%d results delivered to %s", want, session), func() bool {
		// Mirror the sweep: record each ended turn's end, then fire the ons
		// that read it from the record (C0).
		if _, _, err := jobs.RecordTurnEnds(e.q, e.store, nil, time.Now().Add(time.Hour), 200); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.FireOns(queue.DefaultTeam, e.store.TurnEnded, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.FireWatchOns(queue.DefaultTeam, recordReader(e.store), nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		list, err := e.store.Turns(store.TurnQuery{Session: session, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		got = nil
		for _, tn := range list.Turns {
			if tn.Origin != nil && tn.Origin.Kind == event.OriginResult {
				got = append(got, tn)
			}
		}
		return len(got) >= want
	})
	return got
}

// ask drives the three steps ask_agent runs (his API rules, 2026-11-21 and
// 2026-11-27): a turn token opens a session in its own workspace, registers an
// on over it that delivers its turns' replies to the token's own session, then
// starts the asked turn in it, so the asked agent works where the asker does.
// body is the turn body with its agent and prompt; ask injects the session it
// opened, and returns the asked turn. TestAskAgentAppDelivers drives the real
// app through MCP end to end.
func ask(t *testing.T, e *env, tok, body string) Started {
	t.Helper()
	// A turn's idempotency key covers every step, so a retry reuses the same
	// session, the same on and the same turn, as the ask_agent app does.
	var fields struct {
		IdempotencyKey string `json:"idempotency_key"`
	}
	_ = json.Unmarshal([]byte(body), &fields)
	sessBody, onKey := `{}`, ""
	if fields.IdempotencyKey != "" {
		sessBody = `{"idempotency_key":"` + fields.IdempotencyKey + `:s"}`
		onKey = `,"idempotency_key":"` + fields.IdempotencyKey + `:o"`
	}
	code, out := as(t, e, tok, "POST", "/api/v0/sessions", sessBody)
	if code != 201 {
		t.Fatalf("ask: open a session in the asker's workspace: %d %s", code, out)
	}
	var sc SessionCreated
	if err := json.Unmarshal([]byte(out), &sc); err != nil {
		t.Fatal(err)
	}
	if code, out := as(t, e, tok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+sc.Session+`"}`+onKey+`}`); code != 201 {
		t.Fatalf("ask: register the on over %s: %d %s", sc.Session, code, out)
	}
	turnBody := strings.Replace(body, "{", `{"session":"`+sc.Session+`",`, 1)
	code, out = as(t, e, tok, "POST", "/api/v0/turns", turnBody)
	if code != 202 {
		t.Fatalf("ask %s: %d %s", turnBody, code, out)
	}
	var s Started
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

// askRaw does ask's two steps but returns the turn POST's status and body
// instead of asserting it started, for a test that expects the start to be
// capped (depth, per-turn jobs, cost): the cap fires when the turn is created,
// so the session is opened first and the turn refused.
func askRaw(t *testing.T, e *env, tok, body string) (int, string) {
	t.Helper()
	code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{}`)
	if code != 201 {
		t.Fatalf("askRaw: open a session: %d %s", code, out)
	}
	var sc SessionCreated
	if err := json.Unmarshal([]byte(out), &sc); err != nil {
		t.Fatal(err)
	}
	return as(t, e, tok, "POST", "/api/v0/turns", strings.Replace(body, "{", `{"session":"`+sc.Session+`",`, 1))
}

// callAskAgent drives the ask_agent app through the MCP endpoint with a turn's
// own token and returns the started turn and session from the app's result.
func callAskAgent(t *testing.T, e *env, tok, body string) (turn, session string) {
	t.Helper()
	code, out := as(t, e, tok, "POST", "/api/v0/mcp", body)
	if code != 200 {
		t.Fatalf("mcp ask_agent: %d %s", code, out)
	}
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil {
		t.Fatalf("mcp reply %s: %v", out, err)
	}
	if env.Result.IsError || len(env.Result.Content) == 0 {
		t.Fatalf("ask_agent app failed: %s", out)
	}
	var r struct{ Turn, Session string }
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &r); err != nil {
		t.Fatalf("app output %q: %v", env.Result.Content[0].Text, err)
	}
	return r.Turn, r.Session
}

// The real ask_agent app, end to end through MCP: one tool call opens a
// session, registers the on over it and starts the turn (its three Arazzo
// steps, apps.go), the asked turn says who asked it, a retry returns the same
// turn (the derived idempotency key), and the reply is delivered back to the
// asking session.
func TestAskAgentAppDelivers(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	repo := gitRepo(t)
	root := e.firstTurn(t, repo, "claude", "root")
	tok := tokenOf(t, dir, "root")

	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"quick"}}}`
	turn, session := callAskAgent(t, e, tok, call)
	if turn == "" || session == "" {
		t.Fatalf("ask_agent returned turn=%q session=%q", turn, session)
	}
	// A retry (the SAME JSON-RPC id) returns the same turn, not a second one.
	// This is API idempotency: the asked turn is only queued, not yet run.
	if turn2, _ := callAskAgent(t, e, tok, call); turn2 != turn {
		t.Fatalf("a retry started a new turn: %s vs %s", turn2, turn)
	}
	// A FRESH call (a different JSON-RPC id) with the same arguments is a new
	// ask: a different turn, not the completed one (found in review 2026-11-19).
	fresh := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"quick"}}}`
	turn3, session3 := callAskAgent(t, e, tok, fresh)
	if turn3 == turn {
		t.Fatalf("a fresh ask with the same args reused the completed turn: %s", turn3)
	}
	// GET /api/v0/ons lists the ons the asks registered over the sessions they
	// opened, for the main token and for the asking turn's own, by the session
	// they deliver to: one per ask, a retry adding none.
	for _, tk := range []string{token, tok} {
		if got := onWatches(t, e, tk, root.Session); !slices.Equal(got, []string{session, session3}) {
			t.Errorf("GET /api/v0/ons?session=root before delivery: %v, want [%s %s]", got, session, session3)
		}
	}
	// The asked turns run in the asker's workspace lane, after the asker's turn
	// ends, so release root; then the runner starts the first asked turn (check
	// its origin) and BOTH replies come back to the asking session as later turns.
	release(dir, "root")
	asked := waitAskedTurn(t, e, session)
	if o := asked.Origin; o == nil || o.Kind != event.OriginAsked || o.Turn != root.Turn {
		t.Errorf("asked turn origin %+v, want asked by %s", o, root.Turn)
	}
	got := deliverUntil(t, e, root.Session, 2)
	delivered := map[string]bool{}
	for _, tn := range got {
		if tn.Origin != nil {
			delivered[tn.Origin.Turn] = true
		}
	}
	if !delivered[turn] || !delivered[turn3] {
		t.Fatalf("the asked replies were not both delivered to root (want %s and %s): %+v", turn, turn3, got)
	}
	// An on over a session stays after it fires: a later turn of the asked
	// session comes back too.
	if got := onWatches(t, e, token, root.Session); !slices.Equal(got, []string{session, session3}) {
		t.Fatalf("ons after delivery: %v, want both still listed", got)
	}
}

// onWatches is what the ons delivering to session watch, as tok lists them:
// the watched session, or the turn of an on over one turn.
func onWatches(t *testing.T, e *env, tok, session string) []string {
	t.Helper()
	code, out := as(t, e, tok, "GET", "/api/v0/ons?session="+session, "")
	var l OnList
	if code != 200 || json.Unmarshal([]byte(out), &l) != nil {
		t.Fatalf("GET /api/v0/ons: %d %s", code, out)
	}
	watched := []string{}
	for _, on := range l.Ons {
		if on.Filter != nil {
			watched = append(watched, on.Filter.Session)
		} else {
			watched = append(watched, on.Turn)
		}
	}
	return watched
}

// ask_agent's startTurn step does not wait for a runner (POST /turns never
// waits, C1 2026-11-25): it returns once the turn is recorded, so registerOn runs in
// the same tool call even while the turn is only queued. Here the asked session
// is in root's scratch (scratch: asker), so the asked turn waits in the
// scratch's lane while root runs, and cannot start during the call — yet
// the app returns its id and its on is registered. When root ends and the asked
// turn finally runs, its reply still delivers.
func TestAskAgentAppQueuedStillGetsOn(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	root := startTurn(t, e, `{"agent":"claude","prompt":"root"}`)
	tok := tokenOf(t, dir, "root") // root is running now, in its scratch's lane

	turn, asked := callAskAgent(t, e, tok,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"quick","scratch":"asker"}}}`)
	if turn == "" {
		t.Fatal("ask_agent returned no turn")
	}
	// The asked turn is only queued: root holds the scratch's lane.
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil || j.State != queue.Queued {
		t.Fatalf("asked turn state %q (err %v), want queued", j.State, err)
	}
	// Yet its on is registered, watching the asked session, to deliver to root.
	ons, err := e.q.ListOns(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, o := range ons {
		if o.Filter.Session == asked && o.Session == root.Session {
			found = true
		}
	}
	if !found {
		t.Fatalf("no on watching the asked session %s for %s: %+v", asked, root.Session, ons)
	}
	// Release root; the lane frees, the asked turn runs and ends, and its reply
	// delivers back to root through the on registered while it was queued.
	release(dir, "root")
	got := deliverUntil(t, e, root.Session, 1)
	if got[0].Origin == nil || got[0].Origin.Turn != turn {
		t.Fatalf("the queued turn's reply did not deliver: %+v", got)
	}
}

// The 2026-11-26 case through the API and a runner over HTTP (Grok review
// evt_e3e61c1e333c80c6, P1): the person's coordinator asks for three builders
// while its turn runs; ask_agent opens their sessions in its scratch, so
// they queue in its lane. The person then sends the coordinator a message.
// When the coordinator's turn ends, the message runs before any builder: a
// queued delegated turn holds no lane. Before the fix it ran after all three.
func TestPersonsMessageGoesAheadOfAskedBuilders(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	root := startTurn(t, e, `{"agent":"claude","prompt":"root"}`)
	tok := tokenOf(t, dir, "root")
	for i, b := range []string{"b1", "b2", "b3"} {
		turn, _ := callAskAgent(t, e, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":%q,"scratch":"asker"}}}`, i+1, b))
		if j, err := e.q.JobByTurn(queue.DefaultTeam, turn); err != nil || j.State != queue.Queued {
			t.Fatalf("builder %s: %q %v, want queued behind the coordinator", b, j.State, err)
		}
	}
	msg := startTurn(t, e, fmt.Sprintf(`{"session":%q,"agent":"claude","prompt":"next"}`, root.Session))
	// Same agent as the running turn: offered to it as a note (steer), and
	// queued behind it only as the fallback. The fake agent makes no model
	// call, so the note is never taken and the message runs as a turn.
	if msg.State != queue.MessagePending || msg.Steer != queue.SteerOffered || msg.Ahead != 1 {
		t.Fatalf("the person's message: %+v, want pending behind the coordinator's running turn only", msg)
	}
	release(dir, "root")
	tokenOf(t, dir, "next")
	for _, b := range []string{"b1", "b2", "b3"} {
		if _, err := os.Stat(filepath.Join(dir, "args-"+b)); err == nil {
			t.Fatalf("builder %s ran before the person's message", b)
		}
	}
	for _, p := range []string{"next", "b1", "b2", "b3"} {
		release(dir, p)
	}
}

// Through the API (Codex review evt_ffeb7b5ccdb2ee05): a turn token that
// starts a turn in its own root session, the person's session, starts
// delegated work, counted against the limit. The person's own next message in
// that session is not.
func TestAgentTurnInTheRootSessionIsDelegated(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	root := e.firstTurn(t, gitRepo(t), "claude", "root")
	tok := tokenOf(t, dir, "root")
	code, out := as(t, e, tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"agent":"claude","prompt":"again"}`, root.Session))
	var st Started
	if code != 202 || json.Unmarshal([]byte(out), &st) != nil {
		t.Fatalf("the agent's turn: %d %s", code, out)
	}
	j, err := e.q.JobByTurn(queue.DefaultTeam, st.Turn)
	d, derr := e.q.JobDelegated(queue.DefaultTeam, j.ID)
	if err != nil || derr != nil || !d || j.Tree != j.Session {
		t.Fatalf("the agent's turn in its root session: %+v %v, want delegated", j, err)
	}
	mine := startTurn(t, e, fmt.Sprintf(`{"session":%q,"agent":"claude","prompt":"mine"}`, root.Session))
	m, err := e.q.JobByTurn(queue.DefaultTeam, mine.Turn)
	if d, derr := e.q.JobDelegated(queue.DefaultTeam, m.ID); err != nil || derr != nil || d {
		t.Fatalf("the person's message: %+v %v, want not delegated", m, err)
	}
	for _, p := range []string{"root", "again", "mine"} {
		release(dir, p)
	}
}

// Client disconnect: the caller's request context is already cancelled when the
// handler runs, yet the app's steps run server-side, the on before the turn, so
// the reply still delivers (his call (a), 2026-11-19).
func TestAskAgentDisconnectStillDelivers(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	repo := gitRepo(t)
	root := e.firstTurn(t, repo, "claude", "root")
	tok := tokenOf(t, dir, "root")
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the client is gone before the handler runs
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"quick"}}}`
	req := httptest.NewRequest("POST", "http://127.0.0.1:"+e.port+"/api/v0/mcp", strings.NewReader(body)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	e.api.ServeHTTP(httptest.NewRecorder(), req)
	// The on was recorded, despite the dead client.
	ons, err := e.q.ListOns(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	if len(ons) != 1 || ons[0].Session != root.Session || ons[0].Filter.Session == "" {
		t.Fatalf("want one on delivering to root, got %+v", ons)
	}
	release(dir, "root")
	got := deliverUntil(t, e, root.Session, 1)
	if got[0].Origin == nil || got[0].Origin.Session != ons[0].Filter.Session {
		t.Fatalf("the reply did not deliver after the client disconnected: %+v", got)
	}
}

// Caller stopped: the asked session's on is recorded before its turn, so
// stopping the caller's own turn afterward cannot strand the reply — it still
// delivers to the caller's session.
func TestAskAgentCallerStoppedStillDelivers(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	repo := gitRepo(t)
	root := e.firstTurn(t, repo, "claude", "root")
	tok := tokenOf(t, dir, "root")
	turn, _ := callAskAgent(t, e, tok,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"quick"}}}`)
	// Stop the caller's own turn; its reply's on was already written.
	if code, out := as(t, e, token, "POST", "/api/v0/turns/"+root.Turn+"/stop", ""); code != 202 {
		t.Fatalf("stop the caller's turn: %d %s", code, out)
	}
	got := deliverUntil(t, e, root.Session, 1)
	if got[0].Origin == nil || got[0].Origin.Turn != turn {
		t.Fatalf("the reply did not deliver after the caller was stopped: %+v", got)
	}
}

// The public on routes honour the caller's token (0.6.8): a turn token
// registers an on over a session in its reach, its own session's too as the
// watched one, delivering to a session in its reach (its own by default), and
// removes an on its own turn made or one that delivers within its reach
// (O2.3); the main token names any session to watch and the session to deliver
// to. An on may not deliver in a circle.
func TestOnAPIAuth(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	// It works in a scratch: a turn in a folder may deliver to any session its
	// key may write to.
	p := startTurn(t, e, `{"agent":"claude","prompt":"parent"}`)
	ptok := tokenOf(t, dir, "parent")
	other := e.firstTurn(t, gitRepo(t), "claude", "other")
	child := ask(t, e, ptok, `{"agent":"claude","prompt":"child"}`)
	on := func(watch, to string) string {
		b := `{"event":"turn.completed","filter":{"session":"` + watch + `"}`
		if to != "" {
			b += `,"session":"` + to + `"`
		}
		return b + `}`
	}

	// A target outside its reach is refused; without one, its own is used,
	// and the on ask registered over the child's session is the one returned.
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(child.Session, other.Session)); code != 403 || !strings.Contains(out, turnDeliverRefused) {
		t.Fatalf("deliver to a session outside its reach: %d %s, want 403", code, out)
	}
	code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(child.Session, ""))
	if code != 201 {
		t.Fatalf("watch the child's session: %d %s", code, out)
	}
	var ov OnView
	if err := json.Unmarshal([]byte(out), &ov); err != nil {
		t.Fatal(err)
	}
	if ov.Filter == nil || ov.Filter.Session != child.Session || ov.Session != p.Session || ov.Turn != "" {
		t.Fatalf("on %+v, want filter.session %s session %s", ov, child.Session, p.Session)
	}
	// A session outside its own copies: its key lets it watch one.
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(other.Session, "")); code != 201 {
		t.Fatalf("watch another session: %d %s, want 201", code, out)
	}
	// A session it opened, though its own turn started nothing there yet.
	code, out = as(t, e, ptok, "POST", "/api/v0/sessions", `{}`)
	var gs SessionCreated
	if code != 201 || json.Unmarshal([]byte(out), &gs) != nil {
		t.Fatalf("open a session: %d %s", code, out)
	}
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(gs.Session, "")); code != 201 || !strings.Contains(out, `"session":"`+p.Session+`"`) {
		t.Fatalf("watch a session it opened: %d %s, want 201 to its own session", code, out)
	}
	// A key with '/' is refused, the same validator POST /turns uses: this is
	// what reserves the internal delivery/ result/ apply/ namespaces (his call,
	// 2026-11-19; found by grok).
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+gs.Session+`"},"idempotency_key":"delivery/x"}`); code != 400 {
		t.Fatalf("on with a '/' key: %d %s, want 400", code, out)
	}
	// Its own session into itself, or the child's results back into the
	// child: a circle, 409.
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(p.Session, "")); code != 409 || !strings.Contains(out, "circle") {
		t.Fatalf("watch its own session into itself: %d %s, want 409", code, out)
	}
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", on(p.Session, child.Session)); code != 409 {
		t.Fatalf("deliver the parent's results to the child it watches: %d %s, want 409", code, out)
	}
	// The main token must name a session to deliver to (400), and a session
	// that does not exist is 404.
	if resp, out := do(t, e.req(t, "POST", "/api/v0/ons", strings.NewReader(on(child.Session, "")))); resp.StatusCode != 400 {
		t.Fatalf("main without session: %d %s, want 400", resp.StatusCode, out)
	}
	if resp, out := do(t, e.req(t, "POST", "/api/v0/ons", strings.NewReader(on("s_nope", p.Session)))); resp.StatusCode != 404 {
		t.Fatalf("main unknown session: %d %s, want 404", resp.StatusCode, out)
	}
	// The main token may watch any session and deliver to any it names.
	if resp, out := do(t, e.req(t, "POST", "/api/v0/ons", strings.NewReader(on(other.Session, p.Session)))); resp.StatusCode != 201 {
		t.Fatalf("main any session: %d %s, want 201", resp.StatusCode, out)
	}
	if code, out := as(t, e, ptok, "DELETE", "/api/v0/ons/"+ov.ID, ""); code != 204 {
		t.Fatalf("maker remove: %d %s, want 204", code, out)
	}
	// An old on of control's own (a put-away) is no agent's to turn off.
	builtin := oldPutAwayOn(t, e.jobsDB)
	if code, out := as(t, e, ptok, "DELETE", "/api/v0/ons/"+builtin, ""); code != 404 {
		t.Fatalf("a turn token removes the built-in on: %d %s, want 404", code, out)
	}
	release(dir, "parent")
	release(dir, "other")
}

// An on does not count as work asked for (0.6.8; the coordinator's gap of
// 2026-11-27, whose ons used its whole tree budget), and since 0.6.11 no count
// cap is left: a turn that asked for one job and registered ons asks on,
// past the old tree cap of 2.
func TestOnsDoNotCountAsAskedWork(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	e.firstTurn(t, gitRepo(t), "claude", "parent")
	ptok := tokenOf(t, dir, "parent")
	ask(t, e, ptok, `{"agent":"claude","prompt":"child"}`)
	for range 3 {
		code, out := as(t, e, ptok, "POST", "/api/v0/sessions", `{}`)
		var sc SessionCreated
		if code != 201 || json.Unmarshal([]byte(out), &sc) != nil {
			t.Fatalf("open a session: %d %s", code, out)
		}
		if code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+sc.Session+`"}}`); code != 201 {
			t.Fatalf("an on: %d %s", code, out)
		}
	}
	if code, out := askRaw(t, e, ptok, `{"agent":"claude","prompt":"quick"}`); code != 202 {
		t.Fatalf("the second ask after four ons: %d %s, want it to start", code, out)
	}
	if code, out := askRaw(t, e, ptok, `{"agent":"claude","prompt":"quick"}`); code != 202 {
		t.Fatalf("the third ask, past the retired tree cap: %d %s, want it to start", code, out)
	}
	release(dir, "parent")
	release(dir, "child")
}

// The coordinator's case (0.6.8, landing gap of 2026-11-27): a coordinator
// asks a builder with ask_agent, and the builder asks a reviewer with
// ask_agent, naming what to review. The one on ask_agent registered over the builder's session
// carries the builder's work to the coordinator once, when it is done (0.6.11):
// not the builder's own turn, which ended with the review out, but the later
// turn that carries the review's result. No on is registered by hand. Before
// 0.6.8, the coordinator heard only the builder's first turn, and the review
// reached the builder alone.
func TestReviewResultReachesWhoAskedForTheWork(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	coord := e.firstTurn(t, gitRepo(t), "claude", "coord")
	ctok := tokenOf(t, dir, "coord")
	_, builder := callAskAgent(t, e, ctok,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"claude","prompt":"builder"}}}`)
	// The builder shares the coordinator's workspace lane: it runs once the
	// coordinator's turn ends.
	release(dir, "coord")
	btok := tokenOf(t, dir, "builder")
	code, out := as(t, e, btok, "POST", "/api/v0/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"ask_agent","arguments":{"agent":"codex","prompt":"Review PR #1 at commit abc"}}}`)
	if code != 200 || strings.Contains(out, `"isError":true`) {
		t.Fatalf("the review asked by the builder: %d %s", code, out)
	}
	release(dir, "builder")
	// The builder hears the review; then the coordinator hears the builder
	// once, with the turn that read it.
	intoBuilder := deliverUntil(t, e, builder, 1)
	got := deliverUntil(t, e, coord.Session, 1)
	// Once that turn has ended, more sweeps: an on that fired twice queues a
	// second job into the coordinator's session as the sweep runs.
	waitEnded(t, e, got[0].ID)
	for range 10 {
		got = deliverUntil(t, e, coord.Session, 1)
	}
	all, err := e.q.List(queue.DefaultTeam, queue.Filter{Session: coord.Session}, 50)
	if err != nil {
		t.Fatal(err)
	}
	var results int
	for _, j := range all {
		if j.Links.ResultOf != nil {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("%d results queued into the coordinator's session, want 1", results)
	}
	if len(got) != 1 || got[0].Origin == nil || got[0].Origin.Session != builder || got[0].Origin.Turn != intoBuilder[0].ID {
		t.Fatalf("the coordinator heard %+v, want the builder's turn that carries the review (%s), once", got, intoBuilder[0].ID)
	}
	// One on delivers to the coordinator: the one ask_agent registered.
	if ons := onWatches(t, e, token, coord.Session); !slices.Equal(ons, []string{builder}) {
		t.Fatalf("ons delivering to the coordinator: %v, want the one over the builder's session", ons)
	}
}

// A turn asks two agents with its token, in the person's folder: each runs
// there too, says who asked it, and its result comes back to the asking session
// as a later turn of its own, naming no path. A review it
// asks for comes back too. The asked turns read the tree, never write to
// their asker's session, and cancel only asked work.
func TestAskFanOutAndDeliver(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	repo := gitRepo(t)
	p := e.firstTurn(t, repo, "claude", "parent")
	ptok := tokenOf(t, dir, "parent")

	c1 := ask(t, e, ptok, `{"agent":"claude","prompt":"one"}`)
	c2 := ask(t, e, ptok, `{"agent":"codex","prompt":"two"}`)
	w0 := pwdOf(t, dir, "parent")
	if !sameFolder(w0, repo) {
		t.Fatalf("the parent ran in %s, want the folder itself", w0)
	}
	// The asker's token reads across its tree, and a turn carries no folder or
	// mode of its own.
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/api/v0/sessions/" + c1.Session + "/events", "", 200},
		{"GET", "/api/v0/turns?session=" + c2.Session, "", 200},
		{"GET", "/api/v0/turns/" + c1.Turn, "", 200},
		{"GET", "/api/v0/sessions/" + c1.Session, "", 200},
		{"POST", "/api/v0/turns", `{"agent":"claude","prompt":"x","isolate":false}`, 400},
		{"POST", "/api/v0/turns", `{"agent":"claude","prompt":"x","folder":"` + filepath.Dir(repo) + `"}`, 400},
	} {
		if code, out := as(t, e, ptok, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("parent %s %s: %d %s, want %d", tc.method, tc.path, code, out, tc.want)
		}
	}

	// The children run one at a time in the asker's folder, after the asker's turn
	// ends (the workspace lane). While "one" runs, its token reads across the
	// tree but writes to no other session and does not stop the person's work.
	release(dir, "parent")
	ctok := tokenOf(t, dir, "one")
	w1 := pwdOf(t, dir, "one")
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"GET", "/api/v0/sessions/" + p.Session + "/events", "", 200},
		{"GET", "/api/v0/sessions/" + c2.Session + "/events", "", 200},
		// It may stop any turn it may read, as its owner may (O2.3): the
		// person's turn has ended here, so the stop passes the door and is 409.
		// A continuation in its reach is TestAskTokenContinuesTheAskedSession.
		{"POST", "/api/v0/turns/" + p.Turn + "/stop", "", 409},
	} {
		if code, out := as(t, e, ctok, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("child %s %s: %d %s, want %d", tc.method, tc.path, code, out, tc.want)
		}
	}
	release(dir, "one")
	w2 := pwdOf(t, dir, "two")
	release(dir, "two")
	if w1 != w0 || w2 != w0 {
		t.Fatalf("asked turns not in the asker's folder: parent %s, one %s, two %s", w0, w1, w2)
	}
	// Both asked turns ran; each names who asked it.
	for _, c := range []Started{c1, c2} {
		list, err := e.store.Turns(store.TurnQuery{Session: c.Session, Limit: 5})
		if err != nil || len(list.Turns) != 1 {
			t.Fatalf("child %s: %v %+v", c.Session, err, list)
		}
		if o := list.Turns[0].Origin; o == nil || o.Kind != event.OriginAsked || o.Session != p.Session || o.Turn != p.Turn {
			t.Errorf("child %s origin %+v", c.Session, o)
		}
	}
	got := deliverUntil(t, e, p.Session, 2)
	byTurn := map[string]store.Turn{}
	for _, tn := range got {
		byTurn[tn.Origin.Turn] = tn
	}
	for c, w := range map[Started]string{c1: w1, c2: w2} {
		tn, ok := byTurn[c.Turn]
		if !ok {
			t.Fatalf("no result of %s delivered; got %+v", c.Turn, got)
		}
		// The list carries no prompt; the delivered prompt is read from the
		// single turn (the record).
		prompt, _, _, err := e.store.TurnText(tn.Session, tn.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The asked turn ran in the asker's folder (w == w0, checked above), and
		// the delivered result names the asked turn, not any path.
		if tn.Origin.Session != c.Session || tn.Origin.TurnKind != "turn" ||
			!strings.HasPrefix(prompt, "[AgentBus notice: result, from agent ") || !strings.Contains(prompt, "Turn: "+c.Turn+", completed") ||
			strings.Contains(prompt, "sessions/") || w != w0 {
			t.Errorf("result of %s in %s: %+v\n%s", c.Turn, w, tn.Origin, prompt)
		}
		// On the parent's own agent.
		if tn.Harness != "claude" {
			t.Errorf("result of %s ran on %s", c.Turn, tn.Harness)
		}
	}

	// B15: the review route is gone; a review is ask_agent with a prompt that
	// names what to review. A follow-up turn still continues the asker's session, and
	// a stop of asked work in the tree is allowed.
	j1, err := e.q.JobByTurn(queue.DefaultTeam, c1.Turn)
	if err != nil || j1.Ended == nil {
		t.Fatalf("child job: %v %+v", err, j1)
	}
	startTurn(t, e, `{"agent":"claude","session":"`+p.Session+`","prompt":"again"}`)
	atok := tokenOf(t, dir, "again")
	c3 := ask(t, e, atok, `{"agent":"claude","prompt":"three"}`)
	if code, out := as(t, e, atok, "POST", "/api/v0/turns/"+c3.Turn+"/stop", ""); code != 202 {
		t.Errorf("stop asked work: %d %s", code, out)
	}
	release(dir, "again")
	_ = got
}

// A chain of asks stops at the depth cap, and one turn's asks stop at the
// per-turn cap; each refusal says why. A turn's own token may rename its own
// session.
func TestAskCaps(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	folder := t.TempDir()
	// Depth: a chain root -> d1 -> d2, and d2's ask of d3 starts: the depth cap
	// (2 by default until 0.6.11) is retired. The chain shares one workspace and
	// runs one at a time, so release each asker to let the next run and get its
	// token.
	e.firstTurn(t, folder, "claude", "root")
	ask(t, e, tokenOf(t, dir, "root"), `{"agent":"claude","prompt":"d1"}`)
	release(dir, "root")
	ask(t, e, tokenOf(t, dir, "d1"), `{"agent":"claude","prompt":"d2"}`)
	release(dir, "d1")
	code, out := askRaw(t, e, tokenOf(t, dir, "d2"), `{"agent":"claude","prompt":"d3"}`)
	if code != 202 {
		t.Errorf("depth 3, past the retired depth cap: %d %s, want it to start", code, out)
	}
	release(dir, "d2")
	// One turn past the old per-turn count of 10: every ask starts.
	e.firstTurn(t, folder, "claude", "capper")
	ctok := tokenOf(t, dir, "capper")
	for i := 1; i <= 11; i++ {
		if code, out := askRaw(t, e, ctok, `{"agent":"claude","prompt":"quick"}`); code != 202 {
			t.Fatalf("ask %d by one turn: %d %s, want it to start", i, code, out)
		}
	}
	release(dir, "capper")

	// A turn's own token may rename its own session.
	ro := e.firstTurn(t, folder, "claude", "ro")
	code, out = as(t, e, tokenOf(t, dir, "ro"), "PATCH", "/api/v0/sessions/"+ro.Session, `{"title":"x"}`)
	if code != 200 {
		t.Errorf("a turn could not rename its own session: %d %s", code, out)
	}
	release(dir, "ro")
}

// A settings file that cannot be read never reaches a running turn. Within its
// request tree a turn token reads, lists agents, starts, reviews, stops and
// renames. In a copy, a session of another tree in its own copy is outside its
// authority, and it reaches nothing there. No route that changes agents or tokens
// opens to it.
func TestAskedWorkWithinItsAuthority(t *testing.T) {
	t.Parallel()
	perm := filepath.Join(t.TempDir(), settings.PolicyFile)
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(perm, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("")
	e, dir := askEnvWith(t, perm)
	folder := t.TempDir()
	root := e.firstTurn(t, folder, "claude", "root")
	tok := tokenOf(t, dir, "root")
	ask(t, e, tok, `{"agent":"claude","prompt":"quick"}`)
	ask(t, e, tok, `{"agent":"claude","prompt":"child"}`)
	code, out := askRaw(t, e, tok, `{"agent":"claude","prompt":"quick"}`)
	if code != 202 {
		t.Fatalf("past the old turn cap of 2: %d %s, want it to start", code, out)
	}
	// Phase 1 checks that need the asker's own live token: a broken file does
	// not reach it either, and it renames a session.
	write("home_files = all\n")
	if code, out := as(t, e, tok, "GET", "/api/v0/harnesses", ""); code != 200 {
		t.Errorf("a file broken mid-turn reached the running turn: %d %s", code, out)
	}
	write("")
	if code, out := as(t, e, tok, "PATCH", "/api/v0/sessions/"+root.Session, `{"title":"Named by a turn"}`); code != 200 || !strings.Contains(out, "Named by a turn") {
		t.Errorf("rename in the tree: %d %s", code, out)
	}
	// Phase 2: the asked "child" runs once the asker's turn ends. Its own token reads and renames what
	// its key may.
	release(dir, "root")
	child := tokenOf(t, dir, "child")
	// Another tree: a session the person started on their own, in its own
	// workspace, so it runs beside the child.
	other := e.firstTurn(t, t.TempDir(), "claude", "other")
	// The child's token reads, lists, starts, reviews, stops and renames
	// within its tree, the person's session included.
	for _, tc := range []struct {
		name, method, path, body string
	}{
		{"read the person's session", "GET", "/api/v0/sessions/" + root.Session + "/search?q=x", ""},
		{"read by query", "GET", "/api/v0/turns?session=" + root.Session, ""},
		{"read events by query", "GET", "/api/v0/sessions/" + root.Session + "/events?turn=" + root.Turn, ""},
		{"list agents", "GET", "/api/v0/harnesses", ""},
		{"rename the person's session", "PATCH", "/api/v0/sessions/" + root.Session, `{"title":"Named in the tree"}`},
	} {
		if code, out := as(t, e, child, tc.method, tc.path, tc.body); code != 200 {
			t.Errorf("%s: %d %s, want 200", tc.name, code, out)
		}
	}
	started := ask(t, e, child, `{"agent":"claude","prompt":"quick"}`)
	if code, out := as(t, e, child, "POST", "/api/v0/turns/"+started.Turn+"/stop", ""); code == 403 {
		t.Errorf("stop a turn its tree asked for: %d %s", code, out)
	}
	// Another tree the same: its key decides, not the tree.
	for _, tc := range []struct {
		name, method, path, body string
		want                     int
	}{
		{"read another tree", "GET", "/api/v0/sessions/" + other.Session + "/search?q=x", "", 200},
		{"read another tree by query", "GET", "/api/v0/turns?session=" + other.Session, "", 200},
		{"rename another tree's session", "PATCH", "/api/v0/sessions/" + other.Session, `{"title":"x"}`, 200},
		{"stop another tree's turn", "POST", "/api/v0/turns/" + other.Turn + "/stop", "", 202},
	} {
		if code, out := as(t, e, child, tc.method, tc.path, tc.body); code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, code, out, tc.want)
		}
	}
	// No cost stops asking (the cap went in 0.7.4), and a retry of a request
	// already made gets its job.
	const keyed = `{"agent":"claude","prompt":"quick","idempotency_key":"k-cost"}`
	first := ask(t, e, child, keyed)
	cost := 1000.0
	if _, _, err := e.store.Append(event.Event{ID: "evt_cost", Kind: event.ModelResponded, Time: time.Now().UTC(),
		Session: root.Session, Turn: root.Turn, Exchange: "x-cost", Status: 200, CostUSD: &cost}); err != nil {
		t.Fatal(err)
	}
	if code, out := as(t, e, child, "POST", "/api/v0/turns", `{"session":"`+first.Session+`","agent":"claude","prompt":"quick"}`); code != 202 {
		t.Errorf("asking in a tree that has cost a lot: %d %s", code, out)
	}
	if again := ask(t, e, child, keyed); !again.Existing || again.Turn != first.Turn {
		t.Errorf("a retry: %+v, want turn %s again", again, first.Turn)
	}
	for _, p := range []string{"root", "child"} {
		release(dir, p)
	}
}

// A turn token's ask answers at once (C1, 2026-11-25: wait is gone). The
// asked turn runs in the asker's workspace lane after the asker's turn ends,
// so it answers queued, and the answer comes back as a later turn. A wait
// query a client still sends is ignored.
func TestAskAnswersAtOnce(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	e.firstTurn(t, t.TempDir(), "claude", "root")
	tok := tokenOf(t, dir, "root")
	for _, path := range []string{"/api/v0/turns", "/api/v0/turns?wait=true", "/api/v0/turns?wait=false"} {
		code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{}`)
		if code != 201 {
			t.Fatalf("open a session: %d %s", code, out)
		}
		var sc SessionCreated
		if err := json.Unmarshal([]byte(out), &sc); err != nil {
			t.Fatal(err)
		}
		body := `{"session":"` + sc.Session + `","agent":"claude","prompt":"q"}`
		if code, out := as(t, e, tok, "POST", path, body); code != 202 || !strings.Contains(out, `"state":"submitted"`) {
			t.Errorf("%s: %d %s, want 202 queued", path, code, out)
		}
	}
	release(dir, "root")
}

// An asked agent is told where it was asked from, in a line of its
// instructions and in its own turn's origin; its environment holds nothing
// of it (0.6.12). With its own token it reads the turn that asked.
func TestAskedAgentReadsTheTurnThatAsked(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644)
	root := e.firstTurn(t, folder, "claude", "root")
	tok := tokenOf(t, dir, "root")
	child := ask(t, e, tok, `{"agent":"claude","prompt":"child"}`)
	release(dir, "root")
	childTok := tokenOf(t, dir, "child")
	if b, _ := os.ReadFile(filepath.Join(dir, "env-child")); strings.Contains(string(b), "AGENTBUS_ASKED_BY") {
		t.Error("the child's environment names who asked")
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args-child"))
	// The line names who asked and points the agent at the tool calls route
	// through call_api.
	for _, want := range []string{"from session " + root.Session + ", turn " + root.Turn,
		`read_api "/api/v0/turns/` + root.Turn + "/tools?session=" + root.Session} {
		if !strings.Contains(string(args), want) {
			t.Errorf("the child's instructions do not name %s: %s", want, args)
		}
	}
	// The record says the same, from the asking turn's token: the child's
	// own turn names who asked it.
	code, out := as(t, e, childTok, "GET", "/api/v0/turns?session="+child.Session, "")
	var own struct {
		Turns []struct {
			Origin *event.Origin `json:"origin"`
		} `json:"turns"`
	}
	if err := json.Unmarshal([]byte(out), &own); code != 200 || err != nil || len(own.Turns) != 1 || own.Turns[0].Origin == nil ||
		own.Turns[0].Origin.Kind != event.OriginAsked || own.Turns[0].Origin.Session != root.Session || own.Turns[0].Origin.Turn != root.Turn {
		t.Errorf("the child's own turn: %d %s", code, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "env-root")); strings.Contains(string(b), "AGENTBUS_ASKED_BY") {
		t.Error("the person's own turn says it was asked")
	}
	if code, out := as(t, e, childTok, "GET", "/api/v0/turns/"+root.Turn+"?session="+root.Session, ""); code != 200 || !strings.Contains(out, `"prompt":"root"`) {
		t.Fatalf("the child reads the turn that asked: %d %s", code, out)
	}
	release(dir, "child")
}

// A delivery that cannot be made is refused, and the record says so. A
// delivered turn runs on the agent of the session it goes to: with that agent
// removed, the parent's two ons over its own session, into two sessions of its
// own, deliver nothing, and delivery.refused in each says why. Until 0.7.4 the
// refusal here was the cost cap's; what the tree has cost is no reason now.
func TestDeliveryRefusedIsOnTheRecord(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	p := e.firstTurn(t, gitRepo(t), "claude", "parent")
	ptok := tokenOf(t, dir, "parent")
	var into []string
	for range 2 {
		code, out := as(t, e, ptok, "POST", "/api/v0/sessions", `{}`)
		var sc SessionCreated
		if code != 201 || json.Unmarshal([]byte(out), &sc) != nil {
			t.Fatalf("open a session: %d %s", code, out)
		}
		// A session a turn opens reports to it (reportBackOn), so an on
		// delivering the parent's replies into it would be a circle: remove
		// that one first, as the 409 says.
		code, out = as(t, e, ptok, "GET", "/api/v0/ons", "")
		var ons OnList
		if code != 200 || json.Unmarshal([]byte(out), &ons) != nil {
			t.Fatalf("list ons: %d %s", code, out)
		}
		for _, o := range ons.Ons {
			if o.Filter != nil && o.Filter.Session == sc.Session {
				if code, out := as(t, e, ptok, "DELETE", "/api/v0/ons/"+o.ID, ""); code/100 != 2 {
					t.Fatalf("remove the on the session reports through: %d %s", code, out)
				}
			}
		}
		if code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+p.Session+`"},"session":"`+sc.Session+`"}`); code != 201 {
			t.Fatalf("an on: %d %s", code, out)
		}
		into = append(into, sc.Session)
	}
	const removed = "agent Gone was removed"
	gone := func(ids.SessionID, queue.Spec) (queue.Spec, string, error) { return queue.Spec{}, removed, nil }
	spent := 1000.0
	if _, _, err := e.store.Append(event.Event{ID: "evt_cost_parent", Kind: event.ModelResponded, Time: time.Now().UTC(),
		Session: p.Session, Turn: p.Turn, Exchange: "x-cost", Status: 200, CostUSD: &spent}); err != nil {
		t.Fatal(err)
	}
	release(dir, "parent")
	waitEnded(t, e, p.Turn)
	delivered := func(session string) []queue.Job {
		all, err := e.q.List(queue.DefaultTeam, queue.Filter{Session: session}, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []queue.Job
		for _, j := range all {
			if j.Links.ResultOf != nil && j.Links.ResultOf.Turn == p.Turn {
				out = append(out, j)
			}
		}
		return out
	}
	var why string
	testwait.Until(t, "delivery.refused on the record", func() bool {
		if _, _, err := jobs.RecordTurnEnds(e.q, e.store, nil, time.Now().Add(time.Hour), 200); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.FireWatchOns(queue.DefaultTeam, recordReader(e.store), nil, nil, gone); err != nil {
			t.Fatal(err)
		}
		if code, out := as(t, e, token, "GET", "/api/v0/sessions/"+into[1]+"/events", ""); code == 200 && strings.Contains(out, `"kind":"delivery.refused"`) {
			why = out
		}
		return why != ""
	})
	for _, s := range into {
		if d := delivered(s); len(d) != 0 {
			t.Fatalf("into %s: %+v, want none, its agent removed", s, d)
		}
	}
	if !strings.Contains(why, removed) || !strings.Contains(why, `"turn":"`+p.Turn+`"`) {
		t.Fatalf("the refusal on the record: %q, want the removed agent and the parent's turn as the work", why)
	}
}

// A workspace sent empty is refused for every token, never read as left out
// (gap 12-07: "workspace":"" made a session with no workspace, and a turn was
// queued in it). A turn token that leaves it out still opens beside itself.
func TestSessionWithAnEmptyWorkspaceIsRefused(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	e.firstTurn(t, t.TempDir(), "claude", "root")
	tok := tokenOf(t, dir, "root")
	for _, who := range []struct{ name, tok string }{{"the main token", token}, {"a turn token", tok}} {
		if code, out := as(t, e, who.tok, "POST", "/api/v0/sessions", `{"workspace":""}`); code != 400 {
			t.Errorf("%s with an empty workspace: %d %s, want 400", who.name, code, out)
		}
	}
	if code, out := as(t, e, tok, "POST", "/api/v0/sessions", `{}`); code != 201 {
		t.Errorf("a turn token leaving workspace out: %d %s, want 201", code, out)
	}
}
