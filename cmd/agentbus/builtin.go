package main

// The built-in runner of agentbus up runs as a process of its own, so a restart
// of up (an upgrade, many times a day while developing AgentBus) does not stop
// the turns it runs. It is a runner as one on another machine is: it takes jobs
// through the runner protocol, its agents call its own gateway, which relays to
// control, and it keeps a record of its own that it forwards. It keeps
// everything in the runner's own folder (runnerFolder), as a runner on
// another machine does: its record, identity, folders and log in state/, its
// copies and homes in work/. Nothing of it is in up's data folder but
// logs/runner.out, the child's output, which up opens. up starts it with its
// data folder on the runner's hide list (-hide), so no walled turn reads it.
//
// up starts it and watches it (superviseRunner): when none runs, up starts one
// from its own binary. A runner already running, from an earlier up, is kept:
// its turns go on while control is away, and finish once it is back
// (runner/runner.go). It leaves on its own (watchRetire): when it has no job and
// control does not answer, so a stopped up leaves no process behind; and when up
// is started from another build, once its running jobs end, so the next runner
// is the new build. Jobs queued meanwhile wait for that next runner.
//
// A test of up in this process gets the same runner in this process
// (config.spawn false): the same code, its own record and log, no child.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/runner"
)

// builtinEnv marks the runner up starts as its built-in one. It carries no
// secret: up writes "<enrollment token> <build>" on the runner's standard
// input, which the runner reads once as it starts (readBuiltin). A process's
// environment and arguments are no place for a credential, as other
// processes of the same user can read them. The runner takes the mark out of
// its environment at once, so no agent inherits it.
const builtinEnv = "AGENTBUS_BUILTIN_RUNNER"

// builtinMark is builtinEnv's value.
const builtinMark = "stdin"

// builtinMax bounds what the runner reads of its standard input.
const builtinMax = 4096

// buildFile names, in the runner's state folder, the build of the up now
// running: a runner of another build retires.
const buildFile = "build"

// builtinRunner is what makes a runner up's built-in one.
type builtinRunner struct {
	enroll string // up's enrollment token, made new at each start of up
	build  string // the build of the up that started it (buildOf)
	// process: it runs as a process of its own (builtinEnv), so it leaves on
	// its own (watchRetire). One in a test's process does not.
	process bool
	// upHome is up's data folder, where up writes its child's output
	// (logs/runner.out). Up's side only: the child never has it.
	upHome string
}

// builtinConfig is the config of up's built-in runner, for control at server:
// a runner in the runner's own folder root (its real path), hiding up's data
// folder from its walled turns.
func (c config) builtinConfig(root, server, enroll, build string) config {
	rc := c
	rc.mode, rc.server = modeRunner, server
	rc.home, rc.work, rc.hide = stateOf(root), workOf(root), []string{c.home}
	rc.listen = "127.0.0.1:0"
	// The runner keeps up's -folder list: it registers them, as control
	// never opens folders.json.
	rc.origin, rc.hosts, rc.spawn = "", nil, false
	rc.builtin = &builtinRunner{enroll: enroll, build: build, upHome: c.home}
	return rc
}

// storePath is the record's file: control's in its data folder, a runner's
// in its state folder.
func (c config) storePath() string { return filepath.Join(c.home, "events.db") }

// logName is the service log's file in logs/.
func (c config) logName() string {
	if c.builtin != nil {
		return "runner.log"
	}
	return "service.log"
}

// runnerOptions names the options up starts its runner with (spawnRunner),
// as part of its build: an up started again with other options is another
// build, so the runner it finds retires for one of its own (review
// t_f1724c4b98986fcb P2: up started again with -replay=false kept replay).
//
// Its -folder list is one of them: up hands its folders to its runner, the
// one owner of this machine's folders.json (DESIGN_0_6_11 3.1a), so an up
// started with another list is another build. The list is named by a hash,
// so no path is written in the build.
func runnerOptions(c config) string {
	out := ""
	if c.noReplay {
		out = "+replay=false"
	}
	if len(c.folders) > 0 {
		h := sha256.Sum256([]byte(strings.Join(c.folders, "\x00")))
		out += "+folders=" + hex.EncodeToString(h[:8])
	}
	return out
}

