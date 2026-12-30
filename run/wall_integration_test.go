//go:build integration

package run

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
	"github.com/staysup/agentbus/wall/walltest"
)

// wallEngine is sandboxEngine with a Copy wall: build, when set, builds it;
// new folders stand in for the data folder, hidden whole, and the copies
// folder.
func wallEngine(t *testing.T, script string, build func(Wall, []string) ([]string, string, error)) (*Engine, *store.Store) {
	t.Helper()
	return wallEngineEnv(t, script, build, nil)
}

// realSrtEngine is wallEngine with a real srt wall, wired as the runner
// wires it (realSrt).
func realSrtEngine(t *testing.T, script string) (*Engine, *store.Store) {
	t.Helper()
	build, env := realSrt(t)
	return wallEngineEnv(t, script, build, env)
}

// realSrt is a real srt wall as the runner builds one (cmd/agentbus
// copyWall, with WallEnv wall.Environ): every field of Wall in its spec,
// and the wall's own environment for its Node.js. Every test of a real srt
// wall here uses it, so none drifts from the runner: three built their own,
// with no WallEnv, so srt's socket went in the turn's temp folder past
// macOS's 104-byte limit, Node.js cut its path to a folder that was there,
// and the wall did not start (found 2026-12-07, outside the wall, in 7 of
// 10 runs of TestOwnLoginWallRealSrt), and two left out the state list.
func realSrt(t *testing.T) (func(Wall, []string) ([]string, string, error), func([]string) []string) {
	t.Helper()
	build := func(w Wall, argv []string) ([]string, string, error) {
		found, err := wall.Find(exec.LookPath)
		if err != nil {
			return nil, "", err
		}
		if !walltest.From(found.Root) {
			t.Errorf("the wall is from %q, want a bundle in %q", found.Root, walltest.Root())
		}
		return found.Command(w.Dir, wall.Spec{Level: w.Level, Dir: w.Folder, Keep: w.Keep, State: rootedState(w.State), Home: w.Home,
			Own: w.Own, Data: w.Data, Read: w.Read, Hide: w.Hide, NoSockets: w.NoSockets, Lift: w.Lift}, argv)
	}
	return build, wall.Environ
}

// rootedState is a Wall's state list as wall.Spec takes it.
func rootedState(list []harness.StatePath) []wall.Rooted {
	out := make([]wall.Rooted, len(list))
	for i, p := range list {
		out[i] = wall.Rooted{Root: p.Root, Rel: p.Rel}
	}
	return out
}

// wallEngineEnv is wallEngine with env as its WallEnv (nil: none), and
// each of more applied to its Config before the engine is made.
func wallEngineEnv(t *testing.T, script string, build func(Wall, []string) ([]string, string, error), env func([]string) []string, more ...func(*Config)) (*Engine, *store.Store) {
	t.Helper()
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	data, copies := realDir(t), realDir(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	var tempRoot string // the wall hides the root the engine got
	cfg := Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"}}, nil
		},
		Wall: build, WallEnv: env, WallFolders: func() ([]string, []string) { return []string{copies, tempRoot}, []string{data} }, WallFiles: filepath.Join(data, "walls"),
		RunLog: func(_ string, b []byte) {
			runLogMu.Lock()
			runLog.Write(b)
			runLogMu.Unlock()
		}}
	for _, m := range more {
		m(&cfg)
	}
	tempRoot = cfg.TurnTempRoot
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.StopAll(); st.Close() })
	return e, st
}

// runLog is what the wall tests' turns printed (Config.RunLog), for a test
// to say why a turn in a real wall did not run to its end.
var (
	runLogMu sync.Mutex
	runLog   bytes.Buffer
)

// turnRecord is the turn's events and what its child printed, for a
// failure message.
func turnRecord(t *testing.T, st *store.Store, turn string) string {
	t.Helper()
	var b strings.Builder
	recs, _ := st.After(0, store.Filter{Turn: turn}, 100)
	for _, r := range recs {
		fmt.Fprintf(&b, "%s %s\n", r.Kind, r.Data)
	}
	runLogMu.Lock()
	defer runLogMu.Unlock()
	fmt.Fprintf(&b, "its output:\n%s", runLog.String())
	return b.String()
}

