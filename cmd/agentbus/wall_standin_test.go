package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/staysup/agentbus/wall"
)

// The wall's stand-in. Every Copy turn runs in a wall, and srt cannot build
// one inside another (a sandboxed test shell), so this package's tests run
// Copy turns through a stand-in, as the fake agent stands in for a harness.
// The wall itself is tested with the real srt in package wall and
// run/wall_integration_test.go.
//
// The test binary doubles as the stand-in's node: run with
// ABTEST_FAKE_WALL=node and the launcher's arguments (launch.mjs, srt's
// library, the settings, the starter, for a boxed scratch "--in" and its
// folder, "--", the command), it appends the settings, the command, its
// folder, the folder named by --in and its turn's token (AGENTBUS_TOKEN, so a
// test can tell whose a credential is) as one JSON line to
// ABTEST_FAKE_WALL_LOG when that is set, and runs the command in its place,
// in the folder named by --in as the starter does (wall.Start). It holds no wall around a turn.
// With ABTEST_FAKE_WALL_REFUSE set to a path, it leaves one refused write of
// that path where the launcher keeps them on macOS (wall.Refusals), as if the
// command's write there had been refused.
// It holds the probe's: the folders beside the probe's own folder in its
// temp folder that the probe's settings do not let it write (allowWrite is
// an allow-list) are read-only while its command runs, so a runner's probe
// passes as it does on a machine srt can wall.
const fakeWallEnv = "ABTEST_FAKE_WALL"

// init makes this binary the stand-in's node when asked, and swaps the wall's
// probe and finder of this process for the stand-in's.
func init() {
	if os.Getenv(fakeWallEnv) == "node" {
		fakeNode()
	}
	self, err := os.Executable()
	if err != nil {
		return
	}
	// In this process (the in-process runner of start), the probe passes and
	// the wall's node is this binary, by a script of the stand-in's.
	probeWall = func(context.Context, func(string) (string, error), []string) wall.Result {
		return wall.Result{Version: wall.Version, Levels: wall.Levels}
	}
	findWall = func(func(string) (string, error)) (wall.Wall, error) {
		node, err := standInNode(self)
		if err != nil {
			return wall.Wall{}, err
		}
		w := wall.Wall{Node: node, Lib: filepath.Join(filepath.Dir(node), "index.js")}
		// On Linux the wall names srt's own tools by absolute paths; the
		// stand-in's node runs none of them.
		if runtime.GOOS == "linux" {
			w.Tools = &wall.Tools{Bwrap: node, Socat: node, Rg: node}
		}
		return w, nil
	}
}

var (
	wallStandInOnce sync.Once
	wallStandInDir  string
	wallStandInErr  error
)

// standInNode is the stand-in's node, a script in a folder of its own that
// runs self with ABTEST_FAKE_WALL=node, made once: parallel tests'
// in-process runners ask for it at the same time.
func standInNode(self string) (string, error) {
	wallStandInOnce.Do(func() {
		d, err := os.MkdirTemp("", "agentbus-wall-standin-")
		if err == nil {
			err = writeStandIn(d, self)
		}
		wallStandInDir, wallStandInErr = d, err
	})
	if wallStandInErr != nil {
		return "", wallStandInErr
	}
	return filepath.Join(wallStandInDir, "node"), nil
}

// writeStandIn writes the stand-in's node and srt into dir, for a runner of
// its own process to find on PATH: srt a link into a package folder, as npm
// makes it, answering --version with the pinned version, and its library
// beside it. And srt's own tools on Linux (bwrap, socat, rg), which a
// runner's wall finds by absolute paths (wall.Tools) and the stand-in's node
// never runs: the runner's PATH is dir and the system's own folders, so a
// machine with ripgrep or socat elsewhere got no wall (seen live
// 2026-11-30, Ubuntu 22.04: rg and socat in a folder of their own, and the
// probe said "it needs bwrap, socat and ripgrep").
func writeStandIn(dir, self string) error {
	pkg := filepath.Join(dir, "srt-package", "dist")
	if err := os.MkdirAll(pkg, 0o700); err != nil {
		return err
	}
	files := map[string]string{
		filepath.Join(dir, "node"):     "#!/bin/sh\n" + fakeWallEnv + "=node exec '" + self + "' \"$@\"\n",
		filepath.Join(pkg, "cli.js"):   "#!/bin/sh\nif [ \"$1\" = --version ]; then echo " + wall.Version + "; exit 0; fi\nexit 1\n",
		filepath.Join(pkg, "index.js"): "",
		filepath.Join(dir, "bwrap"):    "#!/bin/sh\nexit 1\n",
		filepath.Join(dir, "socat"):    "#!/bin/sh\nexit 1\n",
		filepath.Join(dir, "rg"):       "#!/bin/sh\nexit 1\n",
	}
	for p, body := range files {
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			return err
		}
	}
	return os.Symlink(filepath.Join(pkg, "cli.js"), filepath.Join(dir, "srt"))
}

