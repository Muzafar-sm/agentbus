//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// commandEnv is control (a server) and a runner started on its own, which
// reaches control only over HTTP, as a runner on another machine does, with
// one folder the runner holds. The fake agent is claude.
type commandEnv struct {
	server, runner *service
	tok            string
	folder         string
	ref, machine   string
}

func newCommandEnv(t *testing.T) *commandEnv {
	t.Helper()
	return newCommandEnvVia(t, 0)
}

// newCommandEnvVia is newCommandEnv with the runner reaching control through a
// proxy that holds each record it sends (POST .../record) for slow first, as a
// slow link to another machine does. Everything else passes at once.
func newCommandEnvVia(t *testing.T, slow time.Duration) *commandEnv {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return newCommandEnvOf(t, slow, self, nil)
}

// newCommandEnvOf is newCommandEnvVia whose runner starts program for every
// agent. With pass, the proxy hands the nth record the runner sends (from 1)
// to control only when pass(n) says so, and answers 503 to the others, as a
// link that fails part way.
func newCommandEnvOf(t *testing.T, slow time.Duration, program string, pass func(n int) bool) *commandEnv {
	t.Helper()
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	// The vendor's session id, as Claude Code prints it, so the session's next
	// turn (the delivered result, the person's own) continues it.
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","subtype":"success","result":"done","session_id":"command-test"}`+"\n")
	serverHome, runnerHome := t.TempDir(), t.TempDir()
	loginFake(t)
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	tok := readToken(t, serverHome)
	folder := t.TempDir()
	fr, err := runnerFolders(runnerHome)
	if err != nil {
		t.Fatal(err)
	}
	ref, machine := folders.Ref(folder), fr.Machine()
	controlURL := "http://" + server.addr
	if slow > 0 || pass != nil {
		var mu sync.Mutex
		n := 0
		target, _ := url.Parse(controlURL)
		rp := httputil.NewSingleHostReverseProxy(target)
		rp.FlushInterval = -1
		px := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/record") {
				time.Sleep(slow)
				mu.Lock()
				n++
				k := n
				mu.Unlock()
				if pass != nil && !pass(k) {
					http.Error(w, "the link failed", http.StatusServiceUnavailable)
					return
				}
			}
			r.Host = target.Host // control answers its own address only
			rp.ServeHTTP(w, r)
		}))
		t.Cleanup(px.Close)
		controlURL = px.URL
	}
	signInRunner(t, controlURL, tok, runnerHome, "far")
	r, err := startT(t, config{mode: modeRunner, listen: "127.0.0.1:0", home: stateOf(runnerHome), work: workOf(runnerHome), upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, lookPath: func(string) (string, error) { return program, nil }, noReplay: true,
		server: controlURL, runnerName: "far", folders: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.stop)
	// A failed test says what the runner and control logged: why a turn was
	// refused before its start (run.refused, a job's end) is written there
	// only. Registered last, so it runs first, while both are still up.
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		for _, l := range []string{filepath.Join(stateOf(runnerHome), "logs", "service.log"), filepath.Join(serverHome, "logs", "service.log")} {
			if b, err := os.ReadFile(l); err == nil {
				t.Logf("%s:\n%s", l, b)
			}
		}
	})
	// Its runner may reach control through a proxy: its copies are this
	// control's runner's (copySession).
	runnerCopies.Store("http://"+server.addr, copiesIn(workOf(runnerHome)))
	return &commandEnv{server: server, runner: r, tok: tok, folder: folder, ref: ref, machine: machine}
}

// askCommand makes the fake agent's turn whose prompt is "run it" call the
// run_command tool with line, and write the call's answer to the file it
// returns.
func askCommand(t *testing.T, line string) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "mcp-out")
	args, _ := json.Marshal(map[string]any{"name": "run_command", "arguments": map[string]any{"command": line}})
	ownEnv(t).Setenv("ABTEST_FAKE_MCP_PROMPT", "run it")
	ownEnv(t).Setenv("ABTEST_FAKE_MCP", string(args))
	ownEnv(t).Setenv("ABTEST_FAKE_MCP_OUT", out)
	return out
}

