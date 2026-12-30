// Package runner takes jobs from the job queue and runs each one as a turn,
// through package run, in this process. It talks to the queue only through
// the runner protocol over HTTP (package jobs), the same whether the queue is
// in this process (agentbus up) or on another machine (agentbus runner).
//
// One job, one attempt, one turn: the attempt id is the turn id.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/runner/owndirs"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
	"github.com/staysup/agentbus/workspace"
)

// Config is what a runner needs.
type Config struct {
	Queue string // the queue's service, such as http://127.0.0.1:8787
	// EnrollToken adds the runner when StateFile holds no identity control
	// accepts. Empty: a machine signed in by agentbus login, which has none.
	EnrollToken string
	Name        string
	Labels      []string
	// Version is this runner's release, such as 0.6.0 ("dev" for a build from
	// a clone). The runner refuses to start against a control whose release is
	// older, so control is upgraded first. Empty, or either side not a release,
	// skips the check.
	Version string

	// Engine starts and stops the turns, and Store is the record it writes:
	// a turn's end and its reply are read from it.
	Engine *run.Engine
	Store  *store.Store

	// Workdir holds the copies releases before 0.7.7 made, one per session,
	// each named after its session. The runner names it and opens nothing there.
	Workdir string
	// Scratch holds the scratch folder of each session with no working folder,
	// named after the session (scratch.go), beside Workdir in the runner's
	// work folder. Empty: the runner takes no such session's turn.
	Scratch string
	// Caches holds each agent's build and package cache, named by the key its
	// turns act with (cache.go), beside Workdir. Empty: a turn in the box gets
	// none, and its tools' own places are refused.
	Caches string
	// Settings are the policy a turn runs under. Nil: the defaults.
	Settings settings.Store
	// StateFile keeps the runner's id and token across restarts, so a
	// session's later jobs still find the runner that holds its worktree.
	// Empty enrolls a new runner on every start.
	StateFile string

	// Folders are this machine's folders: the runner reports them, a job that
	// names their machine comes to this runner only, and it does the machine's
	// folder jobs (folders.go). Nil: a runner with no folders, which takes only
	// jobs that name no machine.
	Folders *folders.Registry
	// UserHome is the person's home folder on this machine: the ~ of a folder
	// a person typed. Empty is the process's own.
	UserHome string
	// LookPath and Environ are how the runner probes its harnesses for its
	// report (caps.go). Nil LookPath probes nothing.
	LookPath func(string) (string, error)
	Environ  func() []string
	// Wall probes the wall this runner can put around a turn (package wall),
	// after each harness probe; its report goes with the capabilities. Nil
	// reports no wall, so control sends this runner no walled job.
	Wall func(context.Context) wall.Result

	// Forward sends each turn's record to the control plane while the turn
	// runs (POST /api/v0/runner/attempts/{id}/record and /calls): a runner of a
	// server, whose Store is its own. Its agents then call control's API,
	// at Queue, with the turn token control minted. In agentbus up Store is
	// the control plane's and nothing is sent; its agents get control's
	// token too, as NoSecrets says.
	Forward bool
	// NoSecrets: this runner holds no credential. Its agents' model calls
	// carry the turn's stand-in (jobs.AttemptStarted.StandIn), never its
	// token, and control's gateway adds the real credential
	// (jobs/relay.go): on a runner of a server, and in
	// agentbus up, whose gateways add it in the same process. A turn
	// whose agent control has no credential for is refused before it starts
	// (jobs.AttemptStarted.Signin).
	NoSecrets bool

	// Retire, when it closes, makes the runner take no more jobs, and
	// nothing else: the runner reports that it is finishing
	// (queue.Capabilities.Finishing), the take loops end once the take under
	// way is answered (loop), the housekeeping that is no job's (the trim,
	// the outbox's drain) ends at once, and every job already taken
	// goes on exactly as on a runner that is not retiring, its start, its
	// turn and its end, until it ends or ctx does. Run returns once they
	// have. The built-in runner of agentbus up retires when up is started
	// from another build, so the next runner is the new one
	// (cmd/agentbus/builtin.go); a runner started with -finish-within retires
	// on SIGTERM, so a restart of its service lets its turns finish, and its
	// limit or a second signal ends ctx (#845).
	Retire <-chan struct{}
	// GiveUp is up's built-in runner's only, nil on every other runner: it
	// closes when control is gone and none of the runner's agents runs, as
	// when up stopped for good, so the runner leaves instead of waiting for
	// control for ever. Then a start control has not answered is dropped,
	// and a turn's end is tried stopTries more times and kept on disk for
	// the next runner (pending.go). Set, it also makes Enroll stop when
	// control does not answer its identity check or first report after a
	// restart (waitDown), since up may be gone.
	GiveUp <-chan struct{}

	// Storage is the runner's own folder, which it walks and reports by
	// kind with its disk's free space (storage.go). Nil reports none.
	Storage *Storage

	// Finishes is the folder where a turn's end waits until control has it
	// (pending.go). Empty keeps none.
	Finishes string
	// Outbox is the folder where each attempt's place in its record waits
	// until control holds it all (outbox.go). Empty keeps none: the record
	// then goes while the attempt runs, and with its end, only.
	Outbox string
	// Settled says no call of a turn is still being recorded on this
	// runner's gateways (gateway.Settle with no wait). Nil: always.
	Settled func(session, turn string) bool

	// StartHold, for tests only, holds a taken turn before its start until
	// something is at this path, or the runner stops
	// (AGENTBUS_TEST_START_HOLD).
	StartHold string
	// SetupHold, for tests only, holds a turn control started, before its
	// setup (its copy, its history), until something is at this path, or the
	// runner stops (AGENTBUS_TEST_SETUP_HOLD).
	SetupHold string
	// ProbeHold, for tests only, holds each CLI probe's beat, after its rows
	// are the runner's own and before the probe loop beats, until something
	// is at this path, or the runner stops (AGENTBUS_TEST_PROBE_HOLD). The
	// wall loop and the folder jobs beat in that moment as they would in a
	// real race with the probe's beat.
	ProbeHold string
	// StopWait bounds how long a runner waits for a stopped turn to end
	// before it lets go of the job. Zero means one minute.
	StopWait time.Duration
	// LimitAfter times a turn's time limit (queue.Spec.TimeLimit): the
	// channel it returns fires when the limit of d has run out. nil is the
	// machine's clock. A test hands its own clock.
	LimitAfter func(d time.Duration) <-chan time.Time
	HTTP       *http.Client
	Logf       func(format string, args ...any)
}

// ReasonRunnerStopped: the runner was shut down while the job ran, and
// stopped its turn.
const ReasonRunnerStopped = "runner_stopped"

// Runner is one enrolled runner.
type Runner struct {
	cfg Config
	// ctlProto is the runner protocol control said it speaks (its register
	// and heartbeat answers): 0 for a control that says none.
	ctlProto atomic.Int32
	// hist reads the sessions' history (history.go); nil reads this runner's
	// store.
	hist *History
	// removals counts the turns removed from the store, and swept is the
	// count a sweep that ended had seen when it began: a sweep is due while
	// they differ (trim.go). A count, not a yes or no, so a sweep that ends
	// after a newer removal leaves that removal's sweep due.
	removals, swept atomic.Int64
	id, token       string
	name            string // its name on control
	heartbeat       time.Duration
	lease           time.Duration
	// copies holds, by workspace, the attempts in each copy's line, oldest
	// first (holdCopy), under copiesMu.
	copiesMu sync.Mutex
	copies   map[workspace.CopyKey][]*copyHolder
	// cacheUse is the turns running with each agent's cache, by the key they
	// act with (cache.go).
	cacheUse uses[string]
	// agentUse is the turns running in each agent's own home, and homesMu is
	// held for reading while the homes are probed and for writing while one
	// is removed (removals.go).
	agentUse uses[ids.AgentID]
	homesMu  sync.RWMutex
	down     retry // the take loops' wait while control does not answer
	// entries are the outbox entries' locks and paces, by attempt
	// (entryOf).
	entriesMu sync.Mutex
	entries   map[string]*outEntry
	// answers counts the replies control itself sent to this runner's calls
	// (client, await.go): a wait for control reads from it whether control is
	// here while one call does not get through.
	answers atomic.Uint64
	// batch is the most bytes a record batch holds (batchCap): learned from
	// a proxy's 413s, halved on each and grown back after a run that went
	// through (sendLimit).
	batch      sendLimit
	clientOnce sync.Once
	counted    *http.Client
	// clock, for tests only: the waits between tries of a wait for control
	// (await). Nil is the machine's.
	clock func(time.Duration) <-chan time.Time
	// probed is the last probe's harnesses, under probeMu: every report
	// sends it (caps.go). probes counts the probes that set it, so a beat
	// knows whether control has had the latest (sentProbe).
	probeMu sync.Mutex
	probed  []harness.Report
	probes  int64
	// walled is the last wall probe, under probeMu: nil before the first.
	walled *wall.Result
	// homeLogins is the last probe of agents' homes, under probeMu
	// (homelogins.go): nil before the first. homeProbes counts those probes,
	// so a beat knows whether control has had the latest (sentHomeProbe).
	homeLogins []queue.HomeLogin
	homeProbes int64
	// storage is the last walk of the runner's folder, under probeMu: nil
	// before the first (storage.go). meter is that walk's state.
	storage *queue.StorageReport
	meter   meter
	// disk is what the storage loop keeps of the disk across walks: what it
	// cleared and the state it logged last (disk.go). Only that loop uses it.
	disk diskBook
	// privateOnce logs once that a file's own bytes could not be read
	// (private_darwin.go).
	privateOnce sync.Once
	// plansRead is each plan reading the probe loop last stamped, by
	// harness, account and window (stampPlans). Only the probe loop uses it.
	plansRead map[planKey]harness.PlanReading
	// The report's state, under beatMu (caps.go): gen is the report
	// generation, sentKey the report control last took and sentAt when, ask
	// that control wants the whole report with the next beat, and sentProbe
	// the probe (probes) whose rows control last took in a beat.
	gen       int64
	sentKey   string
	sentAt    time.Time
	ask       bool
	sentProbe int64
	// sentHomeProbe is the probe of agents' homes (homeProbes) whose rows
	// control last took in a beat.
	sentHomeProbe int64
	// probeEvery is the probe interval control gave, in nanoseconds; kick
	// asks the probe loop to probe at once (probeNow).
	probeEvery atomic.Int64
	kick       chan struct{}
	// homeKick asks the probe of agents' homes to probe at once.
	homeKick chan struct{}
	// busy counts the jobs this runner runs now (Busy), and agents the
	// agents it runs now (Agents): a job's agent ends before its end is sent.
	busy, agents atomic.Int32
	// turns counts the turns among busy: what a finishing runner reports it
	// still runs (queue.Finishing.Turns).
	turns atomic.Int32
	// names are the saved agents' names control gave with the latest turn's
	// start (jobs.AttemptStarted.AgentNames), under namesMu (AgentName).
	namesMu sync.Mutex
	names   map[string]string
	// beatMu keeps one report in flight at a time (beat).
	beatMu sync.Mutex
	// attempts are the running attempts by their turn, under attemptsMu
	// (turnattempts.go). A turn runs one attempt at a time.
	attemptsMu sync.Mutex
	attempts   map[string]*attempt
}

