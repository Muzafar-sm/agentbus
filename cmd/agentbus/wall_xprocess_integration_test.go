//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/wall"
)

// spawnWallRunner starts agentbus runner in its own process, signed in to
// control, owning folder, with a PATH of the fake agent, the wall's stand-in
// when walled (wall_standin_test.go), and the system's own folders, so srt is
// there only when walled. Its stand-in logs each wall to log. It answers the
// runner's machine and its data folder.
func spawnWallRunner(t *testing.T, x *xproc, name, folder string, walled bool, log string, extra ...string) (machine, home string) {
	t.Helper()
	home = t.TempDir()
	signInRunner(t, x.base, x.tok, home, name)
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(filepath.Join(stateOf(home), "logs", "service.log"))
			t.Logf("runner %s service.log:\n%s", name, b)
		}
	})
	dir := fakeAgentOnlyDir(t)
	if walled {
		dir = fakeAgentDir(t)
	}
	env := append(ownEnv(t).Environ(), runnerFolderEnv(home), "PATH="+dir+string(os.PathListSeparator)+"/usr/bin:/bin", "ABTEST_FAKE_AGENT=1",
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=", "CODEX_HOME="+t.TempDir(), "ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_WALL_LOG="+log)
	env = append(env, extra...)
	x.spawn(t, "runner:"+name, []string{"runner", "-server", x.base, "-name", name, "-folder", folder, "-replay=false"}, env, reRunnerReady)
	fr, err := runnerFolders(home)
	if err != nil {
		t.Fatal(err)
	}
	machineCopies.Store(string(fr.Machine()), newCopies(home))
	return fr.Machine(), home
}

// waitWallReport waits until control lists a wall report for the runner
// named name. No runner takes a Copy turn before its first wall probe has
// reported (queue, wallTake), and that probe starts the wall once, so a test
// that times its Copy turns waits for it first.
func waitWallReport(t *testing.T, x *xproc, name string) {
	t.Helper()
	waitFor(t, "runner "+name+"'s wall report", func() bool { return wallOf(t, x, name) != nil })
}

// needRealWall waits for the wall report of the runner named name and skips
// the test where it says srt cannot wall (srt missing, or a sandbox around
// the test that refuses a nested one), unless AGENTBUS_WALL_REQUIRED is set:
// then it fails. ci.yml's wall job sets it for the tests the Makefile's
// REAL_BOX names (tools/ci-realbox.sh), and tools/gatecheck holds every test
// that reads it to that list.
func needRealWall(t *testing.T, x *xproc, name string) {
	t.Helper()
	waitWallReport(t, x, name)
	w := wallOf(t, x, name)
	if w["problem"] == nil {
		return
	}
	if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
		t.Fatalf("srt cannot wall here (%v), and AGENTBUS_WALL_REQUIRED is set", w["problem"])
	}
	t.Skipf("srt cannot run here (%v): run this test outside any sandbox", w["problem"])
}

// wallOf is the wall report control lists for the runner named name, or nil.
func wallOf(t *testing.T, x *xproc, name string) map[string]any {
	t.Helper()
	code, raw := x.get("/api/v0/runners")
	var l struct {
		Runners []struct {
			Name string         `json:"name"`
			Wall map[string]any `json:"wall"`
		} `json:"runners"`
	}
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	for _, r := range l.Runners {
		if r.Name == name {
			return r.Wall
		}
	}
	return nil
}

// wallLine is one wall the stand-in was asked to build.
type wallLine struct {
	Settings struct {
		Network    map[string]any `json:"network"`
		Filesystem struct {
			AllowWrite []string `json:"allowWrite"`
			DenyWrite  []string `json:"denyWrite"`
			DenyRead   []string `json:"denyRead"`
		} `json:"filesystem"`
	} `json:"settings"`
	Argv []string `json:"argv"`
	// Files is the content of each argument file of the turn's own
	// (harness.ArgFiler), by the argument that names it.
	Files map[string]string `json:"files"`
	// In is the folder the starter changes into, named for a boxed scratch's
	// wall (wall.InArg); "" for every other.
	In  string `json:"in"`
	Dir string `json:"dir"`
}

