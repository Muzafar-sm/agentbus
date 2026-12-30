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
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// runService starts the service with the test binary standing in for every
// agent, through its lookPath seam. Own replay is off, so claude's next turns
// use --resume as codex's do: the fake agent makes no real model call, so no
// turn has a reply to replay. replay_test.go starts a service with it on.
func runService(t *testing.T, home string, getenv func(string) string, grace time.Duration) *service {
	return runServiceWith(t, home, getenv, grace, "http://127.0.0.1:1", true)
}

// waitFirstReport waits for the built-in runner's first report to land as
// runner.reported. A test that reads every event the record stored in a
// window waits for it first: it lands once, after the first probe, and
// would else fall in the window (it did under -race, 0.6.14's gate).
func waitFirstReport(t *testing.T, svc *service) {
	t.Helper()
	waitFor(t, "the runner's first report", func() bool {
		recs, err := svc.store.After(0, store.Filter{Only: true, Kinds: []string{string(event.RunnerReported)}}, 1)
		return err == nil && len(recs) > 0
	})
}

func runServiceWith(t *testing.T, home string, getenv func(string) string, grace time.Duration, upstream string, noReplay bool) *service {
	t.Helper()
	return runServiceVendors(t, home, getenv, grace, upstream, "http://127.0.0.1:1", noReplay)
}

func runServiceVendors(t *testing.T, home string, getenv func(string) string, grace time.Duration, upstream, chatgpt string, noReplay bool) *service {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	// codex's config is read for the person's own developer_instructions;
	// an empty one, so the machine's own config never changes a test.
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	// agentbus up (the personal runner) now runs sessions in the person's real
	// home, so give the tests a clean temp HOME and clear CLAUDE_CONFIG_DIR
	// (claude.OwnServers reads it before HOME): the machine's own ~/.claude
	// (its MCP servers, config) must never change a test.
	ownEnv(t).Setenv("HOME", t.TempDir())
	ownEnv(t).Setenv("CLAUDE_CONFIG_DIR", "")
	// The service's own environment must not send an agent elsewhere.
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL(upstream),
		chatgpt: mustURL(chatgpt), logf: t.Logf, getenv: getenv, runGrace: grace,
		lookPath: func(string) (string, error) { return self, nil }, noReplay: noReplay,
		heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	return svc
}

type runEvent struct {
	Kind      string `json:"kind"`
	Session   string `json:"session"`
	Agent     string `json:"agent"`
	Folder    string `json:"folder"`
	FolderRef string `json:"folder_ref"`
	Hold      string `json:"hold"`
	ExitCode  *int   `json:"exit_code"`
	ResumeID  string `json:"resume_id"`
	Stopped   bool   `json:"stopped"`
	ErrorTail string `json:"error_tail"`
	State     string `json:"state"`
	Error     string `json:"error"`
}