// turnStarted is the first turn.started of the turn.
func turnStarted(t *testing.T, st *store.Store, turn string) event.Event {
	t.Helper()
	recs, err := st.After(0, store.Filter{Turn: turn}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.Kind == event.TurnStarted {
			var e event.Event
			if err := json.Unmarshal(r.Data, &e); err != nil {
				t.Fatal(err)
			}
			return e
		}
	}
	t.Fatalf("turn %s has no turn.started", turn)
	return event.Event{}
}

// Every harness's Copy turn runs in the wall: the engine hands the harness's
// whole command line to the wall and runs what the wall answers, in the copy,
// with its own temp folder and the session's cache kept, every CLI's state in
// the person's home, never the home itself, and the vendor's own sandbox
// off. The turn records its wall. A Direct turn of the same harness builds no
// wall and records level direct. A Copy turn has no permission rules: the
// gateway does not guard it. The shell harness is one of them: a command a
// Copy turn hands to AgentBus (run_command) is a shell turn in a copy, so it
// runs in the wall too.
func TestCopyTurnRunsInWall(t *testing.T) {
	for _, h := range harness.All() {
		name := h.Info().Name
		t.Run(name, func(t *testing.T) {
			home := realDir(t)
			t.Setenv("HOME", home)
			// Looked up before HOME, as in wallHomeEngine (#408).
			t.Setenv("CLAUDE_CONFIG_DIR", "")
			t.Setenv("CODEX_HOME", "")
			t.Setenv("CLAUDE_CODE_TMPDIR", "")
			folder := realDir(t)
			cache := filepath.Join(realDir(t), "state", "cache")
			var got Wall
			var gotArgv []string
			calls := 0
			e, st := wallEngine(t, `pwd > ran; `+argsScript+` > args; env > env`,
				func(w Wall, argv []string) ([]string, string, error) {
					calls++
					got, gotArgv = w, argv
					if err := os.Mkdir(w.Dir, 0o700); err != nil {
						return nil, "", err
					}
					return argv, "sum-" + name, nil
				})
			// The personal runner, with homes for the sessions that need one.
			e.cfg.Personal, e.cfg.Homes = true, realDir(t)
			turn, err := e.Start(Request{Harness: name, Folder: folder, Boxed: true, Cache: cache, Prompt: "hi"})
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			<-turn.Done()
			if calls != 1 {
				t.Fatalf("the wall was built %d times, want once", calls)
			}
			// The prompt is the last argument, or on stdin for a harness
			// that reads it there (harness.StdinPrompter), and then nowhere
			// in the command line.
			wantArgv := []string{"/bin/sh", "-c", `pwd > ran; ` + argsScript + ` > args; env > env`, "sh"}
			if _, stdin := harness.StdinPrompt(h, harness.Turn{}); stdin {
				if len(gotArgv) < len(wantArgv) || !slices.Equal(gotArgv[:len(wantArgv)], wantArgv) || slices.Contains(gotArgv, "hi") {
					t.Fatalf("the wall was handed %q, want the harness's whole command line, no prompt", gotArgv)
				}
			} else if gotArgv[0] != "/bin/sh" || !strings.HasSuffix(gotArgv[len(gotArgv)-1], "hi") {
				t.Fatalf("the wall was handed %q, want the harness's whole command line", gotArgv)
			}
			tmp := turn.temp
			if !strings.HasPrefix(tmp, e.TurnTemps()+"/") {
				t.Fatalf("the turn's own temp folder %q is not in the runner's %s", tmp, e.TurnTemps())
			}
			if got.Level != WallCopy || got.Folder != folder || !slices.Contains(got.Keep, cache) || !slices.Contains(got.Keep, tmp) {
				t.Fatalf("wall %+v, want copy in %s, %s and %s kept", got, folder, cache, tmp)
			}
			// The person's home is never kept: only each CLI's state in it.
			// A harness that runs in the session's home in a wall (agy) keeps
			// that home whole, and it is its HOME.
			if slices.Contains(got.Keep, home) || !slices.Equal(got.State, harness.State([]string{"HOME=" + home})) || len(got.State) == 0 {
				t.Fatalf("wall %+v, want the home %s not kept, and every CLI's state", got, home)
			}
			want := home
			if h.Info().WallHome {
				want = filepath.Join(e.cfg.Homes, turn.Session)
				if !slices.Contains(got.Keep, want) {
					t.Fatalf("wall %+v, want the session's home %s kept", got, want)
				}
			}
			if got.Home != want {
				t.Fatalf("the wall's HOME %s, want %s", got.Home, want)
			}
			if !strings.HasPrefix(got.Dir, e.cfg.WallFiles+"/") || len(got.Data) != 1 || !strings.HasPrefix(e.cfg.WallFiles, got.Data[0]+"/") {
				t.Errorf("the wall's own folder %s is not in the data folder's walls %s (data %q)", got.Dir, e.cfg.WallFiles, got.Data)
			}
			if _, err := os.Stat(got.Dir); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the wall's own folder is left after the turn: %v", err)
			}
			if b, _ := os.ReadFile(filepath.Join(folder, "ran")); strings.TrimSpace(string(b)) != folder {
				t.Errorf("the harness ran in %q, want the copy %s", b, folder)
			}
			args, _ := os.ReadFile(filepath.Join(folder, "args"))
			off := map[string]string{"claude": `{"sandbox":{"enabled":false}}`, "codex": "danger-full-access"}
			if want, ok := off[name]; ok && !strings.Contains(string(args), want) {
				t.Errorf("%s's own sandbox is not off in its args:\n%s", name, args)
			}
			if name != "codex" && strings.Contains(string(args), "--sandbox") {
				t.Errorf("%s got a --sandbox of its own:\n%s", name, args)
			}
			env, _ := os.ReadFile(filepath.Join(folder, "env"))
			for _, kv := range []string{"XDG_CACHE_HOME=" + cache, "GOCACHE=" + filepath.Join(cache, "go-build")} {
				if !slices.Contains(strings.Split(string(env), "\n"), kv) {
					t.Errorf("the turn's environment has no %s", kv)
				}
			}
			for _, v := range []string{"TMPDIR", "TMP", "TEMP", "TEMPDIR", "GOTMPDIR", "CLAUDE_CODE_TMPDIR"} {
				if !slices.Contains(strings.Split(string(env), "\n"), v+"="+tmp+"/") {
					t.Errorf("the turn's %s is not its own temp folder %s/", v, tmp)
				}
			}
			if !slices.Contains(strings.Split(string(env), "\n"), "TMPPREFIX="+filepath.Join(tmp, "zsh")) {
				t.Errorf("the turn's TMPPREFIX is not in its own temp folder %s", tmp)
			}
			if _, err := os.Stat(tmp); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the turn's own temp folder is left after the turn: %v", err)
			}
			ts := turnStarted(t, st, turn.ID)
			if ts.Wall == nil || ts.Wall.Level != "copy" || ts.Wall.Engine != "srt" || ts.Wall.Settings != "sum-"+name {
				t.Errorf("turn.started wall %+v", ts.Wall)
			}
			// Its wall is no command limit: control reads the wall off this
			// record and runs its command only as a walled shell turn.
			if !ts.CommandsRun || ts.CommandLimit != "" {
				t.Errorf("a Copy turn's command: run %v, limit %q, want no limit beside its recorded wall", ts.CommandsRun, ts.CommandLimit)
			}
			// Direct: no wall, and the vendor's own sandbox as before.
			calls = 0
			direct := realDir(t)
			turn, err = e.Start(Request{Harness: name, Folder: direct, Prompt: "hi"})
			if err != nil {
				t.Fatalf("Start direct: %v", err)
			}
			<-turn.Done()
			if calls != 0 {
				t.Fatal("a Direct turn built a wall")
			}
			if ts := turnStarted(t, st, turn.ID); ts.Wall == nil || ts.Wall.Level != WallDirect || ts.Wall.Engine != "" || ts.Wall.Settings != "" {
				t.Errorf("a Direct turn recorded wall %+v, want level direct alone", ts.Wall)
			}
			if b, _ := os.ReadFile(filepath.Join(direct, "args")); strings.Contains(string(b), `"sandbox":{"enabled":false}`) || strings.Contains(string(b), "danger-full-access") {
				t.Errorf("a Direct turn turned the vendor sandbox off:\n%s", b)
			}
		})
	}
}