// commandOf reads the command id the run_command call answered with, or the turn
// an ask_agent call did.
func commandOf(t *testing.T, out string) string {
	t.Helper()
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the run_command call left no answer: %v", err)
	}
	// "<status> <JSON-RPC reply>", whose one text content is the app's result.
	_, body, _ := strings.Cut(string(b), " ")
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal([]byte(body), &rpc) != nil || rpc.Result.IsError || len(rpc.Result.Content) != 1 {
		t.Fatalf("run_command: %s", b)
	}
	var res struct {
		Command, Turn, State string
	}
	err = json.Unmarshal([]byte(rpc.Result.Content[0].Text), &res)
	if res.Command == "" {
		res.Command = res.Turn
	}
	if err != nil || !strings.HasPrefix(res.Command, "t_") || res.State != "submitted" {
		t.Fatalf("run_command's result: %s", rpc.Result.Content[0].Text)
	}
	return res.Command
}

// waitCommand waits for command id's job to end.
func waitCommand(t *testing.T, svc *service, id string) queue.Job {
	t.Helper()
	var j queue.Job
	waitFor(t, "command "+id+" to end", func() bool {
		var err error
		j, err = commandJob(svc, id)
		if err != nil {
			t.Fatalf("the job of command %s: %v", id, err)
		}
		return j.Ended != nil
	})
	return j
}

// waitCommandState waits for command id's job to reach state.
// commandJob is the job of the command id: run_command's shell turn.
func commandJob(svc *service, id string) (queue.Job, error) {
	return svc.queue.JobByTurn(queue.DefaultTeam, id)
}

func waitCommandState(t *testing.T, svc *service, id, state string) {
	t.Helper()
	waitFor(t, "command "+id+" to be "+state, func() bool {
		j, err := commandJob(svc, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != state && j.Ended != nil {
			t.Fatalf("command %s is %s, want %s", id, j.State, state)
		}
		return j.State == state
	})
}

// deliveredOf waits for the turn job that delivers job j's result, and for it
// to end.
func deliveredOf(t *testing.T, svc *service, j queue.Job) queue.Job {
	t.Helper()
	var id string
	waitFor(t, "a turn to deliver the result of "+j.ID, func() bool {
		list, err := svc.queue.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn}, 200)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range list {
			if r := d.Links.ResultOf; r != nil && r.Job == j.ID {
				id = d.ID
				return true
			}
		}
		return false
	})
	return waitJob(t, svc, "", id)
}

// run_command: an agent hands a long command to AgentBus and its turn ends; the
// command runs as a shell turn (harness/shell.go) on the runner that holds the
// workspace, in that same workspace (here the folder as it is); a new turn arrives in the session with its exit code
// and the end of its output, as a command's end always did.
func TestRunCommandEndsTheTurnAndWakesTheSession(t *testing.T) {
	t.Parallel()
	e := newCommandEnv(t)
	out := askCommand(t, `echo first-line; echo to-stderr >&2; echo made > made-by-command.txt; exit 3`)
	sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
	code, asking := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "run it"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	asking = waitJob(t, e.server, e.tok, asking.ID)
	if asking.State != queue.Finished {
		t.Fatalf("the asking turn: %s %s %s", asking.State, asking.Reason, asking.Result)
	}
	id := commandOf(t, out)
	j := waitCommand(t, e.server, id)
	if j.Kind != queue.KindTurn || j.Spec.Harness != "shell" || j.Spec.Prompt == "" || j.Spec.TimeLimit != 30*60 {
		t.Fatalf("the command's job: %s %+v", j.Kind, j.Spec)
	}
	if j.State != queue.Failed || j.Reason != queue.ReasonExit {
		t.Fatalf("the command: %s %s %s", j.State, j.Reason, j.Result)
	}
	r, _ := queue.ReadResult(j.Result)
	if r.ExitCode == nil || *r.ExitCode != 3 || !strings.Contains(r.Output, "first-line") || !strings.Contains(r.Output, "to-stderr") {
		t.Fatalf("the command's result: %s", j.Result)
	}
	if b, err := os.ReadFile(filepath.Join(e.folder, "made-by-command.txt")); err != nil || string(b) != "made\n" {
		t.Fatalf("the command did not run in the workspace's folder: %q %v", b, err)
	}
	// A new turn in the asking session carries the result.
	d := deliveredOf(t, e.server, j)
	if d.Session != sess || d.State != queue.Finished {
		t.Fatalf("the delivered turn: session %s, %s %s", d.Session, d.State, d.Result)
	}
	for _, want := range []string{"[AgentBus notice: command result, from AgentBus]\n\nCommand: echo first-line", "Id: " + id, "State: failed (exit)", "Exit code: 3", "first-line", "to-stderr"} {
		if !strings.Contains(d.Spec.Prompt, want) {
			t.Errorf("the delivered prompt lacks %q:\n%s", want, d.Spec.Prompt)
		}
	}
}

