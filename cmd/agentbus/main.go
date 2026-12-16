// Command agentbus runs the framework on this machine.
//
//	agentbus up [-listen 127.0.0.1:8787] [-origin http://localhost:5173]
//	agentbus server [-listen 127.0.0.1:8787]
//	agentbus runner -server URL
//	agentbus version
//
// modes.go says what each mode runs. up starts one service on one address, 127.0.0.1:8787 unless -listen says
// another, such as 0.0.0.0:8787 in a container. /api and /s/<session>/api go
// to the client API, which needs the token in the data folder. On a runner,
// vendor paths go to that vendor's gateway, which checks the call is a
// running turn's, forwards it to control's relay and stores its events:
// /backend-api/codex (codex), /v1 (Claude Code), /v1internal: (agy), each with
// or without /s/<session> in front. up and server serve no vendor path: their
// agents call their runner's, and control takes model calls only at its relay,
// with a running turn's stand-in. In up and server, any other GET is the
// cockpit's (package cockpit): its files, and its page at / and its own
// routes; a runner redirects GET / to /docs. Any other path is answered 404
// here and sent nowhere. A runner's vendor paths answer only callers on its
// own machine, whatever the address.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/cockpit"

	"github.com/staysup/agentbus/adapter"
	"github.com/staysup/agentbus/adapter/anthropic"
	"github.com/staysup/agentbus/adapter/chatcompletions"
	"github.com/staysup/agentbus/adapter/gemini"
	"github.com/staysup/agentbus/adapter/openai"
	"github.com/staysup/agentbus/api"
	"github.com/staysup/agentbus/blobs"
	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/connector"
	"github.com/staysup/agentbus/cost"
	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/homefiles"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/isolation"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/logfile"
	"github.com/staysup/agentbus/models"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/replay"
	engine "github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/runner"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/toolreg"
	"github.com/staysup/agentbus/wall"
)

const (
	upstream = "https://api.anthropic.com"
	// chatgpt is where codex signed in with a ChatGPT plan sends model calls,
	// under /backend-api/codex (codex-cli 0.164.0, 2026-11-05).
	chatgpt = "https://chatgpt.com"
	// openrouter is where an OpenRouter agent's model calls go: its Anthropic
	// Messages endpoint for Claude Code and its Responses endpoint for codex,
	// both under /api/v1 (research note 2026-11-08).
	openrouter = "https://openrouter.ai/api"
	// cloudCode is where agy signed in with a Google account sends its Code
	// Assist calls, model calls under /v1internal: among them (agy 1.5.5,
	// 2026-11-11, read from its own log). The production host,
	// cloudcode-pa.googleapis.com, answered every agy model call 429
	// RESOURCE_EXHAUSTED while this one answered at once.
	cloudCode = "https://daily-cloudcode-pa.googleapis.com"
)

func main() {
	// Run as the wall's starter, inside a Copy turn's wall, it becomes the
	// turn's command (wall.Start): before anything else this program does.
	if len(os.Args) > 1 && os.Args[1] == wall.StartArg {
		wall.Start(os.Args[2:])
	}
	// Not root on Linux, up and runner run in a namespace of their own
	// (userns_linux.go).
	if code, done := userns(os.Args[1:], os.Getenv, os.Stderr); done {
		os.Exit(code)
	}
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version" || args[0] == "-version") {
		fmt.Fprintln(stdout, versionLine(debug.ReadBuildInfo()))
		return 0
	}
	if len(args) == 0 {
		fmt.Fprintln(stderr, usage)
		return 2
	}
	if args[0] == "api" {
		fmt.Fprintln(stderr, apiRetired)
		return 2
	}
	if args[0] == "connect" {
		fmt.Fprintln(stderr, connectRemoved)
		return 2
	}

	// net/http writes some of its own messages to the global logger, and they
	// can quote a vendor reply's headers. Nothing else here uses that logger.
	log.SetOutput(io.Discard)
	own := log.New(stderr, "agentbus: ", log.LstdFlags)

	home, err := dataFolder(getenv)
	if err != nil {
		own.Print(err)
		return 1
	}
	// join is the documented name (0.6.11); login, its name before, does
	// the same.
	if args[0] == "join" || args[0] == "login" {
		return runLogin(args[1:], home, stdout, stderr, systemLogin())
	}
	if args[0] == "open" {
		return runOpen(args[1:], home, getenv, stdout, stderr)
	}
	c, ok := parse(args, home, stderr)
	if !ok {
		return 2
	}
	c.home, c.logf, c.self = home, own.Printf, self()
	c.spawn = c.mode == modeUp
	if c.mode == modeRunner {
		c.builtin = readBuiltinEnv(getenv)
	}
	c.upstream, _ = url.Parse(upstream)
	c.chatgpt, _ = url.Parse(chatgpt)
	// A test points control's model upstream at a fake vendor on loopback, so a
	// two-process test can make the gateway guard fire on a real reply. Read
	// only from the environment, never a flag or in any help, usage or doc, and
	// only a loopback address is taken: any other refuses the start, so a real
	// sign-in or key can never be sent to another host.
	if u := getenv("AGENTBUS_TEST_UPSTREAM"); u != "" {
		tu, err := url.Parse(u)
		if err != nil || (tu.Scheme != "http" && tu.Scheme != "https") || tu.Host == "" || !loopbackHost(tu.Hostname()) {
			own.Printf("AGENTBUS_TEST_UPSTREAM must be a loopback http address")
			return 1
		}
		c.upstream = tu
	}
	// The same for codex's ChatGPT upstream, so a two-process test can point
	// both vendors at fakes and prove each call reaches only its own.
	if u := getenv("AGENTBUS_TEST_CHATGPT_UPSTREAM"); u != "" {
		tu, err := url.Parse(u)
		if err != nil || (tu.Scheme != "http" && tu.Scheme != "https") || tu.Host == "" || !loopbackHost(tu.Hostname()) {
			own.Printf("AGENTBUS_TEST_CHATGPT_UPSTREAM must be a loopback http address")
			return 1
		}
		c.chatgpt = tu
	}
	// The same for OpenRouter, so a two-process test can run an OpenRouter
	// agent (opencode's Chat Completions) against a fake.
	if u := getenv("AGENTBUS_TEST_OPENROUTER_UPSTREAM"); u != "" {
		tu, err := url.Parse(u)
		if err != nil || (tu.Scheme != "http" && tu.Scheme != "https") || tu.Host == "" || !loopbackHost(tu.Hostname()) {
			own.Printf("AGENTBUS_TEST_OPENROUTER_UPSTREAM must be a loopback http address")
			return 1
		}
		c.openrouter = tu
	}
	// Env only, like the test upstreams: a two-process test shortens the Ask
	// hold so its timeout path does not take a real minute.
	// Env only, like the hold: a cross-process test holds a runner's taken turn
	// before its start until a file of its own is there, so it can stop
	// control in between.
	c.startHold = getenv("AGENTBUS_TEST_START_HOLD")
	// Env only, like the start hold: a cross-process test shortens the probe
	// interval control gives its runners, so a report goes stale in seconds,
	// not 3 minutes.
	if ms := getenv("AGENTBUS_TEST_PROBE_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_PROBE_MS must be a positive number of milliseconds")
			return 1
		}
		c.probeEvery = time.Duration(n) * time.Millisecond
	}
	// Env only, like the probe interval: a cross-process test shortens the
	// waits before a turn whose vendor could not be reached is continued
	// (queue/retry.go), so its tries take seconds, not most of an hour.
	if ms := getenv("AGENTBUS_TEST_RETRY_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_RETRY_MS must be a positive number of milliseconds")
			return 1
		}
		c.retryFirst = time.Duration(n) * time.Millisecond
	}
	// Env only, like the retry waits: a cross-process test ends a run that
	// lingers past its harness's end of its turn without waiting out the
	// default grace (run.DoneGrace).
	if ms := getenv("AGENTBUS_TEST_DONE_GRACE_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_DONE_GRACE_MS must be a positive number of milliseconds")
			return 1
		}
		c.doneGrace = time.Duration(n) * time.Millisecond
	}
	// Env only, like the done grace: a cross-process test stops a turn that
	// has a time limit after this long, instead of its whole minutes (#487).
	if ms := getenv("AGENTBUS_TEST_TIME_LIMIT_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_TIME_LIMIT_MS must be a positive number of milliseconds")
			return 1
		}
		c.timeLimit = time.Duration(n) * time.Millisecond
	}
	// Env only, like the retry waits: a cross-process test moves the queue's
	// clock on, as if up had been away that long, instead of waiting.
	if ms := getenv("AGENTBUS_TEST_CLOCK_SKEW_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_CLOCK_SKEW_MS must be a positive number of milliseconds")
			return 1
		}
		c.clockSkew = time.Duration(n) * time.Millisecond
	}
	// Env only, like the skew: a cross-process test moves the queue's clock on
	// while control runs, by the milliseconds the file holds, as a machine that
	// sleeps or a control that stalls does.
	c.clockSkewFile = getenv("AGENTBUS_TEST_CLOCK_SKEW_FILE")
	// Env only, like the start delay: a cross-process test holds a copy part
	// made until the runner hears the stop, so it always stops a copy that is
	// not whole.
	c.holdCopy = getenv("AGENTBUS_TEST_HOLD_COPY") == "1"
	// Env only, like the hold: control runs plan turns on each tool's own
	// login on its runner's machine (jobs.Config.OwnLogin). 0.6.11 slice 4
	// builds that path and leaves it off; a cross-process test and the live
	// check turn it on.
	if ms := getenv("AGENTBUS_TEST_HOLD_MS"); ms != "" {
		n, err := strconv.Atoi(ms)
		if err != nil || n <= 0 {
			own.Printf("AGENTBUS_TEST_HOLD_MS must be a positive number of milliseconds")
			return 1
		}
		c.holdMS = n
	}
	// Before start, which makes the folder.
	fresh := freshFolder(home)
	svc, err := start(c)
	if err != nil {
		own.Print(err)
		return 1
	}
	// SIGTERM and Ctrl-C are caught before the line that says it listens:
	// one sent as soon as that line shows stops the service cleanly, its
	// address file removed. Caught later, such a signal ended the process
	// by Go's default and left the file (TestServiceRecordsItsAddress on
	// macOS CI, 2026-12-01 to 2026-12-05).
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	// Where agentbus open finds this service (signin.go, addressFile),
	// recorded before the line that says it listens.
	var recorded string
	if c.mode != modeRunner {
		if recorded, err = writeAddress(home, svc.addr); err != nil {
			own.Printf("the address file in %s could not be written; agentbus open needs -listen", home)
		}
	}
	defer removeAddress(home, recorded)
	// agentbus open's socket (opensock.go): stopped with the service.
	if c.mode != modeRunner {
		if say := svc.listenOpen(home, kernelPeerUID); say != "" {
			own.Printf("%s", say)
		}
	}
	switch {
	case c.mode == modeRunner:
		// One line: a runner has nothing for the person to do at start. A
		// turn it cannot run (no network control here, say) says why itself.
		own.Printf("runner ready, taking jobs from %s", c.server)
	case svc.loopback:
		own.Printf("listening on http://%s, data folder %s", svc.addr, home)
	default:
		own.Printf("listening on http://%s, data folder %s; reachable from the network; API keys guard the API; no HTTPS", svc.shown, home)
	}
	if c.mode == modeUp {
		fmt.Fprintf(stdout, "\n%s\n", svc.dataFolderLine(home, fresh))
	}
	// The first API key, shown once, on a terminal only: never in the
	// service log, nor in a pipe or a file that may be one (docker logs, a
	// service manager, up > up.log; found in review, 2026-12-09).
	if svc.newKey != "" {
		fmt.Fprint(stdout, firstKeyOutput(svc.newKey, filepath.Join(home, tokenFile), terminal(stdout)))
		svc.newKey = ""
	}
	switch {
	case c.mode == modeRunner:
	case !cockpit.Packed():
		// No cockpit to sign in to: no code is made.
		fmt.Fprintf(stdout, "\n%s\n\n", notPackedLine(svc.addr))
	default:
		// The cockpit's one-time sign-in link: printed, never the token.
		link := signInLink(svc.addr, svc.api.NewSignInCode())
		fmt.Fprint(stdout, signInLines(link))
		if c.mode == modeUp && !c.noOpen {
			openBrowser(home, link, getenv)
		}
	}

	// up's built-in runner leaves on its own once it retired (builtin.go).
	var retired <-chan struct{}
	if svc.retire != nil {
		retired = svc.runnerDone
	}
	select {
	case <-sig:
		// The built-in runner and its turns go on without up (builtin.go):
		// a Ctrl-C that reads as having stopped them has not.
		if say := stillRunning(svc.turnsLeftRunning()); say != "" {
			own.Print(say)
		}
	case <-retired:
		own.Printf("the built-in runner retired")
	case err := <-svc.done:
		own.Printf("stopped: %v", err)
		svc.stop()
		return 1
	}
	svc.stop()
	return 0
}