// buildOf names the program at path by its content, so a rebuild in place
// (go build over the installed binary) is another build. "" when it cannot be
// read.
func buildOf(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return ""
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// readBuiltin answers up's built-in runner when builtinEnv marks this runner
// as one: it takes the mark out of the environment and reads its enrollment
// token and build from in, its standard input, to the end. Nil for any other
// runner, whose input it never reads.
func readBuiltin(getenv func(string) string, in io.Reader) *builtinRunner {
	if getenv(builtinEnv) == "" {
		return nil
	}
	os.Unsetenv(builtinEnv)
	b, _ := io.ReadAll(io.LimitReader(in, builtinMax))
	enroll, build, _ := strings.Cut(strings.TrimSpace(string(b)), " ")
	return &builtinRunner{enroll: enroll, build: build, process: true}
}

// seedRunnerRecord gives a built-in runner that has no record yet a copy of
// control's, in its state folder dir: the sessions it continues have their
// history there (own replay, a harness's resume, an earlier turn's agent), as
// when up ran the runner in its own process. Once only: from then on the
// runner records its turns itself and forwards them to control.
func (s *service) seedRunnerRecord(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("the runner's folder %s could not be made: %w", dir, err)
	}
	p := filepath.Join(dir, "events.db")
	if _, err := os.Stat(p); err == nil || !os.IsNotExist(err) {
		return nil
	}
	if err := s.store.CopyTo(p); err != nil {
		return fmt.Errorf("the runner's record could not be made: %w", err)
	}
	s.log.Printf("runner.record_seeded")
	return nil
}

// startBuiltin starts up's built-in runner for control at server: watched,
// as a process of its own (superviseRunner), or in this process for a test.
func (s *service) startBuiltin(c config, server, enroll string) error {
	root, err := realRunnerFolder(c.runnerRoot)
	if err != nil {
		return err
	}
	if err := s.checkRunnerFolder(root); err != nil {
		return err
	}
	if err := s.seedRunnerRecord(stateOf(root)); err != nil {
		return err
	}
	build := ""
	if c.self != "" {
		build = buildOf(c.self) + runnerOptions(c)
	}
	rc := c.builtinConfig(root, server, enroll, build)
	s.startWallSay(c.logf)
	if !c.spawn {
		in, err := start(rc)
		if err != nil {
			return err
		}
		s.inRunner = in
		return nil
	}
	if err := os.WriteFile(filepath.Join(rc.home, buildFile), []byte(build), 0o600); err != nil {
		return fmt.Errorf("the runner's build could not be written: %w", err)
	}
	stop := make(chan struct{})
	s.stopSupervise = func() { close(stop) }
	go s.superviseRunner(rc, stop)
	return nil
}

// checkRunnerFolder refuses the runner folder at root when the runner
// identity in it is one this control never enrolled: the folder is another
// control's. A runner folder serves one control. Two installs kept apart by
// AGENTBUS_HOME alone share the default one: the second up wrote its build
// there, so the first one's runner retired for a new build, and the second
// one's runner took the folder, the record and the copies in it, and replaced
// its identity. The first control then read its machine as offline, its
// turns waited as submitted, and its up started a runner every second
// (2026-12-17, macOS, 1045631). Whether a runner runs there does not matter:
// with the first install stopped, the second took the folder the same way.
// A folder with no identity is taken, as a new one is. Fixed wording.
func (s *service) checkRunnerFolder(root string) error {
	id, err := runner.StateRunner(filepath.Join(stateOf(root), runnerState))
	if err != nil {
		return nil
	}
	_, err = s.queue.GetRunner(queue.DefaultTeam, id)
	if err == nil {
		return nil
	}
	if !errors.Is(err, queue.ErrNotFound) {
		return errors.New("the runners this control enrolled could not be read")
	}
	return fmt.Errorf("the runner folder %s belongs to another agentbus: this one never enrolled the runner in it. Set AGENTBUS_RUNNER_HOME to an absolute path to give this one a runner folder of its own", root)
}

