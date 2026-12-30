//go:build integration

package main

// Cross-process test harness: a real agentbus server and a real agentbus
// runner, each its own OS process, as a team runs them. The in-process
// server+runner of jobs_integration_test.go (TestServerAndRunner) shares one
// heap, so a part that reads another part's memory instead of control's record
// still passes there. A separate runner process cannot: it reaches control
// only over HTTP, through the relay, the blob transport and the folder jobs.
// This is the test setup the record-on-control and one-gateway-path rules ask
// for (AGENTS.md, "Rules of the code"; audit 2026-11-16, finding 11).
//
// The server and runner are the real built binary, so the modes under test are
// the shipped code. The agent is the test binary, which doubles as the fake
// agent (fake_integration_test.go): a symlink named for the harness on the
// runner's PATH, triggered by ABTEST_FAKE_AGENT, which the runner passes to
// the agent through turnEnv. Everything a test reads about a turn it reads from
// control over the API, never from a process's memory.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	"github.com/staysup/agentbus/testchild"
	"github.com/staysup/agentbus/testwait"
)

// agentbusBinary builds the real agentbus binary once per test run and returns
// its path. The build is a couple of seconds; sync.Once shares it across every
// cross-process test. Its temp folder stays until every test of the run is
// done, since any of them may still start the binary: TestMain removes it
// then (removeRunFolders). macOS seldom cleans its temp folder, and each run
// left ~26 MB there (23 gates made 0.6 GB, seen 2026-12-14).
var (
	xbinOnce sync.Once
	xbinDir  string
	xbinPath string
	xbinErr  error
)

// removeRunFolders removes the folders made once per test run and shared by
// its tests: the built binary's and the wall stand-in's. TestMain calls it
// after the tests, when nothing can start from them any more.
func removeRunFolders() {
	for _, d := range []string{xbinDir, wallStandInDir} {
		if d != "" {
			os.RemoveAll(d)
		}
	}
}

func agentbusBinary(t *testing.T) string {
	t.Helper()
	xbinOnce.Do(func() {
		dir, err := os.MkdirTemp("", "agentbus-xproc-bin-")
		if err != nil {
			xbinErr = err
			return
		}
		xbinDir = dir
		out := filepath.Join(dir, "agentbus")
		var errb bytes.Buffer
		// The test build refuses the machine's real root of turns' temp
		// folders (engine.TurnTempRootVar): a runner a test starts with no
		// root of the test's own (ownEnv) starts no walled turn.
		cmd := exec.Command("go", "build", "-tags", "agentbustest", "-o", out, "github.com/staysup/agentbus/cmd/agentbus")
		cmd.Stderr = &errb
		if err := cmd.Run(); err != nil {
			xbinErr = fmt.Errorf("building agentbus: %v: %s", err, errb.String())
			return
		}
		xbinPath = out
	})
	if xbinErr != nil {
		t.Fatal(xbinErr)
	}
	return xbinPath
}