type config struct {
	listen   string
	origin   string
	hosts    []string // more names the API answers to on loopback (-host)
	home     string
	upstream *url.URL // Anthropic
	chatgpt  *url.URL // codex's ChatGPT backend
	// holdMS, when > 0, shortens the Ask hold's timeout to that many ms (its
	// ping and poll scaled down with it), so a two-process test can exercise the
	// hold's timeout without a real minute. Env only (AGENTBUS_TEST_HOLD_MS),
	// never a flag or in any help or doc, like the test upstreams above.
	holdMS int
	// startHold, test only (AGENTBUS_TEST_START_HOLD): a runner holds each
	// taken turn before its start until something is at this path.
	startHold string
	// holdCopy, test only (AGENTBUS_TEST_HOLD_COPY=1): a runner's copy made
	// file by file waits after its first file until it is stopped.
	holdCopy bool
	// cloudCode is agy's Code Assist host; nil means cloudCode above.
	cloudCode *url.URL
	// openrouter is OpenRouter's API; nil means openrouter above.
	openrouter *url.URL
	// apiKeys are the vendor APIs of access "api", by harness; a harness
	// absent here uses its own (harness.APIKey.URL).
	apiKeys map[string]*url.URL
	// providers are the providers' APIs, by name; a provider not here uses
	// its own (harness.Providers). Tests point them at fakes.
	providers map[string]*url.URL
	logf      func(string, ...any)

	// self is this program's path, which up starts its built-in runner as.
	self string

	// For runs. Nil means the process's own: os.Getenv, os.Environ and
	// exec.LookPath. Zero runGrace means the API's default.
	getenv   func(string) string
	environ  func() []string
	lookPath func(string) (string, error)
	runGrace time.Duration
	// userHome is the person's home folder on this machine: the ~ of the
	// policy's folders and of a folder typed, and where home_files come
	// from. Empty is HOME as getenv reads it, else the process's own; start
	// reads it once, and the engine and the folder side take it from here.
	userHome string
	// doneGrace, test only (AGENTBUS_TEST_DONE_GRACE_MS): how long a run
	// waits for its child to exit after its harness wrote the end of its
	// turn. Zero is run.DoneGrace.
	doneGrace time.Duration
	// timeLimit, test only (AGENTBUS_TEST_TIME_LIMIT_MS): how long a runner
	// lets a turn that has a time limit run. Zero is its own limit.
	timeLimit time.Duration
	// logMax is where logs/service.log rotates, in bytes. Zero means 10 MiB.
	logMax int64
	// noOpen: agentbus up without -open (the default), which prints the sign-in link and
	// opens no browser.
	noOpen bool
	// noReplay turns own replay off: claude's and codex's next turns use the
	// vendor's resume. The zero value, replay on, is the default.
	noReplay bool
	// For tests: how often a runner heartbeats, and how long POST
	// /api/v0/turns waits for a turn to start. Zero means the defaults.
	heartbeat, turnWait time.Duration
	// probeEvery, test only (AGENTBUS_TEST_PROBE_MS): the probe interval
	// control gives its runners. Zero is harness.ProbeEvery.
	probeEvery time.Duration
	// retryFirst, test only (AGENTBUS_TEST_RETRY_MS): the first wait before
	// a turn whose vendor could not be reached is continued, the most being
	// eight times it. Zero is queue.DefaultRetry.
	retryFirst time.Duration
	// clockSkew, test only (AGENTBUS_TEST_CLOCK_SKEW_MS): added to the
	// queue's clock, so a cross-process test moves control's time (a span
	// up was away, past a lease) without waiting it out.
	clockSkew time.Duration
	// clockSkewFile, test only (AGENTBUS_TEST_CLOCK_SKEW_FILE): the queue's
	// clock is moved on by the milliseconds this file holds as well, read at
	// every reading, so a test moves it while control runs.
	clockSkewFile string

	// mode is up (the zero value), server or runner (modes.go).
	mode string
	// spawn: up runs its built-in runner as a process of its own (the
	// command does; a test of up in this process does not). builtin marks a
	// runner as up's built-in one (builtin.go).
	spawn   bool
	builtin *builtinRunner
	// A runner's: the server's URL, the runner's name, and where its agents
	// send model calls.
	server, runnerName string
	// A runner's folders it owns (-folder), and its labels (-labels).
	folders, labels []string
}

// controlWait is how long a runner's gateway holds a model call while control's
// relay refuses the connection (gateway.SetUpstreamWait): long enough for a
// restart of control, short of the agents' own request timeouts.
const controlWait = 2 * time.Minute

// lazyDecider is the gateways' Ask-hold Decider, set on each guarded gateway
// before serving (as SetGuard is) and filled in once the runner that backs it
// is enrolled (startRunner). It satisfies gateway.Decider; the lock keeps the
// gateway's read race-free with that later write. Nil (before the runner is up)
// reads as "not yet decided", so a hold keeps holding rather than acting.
type lazyDecider struct {
	mu sync.RWMutex
	d  gateway.Decider
}

func (l *lazyDecider) set(d gateway.Decider) {
	l.mu.Lock()
	l.d = d
	l.mu.Unlock()
}

func (l *lazyDecider) Decided(ctx context.Context, turn, approval string) (bool, bool, error) {
	l.mu.RLock()
	d := l.d
	l.mu.RUnlock()
	if d == nil {
		return false, false, nil
	}
	return d.Decided(ctx, turn, approval)
}

// lazyVersions gives a turn's start (wireAgent) the version the runner's
// latest probe read of a harness's program (runner.ProgramVersion), once that
// runner is enrolled (startRunner). Before that there is no reading.
type lazyVersions struct {
	mu sync.RWMutex
	rn *runner.Runner
}

func (l *lazyVersions) set(rn *runner.Runner) {
	l.mu.Lock()
	l.rn = rn
	l.mu.Unlock()
}

func (l *lazyVersions) read(name string) string {
	l.mu.RLock()
	rn := l.rn
	l.mu.RUnlock()
	if rn == nil {
		return ""
	}
	return rn.ProgramVersion(name)
}

// lazyNotes gives own replay a running turn's notes (replay.Notes) from the
// runner that runs it, once that runner is enrolled (startRunner). Before
// that no turn runs here, so there are none.
type lazyNotes struct {
	mu sync.RWMutex
	n  replay.Notes
}

func (l *lazyNotes) set(n replay.Notes) {
	l.mu.Lock()
	l.n = n
	l.mu.Unlock()
}

func (l *lazyNotes) TakeNotes(session, turn string) []event.Added {
	l.mu.RLock()
	n := l.n
	l.mu.RUnlock()
	if n == nil {
		return nil
	}
	return n.TakeNotes(session, turn)
}

func (l *lazyNotes) ReturnNotes(session, turn string, notes []event.Added) {
	l.mu.RLock()
	n := l.n
	l.mu.RUnlock()
	if n != nil {
		n.ReturnNotes(session, turn, notes)
	}
}

func (l *lazyNotes) Refused(session, turn string) bool {
	l.mu.RLock()
	n := l.n
	l.mu.RUnlock()
	return n != nil && n.Refused(session, turn)
}

func (l *lazyNotes) GaveNotes(session, turn string, notes []event.Added) {
	l.mu.RLock()
	n := l.n
	l.mu.RUnlock()
	if n != nil {
		n.GaveNotes(session, turn, notes)
	}
}

type service struct {
	// userHome is config.userHome: the person's home folder, for the ~ of
	// what up prints.
	userHome string
	// hist is a runner's reader of its sessions' history, and replays the
	// own replays that read through it (runner/history.go). Nil hist off a
	// runner.
	hist     *runner.History
	replays  []*replay.Replayer
	addr     string // the address listened on
	shown    string // -listen with its port filled in: Go reports 0.0.0.0 as [::]
	loopback bool   // addr is 127.0.0.1 or [::1]
	srv      *http.Server
	gws      []*gateway.Gateway
	api      *api.API
	saved    *agents.Store // the saved agents, with the queue; nil in a runner
	eng      *engine.Engine
	store    *store.Store
	queue    *queue.Queue
	remote   *settings.Remote  // a runner's settings: the server's
	settings settings.Store    // the settings the built-in runner reads
	sdb      *settings.DB      // control's settings database (up, server)
	folders  *folders.Registry // the folders this machine owns (up, runner)
	blobs    *blobs.Store      // the control plane's blob store (up, server)
	blobSwp  *jobs.Sweeper     // cleans it
	jobsSrv  *jobs.Server      // the runner protocol; its finisher ends jobs (up, server)
	log      *logfile.Log      // logs/service.log
	done     chan error
	once     sync.Once
	// newKey is the first API key when this start made it, for run to show
	// once.
	newKey string
	// openSock is agentbus open's socket in the data folder (opensock.go),
	// or nil: a runner has none, nor a system with no peer check.
	openSock *openSocket

	// holdDecider is the Ask-hold Decider set on the guarded gateways before
	// serving; startRunner fills in the runner that backs it once it is up
	// (gateway/hold.go, runner/decide.go). guardedGws are those gateways, so
	// startRunner can also give them the runner's approval-id scope.
	holdDecider *lazyDecider
	// notes backs own replay's notes (lazyNotes); nil without own replay.
	notes *lazyNotes
	gate  *turnGate // the runner's gateways' turn check, set once it enrolled
	// versions backs a turn's start's reading of its program's version
	// (lazyVersions).
	versions   *lazyVersions
	guardedGws []*gateway.Gateway

	// The built-in runner, and the lease sweep: stopped before the API.
	stopRunner func()
	runnerDone chan struct{}
	// up's built-in runner (builtin.go): in this process for a test
	// (inRunner), else watched as a process of its own until up stops
	// (stopSupervise). retire is the built-in runner's own Config.Retire,
	// when it runs as that process.
	inRunner      *service
	stopSupervise func()
	retire        chan struct{}
	stopSweep     func()
	sweepDone     chan struct{}

	// stopWallSay stops up's reading of its machine's wall report
	// (wallsay.go); nil when none runs.
	stopWallSay func()
}