// A stopped command: its tree ends, it reads stopped, and its result still
// comes back to the asking session, saying so.
func TestRunCommandStopped(t *testing.T) {
	t.Parallel()
	e := newCommandEnv(t)
	out := askCommand(t, `echo started; sleep 100000`) // only the stop ends it
	sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
	code, asking := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "run it"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	waitJob(t, e.server, e.tok, asking.ID)
	id := commandOf(t, out)
	waitCommandState(t, e.server, id, queue.Running)
	// The on that brings its result back is listed for the session.
	var ons struct {
		Ons []struct{ Event, Session string } `json:"ons"`
	}
	if code := callAPI(t, e.server, e.tok, "GET", "/api/v0/ons?session="+sess, nil, &ons); code != 200 || len(ons.Ons) != 1 ||
		ons.Ons[0].Event != queue.OnTurnCompleted {
		t.Fatalf("GET /api/v0/ons?session=: %d %+v", code, ons)
	}
	if code := callAPI(t, e.server, e.tok, "POST", "/api/v0/turns/"+id+"/stop", nil, nil); code != 202 {
		t.Fatalf("POST /api/v0/turns/%s/stop: %d", id, code)
	}
	j := waitCommand(t, e.server, id)
	if j.State != queue.Cancelled {
		t.Fatalf("the stopped command: %s %s", j.State, j.Result)
	}
	if code := callAPI(t, e.server, e.tok, "POST", "/api/v0/turns/"+id+"/stop", nil, nil); code != 409 {
		t.Fatalf("a second stop of an ended command: %d, want 409", code)
	}
	d := deliveredOf(t, e.server, j)
	if !strings.Contains(d.Spec.Prompt, "State: canceled") || !strings.Contains(d.Spec.Prompt, "started") {
		t.Fatalf("the delivered prompt:\n%s", d.Spec.Prompt)
	}
}

