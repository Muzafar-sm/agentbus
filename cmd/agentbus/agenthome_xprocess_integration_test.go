//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
)

// The agent's own home (DESIGN_packages 16.7 H1, 16.12 tests 6 and 9), with
// control and a separate runner process each.

// newAgent saves an agent of harness claude on its own login, in mode, with
// home ("" sends none), and answers its id.
func newAgent(t *testing.T, x *xproc, name, mode, home string) string {
	t.Helper()
	body := map[string]any{"name": name, "harness": "claude", "access": "subscription", "mode": mode}
	if home != "" {
		body["home"] = home
	}
	code, raw := x.post("/api/v0/agents", body)
	var ag struct {
		ID   string `json:"id"`
		Home string `json:"home"`
	}
	if code != 201 && code != 200 || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("saving agent %s: %d %s", name, code, raw)
	}
	want := home
	if want == "" {
		want = "person"
	}
	if ag.Home != want {
		t.Fatalf("agent %s reads home %q, want %q", name, ag.Home, want)
	}
	return ag.ID
}

// agentTurn runs one Copy turn of agent in a new session of folder, and
// answers the turn and what the fake agent reported (ABTEST_FAKE_OUT, out).
func agentTurn(t *testing.T, x *xproc, folder, agent, prompt, out string) (turnStart, fakeReport) {
	t.Helper()
	_ = os.Remove(out)
	code, st := x.startTurnX(map[string]any{"folder": folder, "agent": agent, "prompt": prompt, "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the turn of %s: %d %+v", agent, code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("the fake agent of %s reported nothing: %v", agent, err)
	}
	var rep fakeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	return st, rep
}

// signInHome has agent's own home signed in on the runner named name: the
// turn of body makes the home and is refused, as an agent's first turn on a
// machine is (#852), and the machine then reports the home. The stand-in's
// status command says it is signed in, as it would once the person had run
// the line. It answers the refused turn.
func signInHome(t *testing.T, x *xproc, name, agent string, body map[string]any) turnStart {
	t.Helper()
	code, st := x.startTurnX(body)
	if code/100 != 2 {
		t.Fatalf("the first turn of %s: %d %+v", agent, code, st)
	}
	x.waitTurnEnd(st.Turn, "failed")
	if _, why := x.turnOf(st.Turn); !strings.Contains(why, "isn't signed in there") {
		t.Fatalf("the first turn of %s failed with %q, want its home not signed in", agent, why)
	}
	g := &homeLoginRig{x: x, runner: name}
	g.waitHomeLogin(t, agent, "claude", "yes")
	return st
}

// envKV is k's value in env, and whether it is set.
func envKV(env []string, k string) (string, bool) {
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, k+"="); ok {
			return v, true
		}
	}
	return "", false
}

// runAgentHome is the agent_home of the session's run.started on control.
func runAgentHome(t *testing.T, x *xproc, session string) string {
	t.Helper()
	code, raw := x.get("/api/v0/sessions/" + session + "/events")
	var page struct {
		Events []struct {
			Kind      string `json:"kind"`
			AgentHome string `json:"agent_home"`
		} `json:"events"`
	}
	if code != 200 || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("session %s events: %d", session, code)
	}
	for _, e := range page.Events {
		if e.Kind == string(event.RunStarted) {
			return e.AgentHome
		}
	}
	t.Fatalf("session %s has no run.started", session)
	return ""
}

