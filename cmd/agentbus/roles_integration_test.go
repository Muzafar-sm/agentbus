//go:build integration

package main

// The built binary in its roles, over HTTP only, as a person and their
// machines use it: agentbus up on one machine, and agentbus server with a
// runner on each of two machines. A stand-in claude edits the files, so no
// model is called.
//
// TestOneMachineFilesPinned pins what one machine does with a session's
// files: the copy, two turns, their diffs, an apply of each, an apply
// asked again, and a refusal when the person changed a file. It held before
// the connector was split from the runner (framework 40228fa) and must hold
// after.

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/testchild"
)

// pinStandIn is claude for these tests. A turn appends the last line of its
// prompt, which claude reads on stdin (harness.StdinPrompter), to a.txt (a later
// turn in the box gets the earlier turns as text above it, #877), adds new.txt when
// it is missing and removes it when it is there, and prints the result line
// claude prints.
const pinStandIn = `#!/bin/sh
case "$1" in
--version) echo "0.0.0 (agentbus test stand-in)"; exit 0 ;;
auth) exit 0 ;;
esac
last=$(tail -n 1)
if [ "$last" = restore ]; then
	printf 'one\n' > a.txt
else
	echo "$last" >> a.txt
	if [ -e new.txt ]; then rm new.txt; else echo "$last" > new.txt; fi
fi
echo '{"type":"result","subtype":"success","result":"done","session_id":"pin-'$$'"}'
`

// built is this module's agentbus, built once per test.
func built(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "agentbus")
	// The test build: no runner it starts uses the machine's real root of
	// turns' temp folders (engine.TurnTempRootVar, ownEnv).
	cmd := exec.Command("go", "build", "-tags", "agentbustest", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	return bin
}

// anyPort is the address a test's service listens on: loopback, with a
// port the kernel picks when the service binds. The service says which in
// its listening line, which the test reads (waitService, startUp). A port a
// test reserved and then released could be taken by another test before the
// service bound it (testwait.TestNoPortReservation).
const anyPort = "127.0.0.1:0"

// reListened is a service's listening line in its log file. The comma after
// the address is there only once the line is written whole.
var reListened = regexp.MustCompile(`listening on http://([^,\s]+),`)

// proc is one agentbus process of a test.
type proc struct {
	cmd  *exec.Cmd
	log  string
	done chan struct{}
}

// startProc starts bin with args, its data folder home, and the stand-in
// claude first on its PATH. It is stopped when the test ends.
func startProc(t *testing.T, bin, home, standInDir string, args ...string) *proc {
	t.Helper()
	// Control holds the sign-in every turn uses (0.5.1).
	if args[0] == "up" || args[0] == "server" {
		loginFake(t)
	}
	p := &proc{log: filepath.Join(t.TempDir(), "out.log"), done: make(chan struct{})}
	logf, err := os.Create(p.log)
	if err != nil {
		t.Fatal(err)
	}
	p.cmd = exec.Command(bin, args...)
	p.cmd.Stdout, p.cmd.Stderr = logf, logf
	var env []string
	for _, kv := range ownEnv(t).Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "PATH", "AGENTBUS_HOME", runnerHomeEnv, "ANTHROPIC_BASE_URL", "OPENAI_BASE_URL":
			continue
		}
		env = append(env, kv)
	}
	// home is control's data folder for up and server, the runner's own
	// folder for a runner. up's runner gets one beside up's data folder.
	folder := ""
	if args[0] == modeRunner {
		folder = runnerFolderEnv(home)
	} else {
		folder = usedHome(t, home)
	}
	if args[0] == "up" {
		env = append(env, runnerFolderEnv(runnerHomeOf(t, home)))
	}
	p.cmd.Env = append(env, "PATH="+standInDir+string(os.PathListSeparator)+ownEnv(t).Getenv("PATH"), folder)
	// A process group of its own, and its stacks in the log when the test
	// fails or the run nears its -timeout (testchild).
	testchild.Prepare(p.cmd)
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.cmd.Wait(); logf.Close(); close(p.done) }()
	child := testchild.Add(strings.Join(args, " "), p.cmd.Process.Pid, p.done, p.log)
	t.Cleanup(func() {
		defer child.Remove()
		if t.Failed() {
			// Where it was when the test gave up: its goroutine stacks.
			child.Quit()
		} else {
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
		}
		<-p.done // a service that does not stop on SIGTERM waits here
		if args[0] == "up" {
			stopBuiltinRunners(t, p.log, home)
		}
		if t.Failed() {
			b, _ := os.ReadFile(p.log)
			t.Logf("%s:\n%s", strings.Join(args, " "), b)
		}
	})
	return p
}