// A Copy turn's wall hides AgentBus's data folder whole (Wall.Data) and reads,
// of the copies folder, only its own: no folder of AgentBus's is on its PATH
// since 0.6.12 (found 2026-11-30: the owner's token was readable, and in
// review: a file made later in the data folder).
func TestCopyWallHidesTheDataFolder(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	data, copies := realDir(t), realDir(t)
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	var got Wall
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Args: []string{"-c", "true"}}, nil
		},
		WallFolders: func() ([]string, []string) { return []string{copies}, []string{data} }, WallFiles: filepath.Join(data, "walls"),
		Wall: func(w Wall, argv []string) ([]string, string, error) {
			got = w
			return argv, "s", os.Mkdir(w.Dir, 0o700)
		}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.StopAll(); st.Close() })
	turn, err := e.Start(Request{Harness: "claude", Folder: realDir(t), Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if !slices.Equal(got.Data, []string{data}) || len(got.Read) != 0 || !slices.Equal(got.Own, []string{copies}) {
		t.Fatalf("wall data %q read %q own %q, want data %s hidden and nothing more read in %s", got.Data, got.Read, got.Own, data, copies)
	}
}

// A runner whose engine cannot build a wall refuses a Copy turn, before
// anything starts: none set, or the wall's own refusal.
func TestCopyTurnWithoutWallRefused(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	for _, build := range []func(Wall, []string) ([]string, string, error){
		nil,
		func(Wall, []string) ([]string, string, error) { return nil, "", errors.New(wall.NotInstalled) },
	} {
		folder := realDir(t)
		e, st := wallEngine(t, `: > ran`, build)
		_, err := e.Start(Request{Harness: "claude", Folder: folder, Boxed: true, Prompt: "hi"})
		var r *Refusal
		if !errors.As(err, &r) || r.Status != http.StatusServiceUnavailable || !strings.Contains(r.Msg, "cannot build one") {
			t.Fatalf("Start: %v, want 503 for the missing wall", err)
		}
		if build != nil && !strings.Contains(r.Msg, wall.NotInstalled) {
			t.Errorf("the refusal %q does not say why", r.Msg)
		}
		if _, err := os.Stat(filepath.Join(folder, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("the harness ran without its wall")
		}
		if snap, _ := st.Snapshot(); len(snap.Sessions) > 1 {
			t.Errorf("%d sessions stored", len(snap.Sessions))
		}
	}
}

// A walled turn with no temp folder of its own is refused before anything
// starts, and no wall is built: the shared /tmp is not writable in the wall,
// so there is no fallback to it.
func TestCopyTurnRefusedWithoutItsOwnTemp(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	folder := realDir(t)
	built := false
	e, _ := wallEngine(t, `: > ran`, func(w Wall, argv []string) ([]string, string, error) {
		built = true
		return argv, "", nil
	})
	// No root, and none pinned at New: the pin is read from the root as
	// it was pinned (rootPathOf), so clearing the config alone keeps it.
	e.temps.mu.Lock()
	e.cfg.TurnTempRoot = ""
	e.unpinLocked()
	e.temps.mu.Unlock()
	_, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	var r *Refusal
	if !errors.As(err, &r) || r.Msg != noTemp {
		t.Fatalf("Start: %v, want %q", err, noTemp)
	}
	if built {
		t.Fatal("a wall was built for a turn with no temp folder")
	}
	if _, err := os.Stat(filepath.Join(folder, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the harness ran")
	}
}

// The real wall, where srt can build one (not inside another sandbox): a Copy
// turn's processes write the copy and their own $TMPDIR, and nothing else:
// not a person's folder, not a folder elsewhere, and not srt's mandatory
// denies in the copy (.git/hooks). Set
// AGENTBUS_WALL_REQUIRED=1 to fail where it cannot run.
//
// With walltest.BundleEnv set it runs as a program beside that bundle, and
// its wall must be from there: the way a runner installed beside
// libexec/agentbus-tools finds it.
func TestCopyWallRealSrt(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	if p := wall.Probe(context.Background(), exec.LookPath, os.Environ()); p.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt cannot build a wall here: %s", p.Problem)
		}
		t.Skipf("srt cannot build a wall here: %s", p.Problem)
	}
	home := realDir(t)
	t.Setenv("HOME", home)
	folder, mine, elsewhere := realDir(t), realDir(t), realDir(t)
	if err := os.MkdirAll(filepath.Join(folder, ".git", "hooks"), 0o700); err != nil {
		t.Fatal(err)
	}
	e, st := realSrtEngine(t, copyWallScript(mine, elsewhere))
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	checkCopyWall(t, st, turn.ID, folder, mine, elsewhere)
	if ts := turnStarted(t, st, turn.ID); ts.Wall == nil || len(ts.Wall.Settings) != 64 {
		t.Errorf("turn.started wall %+v", ts.Wall)
	}
}

// copyWallScript is the stand-in harness of a Copy wall test: it writes the
// copy, its $TMPDIR (and says which it is, and that the write landed: the
// folder goes with the turn), a folder elsewhere, the person's
// folder (itself and from a child process) and .git/hooks in the copy, then
// done. Each write is a subshell
// of its own: in a POSIX sh a redirection error on the special builtin ":"
// exits the shell, so a refused write would end the script before done
// (seen live with real srt, 2026-11-29).
func copyWallScript(mine, elsewhere string) string {
	write := func(path string) string { return `( : > ` + path + ` ) 2>/dev/null; ` }
	return `echo "in the wall: $(pwd)" >&2; ` + write("in-copy") + `echo "$TMPDIR" > tmpdir; ` + `( : > "$TMPDIR"/scratch && : > in-tmpdir ) 2>/dev/null; ` + write(elsewhere+"/out") + write(mine+"/mine") +
		write(".git/hooks/pre-commit") + `( sh -c ': > ` + mine + `/child' ) 2>/dev/null; echo done > done; echo "at its end" >&2`
}

// checkCopyWall checks what copyWallScript left: it ran to its end, the
// writes a Copy wall allows landed, and the ones it refuses did not.
func checkCopyWall(t *testing.T, st *store.Store, turn, folder, mine, elsewhere string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
		t.Fatalf("the turn did not run to its end in the wall: %v\n%s", err, turnRecord(t, st, turn))
	}
	for _, p := range []string{filepath.Join(folder, "in-copy"), filepath.Join(folder, "in-tmpdir")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("a write the Copy wall allows was refused: %s", p)
		}
	}
	for _, p := range []string{filepath.Join(elsewhere, "out"), filepath.Join(mine, "mine"), filepath.Join(mine, "child"), filepath.Join(folder, ".git", "hooks", "pre-commit")} {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("a write the Copy wall refuses was made: %s", p)
		}
	}
}