// superviseRunner starts the built-in runner whenever none runs, until stop
// closes. One runs while its record's lock is held. Stopping up does not stop
// it.
func (s *service) superviseRunner(rc config, stop <-chan struct{}) {
	lock := rc.storePath() + ".lock"
	said := false
	for {
		switch {
		case !held(lock):
			if err := s.spawnRunner(rc); err != nil {
				s.log.Printf("runner.spawn_failed error=%q", err.Error())
			}
			said = false
		case !said:
			s.log.Printf("runner.running")
			said = true
		}
		select {
		case <-stop:
			return
		case <-time.After(time.Second):
		}
	}
}

// stoppedLine is the one line a service says when a signal stops it. It
// always says it stopped, so a stop with no turn running is not silent. When
// n turns go on in up's built-in runner, a process of its own, it says so
// too: the stop did not stop them. Fixed wording.
func stoppedLine(mode string, n int) string {
	name := "agentbus " + mode
	if mode == modeUp {
		name = "agentbus up"
	}
	switch {
	case n <= 0:
		return name + " stopped"
	case n == 1:
		return name + " stopped. 1 turn is still running: stopping agentbus up does not stop it. Start agentbus up again to watch or stop it"
	}
	return name + " stopped. " + strconv.Itoa(n) + " turns are still running: stopping agentbus up does not stop them. Start agentbus up again to watch or stop them"
}

// leftRunningMax bounds the one read turnsLeftRunning makes, and
// leftRunningWait how long the stop waits for it.
const (
	leftRunningMax  = 1000
	leftRunningWait = 2 * time.Second
)

// turnsLeftRunning counts the turns that go on when this up stops: the ones a
// runner has taken and not ended, read from control's queue, never from a
// runner. A queued turn is not one: no runner takes it while up is away. The
// count is as the queue stood when the signal came: a turn a runner takes in
// the moment before up stops serving is not in it. 0 when up's runner stops
// with it (a test of up in this process), and when the queue cannot be read
// or does not answer in leftRunningWait: the stop is not held up for a count.
func (s *service) turnsLeftRunning() int {
	if s.stopSupervise == nil || s.queue == nil {
		return 0
	}
	got := make(chan int, 1)
	go func() {
		open, err := s.queue.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn, Open: true}, leftRunningMax)
		if err != nil {
			got <- 0
			return
		}
		got <- runningOf(open)
	}()
	select {
	case n := <-got:
		return n
	case <-time.After(leftRunningWait):
		return 0
	}
}

// runningOf counts the jobs a runner holds. List reads the open ones and then
// each by itself, so one that ended between the two reads comes back ended:
// it is not counted, and neither is a queued one.
func runningOf(jobs []queue.Job) int {
	n := 0
	for _, j := range jobs {
		if j.State == queue.Taken || j.State == queue.Running {
			n++
		}
	}
	return n
}

// held says another process holds the lock at path.
func held(path string) bool {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return true
	}
	// Released before the close, not by it: a child another goroutine
	// forks meanwhile holds a copy of the file until it execs, and would
	// keep the lock taken here from the store (store.unlockClose).
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