// client is the API of a service, with its main token.
type client struct {
	t     *testing.T
	base  string
	token string
	// ws maps a session this client created to its workspace, so apply can
	// reach the workspace route (apply moved from the turn to the workspace).
	ws map[string]string
}

// waitService waits for the service p, with data folder home, to say where
// it listens and to answer there.
func waitService(t *testing.T, p *proc, home string) *client {
	t.Helper()
	c := &client{t: t}
	waitFor(t, "the service to answer", func() bool {
		select {
		case <-p.done:
			b, _ := os.ReadFile(p.log)
			t.Fatalf("the service ended at start:\n%s", b)
		default:
		}
		if c.base == "" {
			b, _ := os.ReadFile(p.log)
			m := reListened.FindSubmatch(b)
			if m == nil {
				return false
			}
			c.base = "http://" + string(m[1])
		}
		tok, err := mainTokenOf(home)
		if err != nil {
			return false
		}
		c.token = tok
		code, _ := c.call("GET", "/api/v0/version", nil, nil)
		return code == 200
	})
	return c
}

func (c *client) call(method, path string, body, out any) (int, string) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, c.base+path, rd)
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil {
		_ = json.Unmarshal(b, out)
	}
	return resp.StatusCode, string(b)
}

type started struct {
	Session, Turn string
}

// newWorkspaceSession creates a workspace from body's folder/folder_ref/machine
// and a session in it, returning the session id:
// the first two of the three calls a turn now needs.
func (c *client) newWorkspaceSession(body map[string]any) string {
	c.t.Helper()
	wsBody := map[string]any{"mode": "direct"}
	for from, to := range map[string]string{"folder": "folder", "folder_ref": "folder_ref", "machine": "machine"} {
		if v, ok := body[from]; ok {
			wsBody[to] = v
		}
	}
	var ws struct {
		Workspace string `json:"workspace"`
	}
	if code, out := c.postWorkspace(wsBody, &ws); code != http.StatusCreated || ws.Workspace == "" {
		c.t.Fatalf("POST /api/v0/workspaces %v: %d %s", wsBody, code, out)
	}
	var sc struct {
		Session string `json:"session"`
	}
	if code, out := c.call("POST", "/api/v0/sessions", map[string]any{"workspace": ws.Workspace}, &sc); code/100 != 2 || sc.Session == "" {
		c.t.Fatalf("POST /api/v0/sessions: %d %s", code, out)
	}
	if c.ws == nil {
		c.ws = map[string]string{}
	}
	c.ws[sc.Session] = ws.Workspace
	return sc.Session
}

// postWorkspace posts a workspace body with a fresh idempotency_key, again
// with it until the answer is not 202: a typed folder is checked on its
// machine first, and the workspace is made once it is registered (201), or
// the key's retry answers the check's refusal (400). A machine not online
// yet (503) is waited for too.
func (c *client) postWorkspace(body map[string]any, out any) (int, string) {
	c.t.Helper()
	with := map[string]any{"idempotency_key": testKey(c.t)}
	for k, v := range body {
		with[k] = v
	}
	var code int
	var raw string
	waitFor(c.t, "the workspace made", func() bool {
		code, raw = c.call("POST", "/api/v0/workspaces", with, out)
		return code != http.StatusAccepted && code != http.StatusServiceUnavailable
	})
	return code, raw
}