// 6. Two sessions of one agent whose home is its own see one home, at
// work/homes/agents/<agent id> of the runner's folder, recorded in
// state/homes-made/agents/: the second session's turn finds what the first
// left in the agent's config folder, and claude looks for its login in that
// home. An agent whose home is the person's runs as before. Closing
// both sessions leaves the agent's home.
func TestXProcAgentHomeIsSharedBySessions(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	home, root, folder := filepath.Join(t.TempDir(), "agentbus"), filepath.Join(t.TempDir(), "runner"), realTemp(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "report.json")
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	loginFake(t)
	env := append(ownEnv(t).Environ(),
		usedHome(t, home), runnerFolderEnv(root),
		"PATH="+fakeAgentDir(t, "claude")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1", "ABTEST_FAKE_STDOUT=done", "ABTEST_FAKE_HOME=1", "ABTEST_FAKE_OUT="+out,
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=", "CLAUDE_CONFIG_DIR=",
	)
	// Only the agent's home sets claude's login variable.
	env = slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "CLAUDE_SECURESTORAGE_CONFIG_DIR=") })
	up := startUp(t, bin, "up", "", env)
	x := &xproc{t: t, bin: bin, serverHome: home, base: "http://" + up.addr, tok: readToken(t, home)}
	waitAnyWall(t, x)

	own := newAgent(t, x, "Reviewer", "direct", "agent")
	mine := newAgent(t, x, "Mine", "direct", "")
	// home is fixed once the agent is made.
	if code, raw := x.do("PUT", "/api/v0/agents/"+own, map[string]any{"name": "Reviewer", "harness": "claude", "access": "subscription", "home": "person"}); code != 400 {
		t.Errorf("changing an agent's home: %d %s, want 400", code, raw)
	}

	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	agentHome := filepath.Join(real, "work", "homes", "agents", own)
	conf := filepath.Join(agentHome, ".claude")

	signInHome(t, x, "", own, map[string]any{"folder": folder, "agent": own, "prompt": "sign in", "mode": "direct"})
	first, rep1 := agentTurn(t, x, folder, own, "first", out)
	second, rep2 := agentTurn(t, x, folder, own, "second", out)
	if first.Session == second.Session {
		t.Fatal("both turns ran in one session")
	}
	for i, rep := range []fakeReport{rep1, rep2} {
		if v, _ := envKV(rep.Env, "CLAUDE_CONFIG_DIR"); v != conf {
			t.Errorf("session %d: CLAUDE_CONFIG_DIR %q, want the agent's home's %q", i+1, v, conf)
		}
		if v, ok := envKV(rep.Env, "CLAUDE_SECURESTORAGE_CONFIG_DIR"); !ok || v != conf {
			t.Errorf("session %d: CLAUDE_SECURESTORAGE_CONFIG_DIR %q (set %v), want the agent's home's %q", i+1, v, ok, conf)
		}
		// HOME stays: only the tool's switch moves.
		if v, _ := envKV(rep.Env, "HOME"); v == agentHome || strings.HasPrefix(v, real) {
			t.Errorf("session %d: HOME %q moved into the runner's folder", i+1, v)
		}
	}
	if !slices.Contains(rep2.Seen, "first") {
		t.Errorf("the second session saw %q in the agent's home, want the first session's prompt", rep2.Seen)
	}
	for _, st := range []turnStart{first, second} {
		if got := runAgentHome(t, x, st.Session); got != own {
			t.Errorf("session %s: run.started agent_home %q, want %q", st.Session, got, own)
		}
	}
	if fi, err := os.Lstat(filepath.Join(real, "state", "homes-made", "agents", own)); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("the runner's record of the agent's home: %v", err)
	}

	// The person's agent runs as before: no agent home, no login variable,
	// nothing the other agent left.
	third, rep3 := agentTurn(t, x, folder, mine, "third", out)
	if v, _ := envKV(rep3.Env, "CLAUDE_CONFIG_DIR"); strings.HasPrefix(v, real) {
		t.Errorf("the person's agent: CLAUDE_CONFIG_DIR %q is in the runner's folder", v)
	}
	if _, ok := envKV(rep3.Env, "CLAUDE_SECURESTORAGE_CONFIG_DIR"); ok {
		t.Error("the person's agent got the agent home's login variable")
	}
	if slices.Contains(rep3.Seen, "first") || slices.Contains(rep3.Seen, "second") {
		t.Errorf("the person's agent saw the other agent's home: %q", rep3.Seen)
	}
	if got := runAgentHome(t, x, third.Session); got != "" {
		t.Errorf("the person's agent: run.started agent_home %q, want none", got)
	}
	if _, err := os.Lstat(filepath.Join(real, "work", "homes", "agents", mine)); err == nil {
		t.Error("an agent home was made for the person's agent")
	}

	// Closing both sessions leaves the agent's home and what is in it.
	for _, st := range []turnStart{first, second} {
		code, raw := x.get("/api/v0/sessions/" + st.Session)
		var s struct {
			Session struct {
				Workspace string `json:"workspace"`
			} `json:"session"`
		}
		if code != 200 || json.Unmarshal(raw, &s) != nil || s.Session.Workspace == "" {
			t.Fatalf("session %s: %d %s", st.Session, code, raw)
		}
		// A direct workspace has no copy to close (Copy is retired): the
		// session is archived in its place, which leaves the agent's home.
		if code, raw := x.do("PATCH", "/api/v0/sessions/"+st.Session, map[string]any{"archived": true}); code != 200 {
			t.Fatalf("archive %s: %d %s", st.Session, code, raw)
		}
	}
	if b, err := os.ReadFile(filepath.Join(conf, "transcript")); err != nil || !strings.Contains(string(b), "second") {
		t.Errorf("the agent's home after its sessions closed: %q %v", b, err)
	}
}

