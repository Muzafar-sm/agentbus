package main

// One program, three ways to run it:
//
//	agentbus up      the API, the job queue, the record and the gateway, and
//	                 a runner as a process of its own that outlives a restart
//	                 of up (builtin.go): one person on one machine
//	agentbus server  the API, the job queue, the record and the gateway, with no
//	                 runner: the runners of other machines pull from it
//	agentbus runner  the one program of a machine that is not control: it
//	                 holds the machine's folders and runs its turns
//
// agentbus connector, a machine's folders as a program of their own, was
// retired in 0.5: it now says what to run instead (connectorRetired).
//
// Every runner, the built-in one of up too, talks to its queue through the
// runner protocol over HTTP.

import (
	"flag"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/runner"
)

// The modes. up is the zero value of config.mode.
const (
	modeUp     = ""
	modeServer = "server"
	modeRunner = "runner"
	// modeConnector is no mode since 0.5: parse refuses it.
	modeConnector = "connector"
)

// gatewayServer is agentbus runner -gateway's only value, a no-op kept so
// commands from before 0.5.10 keep working: every runner holds no secret and
// gets its agents' credentials from control (jobs/relay.go). gatewayLocal is
// refused at start (parse); its code was removed in 0.5.10.
const (
	gatewayServer = "server"
	gatewayLocal  = "local"
)

// noSecrets: a process that runs turns whose agents' credentials come from
// control: every runner, up's built-in one too, through control's relay. A
// runner holds no secret: it gets its sign-ins from control, not from the
// machine.
func (c config) noSecrets() bool { return c.hasEngine() }

// hasQueue: the service keeps the job queue (up, server).
func (c config) hasQueue() bool { return c.mode != modeRunner }

// hasEngine: the service runs turns on this machine: a runner. up runs its
// built-in runner as a process of its own (builtin.go) since 0.6.7, so a
// restart of up leaves its turns running.
func (c config) hasEngine() bool { return c.mode == modeRunner }

func (c config) modeName() string {
	if c.mode == modeUp {
		return "up"
	}
	return c.mode
}

const usage = `usage: agentbus up     [-listen 127.0.0.1:8787] [-origin http://localhost:5173] [-replay=false] [-open]
       agentbus server [-listen 127.0.0.1:8787] [-origin http://localhost:5173] [-replay=false]
       agentbus runner -server URL [-name NAME] [-folder DIR]... [-hide DIR]... [-labels a,b] [-listen 127.0.0.1:0] [-replay=false]
       agentbus open   [-listen 127.0.0.1:8787] [-print]   (a new one-time sign-in link for the running up or server; opens it here)
       agentbus join URL [runner's flags]    (on a machine, once: it joins the control at URL; approve it on the Runners page. agentbus login URL does the same)
       agentbus packages check FILE...   (checks package files, such as agents/founder.yaml, as the registry's CI does)
       agentbus record compact|swap [-runner]   (with the service stopped: write a smaller copy of the record, check it, then swap it in)
       agentbus version
Control keeps its data in AGENTBUS_HOME (default ~/.local/share/agentbus); a runner, up's too, keeps everything in AGENTBUS_RUNNER_HOME (default ~/.local/share/agentbus-runner).`

// maxRunsRetired is what agentbus up says of -max-runs since 0.6.7.
const maxRunsRetired = "-max-runs was retired in 0.6.7 and is ignored: turns you send start at once, and turns agents start are limited by each machine's turns at once, set on its row on control (PUT /api/v0/runners/{id}/turns-at-once; by default half its CPUs, 2 to 8; a change holds with no restart)"

// capacityRetired is what agentbus runner and login say of -capacity since
// 0.6.11.
const capacityRetired = "-capacity was retired in 0.6.11 and is ignored: a machine's turns at once is set on its row on control (Settings, Machines, or PUT /api/v0/runners/{id}/turns-at-once); by default half its CPUs, 2 to 8, and a change holds with no restart"

// connectRemoved is what agentbus connect says since 0.5. Since 0.6.11 a plan
// turn uses its tool's own login on the machine that runs it (logIn).
const connectRemoved = "agentbus connect was removed in 0.5: " + logIn + "."

// apiRetired is what agentbus api says since 0.6.12: an agent calls the API
// through its call_api tool, and a person through curl with their token.
const apiRetired = "agentbus api was retired in 0.6.12: an agent calls the API through its call_api tool, and from your own terminal you call it with curl and your token (the docs are at /docs on the running service)"