// state is what StateFile keeps.
type state struct {
	Runner      string `json:"runner"`
	Token       string `json:"token"`
	HeartbeatMS int64  `json:"heartbeat_ms"`
	LeaseMS     int64  `json:"lease_ms"`
}

// ErrNotSignedIn: the runner has no enrollment token (only the built-in
// runner of agentbus up has one), and control does not accept the identity
// agentbus login saved (refused, removed, or another control), or there is
// none.
var ErrNotSignedIn = errors.New("this machine has not joined this control, or control no longer accepts it: run agentbus join with control's address")

// Enroll adds the runner to the control plane: with the identity saved in
// StateFile (by an earlier enroll, or by agentbus login) when control still
// accepts it, else with the enrollment token. Without one it answers
// ErrNotSignedIn.
func Enroll(ctx context.Context, cfg Config) (*Runner, error) {
	if cfg.StopWait == 0 {
		cfg.StopWait = time.Minute
	}
	switch {
	case cfg.Engine == nil || cfg.Store == nil:
		return nil, errors.New("runner: an engine and its store are required")
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: jobs.MaxWait + 15*time.Second}
	}
	if cfg.Logf == nil {
		cfg.Logf = func(string, ...any) {}
	}
	if cfg.Labels == nil {
		cfg.Labels = []string{"agentbus"}
	}
	// One client for every call to control, with the long poll's limit. A
	// call that renews a lease runs out sooner, at a third of the lease
	// (attempt.post), and is sent again. Until 2026-12-20 calls other than
	// take ran out at 10 s (a guess), and a restart's first call that did
	// stopped the runner.
	fresh := func() *Runner {
		return &Runner{cfg: cfg, kick: make(chan struct{}, 1), homeKick: make(chan struct{}, 1), meter: meter{kick: make(chan struct{}, 1)}}
	}
	r := fresh()
	// A saved identity is used again when the control plane still knows it.
	// A restart waits for control as the take loops do (r.down): a call it
	// did not answer, answered 5xx or answered 2xx with a reply that could
	// not be read, is tried again until ctx ends, so a
	// control that is slow or away when the runner starts stops nothing.
	// up's built-in runner stops at status 0 instead (waitDown).
	if st, ok := loadState(cfg.StateFile); ok {
		var rn jobs.RunnerBeatReply
		var status int
		for {
			// Generation 0 names no report: the identity check alone. Control
			// answers the generation it holds, which this process counts on from.
			var err error
			status, err = call(ctx, r.client(), cfg.Queue+"/api/v0/runner/heartbeat", st.Token,
				jobs.RunnerBeat{Labels: cfg.Labels, Protocol: jobs.ProtocolVersion}, &rn)
			// A status control answered stands even when its body could not
			// be read, but a 2xx that could not be used is no answer.
			if status != 0 && status < 500 && (err == nil || status/100 != 2) {
				break
			}
			if !r.waitDown(ctx, status) {
				if err == nil {
					err = fmt.Errorf("runner: the saved runner's heartbeat answered %d", status)
				}
				return nil, err
			}
		}
		r.down.answered()
		if status == http.StatusOK {
			// A saved identity, from a restart or agentbus login, checks control
			// the same way a fresh enrol does: its reply carries the version.
			if refuseControl(rn.ControlVersion, cfg.Version) {
				return nil, oldControlErr(rn.ControlVersion, cfg.Version)
			}
			r.id, r.token, r.name = st.Runner, st.Token, rn.Name
			r.ctlProto.Store(int32(rn.Protocol))
			r.heartbeat, r.lease = time.Duration(st.HeartbeatMS)*time.Millisecond, time.Duration(st.LeaseMS)*time.Millisecond
			r.gen = rn.Generation
			r.setInterval(rn.ProbeMS)
			// What control holds is the last process's report. This one has
			// probed nothing yet, so before it takes any work it replaces it
			// with what it knows now: no wall, so control hands it no walled
			// turn before its own wall probe, as a fresh enroll does (found in
			// review 2026-12-02: a restart kept the old wall report, and a
			// Copy turn taken at once failed with no probe yet). It also
			// ends the last process's finishing (Capabilities.Finishing),
			// with which control would hand this one no job.
			// A report control did not answer, or answered 5xx, is sent again,
			// as the identity check is, until ctx ends (2026-12-20: one failed
			// report stopped the restarted runner), and so is a 409 or a 2xx
			// whose body could not be read (beat). A 401 or 404 (the identity
			// replaced since the check) falls back as the check's does, and
			// any other answer, a clean 204 too, is the error.
			for {
				ok, st := r.beat(ctx)
				if ok {
					r.down.answered()
					return r, nil
				}
				if st != 0 && st < 500 {
					status = st
					break
				}
				if !r.waitDown(ctx, st) {
					return nil, errors.New("runner: control did not take this runner's first report")
				}
			}
			if status != http.StatusUnauthorized && status != http.StatusNotFound {
				return nil, fmt.Errorf("runner: the saved runner's first report answered %d", status)
			}
			r = fresh() // nothing of the saved identity goes on
		}
		if status != http.StatusUnauthorized && status != http.StatusNotFound {
			return nil, fmt.Errorf("runner: the saved runner's heartbeat answered %d", status)
		}
	}
	if cfg.EnrollToken == "" {
		// Signed in by agentbus login, which saved the identity: there is
		// no enrollment token to fall back on.
		return nil, ErrNotSignedIn
	}
	var e jobs.Enrolled
	status, err := call(ctx, r.client(), cfg.Queue+"/api/v0/runner/register", cfg.EnrollToken,
		jobs.EnrollRequest{Name: cfg.Name, Labels: cfg.Labels, Protocol: jobs.ProtocolVersion,
			Capabilities: r.caps(nil, nil)}, &e)
	if err != nil {
		return nil, err
	}
	if status != http.StatusCreated {
		return nil, fmt.Errorf("runner: enroll answered %d", status)
	}
	// Upgrade control first: a runner refuses a control older than itself,
	// learned from the enroll reply. Such control reads the old record shape
	// this runner no longer writes (a review's verdict, a delivered reply) and
	// offers routes this runner's instructions no longer name, so it would
	// quietly lose work. A newer control, or an older runner on it, is fine.
	if refuseControl(e.ControlVersion, cfg.Version) {
		return nil, oldControlErr(e.ControlVersion, cfg.Version)
	}
	r.id, r.token, r.name = e.Runner.ID, e.Token, e.Runner.Name
	r.ctlProto.Store(int32(e.Protocol))
	r.heartbeat, r.lease = time.Duration(e.Heartbeat)*time.Millisecond, time.Duration(e.Lease)*time.Millisecond
	r.setInterval(e.ProbeMS)
	if cfg.StateFile != "" {
		if err := saveState(cfg.StateFile, state{e.Runner.ID, e.Token, e.Heartbeat, e.Lease}); err != nil {
			return nil, err
		}
	}
	return r, nil
}

// refuseControl says whether a runner of version mine refuses to start against
// a control whose reply carried controlVersion. A runner that is not a release
// (a dev build) never refuses. A release runner refuses a control that is an
// older release, and one that sent no version at all -- control before 0.6,
// which added the field -- since that is older than any 0.6 release.
func refuseControl(controlVersion, mine string) bool {
	if _, ok := parseRelease(mine); !ok {
		return false
	}
	return controlVersion == "" || controlOlder(controlVersion, mine)
}

// oldControlErr is the plain line a refused runner stops with.
func oldControlErr(controlVersion, mine string) error {
	had := controlVersion
	if had == "" {
		had = "a release before 0.6 (it does not report its version)"
	}
	return fmt.Errorf("control is %s, this runner is %s: upgrade control first", had, mine)
}

// controlOlder is true only when both are releases (major.minor.patch) and
// control is below mine. A "dev" or otherwise unparsable version is never
// older, so a developer's own builds are not blocked.
func controlOlder(control, mine string) bool {
	c, ok1 := parseRelease(control)
	m, ok2 := parseRelease(mine)
	if !ok1 || !ok2 {
		return false
	}
	for i := range c {
		if c[i] != m[i] {
			return c[i] < m[i]
		}
	}
	return false
}

// parseRelease reads major.minor.patch, dropping any -pre or +build suffix.
func parseRelease(v string) ([3]int, bool) {
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// ErrIdentityThere: SaveIdentity found an identity saved in its place.
var ErrIdentityThere = errors.New("runner: a runner's identity is already saved there")

// SaveIdentity keeps a runner's identity in path, the runner's StateFile, as
// Enroll reads it: what agentbus login does once the person approved the
// machine. It never replaces one already there (ErrIdentityThere), so of two
// logins on one data folder the first to be approved keeps it. Whole or not
// at all: written aside, then linked into place.
func SaveIdentity(path string, rn queue.Runner, token string, heartbeatMS, leaseMS int64) error {
	b, _ := json.Marshal(state{rn.ID, token, heartbeatMS, leaseMS})
	tmp := path + "." + queue.NewID("") + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return errors.New("runner: the state file could not be written")
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return ErrIdentityThere
		}
		return errors.New("runner: the state file could not be written")
	}
	return nil
}

// SavedID is the runner id in the identity file at path, or "". It reads
// the id alone, never the token.
func SavedID(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var st struct {
		Runner string `json:"runner"`
	}
	if json.Unmarshal(b, &st) != nil {
		return ""
	}
	return st.Runner
}

// SavedIdentity is the runner id and token in the identity file at path,
// as Enroll reads them, for agentbus login on the same machine, which reads
// a saved agent with the runner's own token. ok is false when path holds
// none Enroll would try.
func SavedIdentity(path string) (id, token string, ok bool) {
	st, ok := loadState(path)
	return st.Runner, st.Token, ok
}

// HasIdentity says path holds a runner's identity Enroll would try.
func HasIdentity(path string) bool {
	_, ok := loadState(path)
	return ok
}