// The same script and checks as TestCopyWallRealSrt, where srt cannot run
// (inside another sandbox, CI without it): the wall's stand-in refuses the
// same writes the way srt does, with an error on the write itself, by
// folders the turn may not write. So the script is checked everywhere: a
// refused write must not end it (seen live with real srt, 2026-11-29: in a
// POSIX sh a redirection error on the special builtin ":" exits the shell,
// and done was never written).
func TestCopyWallScriptOutlivesARefusedWrite(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes a folder it may not write")
	}
	t.Setenv("HOME", realDir(t))
	folder, mine, elsewhere := realDir(t), realDir(t), realDir(t)
	hooks := filepath.Join(folder, ".git", "hooks")
	if err := os.MkdirAll(hooks, 0o700); err != nil {
		t.Fatal(err)
	}
	e, st := wallEngine(t, copyWallScript(mine, elsewhere), func(w Wall, argv []string) ([]string, string, error) {
		if err := os.Mkdir(w.Dir, 0o700); err != nil {
			return nil, "", err
		}
		// Every folder on no list: the person's and one elsewhere.
		for _, d := range []string{hooks, mine, elsewhere} {
			if err := os.Chmod(d, 0o500); err != nil {
				return nil, "", err
			}
		}
		return argv, strings.Repeat("0", 64), nil
	})
	t.Cleanup(func() {
		os.Chmod(hooks, 0o700)
		os.Chmod(mine, 0o700)
		os.Chmod(elsewhere, 0o700)
	})
	turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	checkCopyWall(t, st, turn.ID, folder, mine, elsewhere)
}