func runEvents(t *testing.T, st *store.Store, session string) []runEvent {
	t.Helper()
	recs, err := st.After(0, store.Filter{Session: session, Only: true}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	var out []runEvent
	for _, r := range recs {
		var e runEvent
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func closedEvent(evs []runEvent) *runEvent {
	for i := range evs {
		if evs[i].Kind == "run.ended" {
			return &evs[i]
		}
	}
	return nil
}

func waitClosed(t *testing.T, st *store.Store, session string) runEvent {
	t.Helper()
	var c *runEvent
	waitFor(t, "run.ended", func() bool { c = closedEvent(runEvents(t, st, session)); return c != nil })
	return *c
}

// waitEnded waits for turn's job to end and answers it. A turn is done when
// its job is: the job ends only once its outcome (turn.changed) is in the
// record, so a test that waits here reads the whole turn at once. Its
// run.ended, in the record a moment before, is not that point.
func waitEnded(t *testing.T, svc *service, turn string) queue.Job {
	t.Helper()
	var j queue.Job
	waitFor(t, "the turn's job ended", func() bool {
		var err error
		j, err = svc.queue.JobByTurn(queue.DefaultTeam, turn)
		return err == nil && j.Ended != nil
	})
	return j
}

// waitIdle waits until none of session's jobs is open: each has ended, so
// each one's outcome is in the record and nothing more is written for them.
func waitIdle(t *testing.T, svc *service, session string) {
	t.Helper()
	waitFor(t, "the session's jobs ended", func() bool {
		js, err := svc.queue.List(queue.DefaultTeam, queue.Filter{Session: session, Open: true}, 10)
		return err == nil && len(js) == 0
	})
}

func readReport(t *testing.T, path string) fakeReport {
	t.Helper()
	var b []byte
	waitFor(t, "the fake agent's report", func() bool {
		var err error
		b, err = os.ReadFile(path)
		return err == nil
	})
	var r fakeReport
	if err := json.Unmarshal(b, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func envValue(env []string, k string) (string, bool) {
	for _, kv := range env {
		if name, v, _ := strings.Cut(kv, "="); name == k {
			return v, true
		}
	}
	return "", false
}

func TestRunSetsBaseURLInChildOnlyAndClosesWithExitCode(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "3")
	folder := t.TempDir()

	// The turn runs in folder itself, which events name.
	out, raw := postRunRunning(t, svc, tok, map[string]any{"agent": "claude", "folder": folder,
		"prompt": "--dangerously-skip-permissions hello", "model": "haiku"})
	id, _ := out["session"].(string)
	turn, _ := out["turn"].(string)
	base, _ := out["base_url"].(string)
	if id == "" || turn == "" || base != turnBase(t, svc, id, turn) {
		t.Fatalf("reply %s", raw)
	}

	waitEnded(t, svc, turn)
	c := waitClosed(t, svc.store, id)
	if c.ExitCode == nil || *c.ExitCode != 3 || c.Hold == "" {
		t.Fatalf("run.ended %+v, want exit_code 3 and a hold", c)
	}
	// Nothing writes session.registered any more: run.started carries
	// the agent and folder, and the run stores its turn's turn.started.
	// The turn ran in the folder itself (direct), so AgentBus keeps no record
	// of what it changed (0.6.5): no turn.changed.
	evs := runEvents(t, svc.store, id)
	kinds := make([]string, len(evs))
	for i, e := range evs {
		kinds[i] = e.Kind
	}
	if got := strings.Join(kinds, " "); got != "session.created session.agent run.started turn.started context.added run.ended" || evs[2].Hold != c.Hold {
		t.Fatalf("events %s: %+v", got, evs)
	}
	// The folder by its reference only: its path stays on its machine, in
	// agentbus up as in server (DESIGN_0_6_11 3.1a).
	if evs[2].Agent != "claude" || evs[2].Folder != "" || evs[2].FolderRef != folders.Ref(folder) {
		t.Fatalf("run.started %+v, want agent claude and the folder's reference, no path", evs[2])
	}

	r := readReport(t, report)
	// The gateway address reaches the child through --settings, not a process
	// env var: a user's own settings.json "env" overrides the env var but not
	// --settings, so recording and review cannot be bypassed
	// (VERIFY_copy_level.md check 2).
	if u, _ := envValue(r.Env, "ANTHROPIC_BASE_URL"); u == base {
		t.Fatalf("child ANTHROPIC_BASE_URL env is the gateway %q, want it only in --settings", u)
	}
	if got := ownEnv(t).Getenv("ANTHROPIC_BASE_URL"); got != "" {
		t.Fatalf("the service's own ANTHROPIC_BASE_URL changed to %q", got)
	}
	if s := settingsArg(r.Args); !strings.Contains(s, `"ANTHROPIC_BASE_URL":"`+base+`"`) {
		t.Fatalf("--settings %q, want it to carry the gateway %q", s, base)
	}
	// The prompt comes last, after --, so a prompt shaped like a flag stays a prompt.
	want := "--settings SETTINGS -p --output-format json --append-system-prompt HINT --allowedTools EDIT,Bash,mcp__agentbus --mcp-config MCP --no-chrome --disallowedTools PROTECT,Task,Agent,Workflow,ListAgents,SendMessage,Monitor,TaskOutput,TaskStop --model haiku -- --dangerously-skip-permissions hello"
	if got := argsOf(t, r.Args, id); got != want {
		t.Fatalf("child args %q, want %q", got, want)
	}
	wantDir, _ := filepath.EvalSymlinks(folder)
	if gotDir, _ := filepath.EvalSymlinks(r.Cwd); gotDir != wantDir {
		t.Fatalf("child folder %q, want %q", gotDir, wantDir)
	}
	all := strings.Join(r.Env, "\n") + strings.Join(r.Args, "\n")
	if strings.Contains(all, tok) {
		t.Fatal("the token reached the child")
	}
	// The turn's own token for its tool server, in its environment as every
	// agent's key is (harness.ToolsKeyEnv), and beside it control's address
	// as the runner reaches it (harness.URLEnv, 2026-12-21).
	if r.ToolsBase != "http://"+svc.addr {
		t.Errorf("child's tool server at %q, want http://%s", r.ToolsBase, svc.addr)
	}
	// Control's, which its model calls carry to up's relay too.
	if v := r.ToolsToken; !strings.HasPrefix(v, jobs.TokenPrefix) || v == tok {
		t.Errorf("child's tool server token is not a turn token (%d bytes)", len(v))
	}
	if u, _ := envValue(r.Env, "AGENTBUS_URL"); u != r.ToolsBase {
		t.Errorf("the child's AGENTBUS_URL is %q, want its tool server's base %q", u, r.ToolsBase)
	}
}

// postRunning takes a turn that started and has already ended as started: an
// agent that exits at once can end its turn before postTurn reads it again
// (CI ubuntu, 2026-12-10: TestRunSetsBaseURLInChildOnlyAndClosesWithExitCode
// read 202 "failed" for the fake agent that exits 3). Here the turn's job has
// surely ended before postRunning asks, by the same idempotency key.
func TestPostRunningTakesATurnThatAlreadyEnded(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "3")
	body := firstTurnBody(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(),
		"prompt": "hello", "idempotency_key": testKey(t)})
	code, first, raw := postTurn(t, svc, tok, body)
	tu, _ := first["turn"].(string)
	if code != http.StatusAccepted || tu == "" {
		t.Fatalf("turn: %d %s", code, raw)
	}
	if j := waitEnded(t, svc, tu); j.State != queue.Failed {
		t.Fatalf("the turn's job %s %s, want failed by the agent's exit 3", j.State, j.Result)
	}
	out, _ := postRunning(t, svc, tok, body)
	if out["turn"] != tu || out["state"] != "failed" {
		t.Fatalf("postRunning: %v, want turn %s, failed", out, tu)
	}
}

// endedTurn is session's last turn once it ended: control ends a turn after
// its run.ended is in the record, so a test that waited for that alone could
// still read the turn as working (GitHub, 2026-12-23).
func endedTurn(t *testing.T, st *store.Store, session string) (list store.TurnList, err error) {
	t.Helper()
	waitFor(t, "the turn to end", func() bool {
		list, err = st.Turns(store.TurnQuery{Session: session, Limit: 1})
		return err != nil || (len(list.Turns) == 1 && list.Turns[0].Ended != nil)
	})
	return list, err
}

// An agent that exits with an error leaves its last stderr lines on its
// run.ended, with state failed and its own error line as the error, and
// the turn's error says that line: the record says why it failed, not only
// that it did. One that exits 0 leaves none, with state finished. The fake
// agent makes no model call, so the turn fails before any.
func TestRunErrorTailOnRunEnded(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_STDERR", "starting\nError: Eligibility check failed: request failed with status 401\n")
	for _, exit := range []string{"1", "0"} {
		ownEnv(t).Setenv("ABTEST_FAKE_EXIT", exit)
		code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"})
		if code != http.StatusAccepted {
			t.Fatalf("status %d: %s", code, raw)
		}
		id, _ := out["session"].(string)
		c := waitClosed(t, svc.store, id)
		// run.ended keeps the run's word; the turn reads A2A's.
		want, wantErr, wantState, wantTurn := "", "", store.RunFinished, store.TurnCompleted
		if exit == "1" {
			want = "starting\nError: Eligibility check failed: request failed with status 401"
			wantErr, wantState, wantTurn = "Error: Eligibility check failed: request failed with status 401", store.RunFailed, store.TurnFailed
		}
		if c.ErrorTail != want || c.State != wantState || c.Error != wantErr {
			t.Fatalf("exit %s: run.ended %+v, want error_tail %q, state %s, error %q", exit, c, want, wantState, wantErr)
		}
		list, err := endedTurn(t, svc.store, id)
		if err != nil || len(list.Turns) != 1 {
			t.Fatalf("turns: %+v %v", list, err)
		}
		if tr := list.Turns[0]; tr.State != wantTurn || tr.ErrorTail != want || tr.Error != wantErr {
			t.Fatalf("turn %+v", tr)
		}
	}
}

// agy 1.5.9 refusing a --model it does not know prints its error and then
// its 22-line list of models, all to stderr, and exits 1 before any model
// call (live, 2026-11-14). The error is that first line, not the list's last
// item, though the 20-line tail no longer holds it.
func TestRunErrorIsTheErrorLineNotTheList(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	errLine := `error: invalid model selection (--model "gemini-2.5-flash-preview-tts" --effort ""): model gemini-2.5-flash-preview-tts is not recognized as a known model or custom model in settings`
	stderr := errLine + "\nAvailable models:\n"
	for _, m := range []string{"Gemini 4 Carbon (High)", "Gemini 4 Carbon (Medium)", "Gemini 4 Carbon (Low)", "Gemini 4 Hydrogen (High)",
		"Gemini 4 Hydrogen (XHigh)", "Gemini 4 Hydrogen (Medium)", "Gemini 4 Hydrogen (Low)", "Gemini 4 Argon (High)", "Gemini 4 Argon (Medium)",
		"Gemini 4 Argon (Low)", "Gemini 3.8 Flash (High)", "Gemini 3.8 Flash (Medium)", "Gemini 3.8 Flash (Low)", "Gemini 3.7 Flash (High)",
		"Gemini 3.7 Flash (Medium)", "Gemini 3.7 Flash (Low)", "Gemini 3.6 Flash (High)", "Gemini 3.6 Flash (Medium)", "Gemini 3.6 Flash (Low)",
		"Gemini 3.1 Pro (High)", "Gemini 3.1 Pro (Low)"} {
		stderr += "  " + m + "\n"
	}
	ownEnv(t).Setenv("ABTEST_FAKE_STDERR", stderr)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "1")
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("status %d: %s", code, raw)
	}
	id, _ := out["session"].(string)
	c := waitClosed(t, svc.store, id)
	if c.State != store.TurnFailed || c.Error != errLine || strings.Contains(c.ErrorTail, "invalid model") {
		t.Fatalf("run.ended %+v", c)
	}
	list, err := endedTurn(t, svc.store, id)
	if err != nil || len(list.Turns) != 1 || list.Turns[0].Error != errLine || list.Turns[0].ModelCalls != 0 {
		t.Fatalf("turns: %+v %v", list, err)
	}
}