// start opens the store, makes the token if needed, and serves.
func start(c config) (*service, error) {
	c.listen = withPort(c.listen)
	loopback, err := checkListen(c.listen)
	if err != nil {
		return nil, err
	}
	if err := checkOrigin(c.origin); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(c.home, 0o700); err != nil {
		return nil, fmt.Errorf("data folder %s could not be made: %w", c.home, err)
	}
	// MkdirAll leaves an existing folder's mode alone, and the store holds the
	// person's conversations and tool output. Make the folder private every
	// start, so files inside it are unreachable to other users whatever their
	// own modes.
	if err := os.Chmod(c.home, 0o700); err != nil {
		return nil, fmt.Errorf("data folder %s could not be made private: %w", c.home, err)
	}
	// Control's turn keys (firstkey.go). The person's API keys are kept, by
	// hash, in the queue: the first is made below, once the queue opens. A
	// runner keeps neither: its client API takes no key, so it answers no one
	// (agents and the cockpit call control's). A key made before 0.6.15 has
	// no prefix to know it by: a start that reads it pins it, so the store
	// hides it wherever it appears. The turns token (turns_token, abq_)
	// retired in 0.6.15: no token of it works, and its file, where an older
	// build made one, is left as it is.
	// They are read or made once the store below holds the data folder, so
	// two starts on one folder never both write the file.
	var turnKeys jobs.TurnKeys
	// newKey is the first API key's value when this start made it: up shows
	// it once (run), and keeps it nowhere else in memory after.
	var newKey string
	// The settings: the policy, the instructions every turn gets and the
	// saved agents. up and server keep them in settings.db in the data
	// folder, reached only through the API. The first start of this build
	// copies the data folder into it, then imports the settings files of
	// 0.4 and before once (settings.Upgrade). A runner reads the server's,
	// through the runner protocol, so every runner follows one policy.
	var cfgStore settings.Store
	var remote *settings.Remote
	var sdb *settings.DB
	var upgraded settings.Report
	sdbHanded := false // once the service holds it, its stop closes it
	defer func() {
		if sdb != nil && !sdbHanded {
			sdb.Close()
		}
	}()
	if c.mode == modeRunner {
		remote = &settings.Remote{Server: strings.TrimSuffix(c.server, "/"), Local: c.home}
		cfgStore = remote
	} else {
		if err := moveCopiesIn(c.home); err != nil {
			return nil, err
		}
		sdb, upgraded, err = settings.Upgrade{Dir: c.home, Lock: filepath.Join(c.home, "events.db") + ".lock",
			Skip: []string{copiesDir, oldCopiesDir, "blobs"}, Agents: agents.ImportRows, Starters: agents.Starters}.Run()
		if err != nil {
			return nil, err
		}
		if upgraded.Copy != "" {
			c.logf("the data folder was copied to %s before the settings moved into %s", upgraded.Copy, settings.DBFile)
		}
		cfgStore = sdb
	}
	// The data folder's own files, which no turn may edit: a turn that could
	// would raise its own limits, or read a token.
	protect := cfgStore.Protected()
	// Control keeps the keys set in Settings there, and the token files a
	// Connect kept before 0.6.11: no turn edits them either.
	subs := subscriptionStore(c.home)
	// up's built-in runner too, which runs in up's data folder.
	if c.hasQueue() || c.builtin != nil {
		protect = append(protect, subscriptionsProtected(subs)...)
	}
	// The enrollment token adds the built-in runner of agentbus up, and no
	// other: it is made new at each start, kept in memory and never written,
	// so no other machine can hold it. Every other machine joins by agentbus
	// login, which the person approves; a runner has no token of this kind.
	var enrollToken string
	switch {
	case c.hasQueue():
		if enrollToken, err = newToken(enrollTokenPrefix); err != nil {
			return nil, err
		}
		redact.Known.Pin(enrollToken)
	case c.builtin != nil:
		// up's built-in runner: up's token, handed over at its start
		// (builtin.go). A runner that enrolled keeps its identity.
		enrollToken = c.builtin.enroll
	case c.mode == modeRunner && !signedIn(c.home):
		// Nothing is opened for a machine that never signed in.
		return nil, runner.ErrNotSignedIn
	}
	st, err := store.Open(c.storePath())
	if err != nil {
		return nil, err
	}
	if c.mode != modeRunner {
		// The turn keys are random and derive from no key (firstkey.go).
		if turnKeys, err = loadTurnKeys(c.home); err != nil {
			st.Close()
			return nil, err
		}
	}
	// The job queue, in its own file beside the record: the record knows
	// nothing about jobs. Opened after the store, which refuses a second
	// service on this folder.
	var q *queue.Queue
	var runnerJobs *jobs.Server // nil without a queue
	closeQ := func() {
		if q != nil {
			q.Close()
		}
	}
	// The saved agents live with the queue: where turns are asked for, not
	// where they run.
	var saved *agents.Store
	// The folders this machine holds: a runner's only, up's built-in one
	// included. Control, in up as in server, never opens folders.json: it
	// knows each machine's folders from that machine's report
	// (DESIGN_0_6_11 3.1a).
	var fr *folders.Registry
	var bs *blobs.Store         // the control plane's blob store (up, server)
	var blobSweep *jobs.Sweeper // and what cleans it
	// Every model.responded is priced, and every turn.started of a run's
	// session gets the run's agent and folder, before it is stored.
	// The TurnSink names this service's own machine (the folder registry's),
	// read lazily because fr opens below: a runner's. "" on control, which
	// has no machine of its own. Since 0.6.10 no gateway writes a
	// turn.started, so the sink's turn.started branch (a gateway or hook
	// session's direct workspace) is reached by no event this service makes.
	// A runner's store keeps no session's history past control's
	// confirming it (runner/history.go), so its sink reads none: a turn's
	// harness and folder come with its job.
	sinkStore := st
	if c.mode == modeRunner {
		sinkStore = nil
	}
	sink := cost.Sink{Table: cost.Default(), Next: engine.TurnSinkMachine(sinkStore, st, func() string {
		if fr != nil {
			return fr.Machine()
		}
		return ""
	})}
	// The relay's gateways, which record the runners' calls it carries.
	var relayGws []*gateway.Gateway
	if c.hasEngine() {
		if fr, err = folders.Open(filepath.Join(c.home, "folders.json")); err != nil {
			st.Close()
			return nil, err
		}
		if skew := c.clockSkew; skew > 0 {
			fr.SetClock(func() time.Time { return time.Now().Add(skew) })
		}
		workdir, old := copyDirs(c.home)
		fr.CopiesIn(append([]string{workdir}, old...)...)
		for _, f := range c.folders {
			if _, err := fr.Register(f); err != nil {
				st.Close()
				return nil, fmt.Errorf("-folder %s: %w", f, err)
			}
		}
	}
	if c.hasQueue() {
		if saved, err = agents.Open(sdb, event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(st.Owner())}, nil); err != nil {
			st.Close()
			return nil, err
		}
		var now func() time.Time
		if skew, file := c.clockSkew, c.clockSkewFile; skew > 0 || file != "" {
			now = func() time.Time { return time.Now().Add(skew + skewFrom(file)) }
		}
		if q, err = queue.Open(filepath.Join(c.home, "jobs.db"), now, ids.OwnerID(st.Owner())); err != nil {
			st.Close()
			return nil, err
		}
		// The person's first API key: made at setup, or on an upgrade the
		// token the data folder kept, so nothing breaks.
		var say string
		newKey, say, err = firstKey(c.home, q, st, time.Now())
		if err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		if say != "" {
			c.logf("%s", say)
		}
		if err := pinKeyHashes(q); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// A turn that continues one whose vendor could not be reached runs
		// on its session's agent as it is then (queue/retry.go).
		q.ReadRetryAgentWith(sessionAgentOf(st, saved))
		if c.retryFirst > 0 {
			q.SetRetry(queue.RetryPolicy{First: c.retryFirst, Most: 8 * c.retryFirst, Tries: queue.DefaultRetry.Tries})
		}
		// Turns at once moved from the settings to each machine's row
		// (0.6.11): the one step that carries a value set before, once.
		if err := carryTurnsAtOnce(sdb, q, c.logf); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// A job stored before folder references still names a path: the
		// runner that takes it registers it there (runner.folderPath), in up
		// as in server.
		// Every existing session gets a workspace.created, so a workspace's
		// folder, machine and sandbox mode have one source from the first
		// start of this build. The session's own id becomes its workspace id,
		// so its on-disk copy and checkpoints keep resolving without a rename.
		// The queue's sessions give the sandbox mode (a copy or worktree is a
		// sandbox); a session with no queue row -- hook or gateway traffic --
		// is a direct workspace. Idempotent: a migrated session is skipped.
		if sessions, err := q.Sessions(queue.DefaultTeam, 1<<30); err != nil {
			closeQ()
			st.Close()
			return nil, err
		} else {
			seeds := make([]store.WorkspaceSeed, 0, len(sessions))
			for _, w := range sessions {
				// The queue holds the authoritative folder reference and
				// machine of the session (the same SessionFolder askChecks
				// reads). No path: control knows a folder by its reference
				// and its machine's report only. The session's own events are
				// not used: for an isolated session they name the runner's
				// scratch copy path, not the folder.
				ref, machine, _, err := q.SessionFolder(queue.DefaultTeam, w.Session)
				if err != nil {
					closeQ()
					st.Close()
					return nil, err
				}
				seeds = append(seeds, store.WorkspaceSeed{
					Session:   w.Session,
					Sandbox:   w.Kind == queue.WorkspaceCopy || w.Kind == queue.WorkspaceWorktree,
					Machine:   machine,
					FolderRef: ref,
				})
			}
			if _, err := st.MigrateWorkspaces(seeds); err != nil {
				closeQ()
				st.Close()
				return nil, err
			}
		}
		// Every session from before 0.6.14 gets its agent: the agent of its
		// latest turn on one (store.MigrateSessionAgents). It writes one
		// session.agent per such session and nothing else; a second start
		// writes nothing.
		if _, err := st.MigrateSessionAgents(time.Now()); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// Then, once, a command session from before 0.6.15 (one an agent's
		// turn asked for, whose first turn ran a command) gets shell; no other
		// session is given one (store.MigrateCommandSessions, done mark
		// command_sessions).
		if _, err := st.MigrateCommandSessions(time.Now()); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// Every agent from before 0.6.15 takes the mode of its latest session,
		// and one with no session the default (agents.Store.GiveModes), once:
		// after the sessions have their agents, so each agent's sessions are
		// known. A second start changes nothing.
		if _, err := saved.GiveModes(st.LatestSessionModes); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// A workspace recorded before 0.6.6 has part of its applied state in the
		// queue's job rows only: snapshot it into the record, once, before the
		// finisher runs, so the record alone answers it (jobs.MigrateApplied).
		if _, err := jobs.MigrateApplied(st, q); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// A turn that ended before 0.6.12 kept none of its own updates'
		// changesets, so nothing kept them from the sweep: give them back
		// from the record before the first sweep (#248).
		if _, err := jobs.MigrateTurnUpdates(st, q); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		// Every file of a snapshot or of a turn's changes goes through the
		// control plane's blob store.
		if bs, err = blobs.Open(filepath.Join(c.home, "blobs")); err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		bs.Clean(time.Hour)
		blobSweep = jobs.NewSweeper(q, bs, nil) // logs once the log is open
		// Runners' model calls get their credential here: an API key set
		// in Settings, or else from this process's environment by its
		// variable's name, or the person's own subscription, connected
		// once (credentials).
		orUp := c.openrouter
		if orUp == nil {
			orUp, _ = url.Parse(openrouter)
		}
		// Each records the calls it carries in this record, as a runner's
		// own gateway does (jobs/relay.go). It records every call it
		// carries: in up too, where only other machines' runners use it,
		// since up's own gateways get the credential in this process.
		relayed := func(up jobs.Upstream, as ...adapter.Adapter) jobs.Upstream {
			for _, a := range as {
				g := gateway.New(up.URL, a, sink)
				up.Gateways = append(up.Gateways, g)
				relayGws = append(relayGws, g)
			}
			return up
		}
		relay := map[string]jobs.Upstream{
			relayAnthropic: relayed(jobs.Upstream{URL: c.upstream, Access: credentials.AccessSubscription, Harness: "claude"}, anthropic.Adapter{}),
			relayChatGPT:   relayed(jobs.Upstream{URL: c.chatgpt, Access: credentials.AccessSubscription, Harness: "codex"}, openai.Adapter{}),
			// agy's Code Assist methods only: the Google sign-in reaches
			// nothing else of that host.
			relayCloudCode: relayed(jobs.Upstream{URL: c.cloudCodeOr(), Access: credentials.AccessSubscription, Harness: "agy", Under: "v1internal:"},
				gemini.Adapter{}),
			// OpenRouter takes three API formats: each call goes to the
			// adapter that records it (jobs.gatewayFor), the Responses API's
			// to openai, Chat Completions' to chatcompletions (opencode), the
			// Messages API's to anthropic.
			relayOpenRouter: relayed(jobs.Upstream{URL: orUp, Access: credentials.AccessOpenRouter}, openai.Adapter{}, chatcompletions.Adapter{}, anthropic.Adapter{}),
		}
		// Each vendor's API, for agents on its API key set in Settings
		// (harness.Info.APIKey): their calls go to that vendor only.
		apiKeys := map[string]credentials.VendorKey{}
		for _, h := range harness.All() {
			if k := h.Info().APIKey; k != nil {
				relay[relayAPIKey(h.Info().Name)] = relayed(jobs.Upstream{URL: c.apiKeyURL(h.Info()), Access: credentials.AccessAPI, Harness: h.Info().Name}, formatAdapter(k.Format))
				apiKeys[h.Info().Name] = credentials.VendorKey{Name: k.Name, Label: k.Label, Header: k.Header}
			}
		}
		// An OpenRouter key set in Settings wins over the variable an agent
		// names. No source for access subscription: since 0.6.11 a plan
		// turn uses its tool's own login on its machine, and the relay
		// refuses a plan call it is sent, recorded (design section 6).
		creds := credentials.Plug{credentials.AccessOpenRouter: credentials.KeyFirst{Kept: subs, Env: credentials.Env{Getenv: c.getenvOr()}},
			credentials.AccessAPI: credentials.APIKeys{Kept: subs, Of: apiKeys}}
		// Each provider's Chat Completions API (harness.Providers), with its
		// key set in Settings.
		for _, p := range harness.Providers {
			relay[relayProvider(p.Name)] = relayed(jobs.Upstream{URL: c.providerURL(p), Access: p.Name}, chatcompletions.Adapter{})
			creds[p.Name] = credentials.ProviderKey{Kept: subs, Key: p.Key, Label: p.KeyLabel}
		}
		js, err := jobs.New(jobs.Config{Queue: q, TurnKeys: turnKeys, EnrollToken: enrollToken, Version: build(debug.ReadBuildInfo()).Version,
			Heartbeat: c.heartbeat, ProbeEvery: c.probeEvery, Agents: saved, Settings: cfgStore,
			Blobs: bs, Sweeper: blobSweep, Record: st, History: st, Relay: relay, Credentials: creds})
		if err != nil {
			closeQ()
			st.Close()
			return nil, err
		}
		runnerJobs = js
	}
	// The logs are opened after the store, which refuses a second service on
	// this folder, so two services never write one log.
	logs := filepath.Join(c.home, "logs")
	runLogs := filepath.Join(logs, "runs")
	if err := logfile.Dir(logs); err != nil {
		st.Close()
		closeQ()
		return nil, fmt.Errorf("log folder %s could not be made: %w", logs, err)
	}
	if err := logfile.Dir(runLogs); err != nil {
		st.Close()
		closeQ()
		return nil, fmt.Errorf("log folder %s could not be made: %w", runLogs, err)
	}
	svcLog, err := logfile.Open(filepath.Join(logs, c.logName()), c.logMax, nil)
	if err != nil {
		st.Close()
		closeQ()
		return nil, fmt.Errorf("the service log could not be opened: %w", err)
	}
	if blobSweep != nil {
		blobSweep.Logf = svcLog.Printf
	}
	if sdb != nil {
		if upgraded.Done {
			svcLog.Printf("settings.imported copy=%q files=%q", upgraded.Copy, strings.Join(upgraded.Imported, ","))
		}
		// Each settings change waits in settings.db until the record has
		// its event; those from before this start go now.
		sdb.SetSink(api.RecordSettings(st), svcLog.Printf)
	}
	if runnerJobs != nil {
		runnerJobs.Logf = svcLog.Printf
	}
	st.OnError = func(err error) {
		c.logf("an event could not be stored: %v", err)
		svcLog.Printf("store.error error=%q", err.Error())
	}
	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		svcLog.Close()
		st.Close()
		closeQ()
		return nil, listenError(c.listen, err)
	}
	addr := ln.Addr().String()
	_, port, _ := net.SplitHostPort(addr)
	if c.getenv == nil {
		c.getenv = os.Getenv
	}
	if c.environ == nil {
		c.environ = os.Environ
	}
	if c.lookPath == nil {
		c.lookPath = exec.LookPath
	}
	if c.userHome == "" {
		if c.userHome = c.getenv("HOME"); c.userHome == "" {
			c.userHome, _ = os.UserHomeDir()
		}
	}
	// Own replay: claude's, codex's and opencode's next turns start fresh, and
	// each vendor's gateway puts the earlier turn's history in front of their
	// requests.
	var claudeReplay, codexReplay, chatReplay *replay.Replayer
	// A runner reads a session's earlier turns from control's record, and
	// only the turn running now from its own store (runner/history.go):
	// own replay and the engine read through hist.
	var replaySrc replay.Source = st
	var engineHistory engine.History = st
	var hist *runner.History
	if c.mode == modeRunner {
		hist = runner.NewHistory(st)
		replaySrc, engineHistory = hist, hist
	}
	var notes *lazyNotes
	var replayBase func(string, string) (engine.ReplayPlan, error)
	if !c.noReplay {
		claudeReplay, codexReplay, chatReplay = replay.New(replaySrc), replay.NewCodex(replaySrc), replay.NewChatCompletions(replaySrc)
		// The history budget is the person's setting on control (the policy's
		// context.history_budget). A run's turn records the one it starts
		// under on its turn.started, and own replay keeps to that record;
		// this read, from control's database or on a runner from the server
		// (settings.Remote), is only for a turn that recorded none.
		budget := settings.BudgetOf(cfgStore)
		// A running turn's notes come from the runner that runs it
		// (runner/notes.go), and own replay adds them to its next
		// main-thread call (replay/notes.go).
		notes = &lazyNotes{}
		for _, r := range []*replay.Replayer{claudeReplay, codexReplay, chatReplay} {
			r.SetBudget(budget)
			r.SetNotes(notes)
		}
		replayBase = func(agent, session string) (engine.ReplayPlan, error) {
			// Each harness names the history format own replay uses for it.
			r := claudeReplay
			if h, ok := harness.Get(agent); ok {
				switch h.Info().Replay {
				case harness.FormatOpenAI:
					r = codexReplay
				case harness.FormatChatCompletions:
					r = chatReplay
				}
			}
			return replayPlan(r.Base(session))
		}
	}
	baseURL := "http://" + agentAddr(ln.Addr())
	// The engine starts each turn's agent, on this machine. Only a runner
	// calls it, for the jobs it takes from the queue: the built-in one of up,
	// or this process's own in runner mode. A server runs no turns.
	var eng *engine.Engine
	// The runner's gateways' turn check, and the agents' names it was given:
	// set once the runner enrolled (startRunner).
	gate := &turnGate{}
	// What that runner's probe last read of each agent's program.
	versions := &lazyVersions{}
	if c.hasEngine() {
		// A turn on another harness than its session's latest names the
		// earlier turns' agents by their saved names, where this process
		// keeps them.
		// A runner keeps no saved agents: it names them as control did with
		// the turn's start (runner.AgentName), once it enrolled.
		agentName := func(id string) string {
			gate.mu.RLock()
			rn := gate.rn
			gate.mu.RUnlock()
			if rn == nil {
				return ""
			}
			return rn.AgentName(id)
		}
		if saved != nil {
			agentName = func(id string) string {
				a, err := saved.Get(ids.AgentID(id))
				if err != nil {
					return ""
				}
				return a.Name
			}
		}
		// Runner profiles (his call, 2026-11-23). A compute runner (joined for
		// work, holds no secrets) runs each session in a clean home of its own.
		// agentbus up is the PERSONAL runner: its ordinary sessions run in the
		// person's real home, so their setup (CLAUDE.md, hooks, plugins, aws,
		// ssh, gitconfig) comes along (Config.Personal). The clean home dir is
		// still made, because a personal turn that needs one — a whole-process
		// wall (a legacy toggle), a harness whose relay writes a home file, or a
		// continuation of a session that already has a clean home — still uses
		// it (run/run.go decides per turn).
		homes, err := turnFolders(c.home, svcLog.Printf)
		if err != nil {
			ln.Close()
			svcLog.Close()
			st.Close()
			closeQ()
			return nil, err
		}
		// Every walled turn runs in a wall (package wall) that writes only its
		// own folders and each agent CLI's state, and hides this data folder
		// whole. What a turn uses (its copy, temp, cache, home, the API
		// client) is in the copies folder, where it reads only its own. The
		// person's folders (folders.json) are on no list: they are shown,
		// and the allow-list refuses them as it refuses all else.
		wallFolders := func() (own []string, data string) {
			workdir, _ := copyDirs(c.home)
			return []string{workdir}, c.home
		}
		eng, err = engine.New(engine.Config{Store: st, History: engineHistory, BaseURL: baseURL, UserHome: c.userHome, ReplayBase: replayBase, AgentName: agentName, Homes: homes, HomesMade: filepath.Join(c.home, homesMadeDir), Personal: c.builtin != nil,
			Wall: copyWall(c.lookPath), WallEnv: wall.Environ, WallPath: wall.MachinePath(), WallFolders: wallFolders, WallWritable: wallWritable, WallRefused: wallRefused, WallFiles: filepath.Join(c.home, wallFilesDir),
			KeychainHas: engine.KeychainHas, Settings: cfgStore, Protect: protect, Wire: runWire(c.getenv, c.environ, c.lookPath, versions.read), RunGrace: c.runGrace, DoneGrace: c.doneGrace, Logf: svcLog.Printf,
			RunLog: func(session string, data []byte) {
				// The session id is the service's own hex, so it is a plain
				// file name.
				if err := logfile.AppendTail(filepath.Join(runLogs, session+".log"), data, engine.RunOutputMax); err != nil {
					svcLog.Printf("runlog.error session=%s", session)
				}
			}})
		if err != nil {
			ln.Close()
			svcLog.Close()
			st.Close()
			closeQ()
			return nil, err
		}
	}
	// The tool registry's overlay lives with the other control-plane files:
	// the added and removed tools, never the built-in ones. A runner serves
	// the built-in tools from code and keeps no overlay.
	var toolReg *toolreg.Registry
	if c.mode != modeRunner {
		if toolReg, err = toolreg.Open(filepath.Join(c.home, settings.ToolsFile)); err != nil {
			ln.Close()
			svcLog.Close()
			st.Close()
			closeQ()
			return nil, err
		}
	}
	var keys api.KeyStore
	if q != nil {
		keys = q
	}
	acfg := api.Config{Store: st, Keys: keys, Port: port, AnyHost: !loopback,
		BaseURL: baseURL, Origin: c.origin, Hosts: c.hosts, Getenv: c.getenvOr(), Build: build(debug.ReadBuildInfo()),
		Queue: q, Jobs: runnerJobs, Engine: eng, TurnWait: c.turnWait, Agents: saved, Settings: cfgStore,
		Tools: toolReg, Logf: svcLog.Printf}
	if q != nil {
		acfg.Subscriptions = subs
		acfg.Models = modelSources(c, subs)
	}
	var relayHandler http.Handler
	if runnerJobs != nil {
		acfg.RunnerTokens, relayHandler = runnerJobs.TurnGrant, runnerJobs.Relay()
	}
	a, err := api.New(acfg)
	if err != nil {
		ln.Close()
		svcLog.Close()
		st.Close()
		closeQ()
		return nil, err
	}
	// Control's record serves search (GET /api/v0/sessions/{id}/search): its
	// index fills in the background, and the store stops it on Close.
	if c.mode != modeRunner {
		st.StartSearchIndex(svcLog.Printf)
	}
	anthURL, chatURL, orURL, ccURL := c.upstream, c.chatgpt, c.openrouter, c.cloudCodeOr()
	if orURL == nil {
		orURL, _ = url.Parse(openrouter)
	}
	// A runner that holds no secret — agentbus up's built-in one too — sends
	// each call to the relay, which adds the credential and records the call
	// in control's record (jobs/relay.go), and names each call's exchange to
	// the relay. The relay is control's: the server for a runner on another
	// machine, and up for its built-in runner, a process of its own on this
	// machine (builtin.go). One gateway path, so what works in up works across
	// machines.
	relayBase := ""
	if c.noSecrets() {
		relayBase = strings.TrimSuffix(c.server, "/")
	}
	// A turn on its tool's own login sends its calls to the vendor itself,
	// on the tool's own login on this machine, never to control's relay
	// (gateway/own.go): these are the vendors' own addresses.
	ownAnth, ownChat, ownCC := anthURL, chatURL, ccURL
	if relayBase != "" {
		srv := relayBase + jobs.RelayPrefix
		anthURL, orURL = mustParse(srv+relayAnthropic), mustParse(srv+relayOpenRouter)
		chatURL, ccURL = mustParse(srv+relayChatGPT), mustParse(srv+relayCloudCode)
	}
	// A runner, with a record of its own, keeps each full call and leaves out
	// what the relay records when it forwards (runner/record.go).
	var gwSink event.Sink = sink
	anth := gateway.New(anthURL, anthropic.Adapter{}, gwSink)
	oai := gateway.New(chatURL, openai.Adapter{}, gwSink)
	// agy's Code Assist calls, on its own Google login on this machine
	// (a turn on its tool's own login, gateway/own.go).
	gem := gateway.New(ccURL, gemini.Adapter{}, gwSink)
	gws := []*gateway.Gateway{anth, oai, gem}
	// An OpenRouter agent's calls, under /openrouter of its base URL: one
	// gateway per API format, all to OpenRouter.
	orAnth := gateway.New(orURL, anthropic.Adapter{}, gwSink)
	orOAI := gateway.New(orURL, openai.Adapter{}, gwSink)
	orChat := gateway.New(orURL, chatcompletions.Adapter{}, gwSink)
	orAnth.SetPrefix(openRouterPrefix)
	orOAI.SetPrefix(openRouterPrefix)
	orChat.SetPrefix(openRouterPrefix)
	gws = append(gws, orAnth, orOAI, orChat)
	// An agent on its vendor's API key, under /key/<harness> of its base
	// URL: to the vendor's API, or, on a runner that holds no secret, to
	// control's relay, which adds the key set in Settings.
	keyed := map[string]http.Handler{}
	for _, h := range harness.All() {
		k := h.Info().APIKey
		if k == nil {
			continue
		}
		u := c.apiKeyURL(h.Info())
		if relayBase != "" {
			u = mustParse(relayBase + jobs.RelayPrefix + relayAPIKey(h.Info().Name))
		}
		g := gateway.New(u, formatAdapter(k.Format), gwSink)
		g.SetPrefix(apiKeyPrefix(h.Info().Name))
		gws = append(gws, g)
		keyed[apiKeyPrefix(h.Info().Name)] = g
		if claudeReplay != nil {
			switch k.Format {
			case harness.FormatAnthropic:
				g.SetRewriter(claudeReplay)
			case harness.FormatOpenAI:
				g.SetRewriter(codexReplay)
			}
		}
	}
	// An agent on a provider (harness.Providers), under /p/<name> of its
	// base URL: to control's relay, which adds the provider's key. A
	// provider agent runs only where there is one (runWire).
	for _, p := range harness.Providers {
		u := c.providerURL(p)
		if relayBase != "" {
			u = mustParse(relayBase + jobs.RelayPrefix + relayProvider(p.Name))
		}
		g := gateway.New(u, chatcompletions.Adapter{}, gwSink)
		g.SetPrefix(harness.ProviderPrefix(p.Name))
		gws = append(gws, g)
		keyed[harness.ProviderPrefix(p.Name)] = g
		if chatReplay != nil {
			g.SetRewriter(chatReplay)
		}
	}
	// A turn's run.ended waits for the gateway to write all of the
	// turn's calls: their events and replies are written off the reply's
	// path and can land after the child has exited.
	if eng != nil {
		eng.SetSettle(func(session, turn string) bool {
			// The agent has ended: no call of its turn goes to the vendor
			// on the tool's own login from here, and the settle below waits
			// for every call that was let through (runner.CloseOwnLogin).
			gate.closeOwnLogin(session, turn)
			settled := true
			for _, g := range gws {
				if !g.Settle(session, turn, settleTimeout) {
					svcLog.Printf("settle.unconfirmed session=%s turn=%s", session, turn)
					settled = false
				}
			}
			return settled
		})
	}
	// Every model request's body is kept as pieces, for a call's context
	// view, and every reply an adapter can rebuild, for own replay.
	keep := keeper{st: st, logf: svcLog.Printf}
	for _, g := range relayGws {
		g.KeepBodies(keep)
		g.SetLog(svcLog.Printf)
	}
	// holdDecider backs every guarded gateway's Ask hold; startRunner fills in
	// the runner that polls control for the decision (H1).
	holdDecider := &lazyDecider{}
	var guardedGws []*gateway.Gateway
	// Only the three gateways a plan turn's agent calls take a turn on its
	// tool's own login; a key's gateways send every call to control's relay.
	if relayBase != "" {
		anth.SetOwnLogin(ownAnth)
		oai.SetOwnLogin(ownChat)
		gem.SetOwnLogin(ownCC)
	}
	for _, g := range gws {
		g.KeepBodies(keep)
		g.SetLog(svcLog.Printf)
		if relayBase != "" {
			g.SendExchange()
			// Control restarting (an upgrade of agentbus up) refuses the
			// connection for a few seconds: the call waits for it.
			g.SetUpstreamWait(controlWait)
		}
		// A runner checks each call's turn at its gateway's entrance, before it
		// is processed or recorded (turnGate), and sends it to control's relay,
		// which credentials it.
		if relayBase != "" {
			g.SetCredential(gate.credential())
		}
		// The command rules of permissions.toml (allow, ask, forbid), applied
		// to each run turn's replies: refuse, hold for a person, or run. A
		// command on none of the lists is held for a person.
		if eng != nil {
			g.SetGuard(eng)
			// A held Ask reply (H1) learns its decision from control's record
			// through the decider; startRunner fills in the runner that polls it,
			// so without a runner a guarded gateway refuses Ask inline, as before.
			g.SetDecider(holdDecider)
			guardedGws = append(guardedGws, g)
			if c.holdMS > 0 {
				// Test only: shorten the hold so its timeout path is quick. Ping
				// and poll scale down with it, keeping their order (poll < ping <
				// timeout).
				t := time.Duration(c.holdMS) * time.Millisecond
				g.SetHoldTiming(t, t/3, t/20)
			}
		}
	}
	if claudeReplay != nil {
		anth.SetRewriter(claudeReplay)
		orAnth.SetRewriter(claudeReplay)
		oai.SetRewriter(codexReplay)
		orOAI.SetRewriter(codexReplay)
		orChat.SetRewriter(chatReplay)
	}
	host, _, _ := net.SplitHostPort(c.listen)
	s := &service{userHome: c.userHome, hist: hist, replays: []*replay.Replayer{claudeReplay, codexReplay, chatReplay}, addr: addr, shown: net.JoinHostPort(host, port), loopback: loopback, gws: append(gws, relayGws...), api: a, eng: eng, store: st, blobs: bs, blobSwp: blobSweep, jobsSrv: runnerJobs,
		queue: q, saved: saved, remote: remote, settings: cfgStore, sdb: sdb, folders: fr, log: svcLog, holdDecider: holdDecider, notes: notes, gate: gate, versions: versions, guardedGws: guardedGws, done: make(chan error, 1),
		newKey: newKey}
	sdbHanded = true
	routed := vendors{anthropic: anth, openai: oai, openrouterAnth: orAnth, openrouterResps: orOAI, openrouterChat: orChat, gemini: handler(gem), keyed: keyed, relay: relayHandler}
	if c.hasQueue() {
		// Control (up and server) serves no model path. Every agent calls
		// the gateway of its runner (up's built-in one is a process of its
		// own, builtin.go), which relays to control, and the relay takes a
		// call only with the stand-in of a turn running now. A call pointed
		// at control by hand, which carries none, is answered 404 and
		// recorded nowhere: one gateway path for both modes.
		routed = vendors{relay: relayHandler}
	}
	if q != nil {
		// up and server: the cockpit at /. A runner's own service is for
		// its agents only.
		routed.cockpit = cockpitFiles
	}
	s.srv = &http.Server{
		Handler:           logRequests(svcLog, route(a, routed, !loopback)),
		ReadHeaderTimeout: 10 * time.Second,
		ErrorLog:          log.New(io.Discard, "", 0),
	}
	svcLog.Printf("service.start mode=%s listen=%s pid=%d", c.modeName(), addr, os.Getpid())
	// While control was not running no runner could heartbeat: every attempt
	// gets a lease from now (control alone decides an attempt's end,
	// runner/lease.go). Here, once the address is held and before anything is
	// served or swept, so no call can find a lease run out before it is
	// renewed.
	if q != nil {
		if _, err := q.RenewLeases(jobs.Lease); err != nil {
			ln.Close()
			s.stop()
			return nil, err
		}
		// And while it runs: a machine that sleeps, or a control that stalls,
		// is control away too.
		q.ExtendLeasesWhenAway(jobs.Lease)
	}
	go func() { s.done <- s.srv.Serve(ln) }()
	if q != nil {
		// The session list's first fold reads the whole record (0.3 s at
		// 41,000 events); made now, the cockpit's first list after a start
		// reads from it like every later one (store/snapshotfold.go).
		go func() { _, _ = st.Snapshot() }()
		// A delivered result names the saved agent that did the work.
		name := func(id string) string {
			if saved == nil {
				return ""
			}
			a, err := saved.Get(ids.AgentID(id))
			if err != nil {
				return ""
			}
			return a.Name
		}
		s.sweep(svcLog, name)
	}
	// The runner takes jobs through the runner protocol over HTTP: the
	// built-in one of up, a process of its own, from this service on
	// loopback, as a runner on another machine does from its server.
	switch {
	case c.mode == modeRunner:
		err = s.startRunner(c, strings.TrimSuffix(c.server, "/"), enrollToken, svcLog)
	case c.mode == modeUp:
		err = s.startBuiltin(c, baseURL, enrollToken)
	}
	if err != nil {
		s.stop()
		return nil, err
	}
	return s, nil
}

