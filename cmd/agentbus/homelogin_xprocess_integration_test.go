//go:build integration

package main

// An agent's own login in its home (DESIGN_login_folders L1, L2, his
// decisions 2026-12-21), with control (agentbus server) and a separate
// runner process. The person signs the home in by running, on the runner's
// machine, the tool's own line the runner reports for it. The stand-in tool keeps its login in the switch's
// folder as claude and codex do on Linux (fakeHomeLogin).

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// homeLoginRig is control, one runner holding one folder, and what a test
// of an agent's own login reads.
type homeLoginRig struct {
	x                    *xproc
	runner               string // its runner's name, "" for the only one
	root                 string // the runner's folder, its real path
	person               string // the runner machine's HOME: the person's own
	out, argv            string // the stand-in's turn report and its sign-in argv
	folderRef, machine   string
	runnerEnv, loginEnvs []string
}

func newHomeLoginRig(t *testing.T, probeMS string) *homeLoginRig {
	t.Helper()
	g := &homeLoginRig{runner: "r", person: t.TempDir(), out: filepath.Join(t.TempDir(), "report.json"), argv: filepath.Join(t.TempDir(), "argv.json")}
	g.x = startServerEnv(t, []string{"AGENTBUS_TEST_PROBE_MS=" + probeMS})
	// The person's own codex login on the runner's machine, at its default
	// place, which no turn of an agent with its own home may reach.
	if err := os.MkdirAll(filepath.Join(g.person, ".codex"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(g.person, ".codex", "auth.json"), []byte("PERSON-LOGIN"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The person's shell may point claude back at the default login: no
	// command on a home's login may keep it (harness.HomeLoginEnv).
	g.x.setAgentEnv("HOME="+g.person, "CODEX_HOME="+filepath.Join(g.person, ".codex"), "ABTEST_FAKE_HOME_LOGIN=1", "ABTEST_FAKE_STDOUT=done", "ABTEST_FAKE_OUT="+g.out,
		"CLAUDE_CONFIG_DIR=", "CLAUDE_SECURESTORAGE_CONFIG_DIR=/person/own/store")
	// Every credential source, in the runner's environment as a machine's
	// may hold them (round 1, P1): a turn on a home's own login sees each at
	// the value AgentBus gives it (assertOnlyPins).
	for _, k := range append(slices.Clone(xprocClaudeClear), xprocCodexClear...) {
		if k != "CLAUDE_CODE_OAUTH_TOKEN" { // already the fake's machine login (fakeLoginVars)
			g.x.setAgentEnv(k + "=inherited-" + k)
		}
	}
	g.x.setAgentEnv("ANTHROPIC_CONFIG_DIR=/person/.config/anthropic")
	folder := realTemp(t)
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	g.x.addRunner("r", folder)
	root, err := filepath.EvalSymlinks(g.x.runnerHomes["r"])
	if err != nil {
		t.Fatal(err)
	}
	g.root = root
	fs := g.x.folders()
	g.folderRef, g.machine = fs[0].Ref, fs[0].Machine
	waitAnyWall(t, g.x)
	return g
}

// xprocClaudeClear and xprocCodexClear are the variables that select
// another credential, as the vendors' docs name them (code.claude.com/docs/
// en/authentication and /env-vars; codex-rs/login/src/auth/manager.rs;
// read 2026-12-21): named here, not read from the harness's data.
var (
	xprocClaudeClear = []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN",
		"CLAUDE_CODE_OAUTH_REFRESH_TOKEN", "CLAUDE_CODE_OAUTH_SCOPES", "ANTHROPIC_PROFILE",
		"ANTHROPIC_FEDERATION_RULE_ID", "ANTHROPIC_ORGANIZATION_ID", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX"}
	xprocCodexClear = []string{"CODEX_ACCESS_TOKEN", "CODEX_API_KEY", "OPENAI_API_KEY"}
)

// assertOnlyPins fails unless a turn of harnessName on the login in the
// agent home home saw every credential source at the value AgentBus gives
// it (harness.HomeLoginPins): no variable that selects another credential,
// and every store in the home. For claude it reads the same in the turn's
// --settings env block too, the layer above every settings file the agent
// or its folder can write (round 2, finding 1).
func assertOnlyPins(t *testing.T, harnessName, home string, rep fakeReport) {
	t.Helper()
	clear, stores := xprocCodexClear, map[string]string{"CODEX_HOME": filepath.Join(home, ".codex")}
	if harnessName == "claude" {
		clear = xprocClaudeClear
		stores = map[string]string{"CLAUDE_CONFIG_DIR": filepath.Join(home, ".claude"),
			"CLAUDE_SECURESTORAGE_CONFIG_DIR": filepath.Join(home, ".claude"), "ANTHROPIC_CONFIG_DIR": filepath.Join(home, ".config", "anthropic")}
	}
	for _, k := range clear {
		if v, ok := envKV(rep.Env, k); ok {
			t.Errorf("the %s turn on its home's login got %s=%q", harnessName, k, v)
		}
	}
	for k, want := range stores {
		if v, _ := envKV(rep.Env, k); v != want {
			t.Errorf("the %s turn on its home's login got %s=%q, want %q", harnessName, k, v, want)
		}
	}
	if harnessName != "claude" {
		return
	}
	i := slices.Index(rep.Args, "--settings")
	if i < 0 || i+1 >= len(rep.Args) {
		t.Fatalf("the claude turn has no --settings: %q", rep.Args)
	}
	var set struct {
		Env map[string]string `json:"env"`
	}
	if err := json.Unmarshal([]byte(rep.Args[i+1]), &set); err != nil {
		t.Fatalf("the claude turn's --settings: %v", err)
	}
	if set.Env["ANTHROPIC_BASE_URL"] == "" {
		t.Errorf("the claude turn's --settings lost the gateway URL: %v", set.Env)
	}
	for _, k := range clear {
		if v, ok := set.Env[k]; !ok || v != "" {
			t.Errorf("the claude turn's --settings env %s=%q (set %v), want pinned empty", k, v, ok)
		}
	}
	for k, want := range stores {
		if v := set.Env[k]; v != want {
			t.Errorf("the claude turn's --settings env %s=%q, want %q", k, v, want)
		}
	}
}

// agent saves an agent of harness on its own login in Copy mode, with home.
func (g *homeLoginRig) agent(t *testing.T, name, harnessName, home string) string {
	t.Helper()
	agentBody := map[string]any{"name": name, "harness": harnessName, "access": "subscription", "mode": "direct", "home": home}
	code, raw := g.x.post("/api/v0/agents", agentBody)
	var ag struct {
		ID string `json:"id"`
	}
	if code/100 != 2 || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("saving agent %s: %d %s", name, code, raw)
	}
	return ag.ID
}

// turn runs one Copy turn of agent and answers it and the stand-in's report.
func (g *homeLoginRig) turn(t *testing.T, agent, prompt string) (turnStart, fakeReport) {
	t.Helper()
	_ = os.Remove(g.out)
	code, st := g.x.startTurnX(map[string]any{"folder_ref": g.folderRef, "machine": g.machine, "agent": agent, "prompt": prompt, "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the turn of %s: %d %+v", agent, code, st)
	}
	g.x.waitTurnEnd(st.Turn, "completed")
	b, err := os.ReadFile(g.out)
	if err != nil {
		t.Fatalf("the stand-in reported nothing: %v", err)
	}
	var rep fakeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	return st, rep
}

// run runs line in a shell on the runner's machine, as the person does:
// the stand-in tools on PATH and the person's HOME. It answers the exit
// code and what it printed.
func (g *homeLoginRig) run(t *testing.T, line string) (int, string) {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Env = append(ownEnv(t).Environ(),
		"PATH="+fakeAgentDir(t)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+g.person, "ABTEST_FAKE_AGENT=1", "ABTEST_FAKE_HOME_LOGIN=1", "ABTEST_FAKE_LOGIN_ARGV="+g.argv,
		"CLAUDE_CONFIG_DIR=", "CODEX_HOME=", "CLAUDE_SECURESTORAGE_CONFIG_DIR=/person/own/store")
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("%s: %v", line, err)
	}
	return code, string(out)
}

// refused runs one Copy turn of agent whose home is not signed in: it ends
// failed, no agent started, and it answers its error.
func (g *homeLoginRig) refused(t *testing.T, agent, prompt string) string {
	t.Helper()
	_ = os.Remove(g.out)
	code, st := g.x.startTurnX(map[string]any{"folder_ref": g.folderRef, "machine": g.machine, "agent": agent, "prompt": prompt, "mode": "direct"})
	if code/100 != 2 {
		t.Fatalf("the turn of %s: %d %+v", agent, code, st)
	}
	g.x.waitTurnEnd(st.Turn, "failed")
	if _, err := os.Stat(g.out); err == nil {
		t.Errorf("%q: the agent ran though its home is not signed in", prompt)
	}
	_, why := g.x.turnOf(st.Turn)
	return why
}

// homeRow is one logins row of GET /api/v0/runners.
type homeRow struct {
	Login, Home, Line string
	Own               bool
}

// homeLogin is the row GET /api/v0/runners reads for agent and harness on
// the rig's runner, with Login "" when it lists none.
func (g *homeLoginRig) homeLogin(t *testing.T, agent, harnessName string) homeRow {
	t.Helper()
	code, raw := g.x.get("/api/v0/runners")
	var page struct {
		Runners []struct {
			Name   string `json:"name"`
			Logins []struct {
				Agent, Harness, Login, Home, Line string
				Own                               bool
			} `json:"logins"`
		} `json:"runners"`
	}
	if code != 200 || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	for _, r := range page.Runners {
		for _, l := range r.Logins {
			if (g.runner == "" || r.Name == g.runner) && l.Agent == agent && l.Harness == harnessName {
				return homeRow{Login: l.Login, Home: l.Home, Line: l.Line, Own: l.Own}
			}
		}
	}
	return homeRow{}
}

func (g *homeLoginRig) waitHomeLogin(t *testing.T, agent, harnessName, want string) homeRow {
	t.Helper()
	var row homeRow
	waitFor(t, "the runner to report "+harnessName+" of "+agent+" "+want, func() bool {
		row = g.homeLogin(t, agent, harnessName)
		return row.Login == want
	})
	return row
}

// #852: a home: agent Claude turn whose home is not signed in, or not made
// yet, ends with the line, and no agent runs, though the person is signed in
// on the machine. The runner reports the home with the tool's own line
// that signs it in; the person runs that line, the report reads yes, and
// the next turn runs on the home's login with every credential source
// pinned. The tool's sign-in link reaches the person's terminal and no
// event, file or reply. Signed out with the tool's own logout, the agent's
// next turn ends failed naming the line. A home: person agent is unchanged
// throughout.
func TestXProcAgentOwnLoginInItsHome(t *testing.T) {
	t.Parallel()
	g := newHomeLoginRig(t, "2000")
	own := g.agent(t, "Builder", "claude", "agent")
	mine := g.agent(t, "Mine", "claude", "person")
	home := filepath.Join(g.root, "work", "homes", "agents", own)
	conf := filepath.Join(home, ".claude")

	first := g.refused(t, own, "before")
	row := g.waitHomeLogin(t, own, "claude", "no")
	// The line's exact form is pinned in harness's TestHomeLoginLine: the
	// tool's own sign-in, every credential source removed with env -u.
	claudeH, _ := harness.Get("claude")
	if want := harness.HomeLoginLine(claudeH.Info(), home); row.Home != home || row.Line != want || row.Own ||
		!strings.HasPrefix(want, "env -u ") || !strings.Contains(want, " CLAUDE_CONFIG_DIR="+conf+" ") || !strings.HasSuffix(want, " auth login") {
		t.Fatalf("the reported home: %+v, want home %s and line %s", row, home, want)
	}
	if !strings.Contains(first, "own home on r, and it isn't signed in there") || !strings.HasSuffix(first, row.Line) {
		t.Errorf("the first turn's error %q, want one naming the machine r and ending with %s", first, row.Line)
	}
	if second := g.refused(t, own, "still not"); second != first {
		t.Errorf("control's refusal %q, want the runner's words %q", second, first)
	}

	// The person runs the reported line, as it is.
	code, out := g.run(t, row.Line)
	if code != 0 {
		t.Fatalf("%s: exit %d, %q", row.Line, code, out)
	}
	if !strings.Contains(out, fakeStandInLink) {
		t.Errorf("the tool's sign-in screen did not reach the terminal: %q", out)
	}
	var argv []string
	// Finding 6 (2026-12-22): the sign-in carries the settings-layer pins
	// the probe and the turns carry (harness.HomeCommand), then auth login.
	if want := harness.HomeCommand(claudeH.Info(), home, []string{"auth", "login"}); func() bool {
		b, err := os.ReadFile(g.argv)
		return err != nil || json.Unmarshal(b, &argv) != nil || !slices.Equal(argv, want)
	}() {
		t.Errorf("the vendor's command ran as %q, want %q", argv, want)
	}
	if fi, err := os.Lstat(filepath.Join(conf, ".credentials.json")); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the sign-in is not in the agent's home: %v", err)
	}
	if row = g.waitHomeLogin(t, own, "claude", "yes"); !row.Own {
		t.Errorf("a home read signed in is not kept as one with its own login: %+v", row)
	}

	// Signed in: the home's own login, nothing of the person's.
	st, rep := g.turn(t, own, "after")
	assertOnlyPins(t, "claude", home, rep)

	// The person's agent is unchanged: no agent home, the local login.
	_, rep = g.turn(t, mine, "person")
	if v, _ := envKV(rep.Env, "CLAUDE_CONFIG_DIR"); strings.HasPrefix(v, g.root) {
		t.Errorf("the person's agent: CLAUDE_CONFIG_DIR %q is in the runner's folder", v)
	}

	// The sign-in link is nowhere but the terminal: not in the turn's reply
	// or events, and in no file of control's or the runner's folder.
	for _, p := range []string{"/api/v0/turns/" + st.Turn, "/api/v0/sessions/" + st.Session + "/events", "/api/v0/runners"} {
		if _, raw := g.x.get(p); strings.Contains(string(raw), "STANDIN-LINK") {
			t.Errorf("GET %s holds the sign-in link", p)
		}
	}
	for _, dir := range []string{g.x.serverHome, g.root} {
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			if b, err := os.ReadFile(p); err == nil && strings.Contains(string(b), "STANDIN-LINK") {
				t.Errorf("%s holds the sign-in link", p)
			}
			return nil
		})
	}

	// Signed out with the tool's own logout: the next turn ends failed and
	// names the line; it does not run on the person's login.
	if code, out := g.run(t, "CLAUDE_CONFIG_DIR="+conf+" claude auth logout"); code != 0 {
		t.Fatalf("the tool's logout: exit %d, %q", code, out)
	}
	if row = g.waitHomeLogin(t, own, "claude", "no"); !row.Own {
		t.Fatalf("after sign-out the home is no longer kept as its own: %+v", row)
	}
	_ = os.Remove(g.out)
	code2, st2 := g.x.startTurnX(map[string]any{"folder_ref": g.folderRef, "machine": g.machine, "agent": own, "prompt": "signed out", "mode": "direct"})
	if code2/100 != 2 {
		t.Fatalf("the turn after sign-out: %d %+v", code2, st2)
	}
	g.x.waitTurnEnd(st2.Turn, "failed")
	if _, raw := g.x.get("/api/v0/turns/" + st2.Turn); !strings.Contains(string(raw), " auth login") || !strings.Contains(string(raw), "CLAUDE_CONFIG_DIR="+conf) {
		t.Errorf("the refused turn does not name the line: %s", raw)
	}
	if _, err := os.Stat(g.out); err == nil {
		t.Error("the agent ran after its home was signed out")
	}
}