// spawnRunner starts the built-in runner from this program, in a session of
// its own, so the person's Ctrl-C to up and the terminal closing reach up
// only. Its own lines go to logs/runner.out.
func (s *service) spawnRunner(rc config) error {
	// Its turns at once is its machine's row's on control, as for any runner.
	args := []string{modeRunner, "-server", rc.server}
	if rc.noReplay {
		args = append(args, "-replay=false")
	}
	for _, f := range rc.folders {
		args = append(args, "-folder", f)
	}
	for _, h := range rc.hide {
		args = append(args, "-hide", h)
	}
	cmd := exec.Command(rc.self, args...)
	// The runner works its folder out by the rule (runnerFolder), from the
	// environment up has, and never reads AGENTBUS_HOME: it is not passed on.
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "AGENTBUS_HOME=") })
	cmd.Env = append(env, builtinEnv+"="+builtinMark)
	// Each start gets an enrollment token of its own, on its standard input
	// only: the one before it adds no runner from now on, and this one adds
	// one (jobs.Server.NewEnrollToken). A runner that keeps its identity
	// from an earlier start never uses it.
	enroll := rc.builtin.enroll
	if s.jobsSrv != nil {
		tok, err := newToken(enrollTokenPrefix)
		if err != nil {
			return err
		}
		redact.Known.Pin(tok)
		s.jobsSrv.NewEnrollToken(tok)
		enroll = tok
	}
	cmd.Stdin = strings.NewReader(enroll + " " + rc.builtin.build + "\n")
	out, err := os.OpenFile(filepath.Join(rc.builtin.upHome, "logs", "runner.out"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer out.Close()
	cmd.Stdout, cmd.Stderr = out, out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	s.log.Printf("runner.spawned pid=%d", cmd.Process.Pid)
	go func() { _ = cmd.Wait() }() // while up runs, it reaps its child
	// The runner takes its record's lock as it starts: until then it is not
	// seen as running, so wait a moment rather than start a second one.
	for range 50 {
		if held(rc.storePath() + ".lock") {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil
}

// retireEvery is how often the built-in runner checks whether to leave.
const retireEvery = 500 * time.Millisecond

// watchRetire retires up's built-in runner, and makes it give up on control,
// when it should leave. It retires (runner.Config.Retire) once up runs another
// build, or the same build with other options (runnerOptions): it takes no
// more jobs, and those it took go on as on any runner, so the next runner is
// the new build. It gives up (runner.Config.GiveUp) once control is away and
// no agent of its runs, as when up stopped for good, so it leaves no process
// behind: it retires too, drops a start control has not answered, and keeps
// on disk a turn's end it could not send while control is away, for the next
// runner (runner/pending.go), so it never waits on control to leave. A runner
// that retired for a new build is on its way out already, and its jobs' calls
// alone tell it of control (runner.Away): it gives up once control was away
// for a whole lease (jobs.Lease), when control has ended its attempts anyway,
// so one call that failed as up restarts drops nothing.
//
// A new build is read first. It is a fact on disk. Away is a guess: it stays
// set from the takes that failed while up was gone until a call is answered
// again. So in the moment after up came back from another build and the last
// agent ended, both hold, and the reason logged must be the new build. (CI,
// 2026-12-12: the runner logged control_away there, and
// TestRestartUpNewBuild waited for new_build until the binary's timeout.)
func (s *service) watchRetire(c config, agents func() int, away func() time.Duration) {
	file := filepath.Join(c.home, buildFile)
	var patience time.Duration
	for {
		time.Sleep(retireEvery)
		if b, err := os.ReadFile(file); err == nil && len(b) > 0 && string(b) != c.builtin.build {
			s.leave("new_build")
			patience = jobs.Lease
		}
		if d := away(); d > 0 && d >= patience && agents() == 0 {
			s.leave("control_away")
			s.giveUpOnce.Do(func() {
				s.log.Printf("runner.giving_up why=control_away running=%d", s.busy())
				close(s.giveUp)
			})
			return
		}
	}
}

// leave makes the runner retire (runner.Config.Retire), once, and logs why
// with the jobs it still runs: up's built-in runner from watchRetire, a
// runner with -finish-within on SIGTERM (finishOnTerm).
func (s *service) leave(why string) {
	s.retireOnce.Do(func() {
		s.log.Printf("runner.retiring why=%s running=%d", why, s.busy())
		close(s.retire)
	})
}

// finishesDir holds, in a runner's data folder, the turns' ends waiting for
// control (runner.Config.Finishes).
const finishesDir = "finishes"

// outboxDir is where a runner keeps each attempt's place in its record until
// control holds it all (runner/outbox.go).
const outboxDir = "outbox"

// turnGate is a runner's gateway entrance check, for every runner, up's
// built-in one too: a call's path must name a turn the runner runs now, and
// the call must carry that turn's stand-in, unless that turn runs on its
// tool's own login (Own), whose calls carry the tool's own credential. Else it is refused before the
// gateway holds or records it, and nothing goes to control. It adds no
// credential: the stand-in goes on to control's relay, which swaps it for the
// real one. (Before 0.6.7 up made this check in its own process, in
// jobs.TurnGate; a runner on another machine left it to the relay, which binds
// a call to its stand-in's turn whatever its path.) Nil runner (not enrolled
// yet): every call is refused.
type turnGate struct {
	mu sync.RWMutex
	rn *runner.Runner
}

func (g *turnGate) set(rn *runner.Runner) {
	g.mu.Lock()
	g.rn = rn
	g.mu.Unlock()
}

// Why a runner's gateway refuses a call, in fixed words.
const (
	gateNoTurn    = "the call carries no stand-in of a turn running now; control adds credentials only to a running turn's calls"
	gateOtherTurn = "the call's stand-in is another turn's than its path names; control adds a credential only to a turn's own calls"
)

// closeOwnLogin closes the vendor to the own-login turn session and turn
// name, whose agent has ended (runner.CloseOwnLogin).
func (g *turnGate) closeOwnLogin(session, turn string) {
	g.mu.RLock()
	rn := g.rn
	g.mu.RUnlock()
	if rn != nil {
		rn.CloseOwnLogin(session, turn)
	}
}

func (g *turnGate) credential() gateway.Credential {
	return gateway.Credential{
		Turn: func(r *http.Request, session, turn string) *gateway.Refusal {
			g.mu.RLock()
			rn := g.rn
			g.mu.RUnlock()
			if rn == nil {
				return gateRefusal(http.StatusUnauthorized, gateNoTurn)
			}
			switch own, known := rn.CallOwner(session, turn, callToken(r)); {
			case !known:
				return gateRefusal(http.StatusUnauthorized, gateNoTurn)
			case !own:
				return gateRefusal(http.StatusForbidden, gateOtherTurn)
			}
			return nil
		},
		Read: func(*http.Request) (func(http.Header), gateway.Signin, *gateway.Refusal) {
			return nil, gateway.Signin{}, nil
		},
		// A turn on its tool's own login carries no stand-in: its path alone
		// names it, and its calls go to the vendor (gateway/own.go). Its
		// plan readings are keyed by the account this runner's probe read.
		Own: func(session, turn string) (gateway.Signin, bool) {
			g.mu.RLock()
			rn := g.rn
			g.mu.RUnlock()
			if rn == nil {
				return gateway.Signin{}, false
			}
			h, account, ok := rn.OwnLoginTurn(session, turn)
			return gateway.Signin{Subscription: h, Account: account}, ok
		},
	}
}

func gateRefusal(status int, why string) *gateway.Refusal {
	b, _ := json.Marshal(jobs.JobError{Error: why})
	return &gateway.Refusal{Status: status, ContentType: "application/json", Body: b}
}

// callToken is the stand-in a model call carries: as "Authorization: Bearer",
// or, for agy on the Gemini API, in X-Goog-Api-Key, as control's relay reads
// it (jobs/relay.go).
func callToken(r *http.Request) string {
	if tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return tok
	}
	return r.Header.Get("X-Goog-Api-Key")
}