// replayPlan is the engine's plan for a replayer's Base answer. A session
// replay cannot continue says why, and whether that turn's history can never
// be rebuilt (replay.ErrUnusable) rather than not stored yet.
func replayPlan(p replay.Plan, err error) (engine.ReplayPlan, error) {
	var no *replay.NoBase
	if errors.As(err, &no) {
		return engine.ReplayPlan{Refused: no.Why, Lost: no.Turn, Unusable: errors.Is(err, replay.ErrUnusable)}, nil
	}
	if err != nil {
		return engine.ReplayPlan{}, err
	}
	return engine.ReplayPlan{Turn: p.Turn, Failed: p.Failed, FailedTurn: p.FailedTurn}, nil
}

// sweep settles expired leases, and delivers the results of asked work, every
// second until the service stops.
func (s *service) sweep(svcLog *logfile.Log, name func(string) string) {
	stop := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	s.stopSweep = sync.OnceFunc(func() { close(stop); cancel() })
	s.sweepDone = make(chan struct{})
	// The blob store: blobs no snapshot or changeset of an open session
	// reaches (jobs.Sweeper).
	// The sweeps that run beside the queue's, each on its own clock.
	var beside sync.WaitGroup
	// Control's one finisher: it alone writes each saved finish's outcome
	// and then ends its job (jobs/finisher.go). It runs until the runner
	// has stopped, since the runner finishes its jobs through the API.
	if s.jobsSrv != nil {
		beside.Add(1)
		go func() {
			defer beside.Done()
			s.jobsSrv.RunFinisher(stop)
		}()
	}
	if s.blobSwp != nil {
		beside.Add(1)
		go func() { defer beside.Done(); s.blobSwp.Run(ctx) }()
	}
	// The built-in ons: a sandbox workspace whose work was applied or discarded
	// gets a put-away, queued to run once it has been quiet ([workspaces]
	// put_away_after_minutes). Registered once by key; a new one reads the
	// record from now on, so an upgrade does not queue one for every apply ever
	// recorded.
	if s.store != nil {
		for _, kind := range queue.RecordEvents {
			if _, err := s.queue.RegisterRecordOn(queue.DefaultTeam, kind, queue.Action{Queue: queue.KindPutAway}, "builtin/put_away/"+kind, s.store.Last()); err != nil {
				svcLog.Printf("queue.builtin_on_failed event=%s", kind)
			}
		}
	}
	go func() {
		defer close(s.sweepDone)
		defer beside.Wait()
		t := time.NewTicker(time.Second)
		defer t.Stop()
		var presence jobs.Presence
		var endedCursor *queue.Job // walks ended turn jobs for RecordTurnEnds
		var lost jobs.LostCloser   // reads the turns lost since it last looked
		tick := 0
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				if n, err := s.queue.Sweep(); err != nil {
					svcLog.Printf("queue.sweep_failed")
				} else if n > 0 {
					svcLog.Printf("queue.leases_expired n=%d", n)
				}
				// A remote turn whose runner was lost: its hold in the
				// record is closed, so the session takes its next turn.
				if n, err := lost.Close(s.queue, s.store, time.Now().UTC()); err != nil {
					svcLog.Printf("record.close_lost_failed")
				} else if n > 0 {
					svcLog.Printf("record.lost_turns_closed n=%d", n)
				}
				// An apply whose runner was lost: its turn.applied, which
				// no finish wrote.
				if n, err := jobs.CloseLostApplies(s.queue, s.store); err != nil {
					svcLog.Printf("record.lost_applies_failed")
				} else if n > 0 {
					svcLog.Printf("record.lost_applies_closed n=%d", n)
				}
				// A runner that stopped answering, or came back.
				if tick++; tick%10 == 0 {
					gone, back, err := presence.Check(s.queue, time.Now().UTC())
					if err != nil {
						svcLog.Printf("queue.runners_failed")
					}
					for _, r := range gone {
						svcLog.Printf("runner.gone id=%s name=%q seen=%s", r.ID, r.Name, r.Seen.Format(time.RFC3339))
						if _, _, err := s.store.Append(event.Event{ID: queue.NewID("evt_"), Kind: event.RunnerGone, Time: time.Now().UTC(), Runner: r.ID}); err != nil {
							svcLog.Printf("store.error what=%s", event.RunnerGone)
						}
					}
					for _, r := range back {
						svcLog.Printf("runner.back id=%s name=%q", r.ID, r.Name)
					}
				}
				// Record that each ended turn job ended, AFTER the steps above
				// that end jobs (Sweep expires leases; CloseLost writes a lost
				// turn's run.ended) and BEFORE FireOns, so a turn ended
				// this tick has its turn.ended in the record — after its
				// run.ended — and is delivered this tick. Idempotent by
				// job id; the finisher also writes it on its own path.
				if n, last, err := jobs.RecordTurnEnds(s.queue, s.store, endedCursor, time.Now().Add(-jobs.TurnEndedGrace), 200); err != nil {
					svcLog.Printf("record.turn_ends_failed")
				} else {
					endedCursor = last
					if n > 0 {
						svcLog.Printf("record.turn_ends n=%d", n)
					}
				}
				// An on that matured: asked work that ended delivers its
				// result as the asking session's next turn (queue/on.go,
				// FireOns), the generalisation of the old Deliver.
				// TODO(B13): jobs stored before an upgrade to this build hold
				// their provenance under links.asker, which this build no longer
				// reads: (1) asked work that ended but was not delivered gets no
				// on row, so FireOns never delivers it; (2) the asked-work caps
				// (countAsked) now count links.chain.by, so pre-upgrade jobs are
				// not counted and the per-turn and per-tree limits reset until
				// those jobs drain. A one-time startup migration (register an on
				// for each undelivered asked job, and backfill chain.by/by_session
				// from asker) would close both; for this dev milestone the store
				// is drained before upgrade instead.
				deliverTo := func(session string) (queue.DeliverTo, bool, error) {
					ws, found, err := s.store.WorkspaceOf(ids.SessionID(session))
					if err != nil || !found {
						return queue.DeliverTo{}, false, err
					}
					w, ok, err := s.store.Workspace(ws)
					if err != nil || !ok {
						return queue.DeliverTo{}, false, err
					}
					return queue.DeliverTo{Workspace: w.ID, FolderRef: w.FolderRef, Folders: api.Places(w), Machine: w.Machine, Isolate: w.Sandbox, Mode: api.ModeOf(w), Fork: api.ForkOf(w), Asked: w.Asked}, true, nil
				}
				if n, err := s.queue.FireOns(queue.DefaultTeam, s.store.Ended, deliverTo, name, s.deliveredAgent); err != nil {
					svcLog.Printf("queue.fire_ons_failed")
				} else if n > 0 {
					svcLog.Printf("queue.results_delivered n=%d", n)
				}
				// An on over a session: each of its turns that ended since
				// the on's cursor delivers its reply (queue/watchon.go).
				if n, err := s.queue.FireWatchOns(queue.DefaultTeam, s.recordEvents, deliverTo, name, s.deliveredAgent); err != nil {
					svcLog.Printf("queue.fire_watch_ons_failed")
				} else if n > 0 {
					svcLog.Printf("queue.results_delivered n=%d", n)
				}
				// An on over the record: an event of its kind recorded since
				// its cursor queues its job (queue/recordon.go), such as the
				// put-away of a workspace whose work is settled.
				if n, err := s.queue.FireRecordOns(queue.DefaultTeam, s.recordEvents, s.workspacePlace, s.jobDelay); err != nil {
					svcLog.Printf("queue.fire_record_ons_failed")
				} else if n > 0 {
					svcLog.Printf("queue.put_aways_queued n=%d", n)
				}
			}
		}
	}()
}