func loadState(path string) (state, bool) {
	var st state
	if path == "" {
		return st, false
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm()&0o077 != 0 {
		return st, false
	}
	b, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(b, &st) != nil || st.Runner == "" || st.Token == "" {
		return st, false
	}
	return st, true
}

// saveState writes the state file with mode 0600, by rename, so a crash
// never leaves half a file.
func saveState(path string, st state) error {
	b, _ := json.Marshal(st)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return errors.New("runner: the state file could not be written")
	}
	if err := os.Rename(tmp, path); err != nil {
		return errors.New("runner: the state file could not be written")
	}
	return nil
}

// ID is the runner's id.
func (r *Runner) ID() string { return r.id }

// Name is the runner's name on control, as it was enrolled or joined.
func (r *Runner) Name() string { return r.name }

// Token is the runner's own token, for the settings it reads from the server
// (settings.Remote). It is never logged.
func (r *Runner) Token() string { return r.token }

// Run takes and runs jobs until ctx ends: in each turn lane (queue.Lane),
// one take at a time, running every job it gets beside the others, since
// control counts the lane's places (the delegated limit; interactive work is
// not counted); and, with its folders, as many as queue.FolderCapacity folder
// jobs besides, so a folder check never waits behind running turns. A job still
// running then has its turn stopped and is finished as failed with reason
// runner_stopped. A runner that retires (Config.Retire) takes no more jobs and
// returns once the jobs it took end, as they would have had it not retired.
func (r *Runner) Run(ctx context.Context) {
	// The reports go on while any job runs, and stop with the take loops:
	// when ctx ends, or once a retiring runner's last job ended.
	reportCtx, stopReports := context.WithCancel(ctx)
	var reports sync.WaitGroup
	reports.Add(1)
	go r.report(reportCtx, &reports)
	// The process sweep from the record: at start, then every SweepEvery
	// (procsweep.go).
	reports.Add(1)
	go func() {
		defer reports.Done()
		r.sweepLoop(reportCtx)
	}()
	// The walk of the runner's own folder, for the report's storage
	// (storage.go): at start, after each job, and once an interval.
	reports.Add(1)
	go func() {
		defer reports.Done()
		r.storageLoop(reportCtx)
	}()
	defer reports.Wait()
	defer stopReports()
	// A runner told to retire says so in its report at once (caps,
	// Capabilities.Finishing): control then hands it no job and answers its
	// takes under way, so it leaves at once when none runs.
	if r.cfg.Retire != nil {
		reports.Add(1)
		go func() {
			defer reports.Done()
			select {
			case <-r.cfg.Retire:
				r.beat(reportCtx)
			case <-reportCtx.Done():
			}
		}()
	}
	var wg sync.WaitGroup
	// What a runner before protocol 15 left in this store that control
	// holds goes, beside the jobs, never before them (trim.go).
	wg.Add(1)
	go func() {
		defer wg.Done()
		r.trim(ctx)
	}()
	// The ends a runner before this one could not send (pending.go), and
	// what control lacks of every attempt's record (outbox.go).
	r.sendKept(ctx, &wg)
	r.sendOutbox(ctx, &wg)
	for _, lane := range []queue.Lane{queue.LaneInteractive, queue.LaneDelegated} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.loop(ctx, lane, func(j queue.Job, a queue.Attempt) {
				wg.Add(1)
				r.busy.Add(1)
				turn := j.Kind == queue.KindTurn
				if turn {
					r.turns.Add(1)
				}
				go func() {
					defer wg.Done()
					defer r.busy.Add(-1)
					r.work(ctx, j, a)
					if turn {
						r.turns.Add(-1)
						// A finishing runner's report counts the turns it
						// still runs: one fewer now.
						if r.retiring() {
							r.beat(ctx)
						}
					}
				}()
			})
		}()
	}
	if r.cfg.Folders != nil {
		for range queue.FolderCapacity {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r.loop(ctx, queue.LaneFolders, func(j queue.Job, a queue.Attempt) {
					r.busy.Add(1)
					defer r.busy.Add(-1)
					r.work(ctx, j, a)
				})
			}()
		}
	}
	wg.Wait()
}

// AgentName is a saved agent's name by its id, as control named it with the
// latest turn's start; "" when it named none.
func (r *Runner) AgentName(id string) string {
	r.namesMu.Lock()
	defer r.namesMu.Unlock()
	return r.names[id]
}

// Agents is how many agents the runner runs now.
func (r *Runner) Agents() int { return int(r.agents.Load()) }

// Busy is how many jobs the runner runs now.
func (r *Runner) Busy() int { return int(r.busy.Load()) }

// Away is how long control has not answered the runner: zero while its takes,
// or a job's calls (await), are answered. A runner that retires takes nothing,
// so its jobs' calls alone say it.
func (r *Runner) Away() time.Duration { return r.down.away(time.Now()) }

// loop takes the jobs of lane, one take at a time, until ctx ends or the
// runner retires (Config.Retire), and hands each to do: a folder loop runs it
// before its next take, a turn lane's runs it beside the others.
// A job taken runs to its end either way; only ctx stops it.
//
// A take under way when the runner retires is not cut: control may have
// claimed a job for it already, in that same moment, and a runner that hung
// up would leave that job taken by no runner until its lease ran out. The
// take goes on to its answer, and a job it hands is run like any other, once.
// The runner's report that it is finishing, sent as it retires (Run), makes
// control answer such a take at once, with nothing.
func (r *Runner) loop(ctx context.Context, lane queue.Lane, do func(queue.Job, queue.Attempt)) {
	// takeCtx ends the pause between failed takes once the runner retires;
	// the take itself runs under ctx.
	takeCtx, cancel := r.untilRetired(ctx)
	defer cancel()
	// failed: the last take got no answer it could use. The next asks
	// control to answer at once, so the loop hears control is back the
	// moment it is, not a long poll later (answered, below).
	failed := false
	for takeCtx.Err() == nil {
		var t jobs.TakenWork
		wait := jobs.MaxWait.Milliseconds()
		if failed {
			wait = 0
		}
		status, err := call(ctx, r.client(), r.cfg.Queue+"/api/v0/runner/take", r.token,
			jobs.TakeRequest{WaitMS: wait, Protocol: jobs.ProtocolVersion, Lane: lane}, &t)
		failed = ctx.Err() == nil && (err != nil || (status != http.StatusOK && status != http.StatusNoContent))
		switch {
		case ctx.Err() != nil:
			// The runner stops: a job control handed out as the take was
			// given up is taken with no runner, and its lease runs out.
			return
		case err != nil || (status != http.StatusOK && status != http.StatusNoContent):
			wait, grew := r.down.failed(time.Now())
			if grew {
				r.cfg.Logf("%s", retryLine(r.cfg.Queue, "a take", status, wait))
			}
			sleep(takeCtx, wait)
			continue
		case r.down.answered():
			r.cfg.Logf("control at %s answers again", r.cfg.Queue)
			// A report control did not take while it was away (a beat
			// failed: r.ask, or a probe not yet sent) goes now, on the take
			// loops' own wait, not at the next probe an interval later; a
			// beat with nothing owed sends nothing (beat). One loop sees
			// the answer (answered resets the wait), so one beat goes.
			// (2026-12-23: a new runner whose first report met a stopped
			// control was routed no turn for a minute after it was back.)
			// On a goroutine of its own: the job this take returned starts
			// now, its lease running, whatever the beat waits on (Fable
			// 2026-12-23). Beats are one at a time (beatMu), and one sent
			// as the runner stops ends with ctx.
			go r.beat(ctx)
		}
		switch {
		case status == http.StatusNoContent:
			continue
		case t.Job == nil || t.Attempt == nil:
			continue
		}
		do(*t.Job, *t.Attempt)
	}
}

// attempt is one attempt in progress: its events not yet sent, and what its
// heartbeats have heard.
type attempt struct {
	r   *Runner
	job queue.Job
	a   queue.Attempt
	// run is the runner's context the attempt works under (work): what a
	// call that waits for control (History.read) stops waiting with. Nil
	// for an attempt no work holds (entryAttempt, a kept end).
	run context.Context
	// ran says the job's session has run a model turn before, as control's
	// record reads it at the turn's start: the turn continues it.
	ran bool
	// finishing: the attempt's finish has begun, so it reads no more of its
	// session's history for any turn (attemptOf).
	finishing atomic.Bool

	mu      sync.Mutex
	next    int64 // the next event's sequence number
	pending []queue.AttemptEvent

	// wallNoSockets is the shape of the turn's wall, from the one reading
	// of the probe that allowed the turn (wallReading).
	wallNoSockets bool

	cancel, stale chan struct{} // closed when a heartbeat hears it
	// signin is control's word that the turn's agent can get no
	// credential from it now (jobs.AttemptStarted.Signin).
	signin string
	// settings are the rules control took for the turn when the attempt
	// started, or rulesErr why it has none (jobs.AttemptStarted).
	settings              *settings.RunnerSettings
	rulesErr              *settings.Error
	agent                 *jobs.TurnAgent // the turn's saved agent (jobs.AttemptStarted.Agent)
	cancelOnce, staleOnce sync.Once
	// notes are the notes of the turn's session control has sent and the
	// turn has not been given yet; given, those it was given (notes.go).
	notes []queue.Note
	given map[int64]queue.Note
	// confirmed: the notes of given a call carried that the vendor
	// accepted, which the finish names (givenNotes).
	confirmed map[int64]bool
	// local is the last id of a note the runner gave itself (localNote).
	local int64

	// The workspace, once known: its folder, and for a session's first job
	// the workspace to record. AgentBus keeps no record of what a turn changes
	// there. session is the turn's session once it started. ref is the folder
	// reference of a session's first job, for the record.
	folder  string
	ref     string
	ws      *queue.Workspace
	session string

	agentOn bool // counted in Agents (agentStarted), under mu

	// token is the attempt's turn token, minted by control (jobs.AttemptStarted),
	// and standIn its agent's model credential, minted with it. Whether the
	// turn runs on its tool's own login is a.OwnLogin, as control's start
	// pinned it: set under mu, as the gateway reads it. ownClosed: the
	// agent has ended, so no call of the turn goes to the vendor on its own
	// login any more (CloseOwnLogin).
	token, standIn string
	ownClosed      bool
	// outbox: the attempt's record goes through the outbox (outbox.go), and
	// forward keeps its cursor on disk; outSession is the session its
	// record was last sent in.
	outbox     bool
	outSession string
	// refused: control's last answer to a batch of the record refused it;
	// fived: it answered with a 5xx. fives is how many outbox passes in a
	// row got a 5xx for the same batch, kept on disk with the entry, and
	// outOpened when the attempt entered the outbox (outbox.go).
	refused, fived bool
	fives          int
	// heard is the last record batch's verdict (send, await.go), which a
	// wait for control reads (flushSession). unreached: a final send's wait
	// ended with control here and the batch not getting through (send);
	// deliver lets the finish go on it, the record staying in the outbox.
	heard     verdict
	unreached bool
	// tooLarge: a proxy before control refused one item of the record
	// alone as larger than its body limit (send); flushTooLarge: a flush of
	// the session's earlier turns failed on it (flushSession), so the turn
	// fails with FlushTooLarge.
	tooLarge, flushTooLarge bool
	// noRoom: control had no room for an event of the record sent in parts
	// (sendEvent); flushNoRoom: a flush failed on it, so the turn fails with
	// FlushNoRoom.
	noRoom, flushNoRoom bool
	outOpened           time.Time
	// sent is what of the turn's record control holds (record.go).
	fwdMu sync.Mutex
	sent  sent
}

