//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// boxAgent saves a Direct claude agent with box ("" leaves it out).
func boxAgent(t *testing.T, x *xproc, name, box string) string {
	t.Helper()
	body := map[string]any{"mode": "direct", "name": name, "harness": "claude", "access": "subscription"}
	if box != "" {
		body["box"] = box
	}
	code, raw := x.post("/api/v0/agents", body)
	var a struct{ ID, Box string }
	if code != 201 || json.Unmarshal(raw, &a) != nil || a.ID == "" || a.Box != box {
		t.Fatalf("save agent %s: %d %s", name, code, raw)
	}
	return a.ID
}

// wallLevelOf is the level of the wall turn's start records, "" for a turn that
// never started.
func wallLevelOf(t *testing.T, x *xproc, session, turn string) string {
	t.Helper()
	for _, e := range x.sessionEvents(session) {
		if e.Kind == event.TurnStarted && e.Turn == turn && e.Wall != nil {
			return e.Wall.Level
		}
	}
	return ""
}

// The box in the folder as it is, with control and a separate runner process.
// An agent that asks for none runs with no wall, as every Direct agent did. One
// that asks for nothing runs in the wall, in that same folder, which it writes.
// Under a key that lost the line, the first ends failed with the line named, on
// the record, and its agent never runs; given back, it runs again.
func TestXProcTheBoxInTheFolder(t *testing.T) {
	t.Parallel()
	folder := realTemp(t)
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_WALL_LOG="+log)
	x.addRunner("far", folder)
	f := x.folders()[0]
	made := filepath.Join(folder, "made.txt")
	open, boxed := boxAgent(t, x, "Open", "none"), boxAgent(t, x, "Boxed", "")
	run := func(agent string) (session, turn, state, why string) {
		t.Helper()
		_ = os.Remove(made)
		session, _ = sessionIn(t, x, f)
		turn = startAs(t, x, x.tok, session, agent, "hi").Turn
		state, why = waitEndedState(t, x, turn)
		return session, turn, state, why
	}
	ran := func() bool { _, err := os.Stat(made); return err == nil }

	s, turn, state, why := run(open)
	if l := wallLevelOf(t, x, s, turn); state != queue.TurnCompleted || l != "direct" || !ran() || len(wallLines(t, log)) != 0 {
		t.Fatalf("an agent with box none: %s %q, wall %q, ran %v, %d walls", state, why, l, ran(), len(wallLines(t, log)))
	}
	s, turn, state, why = run(boxed)
	walls := wallLines(t, log)
	if l := wallLevelOf(t, x, s, turn); state != queue.TurnCompleted || l != "copy" || !ran() || len(walls) != 1 {
		t.Fatalf("an agent that asks for nothing: %s %q, wall %q, ran %v, %d walls", state, why, l, ran(), len(walls))
	}
	if d, _ := filepath.EvalSymlinks(walls[0].Dir); d != folder {
		t.Errorf("its wall is round %s, want the folder %s", d, folder)
	}

	key := agentKeyOf(t, x, open)
	if code, raw := x.do("PATCH", "/api/v0/keys/"+key, map[string]any{"version": 1, "policy": map[string]any{"forbid": []any{map[string]any{"action": "box"}}}}); code != 200 {
		t.Fatalf("narrow the key: %d %s", code, raw)
	}
	s, turn, state, why = run(open)
	if state != queue.TurnFailed || ran() || wallLevelOf(t, x, s, turn) != "" || len(wallLines(t, log)) != 1 {
		t.Fatalf("box none under forbid box: %s %q, ran %v", state, why, ran())
	}
	// By its line, and no key: who reads the record may not read the key.
	const line = "does not allow it: forbid box."
	waitFor(t, "the refusal on the record", func() bool {
		return slices.ContainsFunc(x.onControl(event.TurnEnded), func(e event.Event) bool {
			return e.Turn == turn && e.State == queue.TurnFailed && strings.Contains(e.Error, line) && !strings.Contains(e.Error, key)
		})
	})
	if code, raw := x.do("PATCH", "/api/v0/keys/"+key, map[string]any{"version": 2, "policy": map[string]any{}}); code != 200 {
		t.Fatalf("give the line back: %d %s", code, raw)
	}
	if _, _, state, why = run(open); state != queue.TurnCompleted || !ran() {
		t.Errorf("with the line back: %s %q, ran %v", state, why, ran())
	}
}