// fakeAgentDir returns a directory holding an executable named for each harness
// (claude, codex, opencode) that is the test binary: run as the agent, it is the
// fake agent (ABTEST_FAKE_AGENT). It goes on the runner's PATH, so the runner's
// own exec.LookPath finds it, as it would find a real install. A harness left
// out runs whatever install the machine's PATH has (a real opencode, seen
// 2026-11-28).
func fakeAgentDir(t *testing.T, harnesses ...string) string {
	t.Helper()
	dir := fakeAgentOnlyDir(t, harnesses...)
	// The wall's stand-in (wall_standin_test.go), so the runner's probe
	// passes and its Copy turns run.
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStandIn(dir, self); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fakeAgentOnlyDir is fakeAgentDir without the wall's stand-in: a runner
// with it on PATH finds no srt. agy is always in it, whatever harnesses
// names, so a runner's probe never runs a real agy found on PATH further on:
// agy usage, its status command, asks Google with the person's own sign-in.
// The fake answers it with no clear exit unless a test sets
// ABTEST_FAKE_USAGE_EXIT, so agy reads unknown.
func fakeAgentOnlyDir(t *testing.T, harnesses ...string) string {
	t.Helper()
	if len(harnesses) == 0 {
		harnesses = []string{"claude", "codex", "opencode"}
	}
	if !slices.Contains(harnesses, "agy") {
		harnesses = append(slices.Clone(harnesses), "agy")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, h := range harnesses {
		if err := os.Symlink(self, filepath.Join(dir, h)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// xproc is a control process and the runners signed in to it, each a separate
// OS process. Its fields are the client's view: the base URL and token a team
// uses, never a process's internals.
type xproc struct {
	t          *testing.T
	bin        string
	serverHome string
	base       string // http://127.0.0.1:PORT
	tok        string // control's first API key
	// agentEnv is added to every runner's environment, for the fake agent:
	// ABTEST_FAKE_* knobs a test sets before it adds a runner.
	agentEnv []string
	// runnerHomes are the data folders of the runners started, by name.
	runnerHomes map[string]string
	// runnerArgs are added to the command line of every later runner, such
	// as -finish-within.
	runnerArgs []string
	// runnerDone closes, for each runner by name, once its latest process
	// and every child holding its stderr ended; runnerCmds is that process.
	runnerDone map[string]chan struct{}
	runnerCmds map[string]*exec.Cmd
	// control is the server process startServerEnv started, for
	// whileStopped; nil for a server started some other way.
	control *xControl
	// copyRoots are runner folders of runners a test started on its own,
	// where existingCopy looks for a folder's runner too.
	copyRoots []string
	// logMu guards logs: every stderr line of every process spawned, its
	// log, for a test that sweeps it.
	logMu sync.Mutex
	logs  []string
}

// logText is every stderr line the processes spawned wrote so far.
func (x *xproc) logText() string {
	x.logMu.Lock()
	defer x.logMu.Unlock()
	return strings.Join(x.logs, "\n")
}

// xControl is control's process, and how it was started.
type xControl struct {
	env  []string
	cmd  *exec.Cmd
	done chan struct{} // closed once it and every child holding its stderr ended
	// more are arguments it was started with beyond server -listen, which
	// its restart takes too.
	more []string
}

// startServer builds the binary, starts agentbus server in its own process and
// waits until it is listening. Every runner it adds is logged in to the fake
// tools (fakeLoginVars), in a HOME of the test's own.
func startServer(t *testing.T, harnesses ...string) *xproc {
	t.Helper()
	return startServerEnv(t, nil, harnesses...)
}

// startServerEnv is startServer with more variables in control's environment,
// such as a HOME of its own, so control and a runner stand for two machines.
func startServerEnv(t *testing.T, extra []string, harnesses ...string) *xproc {
	t.Helper()
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: shortHome(t), agentEnv: fakeLoginVars(t)}
	// A turn on its tool's own login sends its calls from the runner's
	// gateway to the vendor: a fake vendor control is pointed at, the
	// runner's machine is pointed at too.
	for _, kv := range extra {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "AGENTBUS_TEST_") && strings.HasSuffix(k, "UPSTREAM") {
			x.agentEnv = append(x.agentEnv, kv)
		}
	}
	env := append(append(ownEnv(t).Environ(), usedHome(t, x.serverHome)), extra...)
	addr, cmd, done := x.spawnProc(t, "server", []string{"server", "-listen", "127.0.0.1:0"}, env, reListening)
	x.control = &xControl{env: env, cmd: cmd, done: done}
	x.base = "http://" + addr
	x.tok = readToken(t, x.serverHome)
	return x
}

// whileStopped stops control, runs fn, and starts control again on the same
// address, data folder and environment, so its runners and the test reach it
// where they did. fn is where a test may open control's own databases: a
// test never writes the database of a service that is running
// (TestNoTestWritesARunningServicesDatabase). A runner's turn goes on while
// control is away.
func (x *xproc) whileStopped(fn func()) {
	t := x.t
	t.Helper()
	if x.control == nil {
		t.Fatal("whileStopped: control was not started by startServerEnv")
	}
	c := x.control
	_ = c.cmd.Process.Signal(syscall.SIGTERM)
	testwait.Recv2(t, fmt.Sprintf("control (pid %d) to stop on SIGTERM", c.cmd.Process.Pid), c.done)
	fn()
	want := strings.TrimPrefix(x.base, "http://")
	addr, cmd, done := x.spawnProc(t, "server", append([]string{"server", "-listen", want}, c.more...), c.env, reListening)
	if addr != want {
		t.Fatalf("control listens on %s after its restart, want %s", addr, want)
	}
	x.control = &xControl{env: c.env, cmd: cmd, done: done, more: c.more}
}

// startServerUpstream is startServer with control's model upstream pointed at a
// loopback fake vendor (AGENTBUS_TEST_UPSTREAM), so a two-process test can make
// the gateway guard fire on a real reply — the one thing a server with the real
// vendor cannot do in a test.
func startServerUpstream(t *testing.T, upstream string, harnesses ...string) *xproc {
	t.Helper()
	// A turn on its tool's own login sends its calls from the runner's
	// gateway to the vendor: the runner's machine is pointed at the fake too.
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: shortHome(t),
		agentEnv: append(fakeLoginVars(t), "AGENTBUS_TEST_UPSTREAM="+upstream)}
	env := append(ownEnv(t).Environ(), usedHome(t, x.serverHome), "AGENTBUS_TEST_UPSTREAM="+upstream)
	addr, cmd, done := x.spawnProc(t, "server", []string{"server", "-listen", "127.0.0.1:0"}, env, reListening)
	x.control = &xControl{env: env, cmd: cmd, done: done}
	x.base = "http://" + addr
	x.tok = readToken(t, x.serverHome)
	return x
}

// startServerTwoUpstreams is startServerUpstream with both vendor upstreams
// pointed at loopback fakes (AGENTBUS_TEST_UPSTREAM for Anthropic,
// AGENTBUS_TEST_CHATGPT_UPSTREAM for ChatGPT), so a two-process test can prove
// each vendor's calls reach only that vendor.
func startServerTwoUpstreams(t *testing.T, anthropic, chatgpt string, harnesses ...string) *xproc {
	t.Helper()
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: shortHome(t),
		agentEnv: append(fakeLoginVars(t), "AGENTBUS_TEST_UPSTREAM="+anthropic, "AGENTBUS_TEST_CHATGPT_UPSTREAM="+chatgpt)}
	env := append(ownEnv(t).Environ(), usedHome(t, x.serverHome),
		"AGENTBUS_TEST_UPSTREAM="+anthropic, "AGENTBUS_TEST_CHATGPT_UPSTREAM="+chatgpt)
	addr, cmd, done := x.spawnProc(t, "server", []string{"server", "-listen", "127.0.0.1:0"}, env, reListening)
	x.control = &xControl{env: env, cmd: cmd, done: done}
	x.base = "http://" + addr
	x.tok = readToken(t, x.serverHome)
	return x
}

// addRunner signs a runner in to control (as agentbus login and the Runners
// page do) and starts agentbus runner in its own process, owning folders and
// running the fake agent off its PATH. It waits until the runner is listening,
// then until control lists the runner's folders, so a turn sent after it
// returns has a machine to run on.
func (x *xproc) addRunner(name string, folders ...string) {
	x.t.Helper()
	x.addRunnerVia(x.base, name, folders...)
}

// addRunnerVia is addRunner with the runner reaching control at server, such
// as a proxy in front of it. It signs in at control directly.
func (x *xproc) addRunnerVia(server, name string, folders ...string) {
	x.t.Helper()
	x.startRunner(server, name, folders...)
}

// startRunner is addRunnerVia that answers the runner's process, so a test
// can stop it.
func (x *xproc) startRunner(server, name string, folders ...string) *exec.Cmd {
	x.t.Helper()
	return x.startRunnerAt(server, name, x.t.TempDir(), folders...)
}

// startRunnerAt is startRunner with the runner's data folder home: a second
// call on the same home is the same machine signing in again.
func (x *xproc) startRunnerAt(server, name, home string, folders ...string) *exec.Cmd {
	t := x.t
	t.Helper()
	if x.runnerHomes == nil {
		x.runnerHomes = map[string]string{}
	}
	x.runnerHomes[name] = home
	signInRunner(t, x.base, x.tok, home, name)
	return x.runRunnerAt(server, name, home, folders...)
}

// runRunnerAt is startRunnerAt with the sign-in the runner's folder home
// already holds: it signs in nothing.
func (x *xproc) runRunnerAt(server, name, home string, folders ...string) *exec.Cmd {
	t := x.t
	t.Helper()
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(stateOf(home), "logs", "service.log"))
			t.Logf("runner %s service.log:\n%s", name, b)
		}
	})
	bin := fakeAgentDir(t)
	env := append(ownEnv(t).Environ(),
		runnerFolderEnv(home),
		"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1",
		// The runner's own environment must not send an agent elsewhere.
		"ANTHROPIC_BASE_URL=",
		"OPENAI_BASE_URL=",
		"CODEX_HOME="+t.TempDir(),
	)
	env = append(env, x.agentEnv...)
	args := []string{"runner", "-server", server, "-name", name}
	for _, f := range folders {
		args = append(args, "-folder", f)
	}
	args = append(args, x.runnerArgs...)
	_, cmd, done := x.spawnProc(t, "runner:"+name, args, env, reRunnerReady)
	if x.runnerDone == nil {
		x.runnerDone, x.runnerCmds = map[string]chan struct{}{}, map[string]*exec.Cmd{}
	}
	x.runnerDone[name], x.runnerCmds[name] = done, cmd
	if len(folders) > 0 {
		x.waitFolders(len(folders))
	}
	return cmd
}