func (at *attempt) path(op string) string {
	return at.r.cfg.Queue + "/api/v0/runner/attempts/" + at.a.ID + "/" + op
}

// ReasonChangesNotKept: a turn ran in a copy as its runner was updated to one that
// reads none (keptOfCopy), so what it changed there was not kept.
const ReasonChangesNotKept = "changes_not_kept"

// failNotKept makes a finish that would say finished say failed, as changes
// not kept, with message as its error.
func failNotKept(f *queue.Finish, message string) {
	if f.Status != queue.Finished {
		return
	}
	res, _ := queue.ReadResult(f.Result)
	res.State = "failed"
	res.Error, res.ErrorOf = message, nil
	f.Status, f.Reason, f.Result = queue.Failed, ReasonChangesNotKept, mustJSON(res)
}

// copyHolder is one attempt in a copy's line (holdCopy): its job, and a channel
// closed when it lets go.
type copyHolder struct {
	job  queue.Job
	done chan struct{}
}

// waitsFor is the one rule of who goes ahead of whom in a copy. Every attempt
// waits for every earlier attempt in its copy, a turn or command control
// declared lost whose process has not stopped yet among them. The one exception
// is control's own (queue.Passes): a turn passes an earlier command. A
// command, a removal, and any kind added later wait for everything earlier.
func (h *copyHolder) waitsFor(earlier *copyHolder) bool {
	return !queue.Passes(h.job, earlier.job)
}

// holdCopy puts at in its copy's line, waits for every earlier attempt there
// that it waits for (copyHolder.waitsFor), and holds its place until release.
// It says false, holding nothing, when control answered that at is no longer
// current, or ctx ended, while it waited: an attempt control decided lost may
// still run here until this runner hears of it (lease.go). A job with no copy
// of its own (a folder's, a home's) holds nothing.
func (r *Runner) holdCopy(ctx context.Context, at *attempt) (release func(), ok bool) {
	switch at.job.Kind {
	case queue.KindFolder, queue.KindHome, queue.KindProcesses, queue.KindRemove:
		// A removal takes the line itself, once it is reclaimDisk's
		// (reclaimRecorded).
		return func() {}, true
	}
	key := copyKeyOf(at.job)
	if key.IsZero() {
		return func() {}, true
	}
	me, ahead := r.joinLine(key, at.job)
	if len(ahead) > 0 {
		r.cfg.Logf("job %s attempt %d: waits for %d attempt(s) before it in its copy", at.job.ID, at.a.Number, len(ahead))
	}
	return r.waitLine(ctx, key, me, ahead, at.stale)
}

// waitForCopy takes a place in the line of the copy key that waits for
// everything before it, and that everything after waits for, until release. It
// says false, holding nothing, when stale closed or ctx ended first.
func (r *Runner) waitForCopy(ctx context.Context, key workspace.CopyKey, stale <-chan struct{}) (release func(), ok bool) {
	me, ahead := r.joinLine(key, queue.Job{Kind: holdClear})
	return r.waitLine(ctx, key, me, ahead, stale)
}

// joinLine puts an attempt of job at the end of the line of the copy key, and
// answers its place and the places it waits for (waitsFor).
func (r *Runner) joinLine(key workspace.CopyKey, job queue.Job) (me *copyHolder, ahead []*copyHolder) {
	me = &copyHolder{job: job, done: make(chan struct{})}
	r.copiesMu.Lock()
	defer r.copiesMu.Unlock()
	if r.copies == nil {
		r.copies = map[workspace.CopyKey][]*copyHolder{}
	}
	for _, h := range r.copies[key] {
		if me.waitsFor(h) {
			ahead = append(ahead, h)
		}
	}
	r.copies[key] = append(r.copies[key], me)
	return me, ahead
}

// waitLine waits until every place of ahead has let go of the copy key.
func (r *Runner) waitLine(ctx context.Context, key workspace.CopyKey, me *copyHolder, ahead []*copyHolder, stale <-chan struct{}) (release func(), ok bool) {
	release = func() { r.leaveCopy(key, me) }
	for _, h := range ahead {
		select {
		case <-h.done:
		case <-stale:
			release()
			return nil, false
		case <-ctx.Done():
			release()
			return nil, false
		}
	}
	return release, true
}

// leaveCopy takes me out of the line of the copy key, and lets go of every
// attempt that waits for it.
func (r *Runner) leaveCopy(key workspace.CopyKey, me *copyHolder) {
	r.copiesMu.Lock()
	line := r.copies[key]
	for i, h := range line {
		if h == me {
			line = append(line[:i:i], line[i+1:]...)
			break
		}
	}
	if len(line) == 0 {
		delete(r.copies, key)
	} else {
		r.copies[key] = line
	}
	r.copiesMu.Unlock()
	close(me.done)
}

// holdClear is the kind of a place in a line that a removal takes
// (reclaimRecorded): every attempt that comes after it waits for it.
const holdClear = "\x00clear"

// agentStarted counts the attempt as an agent of its runner (Agents), until
// agentEnded.
func (at *attempt) agentStarted() {
	at.mu.Lock()
	defer at.mu.Unlock()
	if !at.agentOn {
		at.agentOn = true
		at.r.agents.Add(1)
	}
}

// agentEnded stops counting the attempt as an agent of its runner, if it
// was.
func (at *attempt) agentEnded() {
	at.mu.Lock()
	defer at.mu.Unlock()
	if at.agentOn {
		at.agentOn = false
		at.r.agents.Add(-1)
	}
}

// post calls the attempt's op on control.
func (at *attempt) post(ctx context.Context, op string, body, out, errOut any) (int, error) {
	if c, ok := body.(jobs.AttemptCall); ok {
		c.Protocol = jobs.ProtocolVersion
		body = c
	}
	renews := op == "heartbeat" || op == "start"
	call := context.WithoutCancel(ctx)
	if renews {
		// A call that renews the lease runs out at a third of it, so a reply
		// held up leaves time to send it again (its loop does) before the
		// lease ends: the client's own limit is the long poll's, past a lease.
		var cancel context.CancelFunc
		call, cancel = context.WithTimeout(call, at.r.renewWithin())
		defer cancel()
	}
	status, err := callErr(call, at.r.client(), at.path(op), at.r.token, body, out, errOut)
	if err == nil && status == http.StatusOK && renews {
		at.r.down.heard()
	}
	return status, err
}

// renewWithin is how long a call that renews a lease may take: a third of
// the lease control handed out, or of jobs.Lease before it did.
func (r *Runner) renewWithin() time.Duration {
	if r.lease > 0 {
		return r.lease / 3
	}
	return jobs.Lease / 3
}

// gone says control answered that the attempt is no longer current: control
// decided its end (lease.go), so nothing of it is this runner's to send.
func (at *attempt) gone() bool {
	select {
	case <-at.stale:
		return true
	default:
		return false
	}
}

func (at *attempt) event(kind string, data any) {
	b, _ := json.Marshal(data)
	at.mu.Lock()
	defer at.mu.Unlock()
	at.pending = append(at.pending, queue.AttemptEvent{Seq: at.next, Time: time.Now().UTC(), Kind: kind, Data: b})
	at.next++
}

// flush sends the pending events, at most jobs.MaxBatch at a time. A batch
// the control plane already holds, in part or whole, is stored once. A batch
// that fails stays pending for the next flush. It says whether control
// answered: false only while it is out of reach or answers 5xx.
func (at *attempt) flush(ctx context.Context) bool {
	for {
		at.mu.Lock()
		n := min(len(at.pending), jobs.MaxBatch)
		batch := append([]queue.AttemptEvent(nil), at.pending[:n]...)
		at.mu.Unlock()
		if n == 0 {
			return true
		}
		var ack jobs.EventBatchAck
		status, err := at.post(ctx, "events",
			jobs.EventBatch{Number: at.a.Number, Offset: batch[0].Seq, Events: batch}, &ack, nil)
		if err != nil || status >= 500 {
			return false
		}
		if status != http.StatusOK {
			return true // refused: the finish says why
		}
		at.mu.Lock()
		at.pending = at.pending[n:]
		at.mu.Unlock()
	}
}

func (at *attempt) lastSeq() int64 {
	at.mu.Lock()
	defer at.mu.Unlock()
	return at.next - 1
}

// finish ends the attempt. The turn's end is kept on disk first (pending.go),
// and taken off once control has it, so a runner that leaves before control
// is back leaves it to the next runner of this machine. Each step waits for
// control while the attempt is live (await, forEnd): a heartbeat
// that control answers, then the attempt's events, the turn's record and the finish itself, each safe to send
// again. Once the attempt is gone (control said it is not current, or its
// lease ran out) control ends it, and nothing is kept.
func (at *attempt) finish(ctx context.Context, f queue.Finish) {
	// From its finish on, control may hand the session's next turn out, so
	// this attempt serves no more history reads (history.go, attemptOf):
	// they go through the next turn's own attempt.
	at.finishing.Store(true)
	// A turn that ended failed is when a login most often went away: the
	// report says so at once, not at the next interval.
	if f.Status == queue.Failed {
		at.r.probeNow()
	}
	// Its agent, if any, has ended: a runner may leave while the end is
	// sent, which waits for control and is kept on disk meanwhile.
	at.agentEnded()
	if at.job.Kind == queue.KindTurn && f.Reason == queue.ReasonSetup {
		at.r.dropEmptyScratch(at)
	}
	// The notes the turn was given go with its end, so control ends their
	// messages' queued jobs before the lane frees (queue/notes.go). Its
	// calls have settled by now: each was answered, or handed its notes
	// back (gateway Rewrite.Replied, 0 when the agent closed the call).
	if at.job.Kind == queue.KindTurn {
		f.Notes = at.givenNotes()
	}
	at.r.keep(at, f)
	if at.deliver(ctx, f) || at.gone() {
		at.r.unkeep(at)
	}
}