// inProbe says wd is the folder a wall probe's command runs in: "in", in one
// of the probe's walls, in the probe's own temp folder (wall.Probe).
func inProbe(wd string) bool {
	return strings.HasPrefix(filepath.Base(filepath.Dir(filepath.Dir(wd))), "agentbus-wall-")
}

// fakeNode is the stand-in's node.
func fakeNode() {
	os.Unsetenv(fakeWallEnv)
	// It runs the command in the starter's place, so it gives the command
	// its variables back as the starter does (wall.CommandEnv).
	env := wall.CommandEnv(os.Environ())
	os.Clearenv()
	for _, kv := range env {
		if name, value, ok := strings.Cut(kv, "="); ok {
			os.Setenv(name, value)
		}
	}
	a := os.Args[1:]
	into := ""
	if len(a) > 5 && a[4] == wall.InArg {
		into, a = a[5], append(a[:4:4], a[6:]...)
	}
	if len(a) < 6 || filepath.Base(a[0]) != "launch.mjs" || a[4] != "--" {
		os.Exit(1)
	}
	raw, err := os.ReadFile(a[2])
	if err != nil {
		os.Exit(1)
	}
	argv := a[5:]
	wd, _ := os.Getwd()
	if log := os.Getenv("ABTEST_FAKE_WALL_LOG"); log != "" {
		// Each argument that names a file of the turn's own (harness.ArgFiler)
		// with its content, read now: the turn removes them when it ends.
		files := map[string]string{}
		for _, a := range argv {
			if strings.Contains(a, "/agentbus-tools-") {
				if b, err := os.ReadFile(a); err == nil {
					files[a] = string(b)
				}
			}
		}
		line, _ := json.Marshal(map[string]any{"settings": json.RawMessage(raw), "argv": argv, "files": files, "dir": wd, "in": into, "token": os.Getenv("AGENTBUS_TOKEN")})
		if f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(line, '\n'))
			f.Close()
		}
	}
	if p := os.Getenv("ABTEST_FAKE_WALL_REFUSE"); p != "" && !inProbe(wd) {
		line, _ := json.Marshal(map[string]string{"line": "sh(1) deny(1) file-write-create " + p})
		if f, err := os.OpenFile(filepath.Join(filepath.Dir(a[2]), "refused"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			f.Write(append(line, '\n'))
			f.Close()
		}
	}
	var s struct {
		Filesystem struct {
			AllowWrite []string `json:"allowWrite"`
		} `json:"filesystem"`
	}
	json.Unmarshal(raw, &s)
	var held []string
	if inProbe(wd) {
		entries, _ := os.ReadDir(filepath.Dir(wd))
		for _, e := range entries {
			d := filepath.Join(filepath.Dir(wd), e.Name())
			if !e.IsDir() || slices.Contains(s.Filesystem.AllowWrite, d) {
				continue
			}
			if os.Chmod(d, 0o500) == nil {
				held = append(held, d)
			}
		}
	}
	if len(held) == 0 {
		// As the starter: into the folder, with PWD to match, or nothing.
		if into != "" {
			if os.Chdir(into) != nil {
				os.Exit(126)
			}
			os.Setenv("PWD", into)
		}
		bin, err := exec.LookPath(argv[0])
		if err != nil {
			os.Exit(127)
		}
		syscall.Exec(bin, argv, os.Environ())
		os.Exit(126)
	}
	// The probe's command: on Linux it tries to make a user namespace
	// (unshare -U), which a wall refuses and this stand-in cannot. So an
	// unshare of the stand-in's own comes first on its PATH, and refuses.
	// With ABTEST_FAKE_WALL_USERNS=open it makes one in a wall whose
	// settings open every Unix socket, as srt 0.0.83 does on a bubblewrap
	// that cannot refuse one, so the probe settles on the closed shape.
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	// That unshare's folder goes in the probe's own folder, which
	// wall.Probe removes. In the system temp folder, a probe stopped before
	// its end left it behind.
	tools, terr := os.MkdirTemp(filepath.Dir(filepath.Dir(wd)), "standin-tools-")
	if terr == nil {
		code := "1"
		if os.Getenv("ABTEST_FAKE_WALL_USERNS") == "open" && strings.Contains(string(raw), "allowAllUnixSockets") {
			code = "0"
		}
		if os.WriteFile(filepath.Join(tools, "unshare"), []byte("#!/bin/sh\nexit "+code+"\n"), 0o755) == nil {
			cmd.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
		}
	}
	err = cmd.Run()
	if terr == nil {
		os.RemoveAll(tools)
	}
	for _, d := range held {
		os.Chmod(d, 0o700)
	}
	if err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}
