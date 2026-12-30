//go:build integration

package run

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// toolsScript is a fake agent that writes its arguments to $D/args, each
// argument file of the turn's own (harness.ArgFiler) followed by its content
// (argsScript), its environment to $D/env, and copies the tool server config
// of a folder it was given with --add-dir (agy's, harness.ToolsFiler) to
// $D/tools.
const toolsScript = argsScript + ` > "$D/args"; env > "$D/env"; ` +
	`q_=; for a_ do [ "$q_" = --add-dir ] && cp "$a_/.agents/mcp_config.json" "$D/tools"; q_=$a_; done`

// argsScript prints a fake agent's arguments a line each, and after each
// that names a file in the turn's own folder (harness.ArgFiler) that file's
// content, which the turn removes when it ends.
const argsScript = `for a_ do printf '%s\n' "$a_"; case $a_ in */agentbus-tools-*) [ -f "$a_" ] && cat "$a_" && echo;; esac; done`

// toolsEngine is an engine whose turns run toolsScript with D set, in the
// runner's environment, which holds the variables a turn once got and a main
// token the person exported.
func toolsEngine(t *testing.T, d string, walls *[]Wall) (*Engine, string) {
	t.Helper()
	return toolsEnginePolicy(t, d, walls, "")
}

// toolsEnginePolicy is toolsEngine with policy as the settings' policy file.
func toolsEnginePolicy(t *testing.T, d string, walls *[]Wall, policy string) (*Engine, string) {
	t.Helper()
	t.Setenv("AGENTBUS_TOKEN", "abr_the_main_token")
	t.Setenv("AGENTBUS_URL", "http://127.0.0.1:3")
	t.Setenv("AGENTBUS_ASKED_BY_SESSION", "old")
	t.Setenv("AGENTBUS_VERSION", "0.6.12")
	t.Setenv("AGENTBUS_SOMETHING_ELSE", "set")
	// The harnesses' configs come from an empty home, so the developer's
	// own (a codex shell policy, a server named agentbus) cannot change
	// what the turn gets.
	home := t.TempDir()
	t.Setenv("HOME", home)
	for _, k := range []string{"CODEX_HOME", "CLAUDE_CONFIG_DIR", "XDG_CONFIG_HOME", "OPENCODE_CONFIG"} {
		t.Setenv(k, "")
		os.Unsetenv(k)
	}
	agent := filepath.Join(t.TempDir(), "agent")
	if err := os.WriteFile(agent, []byte("#!/bin/sh\n"+toolsScript+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, policy)
	data, copies := realDir(t), realDir(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: agent, Env: append(os.Environ(), "D="+d)}, nil
		},
		Wall: func(w Wall, argv []string) ([]string, string, error) {
			mu.Lock()
			*walls = append(*walls, w)
			mu.Unlock()
			return argv, "stand-in", os.Mkdir(w.Dir, 0o700)
		},
		WallFolders: func() ([]string, []string) { return []string{copies}, []string{data} },
		WallFiles:   filepath.Join(data, "walls"),
		ToolsFiles:  filepath.Join(data, "tools"),
		// The personal runner: agy runs in a home of the session's in a wall.
		Personal: true, Homes: filepath.Join(copies, ".homes")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.StopAll(); st.Close() })
	return e, data
}

// testTurnKey and testAPIURL stand in for the token and address control hands
// a turn through its runner (Request.Token, Request.APIURL): the engine makes
// no token of its own.
const testTurnKey, testAPIURL = "abr_runner.attempt.1.sig", "http://127.0.0.1:2"

// testToolNames stands in for control's list of the turn's tools
// (Request.ToolNames).
func testToolNames() ([]string, error) { return []string{"call_api"}, nil }

// keyIn is the value of ToolsKeyEnv in env, and fails when URLEnv is not
// the runner's address (testAPIURL), or any other AGENTBUS_ variable besides
// the turn's key and its tag (proctag), or the main token, is there.
func keyIn(t *testing.T, env string) string {
	t.Helper()
	key := ""
	for _, kv := range strings.Split(env, "\n") {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case strings.Contains(kv, "abr_the_main_token"):
			t.Errorf("the turn's environment holds the person's main token, as %s", k)
		case k == harness.ToolsKeyEnv:
			key = v
		case k == harness.URLEnv:
			// Control's address as the runner handed it, beside the key
			// (2026-12-21), never the one the runner's environment held.
			if v != testAPIURL {
				t.Errorf("the turn's %s is %q, want %q", k, v, testAPIURL)
			}
		case k == proctag.Turn || k == proctag.Workspace || k == proctag.Within:
		case strings.HasPrefix(k, "AGENTBUS_"):
			t.Errorf("the turn's environment holds %s", k)
		}
	}
	return key
}