// deliver sends the attempt's end to control, and says whether control has it.
//
// Each step waits for control by the runner's one rule (await, forEnd): for
// as long as control is away, and until the attempt is no longer control's.
// When control is here and one step does not get through (await.go), that
// step ends with what the runner knows, so a turn's end is never held for
// ever by one call while its heartbeats keep its lease. The heartbeat and
// the finish, which carry the outcome, are tried for at least the attempt's
// lease first (forOutcome):
//   - the heartbeat, or the finish itself: deliver ends with the end kept on
//     disk (pending.go). The attempt's heartbeats stop with its work, so
//     control ends it by its lease (runner_lost), as for a runner it lost:
//     the finish is the one word the runner has for control, and none of it
//     gets through. Nothing runs twice, and the record already sent stands.
//   - the attempt's events: the finish goes, and control notes the events it
//     lacks (ExpectedSeq above LastSeq).
//   - the turn's record: the finish goes, the record stays in the outbox for
//     the drain, and control closes the run whose end it did not get
//     (jobs.closeOpenRuns), as when it refuses the record.
func (at *attempt) deliver(run context.Context, f queue.Finish) bool {
	ctx := context.WithoutCancel(run)
	waitAs := func(kind waitKind, try func() verdict) awaitEnd {
		return at.await(run, kind, func(context.Context) verdict { return try() })
	}
	wait := func(try func() verdict) awaitEnd { return waitAs(forEnd, try) }
	answeredIf := func(ok bool) verdict {
		if ok {
			return heard
		}
		return noAnswer
	}
	if end := waitAs(forOutcome, func() verdict {
		status, err := at.post(ctx, "heartbeat", jobs.AttemptCall{Number: at.a.Number}, &jobs.AttemptBeat{}, nil)
		return verdictOf(status, err)
	}); end != awaitHeard {
		at.endUnreached(end, "its heartbeat")
		return false
	}
	at.claim(&f)
	if end := wait(func() verdict { return answeredIf(at.flush(ctx)) }); end == awaitUnreached {
		at.r.cfg.Logf("job %s: control answers this runner, but the attempt's events do not get through; its finish goes without them", at.job.ID)
	} else if end != awaitHeard {
		return false
	}
	// The turn's record goes before its finish, and a finish never goes
	// without control's answer to it while control is away: with none, the
	// end stays kept on disk for the next runner (pending.go), which sends the
	// record again from the turn's start. A batch control refused is its
	// answer: the finish goes, and control closes the run it did not get
	// (jobs.closeOpenRuns); and so does a batch that does not get through
	// while control is here (send: at.unreached), its record kept in the
	// outbox.
	at.mu.Lock()
	at.unreached = false
	at.mu.Unlock()
	if _, answered := at.forward(run, at.sessionOf(f), true); !answered {
		at.mu.Lock()
		unreached := at.unreached
		at.mu.Unlock()
		if !unreached {
			return false
		}
	}
	f.LastSeq = at.lastSeq()
	if end := waitAs(forOutcome, func() verdict {
		var j queue.Job
		status, err := at.post(ctx, "finish", jobs.Finishing(at.a.Number, f), &j, nil)
		v := verdictOf(status, err)
		switch {
		case v == heard && status == http.StatusOK:
			at.r.down.heard()
			at.r.cfg.Logf("job %s attempt %d %s %s", at.job.ID, at.a.Number, f.Status, f.Reason)
		case v == heard:
			at.r.cfg.Logf("job %s finish refused: %d", at.job.ID, status)
		}
		return v
	}); end != awaitHeard {
		at.endUnreached(end, "its finish")
		return false
	}
	return true
}

// endUnreached logs a turn's end that does not get through to control while
// control answers the runner's other calls (deliver): what, such as "its
// finish", is the step. Any other end of the wait logs nothing here.
func (at *attempt) endUnreached(end awaitEnd, what string) {
	if end == awaitUnreached || end == awaitUnusable {
		at.r.cfg.Logf("job %s: control answers this runner, but %s does not get through; the end is kept, and control ends the attempt when its lease runs out", at.job.ID, what)
	}
}

// MaxRecordBatch bounds the event bytes of one record batch, under the
// protocol's body limit.
const MaxRecordBatch = jobs.MaxBody * 3 / 4

// batchCap is the most bytes a record batch of this runner holds now:
// MaxRecordBatch, or less once a proxy refused a batch as too large
// (shrinkBatch).
func (r *Runner) batchCap() int { return int(r.batch.Cap(MaxRecordBatch)) }

// batchWent notes a record batch control took: after a run of them the
// size learned grows back (sendLimit.Went).
func (r *Runner) batchWent(size int) { r.batch.Went(MaxRecordBatch, int64(size)) }

// shrinkBatch halves the batch size after a proxy refused a batch of size
// bytes as too large (an unmarked 413): the same items go again in batches
// of at most half of it, down to one item each (send, attach). The size
// grows back after a run of batches that went through (sendLimit); a
// runner that starts learns it again, one refusal per halving.
func (r *Runner) shrinkBatch(size int) {
	if half, smaller := r.batch.Refused(int64(size)); smaller {
		r.cfg.Logf("runner.record_too_large bytes=%d: a proxy before control refused a record batch as too large; batches now hold at most %d bytes", size, half)
	}
}

// claim names, for a turn that started, its session and the workspace it ran
// in, so the session's later jobs come to this runner.
func (at *attempt) claim(f *queue.Finish) {
	if at.ws != nil && at.session != "" && at.job.Kind == queue.KindTurn {
		f.Session, f.Workspace = at.session, at.ws
	}
}

// heartbeats tells control the attempt runs, every heartbeat interval until
// done closes, on its own goroutine, so a slow framework call never holds one
// up. It closes cancel when the control plane asks the job to stop, and stale
// when control answers that the attempt is no longer current: control's
// decision, the only one that ends an attempt here (lease.go).
func (at *attempt) heartbeats(ctx context.Context, done <-chan struct{}) {
	t := time.NewTicker(at.r.heartbeat)
	defer t.Stop()
	local := localRuns{}
	defer local.end()
	for {
		select {
		case <-done:
			return
		case <-at.stale:
			return
		case <-t.C:
		}
		var b jobs.AttemptBeat
		var e jobs.JobError
		status, err := at.post(ctx, "heartbeat", jobs.AttemptCall{Number: at.a.Number}, &b, &e)
		switch {
		case err == nil && status == http.StatusOK:
			if b.Cancel {
				at.cancelOnce.Do(func() { close(at.cancel) })
			}
			at.heardNotes(b.Notes)
			local.heard(ctx, at, b.LocalCalls)
		case err == nil && (e.Stale || status == http.StatusNotFound):
			at.staleOnce.Do(func() { close(at.stale) })
			return
		}
	}
}