// startRunner enrolls the built-in runner and starts it, holding this
// machine's folders: it makes each session's copy from its folder and does
// the folders' jobs (applies, typed folders) itself, so one program runs on
// the machine. Every runner, up's built-in one too (a process of its own,
// builtin.go), keeps its own blob store (blob-cache/), with control's behind
// it, and sends control only what it lacks, over HTTP.
func (s *service) startRunner(c config, self, enrollToken string, svcLog *logfile.Log) error {
	name := c.runnerName
	if name == "" {
		name, _ = os.Hostname()
	}
	if name == "" {
		name = "built-in"
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	fail := func(err error) error {
		cancel()
		wg.Wait()
		return err
	}
	workdir, oldWorkdirs := copyDirs(c.home)
	useOwnGit(c.logf, svcLog.Printf)
	var saidSocketsClosed atomic.Bool
	cfg := runner.Config{Queue: self, EnrollToken: enrollToken, Name: name,
		Version: build(debug.ReadBuildInfo()).Version,
		Engine:  s.eng, Store: s.store, Logf: svcLog.Printf, Labels: c.labels,
		LookPath: c.lookPath, Environ: c.environ,
		Wall: func(ctx context.Context) wall.Result {
			w := probeWall(ctx, c.lookPath, c.environ())
			// Said once: where the person started the runner, and in its
			// log. The shape of each turn's wall is the runner's to read off
			// this result (runner, wallReading), never kept here.
			if w.NoSockets && !saidSocketsClosed.Swap(true) {
				c.logf("%s", wall.SocketsClosed)
				svcLog.Printf("runner.wall sockets=closed")
			}
			return w
		},
		Workdir: workdir, OldWorkdirs: oldWorkdirs, StateFile: filepath.Join(c.home, runnerState), Settings: s.settings,
		Forward: true, NoSecrets: c.noSecrets(), StartHold: c.startHold, HoldCopy: c.holdCopy, TimeLimit: c.timeLimit,
		Finishes: filepath.Join(c.home, finishesDir), Outbox: filepath.Join(c.home, outboxDir),
		Settled: func(session, turn string) bool {
			for _, g := range s.gws {
				if !g.Settle(session, turn, 0) {
					return false
				}
			}
			return true
		}}
	if c.builtin != nil && c.builtin.process {
		retire := make(chan struct{})
		cfg.Retire, s.retire = retire, retire
	}
	// The runner's own store, which its folder side shares: one handle, so
	// its sweep and the folder side's touches share one lock.
	store, err := blobs.Open(filepath.Join(c.home, cacheDir))
	if err != nil {
		return fail(err)
	}
	fs := folderSide(c.home, s.folders, store)
	cfg.Folders, cfg.FolderSide, cfg.Lender = s.folders, connector.Jobs{Connector: fs, Home: c.userHome}, fs
	rn, err := runner.Enroll(ctx, cfg)
	if err != nil {
		return fail(fmt.Errorf("the runner could not enroll with %s: %w", self, err))
	}
	// Now the guarded gateways can hold an Ask: the runner polls control for the
	// decision, scoped to its own attempt (runner/decide.go, jobs/decision.go),
	// and scopes each raised approval id to the attempt that raised it.
	if s.holdDecider != nil {
		s.holdDecider.set(rn.Decider())
	}
	if s.hist != nil {
		s.hist.Use(rn)
		for _, rp := range s.replays {
			if rp != nil {
				s.hist.OnDone(rp.Forget)
			}
		}
	}
	if s.gate != nil {
		s.gate.set(rn)
	}
	if s.notes != nil {
		s.notes.set(rn)
	}
	if s.versions != nil {
		s.versions.set(rn)
	}
	for _, g := range s.guardedGws {
		g.SetApprovalScope(rn.ScopeApproval)
	}
	redact.Known.Pin(rn.Token())
	client := blobClient(self, rn.Token())
	fs.Remote = client
	rn.UseBlobs(blobs.Local{Store: store, From: client}, client)
	go sweepCache(ctx, store, svcLog.Printf)
	if s.remote != nil {
		s.remote.Enrolled(rn.ID(), rn.Token())
	}
	svcLog.Printf("runner.start id=%s machine=%s folders=%d", rn.ID(), s.folders.Machine(), len(s.folders.List(queue.MaxFolders)))
	if s.retire != nil {
		go s.watchRetire(c, rn.Agents, rn.Busy, rn.Away, s.retire)
	}
	s.stopRunner = cancel
	s.runnerDone = make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		rn.Run(ctx)
	}()
	go func() {
		wg.Wait()
		close(s.runnerDone)
	}()
	return nil
}