// A command waits for the turn that handed it over, and a turn the person sends
// to the session while it runs starts, and ends, beside it.
func TestATurnRunsBesideACommand(t *testing.T) {
	t.Parallel()
	e := newCommandEnv(t)
	dir := t.TempDir()
	hold, release := filepath.Join(dir, "hold"), filepath.Join(dir, "release")
	out := askCommand(t, `while [ ! -f `+release+` ]; do sleep 0.05; done; echo released`)
	// The asking turn calls run_command, then keeps running until hold exists.
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", hold)
	sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
	code, asking := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "run it"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	waitFor(t, "the asking turn to call run_command", func() bool { _, err := os.Stat(out); return err == nil })
	id := commandOf(t, out)
	j, err := commandJob(e.server, id)
	if err != nil || j.State != queue.Queued {
		t.Fatalf("the command is %s while its asking turn runs (%v), want it queued", j.State, err)
	}
	if ahead, err := e.server.queue.TurnsAhead(queue.DefaultTeam, j.ID); err != nil || len(ahead) != 1 || ahead[0] != asking.ID {
		t.Fatalf("the command waits behind %v (%v), want the turn that asked alone", ahead, err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_WAIT", "")
	os.WriteFile(hold, nil, 0o600)
	waitJob(t, e.server, e.tok, asking.ID)
	waitCommandState(t, e.server, id, queue.Running)
	ownEnv(t).Setenv("ABTEST_FAKE_MCP_PROMPT", "")
	ownEnv(t).Setenv("ABTEST_FAKE_MCP", "")
	code, next := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "hello"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns while the command runs: %d", code)
	}
	if next = waitJob(t, e.server, e.tok, next.ID); next.State != queue.Finished {
		t.Fatalf("the person's turn: %s %s", next.State, next.Result)
	}
	if j, _ := commandJob(e.server, id); j.State != queue.Running {
		t.Fatalf("the command is %s once the person's turn ended, want running", j.State)
	}
	os.WriteFile(release, nil, 0o600)
	if j = waitCommand(t, e.server, id); j.State != queue.Finished {
		t.Fatalf("the command: %s %s", j.State, j.Result)
	}
	if d := deliveredOf(t, e.server, j); !strings.Contains(d.Spec.Prompt, "Exit code: 0") || !strings.Contains(d.Spec.Prompt, "released") {
		t.Fatalf("the delivered prompt:\n%s", d.Spec.Prompt)
	}
}

// A command handed to AgentBus never gets more than the asking turn itself
// may do, through the API and through the tool alike (review P1, 2026-11-27,
// Codex's reproduction). The runner decides at the turn's launch, from the
// limits its harness started with, and control refuses by that record.
//
// The runner reaches control over a slow link, so its live record comes after
// the child's first call: the decision is there only because the runner sends
// the turn's start to control before the child starts (run.Request.Recorded;
// the gate, 2026-11-27, failed 1 run in 5 without it).
func TestRunCommandNeverGetsMoreThanItsTurn(t *testing.T) {
	t.Parallel()
	e := newCommandEnvVia(t, 700*time.Millisecond)
	line := `echo x > written-by-command.txt`
	// try runs a turn of agent that hands line to AgentBus, over HTTP (as
	// call_api: a turn of the agent shell) or over MCP (the run_command tool), and returns the answer.
	try := func(agent string, mcp bool) string {
		t.Helper()
		out := filepath.Join(t.TempDir(), "out")
		ownEnv(t).Setenv("ABTEST_FAKE_MCP", "")
		ownEnv(t).Setenv("ABTEST_FAKE_POST", "")
		var ws string
		ws = newWorkspaceOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
		inWS := func() string {
			t.Helper()
			b, _ := json.Marshal(map[string]any{"workspace": ws})
			code, got, raw := postAPI(t, e.server, e.tok, "/api/v0/sessions", b)
			s, _ := got["session"].(string)
			if code != 201 || s == "" {
				t.Fatalf("POST /api/v0/sessions: %d %s", code, raw)
			}
			return s
		}
		sess := inWS()
		if mcp {
			askCommand(t, line)
			ownEnv(t).Setenv("ABTEST_FAKE_MCP_OUT", out)
		} else {
			ownEnv(t).Setenv("ABTEST_FAKE_MCP_PROMPT", "")
			b, _ := json.Marshal(map[string]any{"agent": "shell", "prompt": line})
			ownEnv(t).Setenv("ABTEST_FAKE_POST", "/api/v0/turns "+string(b))
			ownEnv(t).Setenv("ABTEST_FAKE_POST_OUT", out)
		}
		code, j := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": agent, "prompt": "run it"})
		if code != 202 {
			t.Fatalf("POST /api/v0/turns: %d", code)
		}
		waitJob(t, e.server, e.tok, j.ID)
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("%s: the call left no answer: %v", agent, err)
		}
		return string(b)
	}
	refused := func(name, got, want string) {
		t.Helper()
		// HTTP: "403 {...}"; MCP: a tool error whose text says why.
		if !strings.Contains(got, want) || (!strings.HasPrefix(got, "403 ") && !strings.Contains(got, `"isError":true`)) {
			t.Errorf("%s: %s, want a refusal saying %q", name, got, want)
		}
	}
	// Codex in a Direct folder runs its shell in its own sandbox, and the
	// command would leave it.
	refused("codex over HTTP", try("codex", false), "own sandbox")
	refused("codex over MCP", try("codex", true), "own sandbox")
	list, err := e.server.queue.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn}, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range list {
		if j.Spec.Harness == "shell" {
			t.Fatalf("a refused command made a job: %s %s", j.ID, j.Spec.Prompt)
		}
	}
	if _, err := os.Stat(filepath.Join(e.folder, "written-by-command.txt")); err == nil {
		t.Fatal("a refused command wrote in the folder")
	}
	// A turn its own shell runs unwalled for, which may edit, may hand one over.
	if got := try("claude", false); !strings.HasPrefix(got, "202 ") {
		t.Fatalf("claude in a direct folder that may edit: %s, want 202", got)
	}
	// No rule reads the line: one named only at run time, and one that would
	// push, are taken from a turn with no box and a boxed one alike.
	named := line
	for _, l := range []string{`$NOWHERE/tool version`, "git push --force"} {
		line = l
		if got := try("claude", false); !strings.HasPrefix(got, "202 ") {
			t.Errorf("claude in a direct folder, %s: %s, want 202", l, got)
		}
	}
	boxed := map[string]string{}
	for _, h := range []string{"claude", "codex"} {
		code, ag := sendAPI(t, e.server, e.tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "name": "Boxed " + h, "harness": h, "access": "subscription"})
		if code != 201 {
			t.Fatalf("save the boxed %s: %d %v", h, code, ag)
		}
		boxed[h] = ag["id"].(string)
	}
	if got := try(boxed["claude"], true); !strings.Contains(got, `\"state\":\"submitted\"`) {
		t.Errorf("claude in the box, %s: %s, want its shell turn queued", line, got)
	}
	line = named
	// The shell turns so far (the Direct turn's, over HTTP) are not walled;
	// only those the boxed turns make below are counted.
	direct := map[string]bool{}
	if before, err := e.server.queue.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn}, 100); err == nil {
		for _, j := range before {
			direct[j.ID] = true
		}
	} else {
		t.Fatal(err)
	}
	for _, agent := range []string{"codex", "claude"} {
		if got := try(boxed[agent], true); strings.Contains(got, `"isError":true`) || !strings.Contains(got, `\"state\":\"submitted\"`) {
			t.Errorf("%s in the box, run_command: %s, want its shell turn queued", agent, got)
		}
	}
	// Each shell turn those calls made ran in the wall: its start records it.
	shells, err := e.server.queue.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn}, 100)
	if err != nil {
		t.Fatal(err)
	}
	walled := 0
	for _, j := range shells {
		if j.Spec.Harness != "shell" || direct[j.ID] {
			continue
		}
		// The shell turn ran to its end first: a turn its runner refused
		// before it started has no start in the record, so no wall to read
		// (CI ubuntu, 2026-12-10: wall "" with no word of how the job ended).
		ended := waitJob(t, e.server, e.tok, j.ID)
		if ended.State != queue.Finished {
			t.Errorf("the shell turn %s of a boxed turn ended %s %s: %s; its record: %q",
				j.Turn, ended.State, ended.Reason, ended.Result, turnRecord(t, e.server.store, j.Session, j.Turn))
			walled++
			continue
		}
		level, err := e.server.store.TurnWall(j.Session, j.Turn)
		if err != nil || level != "copy" || j.Spec.Wall != queue.WallCopy {
			t.Errorf("the shell turn %s of a boxed turn: wall %q (%v), job wall %q, want copy; its record: %q",
				j.Turn, level, err, j.Spec.Wall, turnRecord(t, e.server.store, j.Session, j.Turn))
		}
		walled++
	}
	if walled != 2 {
		t.Errorf("%d shell turns ran for the two boxed turns' commands, want 2", walled)
	}
}