// HoldUntil waits until something is at path, or ctx ends: a test hook's
// hold (StartHold, ProbeHold, and control's take hold, holdTake in
// cmd/agentbus), which the test lets go by writing the file.
func HoldUntil(ctx context.Context, path string) {
	for {
		if _, err := os.Lstat(path); err == nil || ctx.Err() != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (r *Runner) work(ctx context.Context, job queue.Job, a queue.Attempt) {
	at := &attempt{r: r, job: job, a: a, next: 1, run: ctx,
		cancel: make(chan struct{}), stale: make(chan struct{})}
	if r.cfg.StartHold != "" && job.Kind == queue.KindTurn {
		// Test only (AGENTBUS_TEST_START_HOLD): the moment between a turn's
		// take and its start, held open until the test lets it go, so it can
		// stop control in it.
		r.cfg.Logf("test.start_hold job=%s", job.ID)
		HoldUntil(ctx, r.cfg.StartHold)
	}
	// start is safe to send again: a lost reply is retried until control
	// answers, by the runner's one rule (await.go). A stale answer means the
	// job is no longer ours. A runner that retires sends it on as any runner
	// does: control may have made the attempt running already, and its
	// answer lost, so a start given up would end the turn runner_lost
	// unrun (CodeRabbit on #856). A runner that stops, or up's runner that
	// gives up on control (Config.GiveUp), drops a start it could not send:
	// nothing was spent, and control queues the job again when it starts
	// (queue.RenewLeases), or when its lease runs out, as it does for a start
	// that does not get through while control answers the runner's other
	// calls. (Review t_fe36d3855a58fd0f P1: a stopped runner's start loop
	// must end, never spin.)
	var st jobs.AttemptStarted
	starting, stopStarting := context.WithCancel(ctx)
	go func() {
		select {
		case <-r.cfg.GiveUp:
		case <-starting.Done():
		}
		stopStarting()
	}()
	var status int
	startEnd := at.await(starting, forStart, func(context.Context) verdict {
		var err error
		var e jobs.JobError
		status, err = at.post(ctx, "start", jobs.AttemptCall{Number: a.Number}, &st, &e)
		return verdictOf(status, err)
	})
	stopStarting()
	if startEnd != awaitHeard || status != http.StatusOK {
		r.cfg.Logf("job %s start failed: %d", job.ID, status)
		return
	}
	at.mu.Lock()
	at.token, at.standIn, at.signin, at.a.OwnLogin = st.Token, st.StandIn, st.Signin, st.Attempt.OwnLogin
	at.settings = st.Settings
	at.agent = st.Agent
	if st.AgentNames != nil {
		r.namesMu.Lock()
		r.names = st.AgentNames
		r.namesMu.Unlock()
	}
	if st.RulesRefused != nil {
		at.rulesErr = st.RulesRefused.Err()
	}
	at.mu.Unlock()
	at.heardNotes(st.Notes)
	// What the job may change in the runner's folder is measured on every
	// walk while it runs, and once more after (storage.go).
	touched := touchOf(job)
	r.meter.jobBegan(touched)
	defer r.meter.jobEnded(touched)
	done := make(chan struct{})
	defer close(done)
	go at.heartbeats(ctx, done)
	// From its start on control the attempt counts as an agent of this
	// runner (Agents) until its agent ended, or never started: its setup and
	// the turn's start sent to control's record (Request.Recorded) come
	// before the agent, and a runner that left then would drop the turn.
	at.agentStarted()
	defer at.agentEnded()

	// The attempt is current on control now: the gateway's hold can find it by
	// turn and poll its decision while it holds an Ask (decide.go).
	r.registerAttempt(at)
	defer r.unregisterAttempt(at)
	// In the outbox before anything of the turn is recorded: a runner
	// stopped from here on leaves its record to the next one (outbox.go).
	if why := r.openOutbox(at); why != "" {
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: why})
		return
	}
	defer r.historyDone(at)
	defer r.endOutbox(context.WithoutCancel(ctx), at)

	at.event("attempt.started", map[string]any{"runner": r.id})
	// Its place in its copy's line (holdCopy): an attempt control decided
	// lost may still run here until this runner hears of it (lease.go), and
	// what must not overlap it waits.
	release, ok := r.holdCopy(ctx, at)
	if !ok {
		return // control ended it while it waited, or the runner stops
	}
	defer release()
	if st.Cancel {
		at.finish(ctx, queue.Finish{Status: queue.Cancelled})
		return
	}
	r.useFolders(job)
	switch {
	case job.Kind == queue.KindFolder:
		at.finish(ctx, r.folderWork(ctx, at))
		return
	case job.Kind == queue.KindHome:
		at.finish(ctx, r.homeWork(at))
		return
	case job.Kind == queue.KindProcesses:
		at.finish(ctx, r.processesWork(at))
		return
	case job.Kind == queue.KindRemove:
		if f, ok := r.removeWork(ctx, at); ok {
			at.finish(ctx, f)
		}
		return
	case job.Kind == queue.KindExec:
		if f, ok := r.execWork(ctx, at); ok {
			at.finish(ctx, f)
		}
		return
	case job.Kind != queue.KindTurn:
		// A kind this runner does not run, such as an apply or a discard of a
		// copy, or a command job (the person's "!" in 0.4): a control made it
		// before. It touches no folder and no copy.
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
			Result: mustJSON(queue.Result{Refused: fmt.Sprintf("this runner does not run jobs of kind %q", job.Kind), Status: http.StatusBadRequest})})
		return
	}
	// Its place in the record's order, kept before it uses its home and copy,
	// and its use of its agent's own home: a removal reads both (removals.go).
	if err := r.markRan(job); err != nil {
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
			Result: mustJSON(queue.Result{Refused: notMarked, Status: http.StatusInternalServerError})})
		return
	}
	if ag := job.Spec.AgentID; ag != "" && job.Spec.AgentHome == queue.HomeAgent {
		if !r.agentUse.use(ctx, at.stale, ag) {
			return // control ended it while it waited, or the runner stops
		}
		defer r.agentUse.leave(ag)
	}
	// Its use of its agent's cache, which nothing clears until it ends.
	started := false
	if key := job.Spec.AgentKey; key != "" {
		if !r.cacheUse.use(ctx, at.stale, key) {
			return // as above
		}
		defer r.cacheUse.leave(key)
		// A start that was refused is no use of it: a cache that stops its
		// agent's turns then goes by itself, as an idle one does.
		defer func() {
			if started {
				r.markCacheUsed(key)
			}
		}()
	}
	// A turn control stamped for a wall this runner cannot build is refused
	// before its place is made. This only refuses: whether the turn runs in a
	// wall, and in which shape, is read once its workspace is known (below).
	// A turn of a copy is refused for that (prepare), whatever the wall.
	if w := wallOf(job); w != "" && !queue.WorksInCopy(job.Spec, job.Workspace) {
		if msg, _ := r.wallReading(w); msg != "" {
			at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
				Result: mustJSON(queue.Result{Refused: msg, Status: http.StatusServiceUnavailable})})
			return
		}
	}
	if r.cfg.SetupHold != "" {
		// Test only (AGENTBUS_TEST_SETUP_HOLD): the moment between a turn's
		// start on control and its setup, held open until the test lets it
		// go, so it can stop control in it.
		r.cfg.Logf("test.setup_hold job=%s", job.ID)
		HoldUntil(ctx, r.cfg.SetupHold)
	}
	// A cancel, a stale attempt or the runner stopping ends the setup, as it
	// ends a running turn in follow (#95).
	refused := r.prepare(at)
	if refused != nil && r.setupStopped(ctx, at) {
		return
	}
	if refused != nil {
		// A refused setup starts no turn, so it claims no workspace.
		at.ws = nil
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: mustJSON(refused)})
		return
	}
	// One owner for "this turn runs in the box" (boxed), which the request is
	// built from too: the job, and the workspace's own answer (copyTurn). A continuation
	// queued by an older build can name a Copy workspace with no isolate in
	// its spec, so control never stamped it, and its wall was built in the
	// open shape on a runner that needs Unix sockets closed (found in review
	// 2026-11-29, t_d30bb016c76d34ec). The one reading of the probe allows
	// the turn and names its wall's shape.
	if r.boxed(at) {
		msg, noSockets := r.wallReading(queue.WallCopy)
		if msg != "" {
			at.ws = nil
			at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
				Result: mustJSON(queue.Result{Refused: msg, Status: http.StatusServiceUnavailable})})
			return
		}
		at.wallNoSockets = noSockets
	}
	// The session's earlier turns are read from control's record
	// (history.go): what this runner still holds of them goes there first,
	// and a turn whose history cannot be read there does not start.
	if sp := at.job.Spec; sp.Session != "" {
		if r.controlServesHistory() && !r.flushSession(ctx, string(sp.Session), at) {
			// A stop that ended the flush's wait for control ends the
			// turn as the stop asks (setupStopped).
			if r.setupStopped(ctx, at) {
				return
			}
			why := FlushFailed
			at.mu.Lock()
			switch {
			case at.flushTooLarge:
				why = FlushTooLarge
			case at.flushNoRoom:
				why = FlushNoRoom
			}
			at.mu.Unlock()
			at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
				Result: mustJSON(queue.Result{Refused: why, Status: http.StatusServiceUnavailable})})
			return
		}
		c, err := r.continuation(string(sp.Session))
		if err != nil {
			if r.setupStopped(ctx, at) {
				return
			}
			res := queue.Result{Refused: ErrControlRead.Error(), Status: http.StatusServiceUnavailable}
			at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: mustJSON(res)})
			return
		}
		at.ran = c.Ran
	}
	req := r.request(ctx, at)
	turn, err := r.cfg.Engine.Start(req)
	if err != nil {
		// What the engine recorded of the refused start (its run.ended and
		// the reason) goes to control's record, as a started turn's does.
		session := req.Session
		if session == "" {
			session = req.NewSession
		}
		at.forward(ctx, session, true)
		// A stop that ended a read's wait for control (History.read) ends
		// the turn as the stop asks, not as a refused start.
		if r.setupStopped(ctx, at) {
			return
		}
		res := queue.Result{Refused: "the turn could not be started", Status: http.StatusInternalServerError}
		var rf *run.Refusal
		if errors.As(err, &rf) {
			res.Refused, res.Status = rf.Msg, rf.Status
		}
		at.event("turn.refused", map[string]any{"status": res.Status})
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: mustJSON(res)})
		return
	}
	started = true
	at.session = turn.Session
	at.event("turn.created", map[string]any{"session": turn.Session, "turn": turn.ID})
	at.flush(ctx)
	// The turn's record reaches control while it runs (record.go).
	go at.live(ctx, done)
	r.follow(ctx, at, turn)
	// B15: no review teardown here. A review is a normal turn; its session and
	// copy follow the same lifecycle as any asked turn's (the ask app closes an
	// asked session when it is safe, later in milestone C).
}

// setupStopped ends an attempt whose setup a stop ended, as the stop asks
// and as follow ends a running turn: a stale attempt finishes nothing, a
// cancel is cancelled, and a runner stopping fails it with
// ReasonRunnerStopped. It answers false when no stop came, and the setup's own refusal stands.
func (r *Runner) setupStopped(ctx context.Context, at *attempt) bool {
	// The copy is let go only when a stop ends the turn here: with no stop,
	// the caller's own refusal stands with what the attempt holds, so a
	// first turn whose start was recorded still claims its workspace
	// (claim; Fable 2026-12-23: cleared first, control never learned the
	// session had a copy on this runner).
	res := mustJSON(queue.Result{Error: "the turn was stopped before it started"})
	select {
	case <-at.stale:
		at.ws = nil
		r.cfg.Logf("job %s attempt %d is no longer current; its setup was stopped", at.job.ID, at.a.Number)
		return true
	default:
	}
	select {
	case <-at.cancel:
		at.ws = nil
		at.finish(ctx, queue.Finish{Status: queue.Cancelled, Result: res})
		return true
	default:
	}
	if ctx.Err() != nil {
		at.ws = nil
		at.finish(ctx, queue.Finish{Status: queue.Failed, Reason: ReasonRunnerStopped, Result: res})
		return true
	}
	return false
}

// errStartNotSent: a turn's start could not be sent to control's record.
var errStartNotSent = errors.New("runner: the turn's start could not be sent")

// wallOf is the wall control's job says its turn runs in (queue.WallOf):
// queue.WallCopy, or "" for none, which only a job that asks for no box says.
// The runner decides nothing of it: whether the turn may
// have none is control's, settled as the attempt started (queue/box.go). It
// is never read from the job's stamp (Spec.Wall), which an older control may
// leave out.
func wallOf(job queue.Job) string { return queue.WallOf(job.Kind, job.Spec) }

// boxed says the attempt's turn runs in the box: its job says a wall.
func (r *Runner) boxed(at *attempt) bool { return wallOf(at.job) != "" }