// turn starts a turn and waits for it to end, finished. A first turn (a folder, no session) runs the 3-call flow first.
func (c *client) turn(body map[string]any) started {
	c.t.Helper()
	if body["session"] == nil && (body["folder"] != nil || body["folder_ref"] != nil) {
		nb := map[string]any{"session": c.newWorkspaceSession(body)}
		for k, v := range body {
			switch k {
			case "folder", "folder_ref", "machine", "connector", "read_only":
			default:
				nb[k] = v
			}
		}
		body = nb
	}
	var s started
	if code, out := c.call("POST", "/api/v0/turns", body, &s); code/100 != 2 || s.Turn == "" {
		c.t.Fatalf("POST /api/v0/turns %v: %d %s", body, code, out)
	}
	waitFor(c.t, "turn "+s.Turn+" to end", func() bool {
		var one struct {
			Turn struct {
				State, Error string
			}
		}
		c.call("GET", "/api/v0/turns/"+s.Turn, nil, &one)
		switch one.Turn.State {
		case "completed":
			return true
		case "failed", "canceled":
			c.t.Fatalf("turn %s ended %s: %s", s.Turn, one.Turn.State, one.Turn.Error)
		}
		return false
	})
	return s
}

// get sends GET path with the main token, as xproc.get does.
func (c *client) get(path string) (int, []byte) {
	code, out := c.call("GET", path, nil, nil)
	return code, []byte(out)
}