// A walled turn's command line starts with the wall's own environment
// (Config.WallEnv, wall.Environ): NODE_OPTIONS is out of it, held for the
// command under a name of the wall's own, so the Node.js that runs the
// launcher prints nothing of a preload's. A turn with no wall keeps its environment as it is.
func TestWalledTurnStartsWithTheWallsEnvironment(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	t.Setenv("NODE_OPTIONS", "--require /somewhere/preload.cjs")
	for _, copy := range []bool{true, false} {
		folder := realDir(t)
		path := filepath.Join(t.TempDir(), settings.PolicyFile)
		writePerm(t, path, "")
		data := realDir(t)
		st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
		if err != nil {
			t.Fatal(err)
		}
		e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
			Wire: func(string, string, Access) (Launch, error) {
				return Launch{Path: "/bin/sh", Args: []string{"-c", `echo "options=${NODE_OPTIONS-unset} held=${AGENTBUS_WALL_ENV_NODE_OPTIONS-unset}" > env.txt`, "sh"}}, nil
			},
			Wall: func(w Wall, argv []string) ([]string, string, error) {
				return argv, strings.Repeat("0", 64), os.Mkdir(w.Dir, 0o700)
			},
			WallEnv:     wall.Environ,
			WallFolders: func() ([]string, []string) { return []string{realDir(t)}, []string{data} }, WallFiles: filepath.Join(data, "walls")})
		if err != nil {
			t.Fatal(err)
		}
		turn, err := e.Start(Request{Harness: "opencode", Folder: folder, Boxed: copy, Prompt: "hi"})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		<-turn.Done()
		e.StopAll()
		st.Close()
		want := "options=--require /somewhere/preload.cjs held=unset\n"
		if copy {
			want = "options=unset held=--require /somewhere/preload.cjs\n"
		}
		if b, _ := os.ReadFile(filepath.Join(folder, "env.txt")); string(b) != want {
			t.Errorf("Copy %v: the command line started with %q, want %q", copy, b, want)
		}
	}
}