// setAgentEnv adds ABTEST_FAKE_* knobs that each later runner passes to its
// agent. Call it before addRunner.
func (x *xproc) setAgentEnv(kv ...string) { x.agentEnv = append(x.agentEnv, kv...) }

var reListening = regexp.MustCompile(`listening on http://([^,\s]+)`)

// reRunnerReady is a runner's one start line.
var reRunnerReady = regexp.MustCompile(`runner ready, taking jobs from (\S+)`)

// spawn starts the binary in a mode, streams its stderr to the test log with a
// tag, and waits until a line matches ready, returning its first capture. It
// stops the process on cleanup: SIGTERM, then a wait, then Kill.
func (x *xproc) spawn(t *testing.T, tag string, args, env []string, ready *regexp.Regexp) string {
	t.Helper()
	addr, _ := x.spawnCmd(t, tag, args, env, ready)
	return addr
}

// spawnCmd is spawn that answers the process too.
func (x *xproc) spawnCmd(t *testing.T, tag string, args, env []string, ready *regexp.Regexp) (string, *exec.Cmd) {
	t.Helper()
	addr, cmd, _ := x.spawnProc(t, tag, args, env, ready)
	return addr, cmd
}

// spawnProc is spawnCmd that answers a channel closed once the process, and
// every child holding its stderr, has ended.
func (x *xproc) spawnProc(t *testing.T, tag string, args, env []string, ready *regexp.Regexp) (string, *exec.Cmd, chan struct{}) {
	t.Helper()
	cmd := exec.Command(x.bin, args...)
	cmd.Env = env
	// Its stacks reach the log when the test fails or the run nears its
	// -timeout (testchild).
	testchild.Prepare(cmd)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	child := testchild.Add(tag, cmd.Process.Pid, done, "")
	t.Cleanup(func() {
		stop := "SIGTERM"
		if t.Failed() {
			// Where it was when the test gave up: its goroutine stacks.
			stop = "SIGQUIT"
			child.Quit()
		} else {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		// done closes when the process's stderr closes: it and every child
		// that holds its stderr have ended.
		testwait.Recv2(t, fmt.Sprintf("%s (pid %d) and the children holding its stderr to stop on %s", tag, cmd.Process.Pid, stop), done)
		_ = cmd.Wait()
		child.Remove()
	})
	got := make(chan string, 1)
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stderr)
		sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			testchild.Log(t.Logf, tag, line)
			x.logMu.Lock()
			x.logs = append(x.logs, line)
			x.logMu.Unlock()
			if m := ready.FindStringSubmatch(line); m != nil {
				select {
				case got <- m[1]:
				default:
				}
			}
		}
	}()
	select {
	case addr := <-got:
		// The first control a test spawns by hand is its control, which
		// whileStopped stops and starts with the same arguments.
		if x.control == nil && len(args) >= 3 && args[0] == "server" && args[1] == "-listen" {
			x.control = &xControl{env: env, cmd: cmd, done: done, more: append([]string(nil), args[3:]...)}
		}
		// A runner's folder, where folderOn finds the folders it holds.
		if len(args) > 0 && args[0] == "runner" {
			for _, kv := range env {
				if v, ok := strings.CutPrefix(kv, runnerHomeEnv+"="); ok && !slices.Contains(x.copyRoots, v) {
					x.copyRoots = append(x.copyRoots, v)
				}
			}
		}
		return addr, cmd, done
	case <-done:
		t.Fatalf("%s exited before it was ready", tag)
	}
	return "", cmd, done
}