func TestRunHoldsSessionOpenUntilChildExits(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	release := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")

	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "codex", "folder": t.TempDir(), "prompt": "p"})
	if code != http.StatusAccepted {
		t.Fatalf("status %d: %s", code, raw)
	}
	id := out["session"].(string)
	// The child waits for its release, so it runs whenever this reads.
	if closedEvent(runEvents(t, svc.store, id)) != nil {
		t.Fatal("run.ended while the child runs")
	}
	snap, err := svc.store.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Sessions) != 1 || !snap.Sessions[0].Open {
		t.Fatalf("snapshot %+v, want one open session", snap.Sessions)
	}
	os.WriteFile(release, nil, 0o600)
	if c := waitClosed(t, svc.store, id); c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("run.ended %+v, want exit_code 0", c)
	}
}

// Read-only turns retired in 0.6 (B12): an old client may still send read_only
// (the retired step accepts it), but it is ignored — the turn gets the normal
// args, never a restricted tool set. true, false and absent are all the same.
func TestRunReadOnlyRetired(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	for _, tc := range []struct {
		agent string
		want  string // with BASE for the session's base URL
	}{
		{"claude", "--settings SETTINGS -p --output-format json --append-system-prompt HINT --allowedTools EDIT,Bash,mcp__agentbus --mcp-config MCP --no-chrome --disallowedTools PROTECT,Task,Agent,Workflow,ListAgents,SendMessage,Monitor,TaskOutput,TaskStop -- hi"},
		{"codex", codexOwnArgs + ` exec --skip-git-repo-check --json --sandbox workspace-write -c developer_instructions=HINT -c mcp_servers.agentbus.url=TOOLS -c mcp_servers.agentbus.bearer_token_env_var="AGENTBUS_TOKEN" -c mcp_servers.agentbus.enabled=true -c sandbox_workspace_write.network_access=true --disable apps --disable plugins -c agents.enabled=false --disable multi_agent --disable multi_agent_v2 -- hi`},
	} {
		for _, readOnly := range []any{nil, true, false} {
			report := filepath.Join(t.TempDir(), "report")
			ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
			// The fake runs until its report is read, so the turn is seen
			// running: one that exits at once can end between two polls.
			release := filepath.Join(t.TempDir(), "go")
			ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
			// Direct: no permission rules reach the harness (rules apply only
			// in Sandbox), so the tool server is on whatever tool:* says.
			body := map[string]any{"agent": tc.agent, "folder": t.TempDir(), "prompt": "hi"}
			if readOnly != nil {
				body["read_only"] = readOnly
			}
			out, _ := postRunRunning(t, svc, tok, body)
			want := strings.ReplaceAll(tc.want, "BASE", out["base_url"].(string))
			rep := readReport(t, report)
			if got := argsOf(t, rep.Args, out["session"].(string)); got != want {
				t.Errorf("%s read_only %v: args %q, want %q", tc.agent, readOnly, got, want)
			}
			if v := rep.ToolsToken; !strings.HasPrefix(v, jobs.TokenPrefix) || v == tok {
				t.Errorf("%s read_only %v: no turn token for the child's tool server", tc.agent, readOnly)
			}
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitClosed(t, svc.store, out["session"].(string))
		}
	}
}