func fileText(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if os.IsNotExist(err) {
		return "<missing>"
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func merge(a, b map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range a {
		out[k] = v
	}
	for k, v := range b {
		out[k] = v
	}
	return out
}

// personFolder is a folder of the person's, with the files the flow edits.
func personFolder(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for p, c := range map[string]string{"a.txt": "one\n", "b.txt": "keep\n", "sub/c.txt": "c\n"} {
		os.MkdirAll(filepath.Join(dir, filepath.Dir(p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// An hour old, as a person's files are: the copy's base then records
	// them by size, time and mode, as it does on a real folder.
	old := time.Now().Add(-time.Hour)
	filepath.Walk(dir, func(p string, _ os.FileInfo, _ error) error { return os.Chtimes(p, old, old) })
	return dir
}

func standInDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(pinStandIn), 0o755); err != nil {
		t.Fatal(err)
	}
	// The wall's stand-in, so a runner's Copy turns run (wall_standin_test.go).
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := writeStandIn(dir, self); err != nil {
		t.Fatal(err)
	}
	return dir
}

// Two machines and their control as three processes: the server holds the
// queue, the record and the blob store; runner A holds the folder; runner
// B, with a data folder of its own, is another machine. A session in A's
// folder runs on A for its whole life. B takes none of its work, and no
// snapshot is taken.
func TestSessionRunsOnItsFolderMachine(t *testing.T) {
	t.Parallel()
	bin, bins := built(t), standInDir(t)
	serverHome := t.TempDir()
	folder := personFolder(t)
	homeA, homeB := t.TempDir(), t.TempDir()
	sp := startProc(t, bin, serverHome, bins, "server", "-listen", anyPort, "-replay=false")
	c := waitService(t, sp, serverHome)
	signInRunner(t, c.base, c.token, homeA, "a")
	signInRunner(t, c.base, c.token, homeB, "b")
	// B first, so it is asking for work before A's session is queued.
	startProc(t, bin, homeB, bins, "runner", "-server", c.base, "-name", "b", "-replay=false")
	startProc(t, bin, homeA, bins, "runner", "-server", c.base, "-folder", folder, "-name", "a", "-replay=false")
	// The folder, by its reference, once A reports it; and each machine.
	var ref, machineA string
	waitFor(t, "machine A's folder", func() bool {
		var fs struct {
			Folders []struct{ Ref, Name, Machine string }
		}
		c.call("GET", "/api/v0/folders", nil, &fs)
		for _, f := range fs.Folders {
			if f.Name == filepath.Base(folder) {
				ref, machineA = f.Ref, f.Machine
			}
		}
		return ref != ""
	})
	var rl struct {
		Runners []struct{ Name, Machine, Role string }
	}
	waitFor(t, "both machines", func() bool {
		c.call("GET", "/api/v0/runners", nil, &rl)
		return len(rl.Runners) == 2 && rl.Runners[0].Machine != "" && rl.Runners[1].Machine != ""
	})
	for _, r := range rl.Runners {
		if r.Role != "runner" || (r.Name == "a") != (r.Machine == machineA) {
			t.Fatalf("runners: %+v, want one row per machine, a on %s", rl.Runners, machineA)
		}
	}
	for range 3 {
		first := c.turn(map[string]any{"folder_ref": ref, "machine": machineA, "agent": "claude", "prompt": "p1"})
		c.turn(map[string]any{"session": first.Session, "agent": "claude", "prompt": "p2"})
	}
	// They worked in A's folder. No copy was made on either, and B holds no
	// session's home.
	if got := fileText(t, filepath.Join(folder, "new.txt")); got == "" {
		t.Error("no turn's file in A's folder")
	}
	if n := countFiles(t, newCopies(homeA)); n != 0 {
		t.Errorf("%d files of copies on machine A", n)
	}
	for _, dir := range []string{newCopies(homeB), sessionHomesIn(workOf(homeB)), filepath.Join(stateOf(homeB), "blob-cache")} {
		if n := countFiles(t, dir); n != 0 {
			t.Errorf("machine B holds %d files in %s", n, dir)
		}
	}
	// The server's record holds A's turns, as the cockpit reads them.
	var ss struct {
		Store    string
		Sessions []struct{ ID string }
	}
	if code, out := c.call("GET", "/api/v0/sessions", nil, &ss); code != 200 || len(ss.Sessions) < 3 {
		t.Fatalf("the server's sessions: %d %s", code, out)
	}
	for _, se := range ss.Sessions {
		code, out := c.call("GET", "/api/v0/sessions/"+se.ID+"/events?after=0&limit=1000&store="+ss.Store, nil, nil)
		if code != 200 || strings.Contains(out, homeB) || !strings.Contains(out, "turn.started") || !strings.Contains(out, "run.ended") {
			t.Fatalf("the server's record of %s: %d %s", se.ID, code, out)
		}
	}
	// Every attempt of every job ran on A, and no snapshot was taken.
	_ = sp.cmd.Process.Signal(syscall.SIGTERM)
	<-sp.done
	db, err := sql.Open("sqlite", "file:"+filepath.Join(serverHome, "jobs.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var jobsN, onA, offA, snaps int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM jobs),
		(SELECT COUNT(*) FROM attempts a JOIN runners r ON r.id = a.runner WHERE r.name = 'a'),
		(SELECT COUNT(*) FROM attempts a JOIN runners r ON r.id = a.runner WHERE r.name != 'a'),
		(SELECT COUNT(*) FROM jobs WHERE kind = 'snapshot')`).Scan(&jobsN, &onA, &offA, &snaps); err != nil {
		t.Fatal(err)
	}
	if jobsN == 0 || onA == 0 || offA != 0 || snaps != 0 {
		t.Fatalf("%d jobs, %d attempts on A, %d elsewhere, %d snapshots", jobsN, onA, offA, snaps)
	}
}

// agentbus connector is retired: it says what to run instead, with its own
// flags, changes nothing and exits 2.
func TestConnectorRetired(t *testing.T) {
	t.Parallel()
	bin := built(t)
	home := t.TempDir()
	cmd := exec.Command(bin, "connector", "-server", "http://127.0.0.1:1", "-folder", "/my folder", "-name", "box")
	cmd.Env = append(ownEnv(t).Environ(), "AGENTBUS_HOME="+home)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("exit: %v\n%s", err, out)
	}
	if want := "agentbus runner -server http://127.0.0.1:1 -folder '/my folder' -name box"; !strings.Contains(string(out), want) {
		t.Fatalf("output %s, want %q", out, want)
	}
	if n := countFiles(t, home); n != 0 {
		t.Fatalf("it wrote %d files", n)
	}
}

func countFiles(t *testing.T, dir string) int {
	n := 0
	filepath.Walk(dir, func(_ string, fi os.FileInfo, err error) error {
		if err == nil && fi.Mode().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

// stopBuiltinRunners stops the runners an up started, each in its own
// session (builtin.go), and waits until none holds its record's lock. Stopping
// up leaves its runner running by design (#426), so without this the runner,
// and what it starts (a harness's sign-in check writes under HOME), can still
// write into the test's folders while the test removes them.
func stopBuiltinRunners(t *testing.T, log, home string) {
	t.Helper()
	b, _ := os.ReadFile(log)
	for _, line := range strings.Split(string(b), "\n") {
		_, rest, ok := strings.Cut(line, "runner.spawned pid=")
		if !ok {
			continue
		}
		if pid, err := strconv.Atoi(strings.Fields(rest + " ")[0]); err == nil && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
		}
	}
	waitFor(t, "up's runner to stop", func() bool { return !held(runnerLock(home)) })
}