// One rule for every agent (his call, 2026-12-05): each agent's CLI gets the
// turn's own key in its environment as ToolsKeyEnv, whatever the CLI, in
// Direct and Copy alike, and its tool server reads it there. The key is the
// turn's, never the main token the runner's environment held, and it is in
// no argument. Beside it, control's address as the runner handed it
// (harness.URLEnv, 2026-12-21), never the runner environment's. Nothing else
// of AgentBus reaches the turn: no word of who asked, no PATH entry, no folder of files, and no codex shell
// policy. The instructions name call_api, never a program or a variable.
func TestTurnKeyEveryHarness(t *testing.T) {
	for _, h := range []string{"claude", "codex", "opencode", "agy"} {
		for _, copied := range []bool{false, true} {
			d := t.TempDir()
			var walls []Wall
			e, _ := toolsEngine(t, d, &walls)
			req := Request{Harness: h, Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames}
			if copied {
				req.Boxed, req.Cache = true, filepath.Join(realDir(t), "cache")
			}
			turn, err := e.Start(req)
			if err != nil {
				t.Fatalf("%s copy=%v: %v", h, copied, err)
			}
			<-turn.Done()
			env, _ := os.ReadFile(filepath.Join(d, "env"))
			args, _ := os.ReadFile(filepath.Join(d, "args"))
			key := keyIn(t, string(env))
			if key != testTurnKey {
				t.Errorf("%s copy=%v: the turn's key %q", h, copied, key)
				continue
			}
			if !slices.Contains(strings.Split(string(env), "\n"), harness.URLEnv+"="+testAPIURL) {
				t.Errorf("%s copy=%v: the turn's environment lacks %s=%s", h, copied, harness.URLEnv, testAPIURL)
			}
			// Its own tag, so its end stops what it started (proctag).
			if !slices.Contains(strings.Split(string(env), "\n"), proctag.Turn+"="+turn.ID) {
				t.Errorf("%s copy=%v: the turn's environment lacks its tag %s=%s", h, copied, proctag.Turn, turn.ID)
			}
			if strings.Contains(string(args), key) {
				t.Errorf("%s copy=%v: the key is in an argument", h, copied)
			}
			for _, no := range []string{"agentbus-api", "shell_environment_policy", "AGENTBUS_URL", "curl"} {
				if strings.Contains(string(args), no) {
					t.Errorf("%s copy=%v: the arguments name %s", h, copied, no)
				}
			}
			if copied && (len(walls) != 1 || len(walls[0].Read) != 0) {
				t.Errorf("%s: walls %+v, want nothing more read", h, walls)
			}
		}
	}
}

func TestLaunchExplicitSettings(t *testing.T) {
	for _, h := range []string{"codex", "shell"} {
		d := t.TempDir()
		var walls []Wall
		e, _ := toolsEngine(t, d, &walls)
		wire := e.cfg.Wire
		e.cfg.Wire = func(agent, base string, access Access) (Launch, error) {
			launch, err := wire(agent, base, access)
			launch.SetEnv = []string{"MODE=required", harness.ToolsKeyEnv + "="}
			return launch, err
		}
		turn, err := e.Start(Request{Harness: h, Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames})
		if err != nil {
			t.Fatal(err)
		}
		<-turn.Done()
		env, err := os.ReadFile(filepath.Join(d, "env"))
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(strings.Split(string(env), "\n"), "MODE=required") {
			t.Errorf("%s: the explicit MODE setting is missing", h)
		}
		key := keyIn(t, string(env))
		if h == "codex" && key != testTurnKey {
			t.Error("the explicit settings replaced the turn's key")
		}
		if h == "shell" && key != "" {
			t.Error("the shell launch received a turn key")
		}
	}
}