// A run control saw start always ends there, whatever ends the turn on the
// runner (jobs.closeOpenRuns), so the session's next turn starts. Two ways of
// it, each with control and a separate runner:
//
//   - the agent fails to start: an agent program without execute permission
//     (review P1, 2026-11-27, Codex's reproduction: one open run was left on
//     control, and the next turn got 409);
//   - control never gets the run's end: every record the runner sends after
//     the turn's start is lost on the link.
func TestARunControlSawStartEndsThere(t *testing.T) {
	t.Parallel()
	notAProgram := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(notAProgram, []byte("not a program\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name    string
		program string
		pass    func(int) bool
		want    string
	}{
		{"the agent cannot start", notAProgram, nil, queue.Failed},
		{"the run's end is lost on the link", self, func(n int) bool { return n == 1 }, queue.Finished},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newCommandEnvOf(t, 0, c.program, c.pass)
			sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
			code, j := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "hi"})
			if code != 202 {
				t.Fatalf("POST /api/v0/turns: %d", code)
			}
			if j = waitJob(t, e.server, e.tok, j.ID); j.State != c.want {
				t.Fatalf("the turn: %s, want %s", j.State, c.want)
			}
			recs, err := e.server.store.After(0, store.Filter{Turn: j.Turn}, 200)
			if err != nil {
				t.Fatal(err)
			}
			var started, ended int
			for _, r := range recs {
				switch r.Kind {
				case event.RunStarted:
					started++
				case event.RunEnded:
					ended++
				}
			}
			if started != 1 || ended != 1 {
				t.Fatalf("control's record of the turn: %d run.started, %d run.ended; want one each", started, ended)
			}
			if code, _ := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "again"}); code != 202 {
				t.Fatalf("the session's next turn: %d, want 202 (no run left open on control)", code)
			}
		})
	}
}