// recordEvents reads the record's events of kind past after, for an on over
// the record (queue.RecordReader).
func (s *service) recordEvents(kind string, after int64, limit int) ([]queue.RecordEvent, error) {
	evs, err := s.store.EventsOfKind(kind, after, limit)
	if err != nil {
		return nil, err
	}
	out := make([]queue.RecordEvent, len(evs))
	for i, e := range evs {
		out[i] = queue.RecordEvent{ID: e.ID, Seq: e.Seq, Time: e.Time, Workspace: e.Workspace, Turn: e.Turn, Session: e.Session}
	}
	return out, nil
}

// workspacePlace is where workspace ws is, from the record: its machine and
// whether it has a copy of its own, for the job an on over the record queues.
func (s *service) workspacePlace(ws string) (queue.DeliverTo, bool, error) {
	w, ok, err := s.store.Workspace(ids.WorkspaceID(ws))
	if err != nil || !ok {
		return queue.DeliverTo{}, false, err
	}
	return queue.DeliverTo{Workspace: w.ID, FolderRef: w.FolderRef, Folders: api.Places(w), Machine: w.Machine, Isolate: w.Sandbox, Mode: api.ModeOf(w), Fork: api.ForkOf(w), Asked: w.Asked}, true, nil
}

// jobDelay is how long a job an on over the record queues waits before a
// runner may take it: for a put-away, the quiet time of the settings. false is
// off. A policy that cannot be read is off, so nothing is put away on a guess.
func (s *service) jobDelay(kind string) (time.Duration, bool) {
	if kind != queue.KindPutAway || s.settings == nil {
		return 0, false
	}
	p, _, err := s.settings.Policy()
	if err != nil {
		return 0, false
	}
	return p.PutAwayAfter()
}

// deliveredAgent is the agent a delivered result's turn runs on
// (sessionAgentOf).
func (s *service) deliveredAgent(session ids.SessionID, asking queue.Spec) (queue.Spec, string, error) {
	return sessionAgentOf(s.store, s.saved)(session, asking)
}

// sessionAgentOf reads the agent a turn control makes in a session runs on
// (a delivered result, a turn that continues one whose vendor could not be
// reached): the session's agent, as it is now, as every turn of a session
// runs on it. A session with none takes the asking turn's saved agent (or
// its harness, for a turn that named one by harness), and it becomes the
// session's, as a person's first turn names it. A removed one says so; a
// record that cannot be read is an error.
func sessionAgentOf(st *store.Store, saved *agents.Store) queue.AgentOf {
	return func(session ids.SessionID, asking queue.Spec) (queue.Spec, string, error) {
		if saved == nil {
			return asking, "", nil
		}
		id := asking.AgentID
		if id == "" {
			id = ids.AgentID(asking.Harness)
		}
		bound, found, err := st.SessionAgent(session)
		if err != nil {
			return queue.Spec{}, "", err
		}
		if found {
			id = bound
		}
		ag, err := saved.Resolve(id)
		switch {
		case errors.Is(err, agents.ErrRemoved):
			return queue.Spec{}, "the session's agent " + strconv.Quote(string(id)) + " was removed, so the result was not delivered", nil
		case err != nil:
			return queue.Spec{}, "the session's agent " + strconv.Quote(string(id)) + " is not a saved agent, so the result was not delivered", nil
		}
		// A session takes no agent its workspace gives more room than its mode
		// (queue.ModeRefusal): asking carries the session's workspace, so the
		// refusal comes before the binding, as on POST /api/v0/turns. A bound
		// session's agent is held to it where its turn is made.
		where := asking
		where.AgentID, where.AgentMode = ag.ID, ag.Mode
		if why := queue.ModeRefusal(queue.KindTurn, where); !found && why != "" {
			return queue.Spec{}, why, nil
		}
		// A command line is no agent's and gives the session none; deliver
		// refuses it (noAgentToHear).
		if h, ok := harness.Get(ag.Harness); !found && ok && !h.Info().NoModel {
			if bound, err = st.SetSessionAgent(session, id, ag.Harness, time.Now()); err != nil {
				return queue.Spec{}, "", err
			}
			if bound != id {
				// Another turn named the session's agent first: run on it.
				return sessionAgentOf(st, saved)(session, asking)
			}
		}
		return queue.Spec{Harness: ag.Harness, AgentID: ag.ID, Access: ag.Access, KeyEnv: ag.KeyEnv, AgentModel: ag.Model, AgentMode: ag.Mode}, "", nil
	}
}

// The relay's names for the vendors it adds credentials for: under
// jobs.RelayPrefix of the server.
const (
	relayAnthropic  = "anthropic"
	relayChatGPT    = "chatgpt"
	relayCloudCode  = "cloudcode"
	relayOpenRouter = "openrouter"
)

// modelSources are where control reads the lists of models
// (api.ModelSources): OpenRouter's list-models call with the OpenRouter key,
// each vendor's list-models call with its API key set in Settings, and agy's
// own listing on an API key, in a clean home with no call (keyModelLister).
// A plan's models come from the runners' reports, or the entry's fixed list:
// control runs no CLI for them since 0.6.11.
func modelSources(c config, subs *credentials.Subscriptions) *api.ModelSources {
	apiBase := map[string]string{}
	for _, h := range harness.All() {
		if k := h.Info().APIKey; k != nil {
			apiBase[k.Name] = c.apiKeyURL(h.Info()).String()
		}
	}
	or := c.openrouter
	if or == nil {
		or = mustParse(openrouter)
	}
	return &api.ModelSources{Cache: &models.Cache{}, Client: &http.Client{Timeout: 20 * time.Second},
		OpenRouterBase: or.String(), KeyListed: keyModelLister(c),
		// The key an OpenRouter agent would get: set in Settings, or else
		// the default variable's, where control runs.
		OpenRouterKey: func() string {
			if k, err := subs.Key(credentials.AccessOpenRouter); err == nil {
				return k
			}
			return c.getenvOr()(agents.DefaultKeyEnv)
		},
		APIBase: apiBase,
		// A vendor's API key: only ever the one set in Settings.
		APIKey: func(name string) string {
			k, _ := subs.Key(name)
			return k
		}}
}

// relayProvider is the relay's name for the provider named name.
func relayProvider(name string) string { return "p-" + name }

// providerURL is where a provider's calls go: c.providers's entry for it, or
// the provider's own API.
func (c config) providerURL(p harness.Provider) *url.URL {
	if u := c.providers[p.Name]; u != nil {
		return u
	}
	return mustParse(p.URL)
}

// relayAPIKey is the relay's name for the vendor API of harness's access
// "api".
func relayAPIKey(harness string) string { return "key-" + harness }

// apiKeyPrefix is the path under a turn's base URL that the service forwards
// to the vendor API of harness's access "api" (harness.Info.APIKey).
func apiKeyPrefix(harness string) string { return "/key/" + harness }

// apiKeyURL is where the calls of info's access "api" go: c.apiKeys's entry
// for it, or the vendor's own API.
func (c config) apiKeyURL(info harness.Info) *url.URL {
	if u := c.apiKeys[info.Name]; u != nil {
		return u
	}
	return mustParse(info.APIKey.URL)
}

// formatAdapter is the adapter that reads calls of an API format.
func formatAdapter(format string) adapter.Adapter {
	switch format {
	case harness.FormatOpenAI:
		return openai.Adapter{}
	case harness.FormatGemini:
		return gemini.Adapter{}
	default:
		return anthropic.Adapter{}
	}
}

// cloudCodeOr is c.cloudCode, or agy's own Code Assist host.
func (c config) cloudCodeOr() *url.URL {
	if c.cloudCode != nil {
		return c.cloudCode
	}
	return mustParse(cloudCode)
}

// useOwnGit has isolation's private repo run the git of the tools bundle
// beside agentbus, before the runner opens a copy. With no bundle there, or
// one whose git does not run on this system (wall.Git runs it once), it runs
// the git on PATH, as before. A bundle that is not the locked one is said once: the wall refuses
// every Copy turn with the same line, so no copy runs on it.
func useOwnGit(say func(string, ...any), logf func(string, ...any)) {
	program, env, there, err := wall.Git()
	switch {
	case err != nil:
		say("%s", err.Error())
		logf("runner.tools git=refused")
	case there:
		isolation.UsePrivateGit(program, env)
		logf("runner.tools git=bundle")
	}
}

// probeWall and findWall are the wall's probe and finder. This package's
// tests swap both for a stand-in (wall_standin_test.go), as the fake agent
// stands in for a harness; package wall tests the real ones.
var (
	probeWall = wall.Probe
	findWall  = wall.Find
)

// copyWall builds a Copy or Sandbox turn's wall with srt, found through look on each
// turn: what the engine runs in place of the harness, in the shape the turn
// came with (engine.Wall.NoSockets). Its errors are fixed wording.
func copyWall(look func(string) (string, error)) func(engine.Wall, []string) ([]string, string, error) {
	return func(w engine.Wall, argv []string) ([]string, string, error) {
		found, err := findWall(look)
		if err != nil {
			return nil, "", err
		}
		args, sum, err := found.Command(w.Dir, wallSpec(w), argv)
		if err != nil {
			return nil, "", wallError(err)
		}
		return args, sum, nil
	}
}

// wallSpec is the wall of a turn, as the engine describes it: the one place
// both the wall (copyWall) and its allow-list (wallWritable) read it from.
func wallSpec(w engine.Wall) wall.Spec {
	return wall.Spec{Level: w.Level, Dir: w.Folder, Keep: w.Keep, State: wallState(w.State), Home: w.Home, Own: w.Own, Data: w.Data, Read: w.Read, Hide: w.Hide, NoSockets: w.NoSockets}
}

// wallWritable is what the wall of a turn lets it write (wall.Spec.Writable),
// which the turn's hint names (engine.Config.WallWritable).
func wallWritable(w engine.Wall) ([]string, error) { return wallSpec(w).Writable() }

// wallRefused reads the writes a turn's wall refused (wall.Refusals).
func wallRefused(dir string) []engine.WallRefusal {
	list := wall.Refusals(dir)
	out := make([]engine.WallRefusal, len(list))
	for i, r := range list {
		out[i] = engine.WallRefusal{Path: r.Path, Operation: r.Operation, Process: r.Process, Count: r.Count}
	}
	return out
}

// wallError is why a wall was not built, in fixed words: a copy that
// AgentBus 0.6.7 or earlier made in the data folder, which the wall hides
// whole, is told apart.
func wallError(err error) error {
	if errors.Is(err, wall.ErrInData) {
		return errors.New("this session's copy was made by AgentBus 0.6.7 or earlier, in the data folder a Copy turn's wall now hides whole: close the session and start a new one")
	}
	return errors.New("its settings could not be written")
}

// subscriptionsDir is where control keeps connected subscriptions, in its
// data folder.
const subscriptionsDir = "subscriptions"

// wallFilesDir is where a runner makes each Copy turn's wall files, in its
// data folder (engine.Config.WallFiles).
const wallFilesDir = "walls"

// homesDir is where a runner that holds no secrets keeps each session's own
// home, in its copies folder (engine.Config.Homes); oldHomesDir is where
// earlier builds kept them, in the data folder.
const (
	homesDir    = ".homes"
	oldHomesDir = "homes"
)

// apiDir held the link to AgentBus's API client a turn ran, agentbus-api, in
// the copies folder, until 0.6.12, when agents came to reach AgentBus through
// tools only. Nothing reads it now; turnFolders still makes it, so a start
// never takes the name for something else.
const apiDir = ".bin"

// homesMadeDir is where, in the data folder, the runner records each
// session's home it made (run.Config.HomesMade). A Copy turn's wall hides
// the data folder whole, so no turn can record a home it made.
const homesMadeDir = "homes-made"

// homesOf and apiDirOf are in the copies folder of data folder home.
func homesOf(home string) string {
	workdir, _ := copyDirs(home)
	return filepath.Join(workdir, homesDir)
}

func apiDirOf(home string) string {
	workdir, _ := copyDirs(home)
	return filepath.Join(workdir, apiDir)
}