// Codex, the same (#852): a turn before the sign-in ends with the line and
// reaches nothing of the person's auth.json. The person runs
// the reported line, which signs the home in with file storage pinned and
// writes the home's own auth.json, never through a link into the person's;
// a turn then runs on the home's login, its pin on its command line, and a
// later turn never replaces the home's own login with a link.
func TestXProcCodexOwnLoginInItsHome(t *testing.T) {
	t.Parallel()
	g := newHomeLoginRig(t, "2000")
	own := g.agent(t, "Coder", "codex", "agent")
	home := filepath.Join(g.root, "work", "homes", "agents", own)
	conf := filepath.Join(home, ".codex")
	auth := filepath.Join(conf, "auth.json")
	pin := `cli_auth_credentials_store="file"`
	person := func() {
		t.Helper()
		if b, err := os.ReadFile(filepath.Join(g.person, ".codex", "auth.json")); err != nil || string(b) != "PERSON-LOGIN" {
			t.Fatalf("the person's own auth.json changed: %q %v", b, err)
		}
	}

	first := g.refused(t, own, "before")
	row := g.waitHomeLogin(t, own, "codex", "no")
	if want := "env -u CODEX_ACCESS_TOKEN -u CODEX_API_KEY -u OPENAI_API_KEY CODEX_HOME=" + conf + ` codex -c '` + pin + `' login`; row.Line != want || row.Home != home {
		t.Fatalf("the reported home: %+v, want line %s", row, want)
	}
	if !strings.Contains(first, "own home on r, and it isn't signed in there") || !strings.HasSuffix(first, row.Line) {
		t.Errorf("the first turn's error %q, want one naming the machine r and ending with %s", first, row.Line)
	}
	if _, err := os.Lstat(auth); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the agent's home holds an auth.json before its sign-in: %v", err)
	}

	if code, out := g.run(t, row.Line); code != 0 {
		t.Fatalf("%s: exit %d, %q", row.Line, code, out)
	}
	var argv []string
	if b, err := os.ReadFile(g.argv); err != nil || json.Unmarshal(b, &argv) != nil || !slices.Equal(argv, []string{"-c", pin, "login"}) {
		t.Errorf("the vendor's command ran as %q (%v), want -c %s login", argv, err, pin)
	}
	person()
	if fi, err := os.Lstat(auth); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the home's login is not a file of its own: %v", err)
	}
	g.waitHomeLogin(t, own, "codex", "yes")

	_, rep := g.turn(t, own, "after")
	if i := slices.Index(rep.Argv, pin); i < 1 || rep.Argv[i-1] != "-c" || !slices.Contains(rep.Argv[i:], "exec") {
		t.Errorf("signed in: the storage pin is not on the turn's command line before exec: %q", rep.Argv)
	}
	assertOnlyPins(t, "codex", home, rep)
	if fi, err := os.Lstat(auth); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("after a turn the home's login is no longer its own file: %v", err)
	}
	person()
}

// A sign-in the machine has not reported yet (#852): the machine probes once
// an hour here, so only a turn that ended failed makes it look again. The
// first turn's refusal has the new home reported at once. After the sign-in
// the next turn may still end with the line, which says to send again; it has
// the machine look again, and then a turn runs.
func TestXProcSignInMadeJustNowIsReportedByTheRefusedTurn(t *testing.T) {
	t.Parallel()
	g := newHomeLoginRig(t, "3600000")
	own := g.agent(t, "Coder", "codex", "agent")
	g.refused(t, own, "first")
	row := g.waitHomeLogin(t, own, "codex", "no")
	if code, out := g.run(t, row.Line); code != 0 {
		t.Fatalf("%s: exit %d, %q", row.Line, code, out)
	}
	if g.homeLogin(t, own, "codex").Login == "no" {
		if why := g.refused(t, own, "just signed in"); !strings.Contains(why, "If you have just signed it in, send again in a minute.") {
			t.Errorf("the refusal does not say to send again: %q", why)
		}
	}
	g.waitHomeLogin(t, own, "codex", "yes")
	_, rep := g.turn(t, own, "again")
	assertOnlyPins(t, "codex", filepath.Join(g.root, "work", "homes", "agents", own), rep)
}