// get sends GET path with the main token and returns the status and body.
func (x *xproc) get(path string) (int, []byte) {
	x.t.Helper()
	return x.do("GET", path, nil)
}

// post sends POST path with a JSON body (a map or nil) and the main token.
// postWorkspace posts a workspace body with an idempotency_key, again
// until the answer is not 202 (a typed folder's check, still running) or 503
// (no machine online yet, as while up's runner starts), as a client does, and
// answers the last.
func (x *xproc) postWorkspace(wsBody map[string]any) (int, []byte) {
	x.t.Helper()
	with := map[string]any{"idempotency_key": testKey(x.t)}
	for k, v := range wsBody {
		with[k] = v
	}
	var code int
	var b []byte
	waitFor(x.t, "the workspace made", func() bool {
		code, b = x.post("/api/v0/workspaces", with)
		return code != http.StatusAccepted && code != http.StatusServiceUnavailable
	})
	return code, b
}

// setModelKey sets the model key named name on control, the secret
// model/<name>, as the cockpit's secrets page does.
func (x *xproc) setModelKey(name, key string) {
	x.t.Helper()
	if code, raw := x.do("PUT", "/api/v0/secrets/model/"+name, map[string]any{"value": key}); code != http.StatusOK {
		x.t.Fatalf("set model/%s: %d %s", name, code, raw)
	}
}