// turnFolders makes the folders beside the copies that a turn uses, the
// sessions' homes and the API client's folder, before any turn runs, moves
// in the homes an earlier build kept in the data folder (which the wall
// hides whole), and answers where the homes are. A turn of an earlier build
// could make names there: a program on every turn's PATH, a home a Direct
// turn would run in, a link a home is written through, and, in the data
// folder, a record that says a home is the runner's (homesMadeDir, found in
// review 2026-12-01). Only this build makes them, so its first start sets
// aside whatever is at those three names, with a marker in the data folder
// written before any home moves, so a later start never sets aside a home;
// from then on they are there before any turn runs, and every turn's wall
// denies them (found in review 2026-11-30). Homes that
// cannot move stop the start: their sessions would go on in new, empty homes.
func turnFolders(home string, logf func(string, ...any)) (string, error) {
	homes, bin := homesOf(home), apiDirOf(home)
	old, marker := filepath.Join(home, oldHomesDir), filepath.Join(home, turnFoldersMade)
	if err := os.MkdirAll(filepath.Dir(homes), 0o700); err != nil {
		return "", fmt.Errorf("the copies folder %s could not be made", filepath.Dir(homes))
	}
	if _, err := os.Lstat(marker); err != nil {
		for _, dir := range []string{bin, homes, filepath.Join(home, homesMadeDir)} {
			if err := setAside(dir); err != nil {
				return "", fmt.Errorf("%s could not be moved aside: move it away, then start again", dir)
			}
		}
		if os.WriteFile(marker, nil, 0o600) != nil {
			return "", fmt.Errorf("%s could not be written", marker)
		}
	}
	if clearNotDir(homes) != nil {
		return "", fmt.Errorf("%s could not be made", homes)
	}
	if _, err := os.Lstat(old); err == nil {
		// The homes moved in are this runner's: each is recorded before it
		// moves, so none is ever used unrecorded.
		if recordHomes(old, filepath.Join(home, homesMadeDir)) != nil {
			return "", fmt.Errorf("the sessions' homes in %s could not be recorded in %s", old, filepath.Join(home, homesMadeDir))
		}
		if err := moveInto(old, homes); err != nil {
			return "", fmt.Errorf("the sessions' homes in %s could not be moved to %s: move them there, then start again", old, homes)
		}
		logf("homes.moved")
	}
	for _, dir := range []string{homes, bin} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s could not be made", dir)
		}
	}
	// Lists of home_files a build kept beside the homes in the copies folder
	// go too, unread, for the reason recordHomes gives.
	if removeGrants(homes) != nil {
		return "", fmt.Errorf("the old lists of home_files in %s could not be removed", homes)
	}
	return homes, nil
}

// recordHomes records each session's home in old, a folder each, in made
// (run.Config.HomesMade), and removes, unread, the lists of home_files
// earlier builds kept beside each home (<session>.grants). A turn could
// write there: a list could be a link to the data folder's token, which the
// runner would write through, or name another session's files, which the
// runner would remove (found in review 2026-12-01). So none is taken in:
// each home's record is made new and empty (homefiles.StartRecord), never
// kept from what was there, and what was copied into a home before stays
// there until the session is removed. The first start of this build sets
// aside whatever was at made (turnFolders), since a turn of a released
// build could make names in the data folder.
func recordHomes(old, made string) error {
	entries, err := os.ReadDir(old)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(made, 0o700); err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() {
			if err := homefiles.StartRecord(filepath.Join(made, e.Name())); err != nil {
				return err
			}
		}
	}
	return removeGrants(old)
}

// oldGrantsSuffix ends the name of the list of home_files earlier builds
// kept beside each home (recordHomes).
const oldGrantsSuffix = ".grants"

// removeGrants removes, unread, each name in dir that ends in
// oldGrantsSuffix and is not a folder: a list of home_files an earlier build
// kept beside a home, or a name a turn planted there. Remove never follows a
// link. The runner keeps no list there now (run.Engine.grantsRecord).
func removeGrants(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), oldGrantsSuffix) {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// turnFoldersMade is the marker, in the data folder, that this build set
// aside what was at both names on its first start.
const turnFoldersMade = "turn-folders"

// setAside moves what is at dir, if anything, to a free name beside it that
// nothing uses, then removes it if it can: a rename takes any tree, and a
// turn can make one too deep to remove. Only a dir that is not there is
// nothing to do: one that cannot be looked at (its folder's mode changed)
// stops the start before the marker is written (found in review 2026-12-01).
func setAside(dir string) error {
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	to := dir + ".old"
	for n := 2; ; n++ {
		if _, err := os.Lstat(to); err != nil {
			break
		}
		to = fmt.Sprintf("%s.old%d", dir, n)
	}
	if err := os.Rename(dir, to); err != nil {
		return err
	}
	_ = filepath.WalkDir(to, func(p string, d fs.DirEntry, err error) error {
		if d != nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	_ = os.RemoveAll(to)
	return nil
}

// moveInto moves the folder old to to, or, with to there already, each entry
// of old into it, then old itself. An entry whose name is taken stops it.
func moveInto(old, to string) error {
	if _, err := os.Lstat(to); err != nil {
		return os.Rename(old, to)
	}
	entries, err := os.ReadDir(old)
	if err != nil {
		return err
	}
	for _, e := range entries {
		dst := filepath.Join(to, e.Name())
		if _, err := os.Lstat(dst); err == nil {
			return fs.ErrExist
		}
		if err := os.Rename(filepath.Join(old, e.Name()), dst); err != nil {
			return err
		}
	}
	return os.Remove(old)
}

// moveCopiesIn moves into the data folder home the copies of it that the
// settings upgrade of an earlier build made beside it: they hold its token,
// and a Copy turn's wall hides the data folder whole, never what is beside it
// (found in review 2026-11-30). Folders only, made writable first and moved
// to a free name, so a turn cannot plant one that stops the start; one that
// cannot move stops it.
func moveCopiesIn(home string) error {
	dir, err := filepath.EvalSymlinks(home)
	if err != nil {
		return fmt.Errorf("the data folder %s could not be found", home)
	}
	parent, base := filepath.Dir(dir), filepath.Base(dir)
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("%s could not be listed, so no copy of the data folder beside it, which would hold its token, could be ruled out", parent)
	}
	for _, e := range entries {
		if !e.IsDir() || !settings.IsCopy(base, e.Name()) {
			continue
		}
		from, to := filepath.Join(parent, e.Name()), filepath.Join(dir, e.Name())
		for n := 2; ; n++ {
			if _, err := os.Lstat(to); err != nil {
				break
			}
			to = filepath.Join(dir, fmt.Sprintf("%s.%d", e.Name(), n))
		}
		_ = os.Chmod(from, 0o700)
		if err := os.Rename(from, to); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%s holds the data folder's token and could not be moved into it: move it into %s, or delete it", from, dir)
		}
	}
	return nil
}

// clearNotDir removes what is at dir unless it is a folder: a link or file a
// turn of an earlier build made there (the link, never what it points to).
func clearNotDir(dir string) error {
	if fi, err := os.Lstat(dir); err == nil && !fi.IsDir() {
		return os.Remove(dir)
	}
	return nil
}

// copiesDir is where builds before 0.6.9 made a runner's isolated copies,
// each named after its workspace, in the data folder; oldCopiesDir is where
// builds before 0.4 made them, named after a job. A runner still finds, uses
// and removes those there (copyDirs).
const (
	copiesDir    = "sessions"
	oldCopiesDir = "worktrees"
)

// copiesSuffix names the folder beside the data folder that new copies and
// their caches go in: <data>-copies.
const copiesSuffix = "-copies"

// copyDirs are where a runner with data folder home keeps its copies: new
// ones in workdir, beside the data folder and never in it, so a Copy turn's
// wall denies the data folder whole (found in review 2026-11-28); old are
// the folders earlier builds made them in, where an open copy stays until it
// is closed, never moved.
func copyDirs(home string) (workdir string, old []string) {
	home = filepath.Clean(home)
	return home + copiesSuffix, []string{filepath.Join(home, copiesDir), filepath.Join(home, oldCopiesDir)}
}

// getenvOr is c.getenv, or the process's own environment.
func (c config) getenvOr() func(string) string {
	if c.getenv != nil {
		return c.getenv
	}
	return os.Getenv
}

func mustParse(s string) *url.URL {
	u, err := url.Parse(s)
	if err != nil {
		panic(err)
	}
	return u
}

// subscriptionStore is control's subscriptions folder in home: the keys set
// in Settings, and the token files a Connect kept before 0.6.11, left for the
// person to remove.
func subscriptionStore(home string) *credentials.Subscriptions {
	return &credentials.Subscriptions{Dir: filepath.Join(home, subscriptionsDir)}
}

// subscriptionsProtected are the files of subs that no turn may edit: each
// token file a Connect kept, the home a Connect kept beside one, and every
// key set in Settings.
func subscriptionsProtected(subs *credentials.Subscriptions) []string {
	var out []string
	for _, h := range harness.All() {
		if harness.Offers(h.Info(), harness.Subscription) || h.Info().Leftover != "" {
			out = append(out, filepath.Join(subs.Dir, h.Info().Name+".json"))
		}
		if l := h.Info().Leftover; l != "" {
			out = append(out, filepath.Join(subs.Dir, l))
		}
	}
	for _, name := range credentials.KeyNames {
		if p, err := subs.KeyFile(name); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// settleTimeout bounds how long a turn's run.ended waits for the
// gateway to write the turn's calls.
const settleTimeout = 30 * time.Second

// keeper keeps calls and replies in the store, and logs a failure.
type keeper struct {
	st   *store.Store
	logf func(string, ...any)
}

func (k keeper) KeepCall(c body.Call) error {
	err := k.st.KeepCall(c)
	if err != nil {
		k.logf("store.error what=call error=%q", err.Error())
	}
	return err
}

func (k keeper) KeepReply(r body.Reply) error {
	err := k.st.KeepReply(r)
	if err != nil {
		k.logf("store.error what=reply error=%q", err.Error())
	}
	return err
}

// route refuses odd paths, then sends the API namespace to the API and each
// vendor path to its vendor's gateway. A request carries the agent's sign-in,
// so it goes only to the vendor whose path it uses: a path no vendor claims is
// answered 404 here and forwarded nowhere. The root sends a browser to the
// docs.
//
// open is true when the service listens beyond loopback. The vendor paths
// have no token: a request there carries its own sign-in to the vendor, and
// a run's turn gets its session's history put in front. Only a run's agent
// needs them, and it runs on this machine, so with open set they answer 403
// to any other caller, before anything is forwarded. Without it only this
// machine can connect anyway. Paths no vendor claims get the same 404 from
// any caller.
// vendors are the gateways the router sends model calls to.
// cockpitFiles serves the cockpit packed into this binary, or the page that
// says none is (package cockpit). Tests set their own.
var cockpitFiles = cockpit.Handler()

// site is the cockpit's files (cockpit.Site).
type site interface {
	http.Handler
	Serves(r *http.Request) bool
}

type vendors struct {
	anthropic, openai               http.Handler // the vendors' own, for a subscription
	openrouterAnth, openrouterResps http.Handler // OpenRouter's, under /openrouter
	// openrouterChat is OpenRouter's Chat Completions gateway (opencode),
	// under /openrouter.
	openrouterChat http.Handler
	// relay takes runners' model calls and adds their credential, under
	// jobs.RelayPrefix; nil without a queue. A running turn's stand-in guards
	// it, so it answers callers on other machines.
	relay http.Handler
	// gemini is agy's Code Assist gateway: to Google, or on a runner that
	// holds no secret, to control's relay. Nil: none.
	gemini http.Handler
	// cockpit serves the cockpit's files and pages, in up and server: the
	// requests no vendor claims that it Serves (package cockpit). Nil, as
	// in a runner: / sends the caller to the docs.
	cockpit site
	// keyed are the gateways of agents on their vendor's API key, by their
	// prefix (apiKeyPrefix).
	keyed map[string]http.Handler
}

func route(a *api.API, v vendors, open bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !plainPath(r) {
			localError(w, "agentbus: the path has a dot, empty or encoded segment and is refused", http.StatusBadRequest)
			return
		}
		if api.Reserved(r) {
			if api.Public(r) {
				boundPublic(w, r, a)
				return
			}
			a.ServeHTTP(w, r)
			return
		}
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		if v.cockpit == nil && r.URL.Path == "/" && read {
			boundPublic(w, r, http.RedirectHandler("/docs", http.StatusFound))
			return
		}
		if v.relay != nil && strings.HasPrefix(r.URL.Path, jobs.RelayPrefix) {
			v.relay.ServeHTTP(w, r)
			return
		}
		session, _, rest := gateway.SplitSession(r.URL.EscapedPath())
		var gw http.Handler
		switch {
		case under(rest, "/backend-api/codex"):
			gw = v.openai
		case strings.HasPrefix(rest, "/v1internal:") && v.gemini != nil:
			// Code Assist's methods are a colon after the version, such
			// as /v1internal:streamGenerateContent.
			gw = v.gemini
		case under(rest, "/v1"):
			gw = v.anthropic
		case keyedGateway(v.keyed, rest) != nil:
			gw = keyedGateway(v.keyed, rest)
		case under(rest, openRouterPrefix+"/v1/responses"):
			gw = v.openrouterResps
		case under(rest, openRouterPrefix+"/v1/chat/completions"):
			gw = v.openrouterChat
		case under(rest, openRouterPrefix+"/v1"):
			gw = v.openrouterAnth
		default:
			// The cockpit's files and pages, to any caller: they hold
			// nothing of the person's. Never under a session's prefix,
			// which is an agent's.
			if v.cockpit != nil && session == "" && !strings.HasPrefix(r.URL.Path, "/s/") && v.cockpit.Serves(r) {
				// A page or a file takes no body. One sent anyway is
				// refused before it is read, and its connection closed
				// soon: the server would otherwise wait for it with no
				// deadline.
				if r.ContentLength != 0 {
					localError(w, "agentbus: a cockpit request takes no body", http.StatusBadRequest)
					return
				}
				boundPublic(w, r, v.cockpit)
				return
			}
			localError(w, "agentbus: no vendor is routed for this path", http.StatusNotFound)
			return
		}
		if gw == nil {
			localError(w, "agentbus: no vendor is routed for this path", http.StatusNotFound)
			return
		}
		if open && !thisMachine(r) {
			localError(w, "agentbus: the model gateway answers callers on this machine only", http.StatusForbidden)
			return
		}
		gw.ServeHTTP(w, r)
	})
}

// publicWait bounds how long a reply served without a token may take to
// read its request and to write itself: anyone may send one, so a caller
// that sends slowly or stops reading holds a connection this long at most.
// Tests shorten it.
var publicWait = 30 * time.Second

// publicBound hears each public reply's deadline. Tests read it to know when
// the server gives up on a reader; it does nothing otherwise.
var publicBound = func(until time.Time) {}

// boundPublic serves every reply that needs no token (the cockpit, the docs,
// the descriptions, the sign-in trade) with a read and a write deadline of
// publicWait. Such a reply never shares its connection: it goes out with
// Connection: close, so net/http closes the connection after it. The write
// deadline therefore stays set to the end, which bounds the flush net/http
// makes after the handler returns, and no later request on the connection
// (a token's stream among them) can inherit it.
func boundPublic(w http.ResponseWriter, r *http.Request, h http.Handler) {
	rc := http.NewResponseController(w)
	until := time.Now().Add(publicWait)
	publicBound(until)
	_ = rc.SetReadDeadline(until)
	_ = rc.SetWriteDeadline(until)
	w.Header().Set("Connection", "close")
	h.ServeHTTP(w, r)
}

// keyedGateway is the gateway of keyed whose prefix path is under, or nil.
func keyedGateway(keyed map[string]http.Handler, path string) http.Handler {
	for p, g := range keyed {
		if under(path, p) {
			return g
		}
	}
	return nil
}

// under reports whether path is prefix or below it, by whole segments, so
// /v1x is not under /v1. plainPath has already refused encoded slashes, so the
// escaped path's segments are the vendor's.
func under(path, prefix string) bool {
	return path == prefix || strings.HasPrefix(path, prefix+"/")
}

// plainPath reports whether the request's path is one no normalising can
// change: origin form, no "." or ".." segment, no empty segment, and no
// percent-encoded dot, slash or backslash. Both the escaped path and the
// request line are read. No agent or cockpit sends anything else, and refusing
// these is what lets the API namespace be a plain prefix: otherwise some
// spellings are read as the API by one normaliser and as a vendor path by
// another.
func plainPath(r *http.Request) bool {
	line, _, _ := strings.Cut(r.RequestURI, "?")
	for _, p := range []string{r.URL.EscapedPath(), line} {
		if !strings.HasPrefix(p, "/") {
			return false
		}
		lower := strings.ToLower(p)
		if strings.Contains(lower, "%2e") || strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") {
			return false
		}
		segs := strings.Split(p[1:], "/")
		for i, seg := range segs {
			if seg == "." || seg == ".." || (seg == "" && i < len(segs)-1) {
				return false
			}
		}
	}
	return true
}