// wallLines are the walls in log, the probe's left out.
func wallLines(t *testing.T, log string) []wallLine {
	t.Helper()
	b, _ := os.ReadFile(log)
	var out []wallLine
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var w wallLine
		if l == "" || json.Unmarshal([]byte(l), &w) != nil || inProbe(w.Dir) {
			continue
		}
		out = append(out, w)
	}
	return out
}

// The one wall, with control and separate runner processes. Each runner
// probes srt and control lists what it found. Every turn of a Copy workspace
// must run in the wall: a runner that cannot build it refuses the turn
// before any copy or agent, with the reason recorded on the turn. A runner
// that can runs each harness's turn inside it: the harness is the wall's
// command, started in the session's copy, with its own sandbox off, the
// person's folder and the runner's data folder denied (the work folder
// hidden whole, with only the turn's own folders opened),
// and no network filter. A Direct turn runs with no wall, as before.
func TestXProcWallReportAndRefusal(t *testing.T) {
	t.Parallel()
	serverHome := t.TempDir()
	loginFake(t)
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	tok := readToken(t, serverHome)
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: serverHome, base: "http://" + server.addr, tok: tok}

	bare, walled := realTemp(t), realTemp(t)
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	bareMachine, _ := spawnWallRunner(t, x, "bare", bare, false, log)
	walledMachine, walledHome := spawnWallRunner(t, x, "walled", walled, true, log)
	if d, err := filepath.EvalSymlinks(walledHome); err == nil {
		walledHome = d
	}
	waitFor(t, "both wall reports", func() bool { return wallOf(t, x, "bare") != nil && wallOf(t, x, "walled") != nil })
	if w := wallOf(t, x, "bare"); w["engine"] != "srt" || w["problem"] != wall.NotInstalled || w["version"] != nil {
		t.Fatalf("the runner with no srt reports %v", w)
	}
	if w := wallOf(t, x, "walled"); w["engine"] != "srt" || w["version"] != wall.Version || w["problem"] != nil ||
		fmt.Sprint(w["levels"]) != "[copy]" {
		t.Fatalf("the runner whose srt holds the wall reports %v", w)
	}

	boxed := map[string]string{}
	for _, h := range []string{"claude", "codex"} {
		boxed[h] = boxedAgent(t, x, map[string]any{"name": "Boxed " + h, "harness": h, "access": "subscription"})
	}
	// No srt: the boxed turn is refused before it starts, and says why.
	j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(bare), "machine": bareMachine, "agent": boxed["claude"], "prompt": "hi"})
	j = waitJob(t, server, tok, j.ID)
	var res queue.Result
	json.Unmarshal(j.Result, &res)
	want := "cannot build one: " + wall.NotInstalled
	if j.Spec.Wall != "copy" || j.State != queue.Failed || !strings.Contains(res.Refused, want) || len(j.Attempts) != 1 || j.Attempts[0].TurnStarted {
		t.Fatalf("a boxed turn on the runner with no srt: wall %q, %s %s, want failed before it started, with %q", j.Spec.Wall, j.State, j.Result, want)
	}
	if code, raw := x.get("/api/v0/turns/" + j.Turn); code != 200 || !strings.Contains(string(raw), `"failed"`) || !strings.Contains(string(raw), want) {
		t.Fatalf("GET the refused turn: %d %s", code, raw)
	}
	if _, err := os.Stat(filepath.Join(bare, "made.txt")); !os.IsNotExist(err) {
		t.Fatalf("the agent ran in %s", bare)
	}

	// A wall: each harness's boxed turn runs inside it.
	for _, h := range []string{"claude", "codex"} {
		before := len(wallLines(t, log))
		j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(walled), "machine": walledMachine, "agent": boxed[h], "prompt": "hi"})
		if j = waitJob(t, server, tok, j.ID); j.State != queue.Finished {
			t.Fatalf("%s's boxed turn: %s %s", h, j.State, j.Result)
		}
		lines := wallLines(t, log)
		if len(lines) != before+1 {
			t.Fatalf("%s's boxed turn built %d walls, want 1", h, len(lines)-before)
		}
		w := lines[len(lines)-1]
		if d, err := filepath.EvalSymlinks(w.Dir); err == nil {
			w.Dir = d
		}
		if filepath.Base(w.Argv[0]) != h {
			t.Fatalf("the wall's command is %q, want %s", w.Argv, h)
		}
		// With what each argument file holds, where claude reads its settings.
		args := strings.Join(w.Argv, " ")
		for _, v := range w.Files {
			args += " " + v
		}
		if off := map[string]string{"claude": `"sandbox":{"enabled":false}`, "codex": "--sandbox danger-full-access"}[h]; !strings.Contains(args, off) {
			t.Errorf("%s's own sandbox is not off: %s", h, args)
		}
		if w.Dir != walled {
			t.Errorf("%s ran in %s, want the folder %s", h, w.Dir, walled)
		}
		if b, err := os.ReadFile(filepath.Join(walled, "made.txt")); err != nil || string(b) != "ran" {
			t.Errorf("%s's file in the folder: %q %v", h, b, err)
		}
		_ = os.Remove(filepath.Join(walled, "made.txt"))
		if _, ok := w.Settings.Network["allowedDomains"]; ok {
			t.Errorf("the wall filters the network: %v", w.Settings.Network)
		}
		// Writes are an allow-list: the turn's folder, and nothing that holds
		// it. In the runner's work folder only its agent's cache; nothing of
		// the copies, nor of the runner's state folder, which is hidden whole.
		fs := w.Settings.Filesystem
		if !slices.Contains(fs.AllowWrite, w.Dir) {
			t.Errorf("the wall does not let %s write its folder %s: %q", h, w.Dir, fs.AllowWrite)
		}
		state, work := stateOf(walledHome), workOf(walledHome)
		var own []string
		cached := 0
		for _, a := range fs.AllowWrite {
			if filepath.Dir(a) == cachesIn(work) {
				own, cached = append(own, a), cached+1
			}
		}
		if cached != 1 {
			t.Errorf("the wall lets %s write %d agents' caches, want its own: %q", h, cached, fs.AllowWrite)
		}
		for _, a := range fs.AllowWrite {
			if a == "/" || strings.HasPrefix(walled, strings.TrimSuffix(a, "/")+"/") {
				t.Errorf("the wall lets %s write above its folder %s: %s", h, walled, a)
			}
			if a == walledHome || a == state || strings.HasPrefix(a, state+"/") {
				t.Errorf("the wall lets %s write the runner's state folder: %s", h, a)
			}
			if a == work || strings.HasPrefix(a, work+"/") {
				mine := false
				for _, o := range own {
					mine = mine || a == o || strings.HasPrefix(a, o+"/")
				}
				if !mine {
					t.Errorf("the wall lets %s write the runner's work folder outside its agent's cache: %s", h, a)
				}
			}
		}
		if !slices.Contains(fs.DenyRead, state) {
			t.Errorf("the runner's state folder %s is not hidden whole: read %q", state, fs.DenyRead)
		}
	}

	// A Direct turn runs with no wall, on either runner.
	before := len(wallLines(t, log))
	for folder, machine := range map[string]string{bare: bareMachine, walled: walledMachine} {
		j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(folder), "machine": machine,
			"agent": "claude", "prompt": "hi"})
		if j = waitJob(t, server, tok, j.ID); j.State != queue.Finished || j.Spec.Wall != "" {
			t.Fatalf("a Direct turn: wall %q, %s %s", j.Spec.Wall, j.State, j.Result)
		}
	}
	if n := len(wallLines(t, log)); n != before {
		t.Fatalf("a Direct turn built %d walls", n-before)
	}
}