func (x *xproc) post(path string, body any) (int, []byte) {
	x.t.Helper()
	return x.do("POST", path, body)
}

func (x *xproc) do(method, path string, body any) (int, []byte) {
	x.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, x.base+path, rd)
	req.Header.Set("Authorization", "Bearer "+x.tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == "PUT" {
		req.Header.Set("If-Match", "*") // a settings PUT replaces whatever is there
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		x.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), x.tok) {
		x.t.Fatal("the token appeared in a reply")
	}
	return resp.StatusCode, b
}

// xFolder is one folder in GET /api/v0/folders.
type xFolder struct {
	Ref     string `json:"ref"`
	Machine string `json:"machine"`
	Name    string `json:"name"`
}

func (x *xproc) folders() []xFolder {
	x.t.Helper()
	code, b := x.get("/api/v0/folders")
	if code != 200 {
		x.t.Fatalf("GET /api/v0/folders: %d %s", code, b)
	}
	var out struct {
		Folders []xFolder `json:"folders"`
	}
	if err := json.Unmarshal(b, &out); err != nil {
		x.t.Fatalf("GET /api/v0/folders: %v: %s", err, b)
	}
	return out.Folders
}

// waitFolders waits until control lists at least n folders: a runner reports
// them to control as it comes up, so a turn by reference has a machine.
func (x *xproc) waitFolders(n int) {
	x.t.Helper()
	waitFor(x.t, fmt.Sprintf("control lists %d folders", n), func() bool {
		return len(x.folders()) >= n
	})
}

// turnStart is POST /api/v0/turns' answer: the session and turn, whether the
// turn runs at once or waits in the queue.
type turnStart struct {
	Session string `json:"session"`
	Turn    string `json:"turn"`
	State   string `json:"state"`
	Message string `json:"message"`
}