// notRunners names the kinds of evs, but a runner's own. The built-in runner
// records on its own clock while a test runs: runner.reported each time a
// probe changes what it found of a CLI (its version, its login, its models),
// which a slow probe under load does after the first report. No request
// stores one, so a refused request is checked by every other kind.
func notRunners(evs []store.Record) []string {
	var kinds []string
	for _, e := range evs {
		if !strings.HasPrefix(string(e.Kind), "runner.") {
			kinds = append(kinds, string(e.Kind))
		}
	}
	return kinds
}

func TestRunRefusals(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	waitFirstReport(t, svc)
	folder := t.TempDir()
	file := filepath.Join(folder, "f")
	os.WriteFile(file, nil, 0o600)

	// The folder is the workspace's, so folder refusals belong to POST
	// /api/v0/workspaces, before any turn, and store nothing.
	const (
		badFolder    = "folder must be an absolute path or start with ~/, at most 4096 bytes"
		badWorkspace = "the body must be one JSON object with folder (an absolute path or ~/...) or folder_ref, and optionally machine, mode and idempotency_key"
	)
	for _, tc := range []struct{ name, body, want string }{
		{"relative folder", `{"folder":"x/y"}`, badFolder},
		{"another user's home", `{"folder":"~root/x"}`, badFolder},
		{"missing folder under ~", `{"folder":"~/agentbus-no-such-folder-71"}`, "the folder does not exist on the chosen machine"},
		{"missing folder", `{"folder":` + jsonStr(filepath.Join(folder, "nope")) + `}`, "the folder does not exist on the chosen machine"},
		{"folder is a file", `{"folder":` + jsonStr(file) + `}`, "the folder is a file, not a directory"},
		{"neither folder nor folder_ref", `{}`, "send folder or folder_ref, not both and not neither"},
		{"not an object", `["x"]`, badWorkspace},
		{"unknown field", `{"folder":` + jsonStr(folder) + `,"bogus":1}`, badWorkspace},
	} {
		before := svc.store.Last()
		// A typed folder is checked on its machine: the request answers 202,
		// and its retry under the same key the refusal.
		var code int
		var out map[string]any
		var raw string
		var m map[string]any
		if json.Unmarshal([]byte(tc.body), &m) == nil && m["mode"] == nil {
			m["mode"] = "direct" // Copy, the default before, is retired
		}
		if b, err := json.Marshal(m); err == nil && m != nil {
			tc.body = string(b)
		}
		if m["folder"] != nil && m["bogus"] == nil {
			code, out, raw = postWorkspace(t, svc, tok, m)
		} else {
			code, out, raw = postAPI(t, svc, tok, "/api/v0/workspaces", []byte(tc.body))
		}
		if code != http.StatusBadRequest || out["error"] != tc.want {
			t.Errorf("workspace %s: %d %.200s, want 400 %q", tc.name, code, raw, tc.want)
		}
		if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
			t.Fatal(err)
		} else if stray := notRunners(evs); len(stray) != 0 {
			t.Errorf("workspace %s: a refused workspace stored events: %v", tc.name, stray)
		}
	}

	// Turn refusals need a session; its workspace holds the (valid) folder.
	sess := newWorkspaceSession(t, svc, tok, folder)
	turn := func(m map[string]any) []byte {
		b := map[string]any{"session": sess, "agent": "claude", "prompt": "hi"}
		for k, v := range m {
			if v == nil {
				delete(b, k)
			} else {
				b[k] = v
			}
		}
		out, _ := json.Marshal(b)
		return out
	}
	const (
		badAgent  = `agent "opencode" is not a saved agent; GET /api/v0/agents lists them. The package opencode makes one: POST /api/v0/agents with {"from":{"package":"opencode"}}`
		noAgent   = "agent is required on a session's first turn: name the saved agent that answers in this session (GET /api/v0/agents lists them)"
		badPrompt = "prompt must be from 1 byte to 256 KiB, with no NUL byte"
		badModel  = "model must match ^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$"
		badBody   = "the body must be one JSON object with prompt, and with agent or session, or with command alone, and optionally folder or folder_ref (and on), report, model and idempotency_key, at most 2 MiB"
	)
	for _, tc := range []struct {
		name string
		body []byte
		want string
	}{
		{"unknown agent", turn(map[string]any{"agent": "opencode"}), badAgent},
		{"no agent on the session's first turn", turn(map[string]any{"agent": nil}), noAgent},
		{"empty prompt", turn(map[string]any{"prompt": ""}), badPrompt},
		{"prompt over 256 KiB", turn(map[string]any{"prompt": strings.Repeat("a", 256<<10+1)}), badPrompt},
		{"prompt with NUL", turn(map[string]any{"prompt": "a\x00b"}), badPrompt},
		{"model as a flag", turn(map[string]any{"model": "--dangerously-skip-permissions"}), badModel},
		{"model with a space", turn(map[string]any{"model": "haiku --tools Bash"}), badModel},
		{"model with =", turn(map[string]any{"model": "a=b"}), badModel},
		// A turn's folder opens a new session (0.7.1), so a turn of a
		// session that names one too is refused, storing nothing.
		{"a folder", turn(map[string]any{"folder": folder}), "send session, or folder or folder_ref with agent, not both"},
		{"unknown field", []byte(`{"session":"` + sess + `","agent":"claude","prompt":"hi","readonly":false}`), badBody},
		{"not an object", []byte(`["claude"]`), badBody},
		{"trailing data", append(turn(nil), []byte(`{}`)...), badBody},
		{"over 2 MiB", []byte(`{"session":"` + sess + `","agent":"claude","prompt":"` + strings.Repeat("a", 2<<20) + `"}`), badBody},
	} {
		before := svc.store.Last()
		code, out, raw := postAPI(t, svc, tok, "/api/v0/turns", tc.body)
		if code != http.StatusBadRequest || out["error"] != tc.want {
			t.Errorf("turn %s: %d %.200s, want 400 %q", tc.name, code, raw, tc.want)
		}
		if evs, err := svc.store.After(before, store.Filter{}, 10); err != nil {
			t.Fatal(err)
		} else {
			for _, e := range notRunners(evs) {
				if e != "turn.asked" && e != "turn.taken" && e != "turn.ended" { // control's own, of no session
					t.Errorf("%s: a refused turn stored events: %s", tc.name, e)
				}
			}
		}
	}
	// The prompt shaped as a flag is accepted and stays the prompt (the first
	// test checks where it lands); here only that it is not refused.
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	if code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "-x"}); code != http.StatusAccepted {
		t.Fatalf("a prompt starting with - was refused: %d %s", code, raw)
	} else {
		waitClosed(t, svc.store, out["session"].(string))
	}
}