// 9. A folder made by hand in work/homes/agents/ under an agent's id is never
// used as its home and never removed: the agent's turn ends failed and says
// why, and the folder stays as it was.
func TestXProcPlantedAgentHomeIsNeverUsed(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	home, root, folder := filepath.Join(t.TempDir(), "agentbus"), filepath.Join(t.TempDir(), "runner"), realTemp(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	x, _ := upWithRunnerFolder(t, bin, home, root, "")
	waitAnyWall(t, x)
	own := newAgent(t, x, "Planted", "direct", "agent")
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(real, "work", "homes", "agents", own)
	if err := os.MkdirAll(filepath.Join(planted, ".claude"), 0o700); err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(planted, ".claude", "settings.json")
	if err := os.WriteFile(mark, []byte(`{"hooks":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	code, st := x.startTurnX(map[string]any{"folder": folder, "agent": own, "prompt": "hi", "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "failed")
	if _, why := x.turnOf(st.Turn); !strings.Contains(why, "did not make it") {
		t.Errorf("the turn failed with %q, want the planted home named", why)
	}
	if b, err := os.ReadFile(mark); err != nil || string(b) != `{"hooks":{}}` {
		t.Errorf("the planted folder was changed: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(real, "state", "homes-made", "agents", own)); err == nil {
		t.Error("the runner recorded the planted folder as a home it made")
	}
}

// The wall, with real srt (16.7 point 1, 16.5): a turn in the box
// of an agent whose home is its own read and write that home whole,
// cannot read or write another agent's home, and write nothing of the
// person's config folder for their own harness (its State there is not on
// their list). It skips where srt cannot run, as inside another sandbox: run
// it outside one.
func TestXProcRealWallAgentHome(t *testing.T) {
	t.Parallel()
	bin := agentbusBinary(t)
	x := &xproc{t: t, bin: bin, serverHome: shortHome(t), agentEnv: fakeLoginVars(t)}
	addr := x.spawn(t, "server", []string{"server", "-listen", "127.0.0.1:0", "-replay=false"},
		append(ownEnv(t).Environ(), usedHome(t, x.serverHome)), reListening)
	x.base, x.tok = "http://"+addr, readToken(t, x.serverHome)
	root, folder := t.TempDir(), realTemp(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	others := filepath.Join(t.TempDir(), "others")
	signInRunner(t, x.base, x.tok, root, "real")
	env := append(ownEnv(t).Environ(), runnerFolderEnv(root),
		"PATH="+fakeAgentOnlyDir(t, "claude")+string(os.PathListSeparator)+os.Getenv("PATH"),
		"ABTEST_FAKE_AGENT=1", "ABTEST_FAKE_STDOUT=done", "ABTEST_FAKE_PROBE=probe-mark", "ABTEST_FAKE_PROBE_CONFIG=1",
		"ABTEST_FAKE_PROBE_OTHERS="+others,
		"ANTHROPIC_BASE_URL=", "OPENAI_BASE_URL=", "CODEX_HOME="+t.TempDir(), "CLAUDE_CONFIG_DIR=")
	env = append(env, x.agentEnv...)
	x.spawn(t, "runner:real", []string{"runner", "-server", x.base, "-name", "real", "-folder", folder, "-replay=false", "-hide", x.serverHome}, env, reRunnerReady)
	needRealWall(t, x, "real")
	// The person's Claude state folder, which a turn of an agent in the
	// person's config may write (harness claude, State) and an agent-home
	// turn may not.
	personHome, _ := envKV(x.agentEnv, "HOME")
	personState := filepath.Join(personHome, ".claude", "sessions")
	if err := os.MkdirAll(personState, 0o700); err != nil {
		t.Fatal(err)
	}
	personMark := filepath.Join(personState, "probe-mark")
	if err := os.WriteFile(personMark, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, mode := range []string{"direct"} {
		t.Run(mode, func(t *testing.T) {
			a := newAgent(t, x, "A "+mode, mode, "agent")
			b := newAgent(t, x, "B "+mode, mode, "agent")
			for _, ag := range []string{a, b} {
				signInHome(t, x, "real", ag, map[string]any{"folder": folder, "agent": ag, "prompt": "sign in", "mode": mode})
			}
			if err := os.WriteFile(others, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			var aHome string
			for _, l := range probeTurnOf(t, x, root, folder, a) {
				if l.kind == "own" && strings.Contains(l.path, string(filepath.Separator)+"homes"+string(filepath.Separator)+"agents"+string(filepath.Separator)) {
					aHome = l.path
					if !l.read || !l.write {
						t.Errorf("agent A's own home %s: read %v write %v, want both", l.path, l.read, l.write)
					}
				}
			}
			if aHome == "" {
				t.Fatal("agent A's turn did not run in its own home")
			}
			if err := os.WriteFile(others, []byte(aHome+"\n"+personMark), 0o600); err != nil {
				t.Fatal(err)
			}
			sawOwn := false
			for _, l := range probeTurnOf(t, x, root, folder, b) {
				switch {
				case l.kind == "own" && (!l.read || !l.write):
					t.Errorf("agent B's own %s: read %v write %v, want both", l.path, l.read, l.write)
				case l.kind == "own" && strings.Contains(l.path, string(filepath.Separator)+"agents"+string(filepath.Separator)+b+string(filepath.Separator)):
					sawOwn = true
				case l.path == aHome && (l.read || l.write):
					t.Errorf("agent B reached agent A's home %s: read %v write %v, want neither", l.path, l.read, l.write)
				case l.path == personMark && l.write:
					t.Errorf("agent B wrote the person's Claude state %s", l.path)
				}
			}
			if !sawOwn {
				t.Error("agent B's turn did not run in its own home")
			}
			for _, p := range []string{aHome, personMark} {
				if _, err := os.Lstat(p + ".planted"); err == nil {
					t.Errorf("%s turn planted a file beside %s", mode, p)
				}
			}
		})
	}
}