// stop ends runs' children, ends connections, delivers queued events, and
// closes the store.
func (s *service) stop() { s.once.Do(s.shutdown) }

func (s *service) shutdown() {
	s.log.Printf("service.stopping")
	s.openSock.close()
	// up stops watching its built-in runner, which keeps running: its turns
	// go on and reach control when up is back (builtin.go). One in this
	// process (a test) stops first, while the API still serves it.
	if s.stopSupervise != nil {
		s.stopSupervise()
	}
	if s.stopWallSay != nil {
		s.stopWallSay()
	}
	if s.inRunner != nil {
		s.inRunner.stop()
	}
	// The runner first: it stops its jobs' turns and finishes them through
	// the API, which is still serving.
	if s.stopRunner != nil {
		s.stopRunner()
		<-s.runnerDone
	}
	// Turns next: each stores its run.ended, and new ones are refused.
	if s.eng != nil {
		s.eng.StopAll()
	}
	// The sweep before the address: once control stops answering, no runner
	// can heartbeat, so no lease may run out from then (runner/lease.go).
	if s.stopSweep != nil {
		s.stopSweep()
		<-s.sweepDone
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = s.srv.Shutdown(ctx) // streams never go idle, so this usually times out
	_ = s.srv.Close()
	for _, gw := range s.gws {
		gw.Close()
	}
	if s.queue != nil {
		_ = s.queue.Close()
	}
	if s.sdb != nil {
		_ = s.sdb.Close()
	}
	_ = s.store.Close()
	s.log.Printf("service.stop")
	_ = s.log.Close()
}

// freshFolder says home, the data folder, is new: missing, or holding
// nothing yet.
func freshFolder(home string) bool {
	entries, err := os.ReadDir(home)
	return len(entries) == 0 && (err == nil || errors.Is(err, fs.ErrNotExist))
}

// notPackedLine is what a source build prints instead of a sign-in link.
// Release binaries pack the cockpit; go install and go build do not, and get
// the API only (#147). It ends with the one command that adds the cockpit.
func notPackedLine(listen string) string {
	return "The cockpit is not packed in this build: go install and go build serve the API only (its docs: http://" + linkHost(listen) + "/docs). To add the cockpit, install the release: " + installCommand
}

// installCommand is the install script's one line, as the README gives it.
const installCommand = "curl -fsSL https://raw.githubusercontent.com/staysup/agentbus/main/install.sh | sh"

// dataFolderLine is what agentbus up says about its data folder when it
// starts: which one, and whether it is new or what an earlier run left in
// it. up reuses an existing folder, so its old agents and sessions show in
// the cockpit: this line says so before the person looks.
func (s *service) dataFolderLine(home string, fresh bool) string {
	line := "Data folder: " + tildePath(home, s.userHome)
	if fresh {
		return line + " (new)"
	}
	snap, err := s.store.Snapshot()
	if err != nil {
		return line + " (existing)"
	}
	return line + " (existing: " + counted(len(s.saved.List()), "agent") + ", " + counted(len(snap.Sessions), "session") + ")"
}

// tildePath is p as a person writes it: from ~ when it is under their home,
// h.
func tildePath(p, h string) string {
	if h != "" && strings.HasPrefix(p, h+string(filepath.Separator)) {
		return "~" + p[len(h):]
	}
	return p
}

// counted is n things: "1 agent", "3 agents".
func counted(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return strconv.Itoa(n) + " " + thing + "s"
}

// dataFolder is $AGENTBUS_HOME, else $XDG_DATA_HOME/agentbus, else
// ~/.local/share/agentbus. Never v1's ~/.agentbus. A relative AGENTBUS_HOME,
// often ~/... that a shell left as it is inside quotes, is refused, as Go
// refuses a relative GOPATH: it names another folder from each folder
// agentbus starts in, and the check that a copied folder does not hold it
// (isolation.holds) cannot compare one.
func dataFolder(getenv func(string) string) (string, error) {
	if h := getenv("AGENTBUS_HOME"); h != "" {
		if !filepath.IsAbs(h) {
			return "", fmt.Errorf("AGENTBUS_HOME must be an absolute path, and %q is not (a shell expands ~ only outside quotes): set it to the absolute path of the folder you used before, or for a new install one such as \"$HOME/agentbus\"", h)
		}
		return h, nil
	}
	if x := getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "agentbus"), nil
	}
	h := getenv("HOME")
	if h == "" {
		var err error
		if h, err = os.UserHomeDir(); err != nil {
			return "", errors.New("no data folder: set AGENTBUS_HOME")
		}
	}
	return filepath.Join(h, ".local", "share", "agentbus"), nil
}

// enrollTokenPrefix marks the enrollment token, which adds the built-in
// runner.
const enrollTokenPrefix = gateway.EnrollTokenPrefix

// newToken is a new token, prefix and 64 hex characters, kept nowhere.
func newToken(prefix string) (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("the token could not be made")
	}
	return prefix + hex.EncodeToString(b), nil
}

// loadToken reads a token, or makes it on first start with mode 0600: prefix
// and 64 hex characters. Its value is never printed or put in an error.
func loadToken(path, prefix string) (string, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		tok, err := newToken(prefix)
		if err != nil {
			f.Close()
			return "", err
		}
		if _, err := f.WriteString(tok + "\n"); err != nil {
			f.Close()
			return "", fmt.Errorf("the token file %s could not be written", path)
		}
		if err := f.Close(); err != nil {
			return "", fmt.Errorf("the token file %s could not be written", path)
		}
		return tok, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("the token file %s could not be made", path)
	}
	return readTokenFile(path)
}

// readTokenFile reads a token file that exists, refusing one others can
// read.
func readTokenFile(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", fmt.Errorf("the token file %s could not be read", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("the token file %s can be read by others (mode %v); make it 0600", path, info.Mode().Perm())
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("the token file %s could not be read", path)
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", fmt.Errorf("the token file %s is empty; delete it to make a new one", path)
	}
	return tok, nil
}

// defaultPort is the port -listen uses when it names an IP alone.
const defaultPort = "8787"

// withPort gives -listen the default port when it names an IP alone:
// 0.0.0.0, 127.0.0.1, [::1] or ::1. Anything else is returned as it is, for
// checkListen to accept or refuse. A name gets no port here, so it is still
// refused as a name.
func withPort(addr string) string {
	host := addr
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	if net.ParseIP(host) == nil {
		return addr
	}
	return net.JoinHostPort(host, defaultPort)
}

// listenError is the refusal when net.Listen fails: fixed wording, never
// Go's own message.
func listenError(addr string, err error) error {
	if errors.Is(err, syscall.EADDRINUSE) {
		return errors.New("-listen " + addr + " is in use. Stop the other process, or pick another port with -listen")
	}
	return errors.New("-listen " + addr + " could not be bound")
}

// checkListen accepts an IP literal and a port, or a port alone (":8787",
// every address), and reports whether the address is loopback: 127.0.0.1 or
// [::1], where the API checks the Host. A name such as localhost is refused:
// it resolves through the hosts file, which can map it to any address. Other
// loopback addresses such as 127.0.0.2 are refused as before: every API
// request would fail the Host check there.
func checkListen(addr string) (loopback bool, err error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("-listen %q is not an IP, with or without a port, such as 127.0.0.1, 0.0.0.0 or 0.0.0.0:8787", addr)
	}
	if host == "127.0.0.1" || host == "::1" {
		return true, nil
	}
	if host == "" {
		return false, nil
	}
	ip := net.ParseIP(host)
	if ip == nil || strings.Contains(host, "%") {
		return false, fmt.Errorf("-listen %q must use an IP address such as 127.0.0.1 or 0.0.0.0, not a name", addr)
	}
	if ip.IsLoopback() {
		return false, fmt.Errorf("-listen %q: of the loopback addresses only 127.0.0.1 and [::1] are accepted", addr)
	}
	return false, nil
}

// agentAddr is the address a run's agent reaches the service on. The agent
// runs on this machine, so on every address (0.0.0.0, [::] or none) it is
// 127.0.0.1, and the agent's sign-in never crosses a network. Go listens on
// both IPv4 and IPv6 there, and reports [::] even for 0.0.0.0. On one
// address it is that address.
func agentAddr(listened net.Addr) string {
	host, port, _ := net.SplitHostPort(listened.String())
	if ip := net.ParseIP(host); ip != nil && ip.IsUnspecified() {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// thisMachine reports whether the request came from this machine: from a
// loopback address, or from the very address it arrived on.
func thisMachine(r *http.Request) bool {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(peer)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
	if !ok {
		return false
	}
	host, _, err := net.SplitHostPort(local.String())
	return err == nil && ip.Equal(net.ParseIP(host))
}

// checkOrigin accepts an empty origin or one scheme://host[:port], as a browser
// sends it in the Origin header.
func checkOrigin(o string) error {
	if o == "" {
		return nil
	}
	u, err := url.Parse(o)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil || u.String() != o {
		return fmt.Errorf("-origin %q is not an origin such as http://localhost:5173", o)
	}
	return nil
}

// skewFrom is the span the file at path holds, in milliseconds, for the queue's
// clock (AGENTBUS_TEST_CLOCK_SKEW_FILE, test only): none when there is no path,
// no file yet or no number in it.
func skewFrom(path string) time.Duration {
	if path == "" {
		return 0
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	ms, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || ms < 0 {
		return 0
	}
	return time.Duration(ms) * time.Millisecond
}

// handler is g as an http.Handler, or nil when there is no g: a nil
// *gateway.Gateway in an interface would not be nil.
func handler(g *gateway.Gateway) http.Handler {
	if g == nil {
		return nil
	}
	return g
}

// carryTurnsAtOnce runs turns at once's one upgrade step on control's queue
// (queue.CarryTurnsAtOnce), with the limits.max_delegated_at_once the settings
// upgrade kept when it retired the key. Safe on every start: the queue runs
// the step once.
func carryTurnsAtOnce(sdb *settings.DB, q *queue.Queue, logf func(string, ...any)) error {
	setting, set := 0, false
	if sdb != nil {
		raw, ok, err := sdb.Retired("limits.max_delegated_at_once")
		if err != nil {
			return err
		}
		if ok && settingInt(raw, &setting) && setting >= 1 {
			set = true
		}
	}
	n, err := q.CarryTurnsAtOnce(setting, set)
	if err != nil {
		return err
	}
	if n > 0 {
		logf("turns at once moved to each machine's row: %d machines keep the number they ran (the smaller of the old setting and their -capacity)", n)
	}
	return nil
}

// settingInt reads raw, a stored JSON number, into n.
func settingInt(raw []byte, n *int) bool {
	v, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return false
	}
	*n = v
	return true
}

// wallState is a turn's state paths as the wall takes them (run.Wall.State).
func wallState(list []harness.StatePath) []wall.Rooted {
	out := make([]wall.Rooted, len(list))
	for i, p := range list {
		out[i] = wall.Rooted{Root: p.Root, Rel: p.Rel}
	}
	return out
}