// jsonStr quotes s as a JSON string (with its surrounding quotes).
func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

// The person's turns are not bounded (queue/lanes.go): nine turns sent to nine
// sessions, past the delegated limit of 8 and the 4 a runner ran before 0.6.7,
// all run at once on agentbus up's built-in runner.
func TestPersonsTurnsAreNotBounded(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	release := filepath.Join(t.TempDir(), "release")
	t.Cleanup(func() { os.WriteFile(release, nil, 0o600) })
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	// The first turn must still wait when the ninth starts: the fake waits
	// for its release with no limit. Under -race on a loaded machine sending
	// the nine took 50 s (2026-11-30), past the fake's old 20 s limit, after
	// which it exited and its turn ended before the others ran.
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	body := map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"}
	var sessions, turns []string
	for i := 0; i < 9; i++ {
		code, out, raw := postRun(t, svc, tok, body)
		if code != http.StatusAccepted {
			t.Fatalf("run %d: %d %s", i+1, code, raw)
		}
		sessions = append(sessions, out["session"].(string))
		turns = append(turns, out["turn"].(string))
	}
	waitFor(t, "nine turns running at once", func() bool {
		for _, id := range turns {
			code, one := sendAPI(t, svc, tok, "GET", "/api/v0/turns/"+id, nil)
			if code != 200 || one["turn"].(map[string]any)["state"] != "working" {
				return false
			}
		}
		return true
	})
	os.WriteFile(release, nil, 0o600)
	for _, id := range sessions {
		waitClosed(t, svc.store, id)
	}
}