// request is the turn the attempt runs. Its id is the job's turn. A turn
// job's first turn opens the session the queue named for it; a review opens
// one of its own, in the reviewed job's folder, as a normal turn (B12).
func (r *Runner) request(ctx context.Context, at *attempt) run.Request {
	sp := at.job.Spec
	req := run.Request{Turn: at.job.Turn, Prompt: sp.Prompt, Model: sp.Model, Workspace: string(sp.Workspace),
		IdempotencyKey: at.job.IdempotencyKey,
		// Who asked goes to the turn as a note of the runner's own, after
		// the history (run.Request.Note).
		Note: at.localNote}
	req.WallNoSockets, req.Scratch = at.wallNoSockets, string(sp.Scratch)
	// Git works in a boxed scratch as in any folder (queue's scratchBoxed):
	// the wall keeps no guard of git's names there. The folder of scratches says where the scratch is plain.
	if sp.ScratchBoxed {
		req.BoxedScratch = r.cfg.Scratch
	}
	// In the box, unless control's job says none.
	req.Boxed = r.boxed(at)
	// In the box its commands keep their caches in its agent's cache on this
	// runner, wherever the turn works, never in the person's cache folders.
	if r.boxed(at) {
		req.Cache = owndirs.AgentCacheDir(r.cfg.Caches, sp.AgentKey)
	}
	// The agent's token for the API is control's, always: the engine makes
	// none of its own (0.6.15). Its model calls carry the stand-in, not the
	// token.
	if at.token != "" {
		req.Token, req.APIURL = at.token, r.cfg.Queue
		req.ToolNames = func() ([]string, error) { return at.toolNames(ctx) }
		// The settings control took for the turn when its attempt started.
		req.Settings, req.RulesError = at.settings, at.rulesErr
	}
	if at.agent != nil {
		req.AgentName, req.AgentDescription, req.Install = at.agent.Name, at.agent.Description, at.agent.Install
	}
	// The turn's start is in control's record before its child starts: the
	// child may ask control at once for what control decides by that start (a
	// command, by turn.started's commands_run), and the record that goes live
	// later would come too late (2026-11-27: the gate's run_command test read
	// no limit for a turn of a current runner, 1 run in 5). Tried as a final
	// send is; a start control cannot take refuses the turn.
	if r.cfg.Forward {
		req.Recorded = func(session string) error {
			// From here the turn is in control's record, so the attempt names
			// its session at once: whatever ends the turn now, a child that
			// fails to start too, sends its run.ended to control at finish
			// (review P1, 2026-11-27: the session stayed open on control, and
			// its next turn got 409). Engine.Start calls this on the attempt's
			// own goroutine, before it returns.
			at.session = session
			if took, _ := at.forward(ctx, session, true); !took {
				return errStartNotSent
			}
			return nil
		}
	}
	// Control adds this runner's agents' credentials, and has none for
	// this agent now: the engine refuses the turn in control's words. The
	// agent's own credential is the stand-in control minted with the
	// token; a control that sent none is one from before stand-ins, and its
	// relay would want the turn token, which the agent never gets.
	// A turn on its tool's own login runs in this machine's real home, with
	// its login files open to it (run.Request.OwnLogin), or, when its agent's
	// home is its own, on that home's login only (run.Request.AgentHome).
	req.OwnLogin = at.a.OwnLogin
	if r.cfg.NoSecrets {
		req.StandIn, req.Signin = at.standIn, at.signin
		if at.standIn == "" && at.signin == "" && !at.a.OwnLogin {
			req.Signin = "control sent this turn no stand-in credential for its agent; update agentbus on control to this runner's version"
		}
	}
	// First turn vs continuation: the session is created before its first turn
	// (POST /api/v0/sessions), so sp.Session is always set. A session that has
	// not run a turn yet (only session.created) opens a fresh child in its
	// workspace; one with a prior run continues the conversation, on the agent
	// it names. It is told by whether the session RAN, not by its agent, which a
	// gateway session leaves empty.
	switch {
	case sp.Session != "" && at.ran:
		req.Session = string(sp.Session)
		// Whether AgentBus made the session is control's to say: only its
		// record holds session.created.
		req.Made = sp.Made
		req.Harness, req.AgentID, req.Access, req.KeyEnv, req.AgentModel = sp.Harness, sp.AgentID, sp.Access, sp.KeyEnv, sp.AgentModel
		req.AgentHome = sp.AgentHome == queue.HomeAgent
	default:
		req.Harness, req.Folder, req.FolderRef = sp.Harness, at.folder, at.ref
		req.AgentID, req.Access, req.KeyEnv, req.AgentModel = sp.AgentID, sp.Access, sp.KeyEnv, sp.AgentModel
		req.AgentHome = sp.AgentHome == queue.HomeAgent
		// The first turn opens the session the caller created for it.
		req.NewSession = string(sp.Session)
		if req.NewSession == "" {
			req.NewSession = at.job.Session
		}
	}
	// Work an agent asked for, and a delivered result, say so on their
	// turn.started, and place the turn's token in its request tree.
	l := at.job.Links
	if l.Chain != nil {
		req.Root, req.Depth = l.Chain.Root, l.Chain.Depth
	}
	switch {
	case l.Retry != nil:
		req.Origin = &event.Origin{Kind: event.OriginRetry, Session: at.job.Session, Turn: l.Retry.Of}
	case l.ResultOf != nil:
		req.Origin = &event.Origin{Kind: event.OriginResult, Session: l.ResultOf.Session, Turn: l.ResultOf.Turn,
			TurnKind: l.ResultOf.Kind, Agent: l.ResultOf.Agent, ReplyTo: l.ResultOf.ReplyTo,
			Automation: l.ResultOf.Automation, Run: l.ResultOf.Run}
	case l.Fired != nil:
		req.Origin = &event.Origin{Kind: event.OriginOn, On: l.Fired.On, Due: &l.Fired.Due}
	case l.Step != nil:
		req.Origin = event.StepOrigin(l.Step.Automation, l.Step.Run, l.Step.Step, l.AskedIn(), l.AskedBy())
	case l.Chain != nil && l.Chain.By != "":
		req.Origin = &event.Origin{Kind: event.OriginAsked, Session: l.Chain.BySession, Turn: l.Chain.By}
	}
	return req
}

// prepare finds where the job's turn works: its session's scratch, or a folder
// as it is, its own or its workspace's. A turn of a copy is refused first, by the
// one rule for it (queue.WorksInCopy): Copy is retired, and such a turn never
// falls through to the person's folder. Control refuses it as it is asked for, so
// one that gets here was queued by an older control. It answers why the job
// cannot run, or nil.
func (r *Runner) prepare(at *attempt) *queue.Result {
	if res := refuseCopy(at.job); res != nil {
		return res
	}
	sp := at.job.Spec
	// A session with no folder has no workspace, and nothing below is about it.
	if sp.Scratch != "" {
		return r.useScratch(at)
	}
	switch {
	case sp.Folder != "" || sp.FolderRef != "":
		// A session runs on the machine that holds its folder: this one.
		folder, ok := r.folderPath(sp.Folder, sp.FolderRef, sp.Machine)
		if !ok {
			return &queue.Result{Refused: folderUnknown, Status: http.StatusBadRequest}
		}
		at.folder, at.ref = folder, sp.FolderRef
		if at.ref == "" && r.cfg.Folders != nil {
			at.ref = folders.Ref(folder)
		}
		if info, err := os.Stat(folder); err != nil || !info.IsDir() {
			return nil // the engine refuses it, in its own words
		}
		at.ws = &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: at.ref}
	case at.job.Workspace != nil:
		at.folder = r.workspaceDir(*at.job.Workspace)
	default:
		// A turn's place -- its folder -- comes from its WORKSPACE, the one
		// source (his rule, 2026-11-21), not from a session continuation, which
		// is empty for a new or asked session that has not run a turn yet. A
		// direct workspace runs here: its folder is on its
		// workspace.created. A session the record places in no workspace, or one
		// whose workspace names no folder, has nowhere to run and is refused.
		// Since protocol 15 control names a direct workspace's folder on the
		// job (jobs.directFolder), and this runner's store, which removes what
		// control holds, is not read for it.
		if sp.Workspace != "" && !r.controlServesHistory() {
			if w, ok, err := r.cfg.Store.Workspace(sp.Workspace); err == nil && ok {
				if w.Mode != store.ModeDirect {
					return &queue.Result{Refused: queue.CopySessionRetired, Status: http.StatusGone}
				}
				at.folder = w.Folder
			}
		}
		if at.folder == "" && sp.Session != "" {
			// A legacy session with no workspace record of its own: its folder is
			// on its own run events, as the session's record holds them.
			if c, err := r.continuation(string(sp.Session)); err == nil && c.Known {
				at.folder = c.Folder
			}
		}
		if at.folder == "" && sp.Session != "" {
			return &queue.Result{Refused: "no such session", Status: http.StatusNotFound}
		}
	}
	return r.useFolder(at)
}

// refuseCopy refuses a turn or a command of a copy (queue.WorksInCopy), or nil.
func refuseCopy(job queue.Job) *queue.Result {
	if !queue.WorksInCopy(job.Spec, job.Workspace) {
		return nil
	}
	return &queue.Result{Refused: queue.CopySessionRetired, Status: http.StatusGone}
}

// workspaceDir is where a session's workspace is on this runner: a folder used
// as it is, or the path a session made before ids recorded.
func (r *Runner) workspaceDir(w queue.Workspace) string {
	if w.FolderRef != "" {
		if r.cfg.Folders != nil {
			p, _ := r.cfg.Folders.Path(w.FolderRef)
			return p
		}
		return ""
	}
	return w.Folder
}

// copyAsFolder refuses a job whose folder is in a copy this runner made, named
// by its path: AgentBus touches no copy.
const copyAsFolder = "this folder is in a copy AgentBus made, and Copy is retired, so nothing runs in it and nothing there was changed. " +
	"Copy what you want to keep to a folder of your own, and start a session there"

// useFolder readies a folder the job uses as it is (Direct): the turn changes
// it in place, and AgentBus keeps no record of those changes. A folder in a
// copy this runner made is no folder to work in.
func (r *Runner) useFolder(at *attempt) *queue.Result {
	if at.folder == "" {
		return nil // no folder: the engine still runs the turn, or refuses it
	}
	if within(r.cfg.Workdir, at.folder) {
		return &queue.Result{Refused: copyAsFolder, Status: http.StatusGone}
	}
	if !r.boxed(at) && r.inScratch(at.folder) {
		return &queue.Result{Refused: scratchAsFolder, Status: http.StatusForbidden}
	}
	return nil
}