// A Linux runner whose wall, as built, lets a command make a user namespace
// (srt 0.0.83 with Unix sockets open, on a bubblewrap that cannot refuse
// one) settles on the wall with Unix sockets closed: control lists it so, and
// each of its Copy turns runs in that shape. Its own process and its real
// probe, with the stand-in for srt. Linux only: the probe tries a user
// namespace nowhere else.
func TestXProcWallClosesSocketsWhereANamespaceCanBeMade(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "linux" {
		t.Skip("the probe tries a user namespace on Linux only")
	}
	serverHome := t.TempDir()
	loginFake(t)
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	tok := readToken(t, serverHome)
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: serverHome, base: "http://" + server.addr, tok: tok}
	folder := realTemp(t)
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	machine, home := spawnWallRunner(t, x, "closed", folder, true, log, "ABTEST_FAKE_WALL_USERNS=open")
	waitFor(t, "the wall report", func() bool { return wallOf(t, x, "closed") != nil })
	if w := wallOf(t, x, "closed"); w["no_sockets"] != true || w["problem"] != nil || fmt.Sprint(w["levels"]) != "[copy]" {
		t.Fatalf("the runner reports %v, want the copy level with no_sockets", w)
	}
	if b, _ := os.ReadFile(filepath.Join(stateOf(home), "logs", "service.log")); !strings.Contains(string(b), "runner.wall sockets=closed") {
		t.Errorf("the runner did not say its walls close Unix sockets:\n%s", b)
	}
	j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(folder), "machine": machine, "agent": boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"}), "prompt": "hi"})
	if j = waitJob(t, server, tok, j.ID); j.State != queue.Finished {
		t.Fatalf("the boxed turn: %s %s", j.State, j.Result)
	}
	lines := wallLines(t, log)
	if len(lines) != 1 {
		t.Fatalf("the boxed turn built %d walls, want 1", len(lines))
	}
	if _, open := lines[0].Settings.Network["allowAllUnixSockets"]; open {
		t.Errorf("the turn's wall opens Unix sockets: %v", lines[0].Settings.Network)
	}
}