func TestServiceStopEndsRuns(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		ignoreTerm string
		want       int
	}{
		{"SIGTERM", "", 128 + 15},
		{"SIGKILL after SIGTERM is ignored", "1", 128 + 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			svc := runService(t, home, nil, 300*time.Millisecond)
			tok := readToken(t, home)
			report := filepath.Join(t.TempDir(), "report")
			ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
			ownEnv(t).Setenv("ABTEST_FAKE_WAIT", filepath.Join(t.TempDir(), "never"))
			ownEnv(t).Setenv("ABTEST_FAKE_IGNORE_TERM", tc.ignoreTerm)
			code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hi"})
			if code != http.StatusAccepted {
				t.Fatalf("%d %s", code, raw)
			}
			readReport(t, report) // the child is running and has set up its signals
			svc.stop()            // a stop that waited on the child for good waits here
			st, err := store.Open(filepath.Join(home, "events.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			c := closedEvent(runEvents(t, st, out["session"].(string)))
			if c == nil || c.ExitCode == nil || *c.ExitCode != tc.want {
				t.Fatalf("run.ended %+v, want exit_code %d", c, tc.want)
			}
		})
	}
}

// Every turn.started of a run's session names the run's agent and folder,
// and GET /api/v0/sessions reads them. A session pointed at the gateway by hand has neither.
func TestRunTurnCarriesAgentAndFolder(t *testing.T) {
	t.Parallel()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","model":"claude-x","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	defer upstream.Close()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	home := t.TempDir()
	loginFake(t)
	svc, err := startT(t, config{listen: "127.0.0.1:0", home: home, upstream: mustURL(upstream.URL),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, getenv: ownEnv(t).Getenv,
		lookPath: func(string) (string, error) { return self, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(svc.stop)
	tok := readToken(t, home)

	// Before the run's child reaches a model call, the run's own record
	// already names the agent and folder.
	release := filepath.Join(t.TempDir(), "release")
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", release)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	folder := t.TempDir()
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": folder, "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("run %d %s", code, raw)
	}
	waiting := out["session"].(string)
	// No path on control: the session names its workspace, whose folder is
	// a reference (DESIGN_0_6_11 3.1a).
	if s := snapSession(t, svc, tok, waiting); s["agent"] != "claude" || s["folder"] != "" || s["workspace"] == "" || s["open"] != true {
		t.Fatalf("a running child's session before any model call: %v", s)
	}
	os.WriteFile(release, nil, 0o600)
	waitClosed(t, svc.store, waiting)
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")

	// A run whose child makes one model call through the gateway.
	ownEnv(t).Setenv("ABTEST_FAKE_CALL", "1")
	code, out, raw = postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": folder, "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("run %d %s", code, raw)
	}
	id := out["session"].(string)
	waitClosed(t, svc.store, id)
	var turn *storedEvent
	waitFor(t, "the run's turn.started", func() bool {
		for _, e := range storedEvents(t, svc.store) {
			if e.Kind == "turn.started" && e.Session == id {
				turn = &e
				return true
			}
		}
		return false
	})
	// No path on control's record (DESIGN_0_6_11 3.1a).
	if turn.Agent != "claude" || turn.Folder != "" {
		t.Fatalf("turn.started %+v, want agent claude and no path", *turn)
	}
	if s := snapSession(t, svc, tok, id); s["agent"] != "claude" || s["folder"] != "" || s["open"] != false {
		t.Fatalf("session %v, want claude, no path, and not open", s)
	}

	// The same call pointed at control by hand, with no turn's token: up's
	// control serves no model path (its runner's gateway does), so it is
	// refused and recorded nowhere.
	resp, err := http.Post("http://"+svc.addr+"/s/byhand/v1/messages", "application/json",
		strings.NewReader(`{"model":"claude-x","messages":[{"role":"user","content":"by hand"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("a hand-pointed call: %d, want 404", resp.StatusCode)
	}
	for _, e := range storedEvents(t, svc.store) {
		if e.Session == "byhand" {
			t.Fatalf("a hand-pointed call was recorded: %+v", e)
		}
	}
}

// argsOf joins a child's arguments as the tests compare them: the history
// hint, which names the session and is long, becomes HINT, once it is checked
// to name session.
func argsOf(t *testing.T, args []string, session string) string {
	t.Helper()
	out := append([]string(nil), args...)
	// The hint names the session; with the agentbus MCP tools it names no
	// route, so the session's own words are what is checked.
	search := "in session " + session + "."
	for i, a := range out {
		switch {
		case i > 0 && out[i-1] == "--mcp-config":
			if !strings.Contains(a, `"Bearer ${AGENTBUS_TOKEN}"`) || !strings.Contains(a, "/api/v0/mcp") || !strings.Contains(a, `"agentbus":`) {
				t.Errorf("claude's tool server: %q", a)
			}
			out[i] = "MCP"
		case codexToolsURL.MatchString(a):
			if !strings.HasSuffix(a, `/api/v0/mcp"`) {
				t.Errorf("codex's tool server: %q", a)
			}
			out[i] = "mcp_servers.agentbus.url=TOOLS"
		case i > 0 && out[i-1] == "--settings":
			// The gateway URL and the per-turn stand-in travel here; both are
			// dynamic. TestRunSetsBaseURLInChildOnlyAndClosesWithExitCode
			// checks them directly.
			out[i] = "SETTINGS"
		case i > 0 && out[i-1] == "--append-system-prompt":
			if !strings.Contains(a, search) {
				t.Errorf("claude's hint does not name session %s: %q", session, a)
			}
			out[i] = "HINT"
		case strings.HasPrefix(a, "developer_instructions="):
			if !strings.Contains(a, search) {
				t.Errorf("codex's hint does not name session %s: %q", session, a)
			}
			out[i] = "developer_instructions=HINT"
		case i > 0 && (out[i-1] == "--allowedTools" || out[i-1] == "--disallowedTools"):
			out[i] = editRulesShort(a)
		}
	}
	return strings.Join(out, " ")
}