// Every harness gets the tool server under one name, on every session and
// every runner (harness.ToolServer), so its tools stay the same across a
// restart (#763). The agent here is a script that reads no config: which server
// each real one takes when the person's config names one too is in ToolServer's
// comment.
func TestToolServerHasOneName(t *testing.T) {
	want := map[string]string{"claude": `{"mcpServers":{"agentbus":{`, "codex": "mcp_servers.agentbus.url=", "opencode": `"agentbus":{"enabled":true`, "agy": `{"mcpServers":{"agentbus":{`}
	for h, w := range want {
		for _, session := range []string{"s0000001", "s0000002"} {
			d := t.TempDir()
			var walls []Wall
			e, _ := toolsEngine(t, d, &walls) // another runner each time
			turn, err := e.Start(Request{Harness: h, Folder: realDir(t), NewSession: session, Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames})
			if err != nil {
				t.Fatalf("%s: %v", h, err)
			}
			<-turn.Done()
			named := func(when string) {
				t.Helper()
				var got string
				for _, f := range []string{"env", "args", "tools"} {
					b, _ := os.ReadFile(filepath.Join(d, f))
					got += string(b)
				}
				if !strings.Contains(got, w) {
					t.Errorf("%s, %s: no tool server under %s:\n%s", h, when, w, got)
				}
			}
			named("first turn")
			if h == "agy" { // it continues by its own resume, which this script never gives
				continue
			}
			first := turn.ID
			e.cfg.ReplayBase = func(string, string) (ReplayPlan, error) { return ReplayPlan{Turn: first}, nil }
			if turn, err = e.Start(Request{Harness: h, Session: session, Made: true, Prompt: "again", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames}); err != nil {
				t.Fatalf("%s: next turn: %v", h, err)
			}
			<-turn.Done()
			named("next turn")
		}
	}
}

// agy reads its tool server from a file only (harness.ToolsFiler): the turn
// gets a folder of its own for it, outside its working folder, in the
// turn's own temp folder in a wall, and the file holds the very key the turn's
// environment holds. The folder goes when the agent's process exits, and
// the turn's working folder never holds it.
func TestAgyToolsFolder(t *testing.T) {
	for _, copied := range []bool{false, true} {
		d := t.TempDir()
		var walls []Wall
		e, _ := toolsEngine(t, d, &walls)
		folder := realDir(t)
		req := Request{Harness: "agy", Folder: folder, Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: testToolNames}
		if copied {
			req.Boxed, req.Cache = true, filepath.Join(realDir(t), "cache")
		}
		turn, err := e.Start(req)
		if err != nil {
			t.Fatalf("copy=%v: %v", copied, err)
		}
		<-turn.Done()
		env, _ := os.ReadFile(filepath.Join(d, "env"))
		args, _ := os.ReadFile(filepath.Join(d, "args"))
		files, err := os.ReadFile(filepath.Join(d, "tools"))
		if err != nil {
			t.Fatalf("copy=%v: no tool server file: %v\n%s", copied, err, args)
		}
		key := keyIn(t, string(env))
		if key == "" || !strings.Contains(string(files), `"Bearer `+key+`"`) {
			t.Errorf("copy=%v: the file does not hold the turn's key: %s", copied, files)
		}
		lines := strings.Split(strings.TrimSpace(string(args)), "\n")
		i := slices.Index(lines, "--add-dir")
		if i < 0 || i+1 >= len(lines) {
			t.Fatalf("copy=%v: no --add-dir: %q", copied, lines)
		}
		dir := lines[i+1]
		if strings.HasPrefix(dir, folder) {
			t.Errorf("copy=%v: the tool server folder %s is in the working folder", copied, dir)
		}
		if own := turn.temp; copied && (own == "" || !strings.HasPrefix(dir, own+string(filepath.Separator))) {
			t.Errorf("the tool server folder %s is not in the turn's own temp folder %s", dir, own)
		}
		if _, err := os.Stat(turn.temp); copied && !os.IsNotExist(err) {
			t.Errorf("the turn's own temp folder is still there after the turn: %v", err)
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("copy=%v: the tool server folder is still there after the turn: %v", copied, err)
		}
	}
}

// A Copy turn writes its cache, so it can put a link to another folder, such
// as a registered project, in the cache's place. The next agy turn's tool
// server file must not go through it (review P1, 2026-12-06): the turn does
// not start, and nothing lands in the folder the link names.
func TestAgyToolsFolderNotThroughLink(t *testing.T) {
	d := t.TempDir()
	var walls []Wall
	e, _ := toolsEngine(t, d, &walls)
	project := realDir(t)
	cache := filepath.Join(realDir(t), "cache")
	if err := os.Symlink(project, cache); err != nil {
		t.Fatal(err)
	}
	if turn, err := e.Start(Request{Harness: "agy", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, Boxed: true, Cache: cache}); err == nil {
		<-turn.Done()
		t.Error("the turn started with its cache a link out")
	}
	if left, _ := os.ReadDir(project); len(left) != 0 {
		t.Errorf("the linked folder holds %v", left)
	}
}