// startTurnX starts a turn. A first turn (a folder or folder_ref, no session)
// runs the 3-call flow first: create the workspace (its folder and sandbox
// mode) and a session in it, then post the turn naming the session. A body that
// already names a session is posted as-is. The turn runs on whichever runner
// owns its folder.
func (x *xproc) startTurnX(body map[string]any) (int, turnStart) {
	x.t.Helper()
	if body["session"] == nil && (body["folder_ref"] != nil || body["folder"] != nil) {
		// A first turn works in the folder itself.
		wsBody := map[string]any{"mode": "direct"}
		for from, to := range map[string]string{"folder": "folder", "folder_ref": "folder_ref", "machine": "machine", "mode": "mode"} {
			if v, ok := body[from]; ok {
				wsBody[to] = v
			}
		}
		var ws struct {
			Workspace string `json:"workspace"`
		}
		code, wb := x.postWorkspace(wsBody)
		if code/100 != 2 {
			return code, turnStart{}
		}
		json.Unmarshal(wb, &ws)
		code, sb := x.post("/api/v0/sessions", map[string]any{"workspace": ws.Workspace})
		if code/100 != 2 {
			return code, turnStart{}
		}
		var sc struct {
			Session string `json:"session"`
		}
		json.Unmarshal(sb, &sc)
		nb := map[string]any{"session": sc.Session}
		for k, v := range body {
			switch k {
			case "folder", "folder_ref", "machine", "connector", "read_only", "mode":
			default:
				nb[k] = v
			}
		}
		body = nb
	}
	code, b := x.post("/api/v0/turns", body)
	var st turnStart
	_ = json.Unmarshal(b, &st)
	return code, st
}

// recordKinds is the kinds in control's record of a session, read over the API.
func (x *xproc) recordKinds(session string) []string {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions/" + session + "/events")
	if code != 200 {
		x.t.Fatalf("GET events: %d %s", code, b)
	}
	var page struct {
		Events []struct {
			Kind string `json:"kind"`
		} `json:"events"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("events: %v: %s", err, b)
	}
	var kinds []string
	for _, e := range page.Events {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func hasKind(kinds []string, want string) bool {
	for _, k := range kinds {
		if k == want {
			return true
		}
	}
	return false
}

// A job made on control runs on a separate runner process, and the turn's
// record reaches control over HTTP. The runner's gateway and record are its
// own memory; control holds only what the runner forwards. This is the
// record-forwarding test (TestServerAndRunner) across real processes.
func TestXProcRunnerForwardsRecord(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_MARK=" + filepath.Join(folder, "made.txt"))
	x.addRunner("far", folder)

	fs := x.folders()
	if len(fs) != 1 || fs[0].Name != filepath.Base(folder) {
		t.Fatalf("control's folders: %+v", fs)
	}
	// The server never learns the folder's path, only its reference.
	if _, b := x.get("/api/v0/folders"); strings.Contains(string(b), folder) {
		t.Fatalf("control holds the folder's path:\n%s", b)
	}

	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "hello"})
	if code/100 != 2 || st.Session == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}

	// The runner wrote the turn's record and forwarded it; control holds its
	// start and close. The turn ran in the folder itself (direct), so AgentBus
	// keeps no record of what it changed (0.6.5): no turn.changed follows.
	waitFor(t, "the runner's turn in control's record", func() bool {
		return hasKind(x.recordKinds(st.Session), "run.ended")
	})
	k := x.recordKinds(st.Session)
	for _, want := range []string{"run.started", "turn.started", "run.ended"} {
		if !hasKind(k, want) {
			t.Fatalf("control's record lacks %s: %v", want, k)
		}
	}
	// The fake agent ran on the runner: it wrote the mark in the folder itself.
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); err != nil {
		t.Fatalf("the agent did not run on the runner: %v", err)
	}
}

// sessionIDs is the ids of control's sessions, over the API.
func (x *xproc) sessionIDs() []string {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions")
	if code != 200 {
		x.t.Fatalf("GET /api/v0/sessions: %d %s", code, b)
	}
	var page struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if err := json.Unmarshal(b, &page); err != nil {
		x.t.Fatalf("sessions: %v: %s", err, b)
	}
	var ids []string
	for _, s := range page.Sessions {
		ids = append(ids, s.ID)
	}
	return ids
}

// An agent on a separate runner process asks another agent through control's
// API, with the token control minted for its turn. The ask reaches control over
// HTTP, control starts the asked turn on the runner, and control's record holds
// both sessions. This is TestRunnerAgentAsksAnother across real processes.
func TestXProcRunnerAgentAsksAnother(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	asked := filepath.Join(t.TempDir(), "asked")
	x := startServer(t, "claude")
	x.setAgentEnv(
		"ABTEST_FAKE_CALL=",
		`ABTEST_FAKE_ASK={"agent":"claude","prompt":"answer me"}`,
		"ABTEST_FAKE_ASKED="+asked,
		// A resume id, so the asking session could take a next turn.
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`,
	)
	x.addRunner("far", folder)
	fs := x.folders()

	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "ask someone"})
	if code/100 != 2 || st.Session == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}

	// The agent's ask reached control and control accepted the asked turn.
	waitFor(t, "the agent's ask recorded", func() bool {
		_, err := os.Stat(asked)
		return err == nil
	})
	b, err := os.ReadFile(asked)
	if err != nil || !strings.HasPrefix(string(b), "202 ") {
		t.Fatalf("the ask through control's API: %v %s", err, b)
	}

	// Control's record holds the asking session and the asked one.
	waitFor(t, "both sessions in control's record", func() bool {
		return len(x.sessionIDs()) >= 2
	})
}