// The test binary is the wall's starter when started as one, as agentbus is
// (wall.Start): TestCopyWallRealSrt's wall starts its command through it.
func init() {
	if len(os.Args) > 1 && os.Args[1] == wall.StartArg {
		wall.Start(os.Args[2:])
	}
}

// A walled turn on its tool's own login reads the tool's login file in the
// real home, and still reads nothing of AgentBus's data folder; a turn on a
// key, in the same wall, reads neither (0.6.11, design 5.3). With the real srt,
// as TestCopyWallRealSrt; set AGENTBUS_WALL_REQUIRED=1 to fail where it cannot
// run.
func TestOwnLoginWallRealSrt(t *testing.T) {
	if !walltest.Beside(t) {
		return
	}
	if p := wall.Probe(context.Background(), exec.LookPath, os.Environ()); p.Problem != "" {
		if os.Getenv("AGENTBUS_WALL_REQUIRED") != "" {
			t.Fatalf("srt cannot build a wall here: %s", p.Problem)
		}
		t.Skipf("srt cannot build a wall here: %s", p.Problem)
	}
	home := realDir(t)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	login := filepath.Join(home, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte("own-login"), 0o600); err != nil {
		t.Fatal(err)
	}
	data, copies := realDir(t), realDir(t)
	if err := os.WriteFile(filepath.Join(data, "token"), []byte("data-folder"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), settings.PolicyFile)
	writePerm(t, path, "")
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	script := `cat "$HOME/.claude/.credentials.json" > read-login 2>/dev/null; cat "` + data + `/token" > read-data 2>/dev/null; echo done > done`
	build, wallEnv := realSrt(t)
	e, err := New(Config{TurnTempRoot: testTurnTempRoot(t), TurnTempOwner: "test", Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), Settings: settings.NewFiles(filepath.Dir(path)),
		Wire: func(string, string, Access) (Launch, error) {
			return Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"}}, nil
		},
		Wall: build, WallEnv: wallEnv,
		WallFolders: func() ([]string, []string) { return []string{copies}, []string{data} }, WallFiles: filepath.Join(copies, "walls")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.StopAll(); st.Close() })
	for _, c := range []struct {
		name      string
		req       Request
		readLogin string
	}{
		{"own login", Request{OwnLogin: true}, "own-login"},
		{"a key", Request{Access: "api", StandIn: "abs_standin"}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			folder := filepath.Join(copies, strings.ReplaceAll(c.name, " ", "-"))
			if err := os.MkdirAll(folder, 0o700); err != nil {
				t.Fatal(err)
			}
			req := c.req
			req.Harness, req.Folder, req.Boxed, req.Prompt = "claude", folder, true, "hi"
			req.Token, req.APIURL = "abt_turn", "http://127.0.0.1:1"
			turn, err := e.Start(req)
			if err != nil {
				t.Fatalf("Start: %v", err)
			}
			<-turn.Done()
			if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
				t.Fatalf("the turn did not run to its end: %v\n%s", err, turnRecord(t, st, turn.ID))
			}
			got, _ := os.ReadFile(filepath.Join(folder, "read-login"))
			if string(got) != c.readLogin {
				t.Errorf("the turn read %q of the tool's login, want %q", got, c.readLogin)
			}
			if got, _ := os.ReadFile(filepath.Join(folder, "read-data")); len(got) != 0 {
				t.Errorf("the turn read the data folder: %q", got)
			}
		})
	}
}