// A turn's temp folder is made fresh in the runner's folder of them, by an
// exclusive mkdir, so nothing a turn left can stand in its place. What is
// above it, the root and the runner's folder, is checked at each walled
// turn's start: a link in the place of either refuses the turn, and nothing
// lands in the folder the link names, a project outside the root or, by a
// relative link, another runner's folder beside it (review P2, 2026-12-18,
// as it was for the session's temp folder; his rule 2026-12-21: a root that
// is a link is refused).
func TestAgyToolsFolderNotThroughALinkedTemp(t *testing.T) {
	for _, c := range []struct {
		name          string
		root, sibling bool
	}{{"runner's folder", false, false}, {"runner's folder to a sibling", false, true}, {"root", true, false}} {
		d := t.TempDir()
		var walls []Wall
		e, _ := toolsEngine(t, d, &walls)
		req := Request{Harness: "agy", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, Boxed: true,
			Cache: filepath.Join(realDir(t), "cache")}
		// Without the link it starts: the refusal below is the link's.
		turn, err := e.Start(req)
		if err != nil {
			t.Fatalf("%s: the turn without a link: %v", c.name, err)
		}
		<-turn.Done()
		project := realDir(t)
		at, target := e.TurnTemps(), project
		if c.root {
			at = e.cfg.TurnTempRoot
		}
		if c.sibling {
			project = filepath.Join(filepath.Dir(at), "aaaaaaaa")
			if err := os.Mkdir(project, 0o700); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(project) })
			target = "aaaaaaaa"
		}
		if err := os.RemoveAll(at); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, at); err != nil {
			t.Fatal(err)
		}
		_, err = e.Start(req)
		var r *Refusal
		if !errors.As(err, &r) || r.Msg != noTemp {
			t.Errorf("%s: a link in its place: Start %v, want %q", c.name, err, noTemp)
		}
		if left, _ := os.ReadDir(project); len(left) != 0 {
			t.Errorf("%s: the linked folder holds %v", c.name, left)
		}
		_ = os.Remove(at)
	}
}

// Only an opencode turn outside the wall asks control for its tools' names
// (harness.ToolNamer), once, and allows those. One whose
// list control does not give does not start, and its hold is closed.
func TestToolNamesAreAskedFor(t *testing.T) {
	for _, h := range []string{"claude", "codex", "opencode", "agy"} {
		for _, copied := range []bool{false, true} {
			d := t.TempDir()
			var walls []Wall
			e, _ := toolsEngine(t, d, &walls)
			asked := 0
			req := Request{Harness: h, Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: func() ([]string, error) {
				asked++
				return []string{"call_api"}, nil
			}}
			if copied {
				req.Boxed, req.Cache = true, filepath.Join(realDir(t), "cache")
			}
			turn, err := e.Start(req)
			if err != nil {
				t.Fatalf("%s copy=%v: %v", h, copied, err)
			}
			<-turn.Done()
			want := 0
			if h == "opencode" && !copied {
				want = 1
				env, _ := os.ReadFile(filepath.Join(d, "env"))
				if !strings.Contains(string(env), `"agentbus_call_api":"allow"`) {
					t.Errorf("the tool is not allowed: %s", env)
				}
			}
			if asked != want {
				t.Errorf("%s copy=%v: asked %d times, want %d", h, copied, asked, want)
			}
		}
	}

	d := t.TempDir()
	var walls []Wall
	e, _ := toolsEngine(t, d, &walls)
	noList := func() ([]string, error) { return nil, errors.New("no list") }
	_, err := e.Start(Request{Harness: "opencode", NewSession: "s0000001", Turn: "t_nolist", Folder: realDir(t), Prompt: "hi", Token: testTurnKey, APIURL: testAPIURL, ToolNames: noList})
	var ref *Refusal
	if !errors.As(err, &ref) || !strings.Contains(err.Error(), toolsNotListed) {
		t.Errorf("no list: %v", err)
	}
	if _, err := os.Stat(filepath.Join(d, "env")); err == nil {
		t.Error("the agent started without its tools' names")
	}
	if open, err := e.cfg.Store.OpenHoldsOfTurn("t_nolist"); err != nil || len(open) != 0 {
		t.Errorf("the session is still open: %v %v", open, err)
	}
}