// settingsArg returns the value of the child's --settings argument, or "".
func settingsArg(args []string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--settings" {
			return args[i+1]
		}
	}
	return ""
}

// editRulesShort shows a rule list with the edit rule for the turn's folder
// as EDIT and the deny rules on the data folder's files as PROTECT: their
// paths are temporary folders, and run's own tests check them exactly.
func editRulesShort(list string) string {
	var out []string
	for _, r := range strings.Split(list, ",") {
		short := r
		switch {
		case strings.HasPrefix(r, "Edit(//") && strings.HasSuffix(r, "/**)"):
			short = "EDIT"
		case strings.HasPrefix(r, "Edit(//"):
			short = "PROTECT"
		}
		if len(out) > 0 && out[len(out)-1] == short && (short == "EDIT" || short == "PROTECT") {
			continue
		}
		out = append(out, short)
	}
	return strings.Join(out, ",")
}

// A developer_instructions the person set for codex wins: the turn gets no
// hint, and claude is unaffected.
func TestCodexOwnInstructionsLeaveOutTheHint(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	if err := os.WriteFile(filepath.Join(ownEnv(t).Getenv("CODEX_HOME"), "config.toml"), []byte("developer_instructions = \"mine\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	// agentbus up (the personal runner) runs in the person's real home, so the
	// person's own codex config IS read: its developer_instructions leaves the
	// hint out (codex.OwnInstructions), as it would in their terminal. claude
	// has no such config here, so it still gets the hint.
	for agent, want := range map[string]bool{"codex": false, "claude": true} {
		report := filepath.Join(t.TempDir(), "report")
		ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
		code, out, raw := postRun(t, svc, tok, map[string]any{"agent": agent, "folder": t.TempDir(), "prompt": "hi"})
		if code != http.StatusAccepted {
			t.Fatalf("%s: %d %s", agent, code, raw)
		}
		got := argsOf(t, readReport(t, report).Args, out["session"].(string))
		if strings.Contains(got, "HINT") != want {
			t.Errorf("%s: args %q, want the hint %v", agent, got, want)
		}
		waitClosed(t, svc.store, out["session"].(string))
	}
}

// A boxed session's FIRST turn runs in the wall, though the workspace's queue row
// is written only when a turn finishes (agy review evt_3daaa8a056a9d8ec, P1.1).
func TestFirstBoxedTurnIsWalled(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	report := filepath.Join(t.TempDir(), "report")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", report)
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	// It runs inside AgentBus's wall, with Claude Code's own sandbox off.
	made, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "name": "Boxed", "harness": "claude", "access": "subscription"})
	if made != http.StatusCreated {
		t.Fatalf("save the agent: %d %v", made, ag)
	}
	code, out, raw := postRun(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("run: %d %s", code, raw)
	}
	waitClosed(t, svc.store, out["session"].(string))
	s := settingsArg(readReport(t, report).Args)
	if !strings.Contains(s, `"sandbox":{"enabled":false}`) {
		t.Fatalf("the first boxed turn keeps Claude Code's own sandbox: --settings %q", s)
	}
	// A turn with no box has no wall and no sandbox block.
	direct := filepath.Join(t.TempDir(), "direct")
	ownEnv(t).Setenv("ABTEST_FAKE_OUT", direct)
	code, out, raw = postRun(t, svc, tok, map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "one"})
	if code != http.StatusAccepted {
		t.Fatalf("direct run: %d %s", code, raw)
	}
	waitClosed(t, svc.store, out["session"].(string))
	if d := settingsArg(readReport(t, direct).Args); strings.Contains(d, `"sandbox":`) {
		t.Fatalf("a turn with no box carries a sandbox block: --settings %q", d)
	}
}

// A folder typed as ~ or ~/... is the home of the user the folder's machine's
// runner runs as: that runner expands it and registers the folder by its
// expanded path, so the workspace's reference is the expanded path's. The
// workspace keeps no path: control knows its folder by reference only.
func TestWorkspaceFolderUnderHome(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0) // sets HOME to a clean temp folder
	tok := readToken(t, home)
	userHome := ownEnv(t).Getenv("HOME")
	project := filepath.Join(userHome, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ typed, want string }{
		{"~/project", project},
		{"~/project/", project},
		{"~", userHome},
	} {
		code, out, raw := postWorkspace(t, svc, tok, map[string]any{"folder": tc.typed, "mode": "direct"})
		if code != http.StatusCreated {
			t.Errorf("folder %q: %d %.200s, want 201", tc.typed, code, raw)
			continue
		}
		if out["folder_ref"] != folders.Ref(tc.want) || out["folder"] != nil {
			t.Errorf("folder %q: workspace folder %v %v, want the reference of %q and no path", tc.typed, out["folder_ref"], out["folder"], tc.want)
		}
	}
}