// A command a turn hands over, by run_command or by ask_agent naming shell, in the
// folder as it is, runs as the turn does: with no wall for a turn with none, and
// in the wall for one in it. It is no way out of the box.
func TestXProcACommandTakesItsTurnsBox(t *testing.T) {
	t.Parallel()
	const line = "echo made > by-command.txt"
	for _, c := range []struct {
		tool, box, want string
		args            map[string]any
	}{
		{"run_command", "none", "direct", map[string]any{"command": line}},
		{"run_command", "", "copy", map[string]any{"command": line}},
		{"ask_agent", "none", "direct", map[string]any{"agent": "shell", "prompt": line}},
		{"ask_agent", "", "copy", map[string]any{"agent": "shell", "prompt": line}},
	} {
		box, want := c.box, c.want
		// No comma: the name is in the folder's path, which claude's edit rules
		// must be able to hold, or its turn is read-only.
		t.Run(c.tool+"/box="+box, func(t *testing.T) {
			t.Parallel()
			out := filepath.Join(t.TempDir(), "mcp-out")
			args, _ := json.Marshal(map[string]any{"name": c.tool, "arguments": c.args})
			x := startServerEnv(t, nil, "claude")
			log := filepath.Join(t.TempDir(), "walls.jsonl")
			x.setAgentEnv("ABTEST_FAKE_MCP_PROMPT=run it", "ABTEST_FAKE_MCP="+string(args), "ABTEST_FAKE_MCP_OUT="+out, "ABTEST_FAKE_WALL_LOG="+log)
			folder, outside := realTemp(t), realTemp(t)
			x.addRunner("far", folder)
			session, _ := sessionIn(t, x, x.folders()[0])
			st := startAs(t, x, x.tok, session, boxAgent(t, x, "Lead", box), "run it")
			if state, why := waitEndedState(t, x, st.Turn); state != queue.TurnCompleted {
				t.Fatalf("the asking turn: %s %q", state, why)
			}
			command := commandOf(t, out)
			if state, why := waitEndedState(t, x, command); state != queue.TurnCompleted {
				t.Fatalf("the command: %s %q", state, why)
			}
			_, raw := x.get("/api/v0/turns/" + command)
			var v struct {
				Turn struct{ Session string }
			}
			if err := json.Unmarshal(raw, &v); err != nil {
				t.Fatal(err)
			}
			if a, c := wallLevelOf(t, x, session, st.Turn), wallLevelOf(t, x, v.Turn.Session, command); a != want || c != want {
				t.Errorf("the turn's wall is %q and its command's %q, want %q for both", a, c, want)
			}
			if _, err := os.Stat(filepath.Join(folder, "by-command.txt")); err != nil {
				t.Errorf("the command did not run in the folder: %v", err)
			}
			// What each wall lets its turn write: the folder, and nothing beside
			// it. The turn's is the first, its command's the second.
			walls := wallLines(t, log)
			if want == "direct" {
				if len(walls) != 0 {
					t.Errorf("%d walls round a turn and a command with none", len(walls))
				}
				return
			}
			if len(walls) < 2 {
				t.Fatalf("%d walls, want one round the turn and one round its command", len(walls))
			}
			for i, w := range walls[:2] {
				may := func(p string) bool {
					return slices.ContainsFunc(w.Settings.Filesystem.AllowWrite, func(d string) bool {
						return p == d || strings.HasPrefix(p, strings.TrimSuffix(d, "/")+"/")
					})
				}
				if !may(folder) || may(outside) {
					t.Errorf("wall %d may write its folder: %v, and one beside it: %v", i, may(folder), may(outside))
				}
			}
		})
	}
}