// An agent's shell turn runs where its turn works: an agent asking for one in a
// session it names is refused with a plain reason. The person's own "!" line, with the main token, runs in
// the session it is sent to: TestXProcPersonsLineRunsInTheSessionsFolder.
func TestShellTurnNamesNoSession(t *testing.T) {
	t.Parallel()
	e := newCommandEnv(t)
	sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
	out := filepath.Join(t.TempDir(), "post-out")
	ownEnv(t).Setenv("ABTEST_FAKE_POST", `/api/v0/turns {"session":"`+sess+`","agent":"shell","prompt":"echo hi"}`)
	ownEnv(t).Setenv("ABTEST_FAKE_POST_OUT", out)
	code, asking := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "ask"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	waitJob(t, e.server, e.tok, asking.ID)
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the agent's call left no answer: %v", err)
	}
	if status, body, _ := strings.Cut(string(b), " "); status != "400" || !strings.Contains(body, "runs where your turn works") {
		t.Fatalf("a shell turn in a session it names: %s", b)
	}
}

// A run_command call sent again, as a client resends one whose answer it
// lost, answers with the command the first call made and runs nothing new
// (review P2, 2026-11-28: the new-session check ran before the key was looked
// up, so the retry was refused, 409, by the very turn it had made).
func TestRunCommandRetriedAnswersTheSameCommand(t *testing.T) {
	t.Parallel()
	e := newCommandEnv(t)
	out := askCommand(t, `echo once >> ran.txt`)
	again := filepath.Join(t.TempDir(), "mcp-again")
	ownEnv(t).Setenv("ABTEST_FAKE_MCP_AGAIN_OUT", again)
	sess := newSessionOf(t, e.server, e.tok, map[string]any{"folder_ref": e.ref, "machine": e.machine, "mode": "direct"})
	code, asking := startTurn(t, e.server, e.tok, map[string]any{"session": sess, "agent": "claude", "prompt": "run it"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	waitJob(t, e.server, e.tok, asking.ID)
	id := commandOf(t, out)
	b, err := os.ReadFile(again)
	if err != nil {
		t.Fatalf("the second call left no answer: %v", err)
	}
	if strings.Contains(string(b), `"isError":true`) || !strings.Contains(string(b), id) {
		t.Fatalf("the retried call did not answer with command %s: %s", id, b)
	}
	if j := waitCommand(t, e.server, id); j.State != queue.Finished {
		t.Fatalf("the command: %s %s", j.State, j.Result)
	}
	if b, err := os.ReadFile(filepath.Join(e.folder, "ran.txt")); err != nil || string(b) != "once\n" {
		t.Fatalf("the command ran other than once: %q %v", b, err)
	}
}