// logIn says how a plan turn gets its login since 0.6.11, in every message
// that once sent the person to Connect.
const logIn = "log in to the tool on the machine that runs it (claude auth login, codex login, or run agy), or give the agent an API key: set the secret model/<name> with PUT /api/v0/secrets/model/<name>"

// parse reads a mode's command line into a config. It returns the exit code
// 2 and writes why to stderr when the line is not one it takes.
func parse(args []string, home string, stderr io.Writer) (config, bool) {
	var c config
	switch args[0] {
	case "up":
		c.mode = modeUp
	case modeServer, modeRunner:
		c.mode = args[0]
	case modeConnector:
		fmt.Fprintln(stderr, connectorRetired(args[1:]))
		return c, false
	default:
		fmt.Fprintln(stderr, usage)
		return c, false
	}
	name := "agentbus " + args[0]
	fl := flag.NewFlagSet(args[0], flag.ContinueOnError)
	fl.SetOutput(stderr)
	listenDefault := "127.0.0.1:8787"
	if c.mode == modeRunner {
		// A runner's own service is for its agents only: any free port.
		listenDefault = "127.0.0.1:0"
	}
	listen := fl.String("listen", listenDefault, "address to listen on: an IP, with or without a port (8787 if none); 0.0.0.0 is reachable from the network, with the token guarding the API")
	replayOn := fl.Bool("replay", true, "continue claude, codex and opencode sessions by own replay (the gateway sends the earlier turn's history); false uses the vendor's resume")
	var origin *string
	var hostList folderFlags
	if c.mode != modeRunner {
		origin = fl.String("origin", "", "lock the API to this one browser origin, such as http://localhost:5173; without it any origin may call the API, and the token still guards every call")
		fl.Var(&hostList, "host", "another name the API answers to on loopback, such as host.lima.internal, the name a Lima VM reaches this machine's loopback by; repeat it for each one")
	}
	capacity := new(int)
	retiredMaxRuns := new(int)
	openOn := new(bool)
	switch c.mode {
	case modeUp:
		fl.BoolVar(openOn, "open", false, "also open the cockpit's sign-in link in this desktop's browser; without it the link is only printed")
		fl.IntVar(retiredMaxRuns, "max-runs", 0, "retired in 0.6.7 and ignored: the limit on turns agents start is each machine's turns at once, set on control, and turns you send are not counted")
	case modeRunner:
		fl.IntVar(capacity, "capacity", 0, "retired in 0.6.11 and ignored: a machine's turns at once is set on its row on control")
	}
	var server, runnerName, gatewayMode, labels *string
	var finishWithin *time.Duration
	var folderList, hideList folderFlags
	if c.mode == modeRunner {
		fl.Var(&hideList, "hide", "a folder on this machine no walled turn may read or write, whole, by its absolute path, such as control's data folder when agentbus server runs on this machine too; repeat it for each one. The runner's own state folder is always hidden; agentbus up hides its data folder from its runner on its own")
		fl.Var(&folderList, "folder", "a folder on this machine that sessions may run in, by its absolute path; repeat it for each one. The server knows it only by its reference (GET /api/v0/folders). A folder a person types for this machine is added when its session starts, so none is required")
		labels = fl.String("labels", "", "words a job can ask for in spec.labels, comma-separated, such as gpu,docker; default agentbus")
		server = fl.String("server", "", "the server's URL, such as http://192.168.1.10:8787 (required)")
		runnerName = fl.String("name", "", "the runner's name; default the host name")
		finishWithin = fl.Duration("finish-within", 0, "on SIGTERM, take no more jobs and let the running ones finish for at most this long, such as 3h, then stop them; a runner with none stops at once, and a second SIGTERM or Ctrl-C stops them now. 0, the default, stops them at once on SIGTERM, as docker stop expects")
		gatewayMode = fl.String("gateway", gatewayServer, "kept for commands from before 0.5.10; server is the only value. A runner gets its agents' credentials from control, never from this machine")
	}
	if c.mode == modeRunner {
		for _, a := range args[1:] {
			if a == "-enroll-token-file" || strings.HasPrefix(a, "-enroll-token-file=") || strings.HasPrefix(a, "--enroll-token-file") {
				fmt.Fprintln(stderr, enrollFileRemoved)
				return c, false
			}
		}
	}
	if err := fl.Parse(args[1:]); err != nil {
		return c, false
	}
	if fl.NArg() > 0 {
		fmt.Fprintf(stderr, "%s: unexpected argument %q\n", name, fl.Arg(0))
		return c, false
	}
	// compat 0.6.7: drop -max-runs; compat 0.6.11: drop -capacity. A command
	// from before either keeps starting, told where the limit is now.
	fl.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "max-runs":
			fmt.Fprintf(stderr, "%s: %s\n", name, maxRunsRetired)
		case "capacity":
			fmt.Fprintf(stderr, "%s: %s\n", name, capacityRetired)
		}
	})
	c.listen, c.noReplay = *listen, !*replayOn
	c.noOpen = c.mode == modeUp && !*openOn
	if origin != nil {
		c.origin = *origin
		c.hosts = hostList
	}
	if c.mode == modeRunner {
		u, err := url.Parse(*server)
		if *server == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			fmt.Fprintf(stderr, "%s: -server must be the server's URL, such as http://192.168.1.10:8787\n", name)
			return c, false
		}
		switch *gatewayMode {
		case gatewayServer:
		case gatewayLocal:
			fmt.Fprintln(stderr, gatewayLocalRemoved)
			return c, false
		default:
			fmt.Fprintf(stderr, "%s: -gateway server is the only value\n", name)
			return c, false
		}
		c.server, c.runnerName = *server, *runnerName
		if *finishWithin < 0 {
			fmt.Fprintf(stderr, "%s: -finish-within must be 0 or more, such as 3h\n", name)
			return c, false
		}
		c.finishWithin = *finishWithin
		for _, f := range folderList {
			if !filepath.IsAbs(f) || len(f) > 4096 {
				fmt.Fprintf(stderr, "%s: -folder must be an absolute path\n", name)
				return c, false
			}
		}
		c.folders = folderList
		for _, h := range hideList {
			if !filepath.IsAbs(h) || len(h) > 4096 {
				fmt.Fprintf(stderr, "%s: -hide must be an absolute path\n", name)
				return c, false
			}
			c.hide = append(c.hide, filepath.Clean(h))
		}
		if *labels != "" {
			for _, l := range strings.Split(*labels, ",") {
				if !queue.LabelOK(l) {
					fmt.Fprintf(stderr, "%s: each of -labels is 1 to 64 of A-Z, a-z, 0-9 and . _ : -, starting with a letter or digit\n", name)
					return c, false
				}
				c.labels = append(c.labels, l)
			}
		}
	}
	return c, true
}