// A control that says nothing of the box: a proxy takes the field out of each
// job on its way to a real runner, as an older control never wrote it. The
// runner then builds the box: a field that is missing never takes a wall away.
func TestXProcAJobThatSaysNothingIsBoxed(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	u := mustURL(x.base)
	p := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(u); r.Out.Header.Del("Accept-Encoding") }, FlushInterval: -1,
		ModifyResponse: func(r *http.Response) error {
			if r.Request.URL.Path != "/api/v0/runner/take" || r.StatusCode != 200 {
				return nil
			}
			b, err := io.ReadAll(r.Body)
			if err != nil {
				return err
			}
			b = bytes.ReplaceAll(b, []byte(`"agent_box":"none",`), nil)
			r.Body, r.ContentLength = io.NopCloser(bytes.NewReader(b)), int64(len(b))
			r.Header.Del("Content-Length")
			return nil
		}}
	srv := httptest.NewServer(p)
	t.Cleanup(srv.Close)
	x.addRunnerVia(srv.URL, "far", realTemp(t))
	waitWallReport(t, x, "far")
	session, _ := sessionIn(t, x, x.folders()[0])
	st := startAs(t, x, x.tok, session, boxAgent(t, x, "Open", "none"), "hi")
	state, why := waitEndedState(t, x, st.Turn)
	if l := wallLevelOf(t, x, session, st.Turn); state != queue.TurnCompleted || l != "copy" {
		t.Errorf("a job with no word of the box: %s %q, wall %q, want it in the box", state, why, l)
	}
}

// A runner that does not say it can put the box around a turn in the folder as it
// is: control never hands it one that has the box. It gets the turn with no box,
// asked for after it.
func TestXProcARunnerWithNoBoxInPlaceNeverGetsABoxedTurn(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	const machine, ref = "con_00000000000000aa", "fld_00000000000000aa"
	call := func(method, path, tok string, body, out any) int {
		t.Helper()
		b, _ := json.Marshal(body)
		req, _ := http.NewRequest(method, x.base+path, bytes.NewReader(b))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == 200 || resp.StatusCode == 201 {
			_ = json.NewDecoder(resp.Body).Decode(out)
		}
		return resp.StatusCode
	}
	caps := &queue.Capabilities{OS: "linux", Machine: machine, Folders: []queue.FolderInfo{{Ref: ref, Name: "code"}},
		Wall: &queue.WallReport{Engine: "srt", Levels: []string{"copy", "sandbox"}}}
	var in jobs.LoginStarted
	if code := call("POST", "/api/v0/runner/login", "", jobs.EnrollRequest{Name: "old", Protocol: jobs.ProtocolVersion, Capabilities: &queue.Capabilities{Machine: machine}}, &in); code != 201 {
		t.Fatalf("the runner's sign-in: %d", code)
	}
	if code, raw := x.post("/api/v0/runners/pending/"+in.Login+"/approve", map[string]string{"code": in.Code}); code/100 != 2 {
		t.Fatalf("approve: %d %s", code, raw)
	}
	var beat jobs.RunnerBeatReply
	if code := call("POST", "/api/v0/runner/heartbeat", in.Token, jobs.RunnerBeat{Protocol: jobs.ProtocolVersion, Generation: 1, Probed: true, Capabilities: caps}, &beat); code != 200 {
		t.Fatalf("its report: %d", code)
	}
	start := func(name, box string) string {
		t.Helper()
		session, _ := sessionIn(t, x, xFolder{Ref: ref, Machine: machine})
		return startAs(t, x, x.tok, session, boxAgent(t, x, name, box), "hi").Turn
	}
	boxed, open := start("Boxed", ""), start("Open", "none")
	take := func() jobs.TakenWork {
		t.Helper()
		var w jobs.TakenWork
		if code := call("POST", "/api/v0/runner/take", in.Token, jobs.TakeRequest{Protocol: jobs.ProtocolVersion, Lane: queue.LaneInteractive}, &w); code != 200 && code != 204 {
			t.Fatalf("take: %d", code)
		}
		return w
	}
	if w := take(); w.Job == nil || w.Job.Turn != open {
		t.Fatalf("the runner took %+v, want the turn with no box", w.Job)
	}
	if w := take(); w.Job != nil {
		t.Fatalf("it was handed turn %s, wall %q", w.Job.Turn, w.Job.Spec.Wall)
	}
	if st := x.turnState(boxed); st != "submitted" {
		t.Errorf("the boxed turn is %s, want it waiting", st)
	}
}