// A write a turn's wall refused reaches control's record from a separate
// runner process, as wall.refused before the turn's run.ended, and the batch
// that carries it is stored whole: a kind control did not take from a runner
// refused the batch, run.ended with it (found in review 2026-12-07,
// t_be441d7bc08a9c3d). A /tmp path's message names $TMPDIR.
func TestXProcWallRefusedReachesControl(t *testing.T) {
	t.Parallel()
	serverHome := t.TempDir()
	loginFake(t)
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	tok := readToken(t, serverHome)
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: serverHome, base: "http://" + server.addr, tok: tok}
	walled := realTemp(t)
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	refused := "/tmp/agentbus-test-refused"
	machine, _ := spawnWallRunner(t, x, "walled", walled, true, log, "ABTEST_FAKE_WALL_REFUSE="+refused)
	waitFor(t, "the wall report", func() bool { return wallOf(t, x, "walled") != nil })
	j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(walled), "machine": machine, "agent": boxedAgent(t, x, map[string]any{"name": "Boxed", "harness": "claude", "access": "subscription"}), "prompt": "hi"})
	if j = waitJob(t, server, tok, j.ID); j.State != queue.Finished {
		t.Fatalf("the boxed turn: %s %s", j.State, j.Result)
	}
	code, raw := x.get("/api/v0/turns/" + j.Turn)
	var tv struct {
		Turn struct {
			Session string `json:"session"`
		} `json:"turn"`
	}
	if code != 200 || json.Unmarshal(raw, &tv) != nil || tv.Turn.Session == "" {
		t.Fatalf("GET the turn: %d %s", code, raw)
	}
	var kinds []string
	waitFor(t, "the turn's run.ended on control", func() bool {
		kinds = kinds[:0]
		for _, e := range x.events(tv.Turn.Session) {
			kinds = append(kinds, e.Kind)
		}
		return slices.Contains(kinds, "run.ended")
	})
	code, raw = x.get("/api/v0/sessions/" + tv.Turn.Session + "/events")
	body := string(raw)
	if code != 200 || !slices.Contains(kinds, "wall.refused") || !strings.Contains(body, refused) ||
		!strings.Contains(body, "file-write-create") || !strings.Contains(body, "$TMPDIR") {
		t.Fatalf("control's record of the turn holds %v, want wall.refused of %s naming $TMPDIR: %s", kinds, refused, body)
	}
	if slices.Index(kinds, "wall.refused") > slices.Index(kinds, "run.ended") {
		t.Errorf("wall.refused came after run.ended: %v", kinds)
	}
}