// enrollFileRemoved is what agentbus runner says to -enroll-token-file
// since 0.5.1: control writes no enrollment token, and a machine joins only
// by agentbus login, which the person approves.
const enrollFileRemoved = "agentbus runner: -enroll-token-file was removed in 0.5.1: join this machine with agentbus join URL, and approve it on control's Runners page"

// gatewayLocalRemoved is what agentbus runner -gateway local says since 0.5.10.
// Every runner takes the same path: a key turn's key comes from control, and
// a plan turn uses its tool's own login on the runner's machine (0.6.11).
const gatewayLocalRemoved = "agentbus runner: -gateway local was removed in 0.5.10. For a plan turn, " + logIn + ". Run with -gateway server, or with no -gateway at all."

// folderFlags is -folder, given once per folder.
type folderFlags []string

func (f *folderFlags) String() string     { return strings.Join(*f, ",") }
func (f *folderFlags) Set(v string) error { *f = append(*f, v); return nil }

// connectorRetired is what agentbus connector says since 0.5: what to run
// instead, with the flags it was given. agentbus runner takes each of them.
// Nothing is changed or removed. Since 0.7.1 a runner keeps everything in a
// folder of its own (runnerFolder), so it starts as a new machine.
func connectorRetired(args []string) string {
	line := "agentbus runner"
	for _, a := range args {
		if a == "" || strings.ContainsAny(a, " \t\n'\"\\$`!*?[]{}()<>|&;#~") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		line += " " + a
	}
	return "agentbus connector was retired in 0.5: one program, agentbus runner, runs on each machine, holds its folders and runs their sessions.\n" +
		"Run instead:\n\n    " + line + "\n\n" +
		"The runner keeps everything in a folder of its own, ~/.local/share/agentbus-runner or AGENTBUS_RUNNER_HOME, and starts there as a new machine. " +
		"The runner also runs the agents of every session in this machine's folders, so the agents' programs must be installed here. " +
		"Nothing was changed. See Upgrading to 0.5 in README.md."
}

// signedIn says the data folder holds a runner's identity (runner.json), as
// an enroll or agentbus login saved it.
func signedIn(home string) bool { return runner.HasIdentity(filepath.Join(home, runnerState)) }

// runnerState is the runner's identity in its data folder.
const runnerState = "runner.json"