// Vendor isolation end to end across processes (rule 3): a plan turn's call
// goes from the runner's gateway to the one vendor the path names, on the
// tool's own login. A claude turn's model call reaches only the Anthropic
// upstream and a codex turn's only the ChatGPT upstream, each with the tool's
// own login (never a stand-in abs_ or the turn token abr_), and neither
// reaches the other. Covers the isolation the retired -gateway local
// codex tests checked, now on the one gateway path.
func TestXProcEachVendorPathReachesOnlyItsVendor(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var anthHits, cgHits []string // "path auth" per request
	rec := func(dst *[]string, reply string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.ReadAll(r.Body)
			mu.Lock()
			*dst = append(*dst, r.URL.Path+" "+r.Header.Get("Authorization"))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, reply)
		}))
	}
	anth := rec(&anthHits, claudeReply)
	cg := rec(&cgHits, codexReply)
	defer anth.Close()
	defer cg.Close()
	snap := func(dst *[]string) []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), *dst...) }

	folder := t.TempDir()
	x := startServerTwoUpstreams(t, anth.URL, cg.URL, "claude", "codex")
	// A claude turn's agent makes one claude call (ABTEST_FAKE_CALL), a codex
	// turn's one codex call (ABTEST_FAKE_CODEX_BODY). Each knob fires only for
	// the harness whose vendor base URL the runner set, so neither agent makes
	// the other's call.
	x.setAgentEnv("ABTEST_FAKE_CALL=1",
		`ABTEST_FAKE_CODEX_BODY={"model":"gpt-x","input":[{"type":"message","role":"user","content":"hi"}]}`)
	x.addRunner("r", folder)
	fs := x.folders()
	run := func(agent string) {
		code, st := x.startTurnX(map[string]any{"agent": agent, "folder_ref": fs[0].Ref,
			"machine": fs[0].Machine, "prompt": "hi"})
		if code/100 != 2 || st.Session == "" {
			t.Fatalf("%s turn: %d %+v", agent, code, st)
		}
	}

	run("claude")
	waitFor(t, "the claude call reached the Anthropic upstream", func() bool { return len(snap(&anthHits)) >= 1 })
	run("codex")
	waitFor(t, "the codex call reached the ChatGPT upstream", func() bool { return len(snap(&cgHits)) >= 1 })

	a, c := snap(&anthHits), snap(&cgHits)
	if len(a) != 1 || !strings.HasPrefix(a[0], "/v1/messages ") {
		t.Fatalf("Anthropic upstream saw %v, want one /v1/messages", a)
	}
	if len(c) != 1 || !strings.Contains(c[0], "/backend-api/codex/responses") {
		t.Fatalf("ChatGPT upstream saw %v, want one codex call", c)
	}
	// Each carried control's credential, never the stand-in or the turn token.
	for _, got := range []string{a[0], c[0]} {
		_, auth, _ := strings.Cut(got, " ")
		auth = strings.TrimPrefix(auth, "Bearer ")
		if auth != fakeSubscription {
			t.Fatalf("vendor saw %q: want the tool's own login, not a stand-in or turn token", got)
		}
	}
}

// turnState is a turn's state on control.
func (x *xproc) turnState(turn string) string {
	x.t.Helper()
	code, raw := x.get("/api/v0/turns/" + turn)
	var st struct {
		Turn struct {
			State string `json:"state"`
		} `json:"turn"`
	}
	if code != 200 || json.Unmarshal(raw, &st) != nil {
		return ""
	}
	return st.Turn.State
}