// follow waits for the turn to end, then finishes the attempt with how it
// ended. A cancel or a shutdown stops the turn. A stale attempt stops the
// turn and finishes nothing: the queue has already settled it.
func (r *Runner) follow(ctx context.Context, at *attempt, turn *run.Turn) {
	// The agent is counted until its turn has ended, or the runner let go of
	// it (Agents), not while its end is sent.
	agentEnded := at.agentEnded
	quit, cancelCh := ctx.Done(), (<-chan struct{})(at.cancel)
	cancelled, shutdown, timedOut := false, false, false
	var limit <-chan time.Time // the turn's time limit, when it has one
	if s := at.job.Spec.TimeLimit; s > 0 && r.cfg.LimitAfter != nil {
		limit = r.cfg.LimitAfter(time.Duration(s) * time.Second)
	} else if s > 0 {
		t := time.NewTimer(time.Duration(s) * time.Second)
		defer t.Stop()
		limit = t.C
	}
	var stopWait <-chan time.Time // set once a stop is sent
	stop := func(why string) {
		at.event("turn.stop", map[string]any{"why": why, "running": r.cfg.Engine.Stop(turn.ID)})
		if stopWait == nil {
			stopWait = time.After(r.cfg.StopWait)
		}
	}
wait:
	for {
		select {
		case <-turn.Done():
			break wait
		case <-quit:
			// The runner is stopping, as the service is: the turn is
			// interrupted, not stopped by a person, so its next turn says
			// its agent was stopped.
			quit, shutdown = nil, true
			at.event("turn.stop", map[string]any{"why": ReasonRunnerStopped, "running": r.cfg.Engine.Interrupt(turn.ID)})
			if stopWait == nil {
				stopWait = time.After(r.cfg.StopWait)
			}
		case <-cancelCh:
			cancelCh, cancelled = nil, true
			stop("cancel")
		case <-limit:
			limit, timedOut = nil, true
			stop(queue.ReasonTimeout)
		case <-at.stale:
			stop("stale")
			select {
			case <-turn.Done():
			case <-time.After(r.cfg.StopWait):
			}
			r.cfg.Logf("job %s attempt %d is no longer current; its turn was stopped", at.job.ID, at.a.Number)
			return
		case <-stopWait:
			// The stop's SIGKILL came and went and the turn has not ended:
			// its run.ended waits on something. The job ends now and
			// says so; the turn ends on its own.
			agentEnded()
			at.event("turn.unended", map[string]any{"turn": turn.ID})
			res := queue.Result{Session: turn.Session, Error: "the turn was stopped and had not ended in time"}
			f := queue.Finish{Status: queue.Failed, Reason: ReasonRunnerStopped, Result: mustJSON(res)}
			if cancelled && !shutdown {
				f = queue.Finish{Status: queue.Cancelled, Result: mustJSON(res)}
			}
			at.finish(ctx, f)
			return
		}
	}
	agentEnded()
	// A harness that keeps its own list of models in the session's home
	// may have just written it: control hears of it now, not at the next
	// probe (run.Engine.Models).
	if h, ok := harness.Get(at.job.Spec.Harness); ok && h.Info().ModelsCache != "" {
		go r.beat(ctx)
	}
	end := turn.Ended()
	res := queue.Result{Session: turn.Session, ExitCode: &end.ExitCode, Stopped: end.Stopped, Unsettled: end.Unsettled, State: store.TurnFailed}
	if end.ExitCode == 0 {
		res.State = store.TurnCompleted
	}
	if list, err := r.cfg.Store.Turns(store.TurnQuery{Session: turn.Session, Turn: turn.ID, Limit: 1}); err == nil && len(list.Turns) > 0 {
		t := list.Turns[0]
		res.State, res.Error, res.ModelCalls, res.CostUSD = t.State, t.Error, t.ModelCalls, t.CostUSD
		if t.ErrorOf != nil {
			res.ErrorOf = mustJSON(t.ErrorOf)
		}
	}
	// A harness with no model: its result is its output's end and its exit
	// code, as a command's was. How long it ran is the record's, from the
	// turn's start to its end (queue.SpanReader), never this attempt's clock,
	// which misses the attempts before it. A turn stopped by its time limit
	// says so.
	noModel := false
	if h, ok := harness.Get(at.job.Spec.Harness); ok && h.Info().NoModel {
		noModel = true
		res.Output, res.OutputBytes = end.Output, end.OutputBytes
		// Its error line is its own stderr, already at the end of its output.
		res.Error, res.ErrorOf = "", nil
	}
	res.TimedOut = timedOut
	// The turn's reply is not copied into the result: it lives once in the
	// record (its model.responded event). Control reads a review's verdict,
	// and an asked result's reply, from there by the turn (store.TurnText).
	at.event("turn.ended", map[string]any{"state": res.State, "exit_code": end.ExitCode})
	f := queue.Finish{Result: mustJSON(res)}
	switch {
	case shutdown:
		f.Status, f.Reason = queue.Failed, ReasonRunnerStopped
	case timedOut:
		f.Status, f.Reason = queue.Failed, queue.ReasonTimeout
	case cancelled:
		f.Status = queue.Cancelled
	case res.State == store.TurnCompleted:
		// The record's word for a turn that ended well (A2A's): the store
		// read above sets it. Checked against "finished" until 2026-12-08,
		// which the store no longer says, so every turn ended failed.
		f.Status = queue.Finished
	case noModel:
		// A command line that exited non-zero, as a command's end said.
		f.Status, f.Reason = queue.Failed, queue.ReasonExit
	default:
		f.Status, f.Reason = queue.Failed, queue.ReasonAgent
	}
	at.finish(ctx, f)
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

// waitDown waits the take loops' retry (r.down) after a heartbeat of a
// restart (the identity check or the first report) that control did not
// answer (status 0) or answered with status, and says false once ctx ended.
// A runner that is stopping logs no retry. up's built-in runner
// (Config.GiveUp set) stops at status 0: up may be gone, nothing watches
// for that before Enroll returns (watchRetire, cmd/agentbus/builtin.go), and
// an up that still runs starts the next one. A runner that may retire
// (Config.Retire) waits, as every other runner does.
func (r *Runner) waitDown(ctx context.Context, status int) bool {
	if ctx.Err() != nil || (r.cfg.GiveUp != nil && status == 0) {
		return false
	}
	wait, grew := r.down.failed(clock.Now())
	if grew {
		r.cfg.Logf("%s", retryLine(r.cfg.Queue, "a heartbeat", status, wait))
	}
	select {
	case <-r.after(wait):
		return true
	case <-ctx.Done():
		return false
	}
}

// sleep waits d, or until ctx ends, and says whether it waited all of d.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// call POSTs body as JSON (or GETs with a nil body to a path that takes
// none), and decodes a 2xx reply into out.
func call(ctx context.Context, c *http.Client, u, token string, body, out any) (int, error) {
	return callErr(ctx, c, u, token, body, out, nil)
}

// continuation reads how session continues: from control's record through
// the History (history.go), or this runner's store when there is none.
func (r *Runner) continuation(session string) (store.Continuation, error) {
	if r.hist != nil {
		return r.hist.Continuation(session)
	}
	return r.cfg.Store.Continuation(session)
}

// callErr is call that also decodes an error reply into errOut.
// wireJSON is the rule a message to control is matched by: every string
// value, no key.
var wireJSON = &redact.JSONRule{}

func callErr(ctx context.Context, c *http.Client, u, token string, body, out, errOut any) (int, error) {
	return callLimit(ctx, c, u, token, body, out, errOut, 8<<20)
}

// callLimit is callErr reading at most limit bytes of the reply.
func callLimit(ctx context.Context, c *http.Client, u, token string, body, out, errOut any, limit int64) (int, error) {
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, err
		}
		// Everything a runner sends control leaves this process here: every
		// credential this runner handled is hidden in it (redact.Known), as in
		// its own record. Control never learns the value; only its place.
		// Every string value is matched, never a key: a message here is the
		// runner protocol's, not an event, so the event's own fields mean
		// nothing in it (a finish's result holds a command's output).
		b, _ = redact.Known.HideJSON(b, wireJSON)
		method, rd = http.MethodPost, bytes.NewReader(b)
	} else if out == nil {
		method = http.MethodPost // a POST with no body, such as a stop
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, unsent(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 && !jobs.FromControl(resp.Header) {
		// A status control did not send (a proxy's 404 or 502 while
		// control's container restarts) is no answer from control, never a
		// refusal, a stale attempt or control's own failure: every caller
		// waits it out as it does a dropped connection (Fable 2026-12-23: a
		// proxy's 404 to a heartbeat stopped a running turn). A 2xx is
		// read as it is: no proxy makes one up, and a control before 0.7.2
		// marks nothing, so its answers still stand.
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode == http.StatusRequestEntityTooLarge {
			// One status is read, for one purpose: a proxy with a body
			// limit (nginx's default is 1 MB) answers 413 for good, so the
			// runner sends less (send, deliver). It is still no answer from
			// control (errTooLarge is errNotControl), and ends nothing.
			return 0, errTooLarge
		}
		return 0, errNotControl
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	if err != nil {
		if timedOut(err) {
			return resp.StatusCode, errReplyTimedOut
		}
		return resp.StatusCode, errReplyUnread
	}
	if resp.StatusCode/100 == 2 {
		if out != nil && len(b) > 0 {
			if err := json.Unmarshal(b, out); err != nil {
				return resp.StatusCode, errReplyNotJSON
			}
		}
	} else if errOut != nil {
		_ = json.Unmarshal(b, errOut)
	}
	return resp.StatusCode, nil
}

// What a call to control (callLimit) answers when it gets no reply it can
// use. Each is fixed wording, never Go's own error text, which can quote a
// header; a caller tells them apart with errors.Is.
var (
	errUnsent        = errors.New("runner: the request could not be sent")
	errTimedOut      = errors.New("runner: the request could not be sent: control did not answer in time")
	errRefused       = errors.New("runner: the request could not be sent: control refused the connection")
	errStopped       = errors.New("runner: the request could not be sent: the runner stopped waiting")
	errReplyTimedOut = errors.New("runner: the reply could not be read: control did not finish it in time")
	errReplyUnread   = errors.New("runner: the reply could not be read")
	errReplyNotJSON  = errors.New("runner: the reply is not the expected JSON")
	errNotControl    = errors.New("runner: the reply did not come from control")
	// errTooLarge: a proxy, not control, refused the body as too large
	// (413). errors.Is reads it as errNotControl too.
	errTooLarge = fmt.Errorf("runner: a proxy refused the body as too large: %w", errNotControl)
)

// unsent names why a request got no reply, as one of callLimit's errors.
func unsent(err error) error {
	var op *net.OpError
	switch {
	case errors.As(err, &op) && op.Op == "dial" && !errors.Is(err, syscall.ECONNREFUSED):
		// No connection was made: control is away, or a firewall drops
		// the packets, not slow to answer.
		return errUnsent
	case timedOut(err):
		return errTimedOut
	case errors.Is(err, syscall.ECONNREFUSED):
		return errRefused
	case errors.Is(err, context.Canceled):
		return errStopped
	}
	return errUnsent
}

// timedOut says err is a deadline passing: the client's timeout, or its
// context's deadline.
func timedOut(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout()
}

// askFailed is a fixed line, for a log, of why a call to control got no
// reply it could use (callLimit's error err).
func askFailed(err error) string {
	switch {
	case errors.Is(err, errTimedOut), errors.Is(err, errReplyTimedOut):
		return "control did not answer in time"
	case errors.Is(err, errRefused):
		return "control refused the connection"
	case errors.Is(err, errStopped):
		return "the runner stopped waiting for control"
	case errors.Is(err, errReplyUnread), errors.Is(err, errReplyNotJSON):
		return "control's reply could not be read"
	case errors.Is(err, errUnsent):
		return "control could not be reached"
	}
	return "control could not be asked"
}