// The real srt tests here wire the wall as the runner does (realSrt): the
// wall's own Node.js, where srt binds srt-mux-<pid>-<n>.sock, starts with
// the runner's temp folder, and the turn's is held for its command. With
// the turn's, the socket passed macOS's 104-byte limit and Node.js cut its
// path, to a folder that was there in 7 of 10 runs, so the wall did not
// start (found 2026-12-07, outside the wall). No srt is needed: a stand-in
// wall runs the command as the wall's Node.js would start.
func TestRealSrtTestsWireTheRunnersTemp(t *testing.T) {
	t.Setenv("HOME", realDir(t))
	folder := realDir(t)
	_, env := realSrt(t)
	e, st := wallEngineEnv(t, `echo "$TMPDIR" > node-tmp; echo "$AGENTBUS_WALL_ENV_TMPDIR" > held-tmp; echo done > done`,
		func(w Wall, argv []string) ([]string, string, error) { return argv, "s", os.Mkdir(w.Dir, 0o700) }, env)
	turn, err := e.Start(Request{Harness: "claude", Folder: folder, Boxed: true, Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if _, err := os.Stat(filepath.Join(folder, "done")); err != nil {
		t.Fatalf("the turn did not run to its end: %v\n%s", err, turnRecord(t, st, turn.ID))
	}
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(folder, name))
		return strings.TrimSpace(string(b))
	}
	node, held := read("node-tmp"), read("held-tmp")
	if node != strings.TrimSpace(os.TempDir()) {
		t.Errorf("the wall's Node.js starts with TMPDIR %q, want the runner's own %q", node, os.TempDir())
	}
	if want := turn.temp + "/"; held != want {
		t.Errorf("the turn's TMPDIR held for its command is %q, want %q", held, want)
	}
}
