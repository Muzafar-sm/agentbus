//go:build integration

package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/blobs"
	"github.com/staysup/agentbus/connector"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/racetest"
	"github.com/staysup/agentbus/testwait"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/isolation"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
	"github.com/staysup/agentbus/workspace"
)

// The test binary doubles as the fake agent. With RUNNER_FAKE_AGENT set it
// appends its folder and arguments to $RUNNER_FAKE_LOG, then follows its
// prompt (the last argument), one instruction a line:
//
//	write <path> <text>   writes text to path, in its folder
//	hold                  waits until the file $RUNNER_FAKE_LOG.go exists
//	exit <n>              exits with n
//	slowterm              ignores SIGTERM: only the stop's SIGKILL ends it
//	termnote              writes $RUNNER_FAKE_LOG.ready, and on SIGTERM writes
//	                      $RUNNER_FAKE_LOG.termed and goes on: only SIGKILL ends it
//	outlive               starts a copy of itself that ignores SIGTERM and goes
//	                      on once it does; the copy writes $RUNNER_FAKE_LOG.orphaned
//	                      once this agent has exited, and lives until SIGKILL or
//	                      $RUNNER_FAKE_LOG.release, so the turn's end waits out
//	                      the stop grace
//	alone                 holds $RUNNER_FAKE_LOG.copy locked until it exits;
//	                      when another agent holds it, writes $RUNNER_FAKE_LOG.overlap
//
// While the file $RUNNER_FAKE_LOG.hold exists, every turn holds first, as
// hold does: for a turn whose prompt the test does not write, a review's.
func TestMain(m *testing.M) {
	// Every fake agent skips the race exit pause (racetest).
	racetest.Setenv()
	if os.Getenv("RUNNER_FAKE_AGENT") == "1" {
		fakeAgent()
	}
	os.Exit(m.Run())
}

func fakeAgent() {
	cwd, _ := os.Getwd()
	log := os.Getenv("RUNNER_FAKE_LOG")
	b, _ := json.Marshal(fakeRun{Cwd: cwd, Args: os.Args[1:]})
	if f, err := os.OpenFile(log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		f.Write(append(b, '\n'))
		f.Close()
	}
	prompt := os.Args[len(os.Args)-1]
	if _, err := os.Stat(log + ".hold"); err == nil {
		prompt = "hold\n" + prompt
	}
	code := 0
	for _, line := range strings.Split(prompt, "\n") {
		f := strings.SplitN(line, " ", 3)
		switch f[0] {
		case "write":
			p := filepath.Join(cwd, f[1])
			os.MkdirAll(filepath.Dir(p), 0o755)
			os.WriteFile(p, []byte(f[2]), 0o644)
		case "hold":
			testwait.ForFile(log + ".go")
		case "exit":
			fmt.Sscan(f[1], &code)
		case "slowterm":
			signal.Ignore(syscall.SIGTERM)
		case "termnote":
			sig := make(chan os.Signal, 1)
			signal.Notify(sig, syscall.SIGTERM)
			go func() { <-sig; os.WriteFile(log+".termed", nil, 0o600) }()
			os.WriteFile(log+".ready", nil, 0o600)
		case "outlive":
			self, _ := os.Executable()
			exec.Command(self, "slowterm\nwrite .outlives yes\norphan").Start()
			testwait.ForFile(filepath.Join(cwd, ".outlives"))
		case "orphan":
			// ForFile ends once its parent, the agent, has gone: the moment
			// this waits for. Then it outlives the agent until SIGKILL or the
			// release, which Until waits for whatever its parent does.
			testwait.ForFile(log + ".release")
			os.WriteFile(log+".orphaned", nil, 0o600)
			testwait.Until(fakeTB{}, "the release", func() bool { _, err := os.Stat(log + ".release"); return err == nil })
		case "alone":
			lk, _ := os.OpenFile(log+".copy", os.O_RDWR|os.O_CREATE, 0o600)
			if lk != nil && syscall.Flock(int(lk.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
				os.WriteFile(log+".overlap", []byte("two agents at once"), 0o600)
			}
		}
	}
	// The vendor's session id, as claude prints it, so a next turn can
	// continue the session by resume. It comes last, as claude's does: the
	// result line ends the turn (harness.DoneEnd), and the engine ends a
	// child still running run.DoneGrace after it. Printed first, it ended
	// every held turn 10 s in, and a test that waited longer under load for
	// that turn's heartbeat waited until -timeout
	// (TestHeartbeatWaitsOutASlowQueue, CI run 49572208947, 2026-12-15).
	fmt.Printf("{\"type\":\"result\",\"session_id\":\"fake-%d\"}\n", os.Getpid())
	os.Exit(code)
}

// fakeTB names a fake agent's own waits (testwait.Until), which run in no test.
type fakeTB struct{}

func (fakeTB) Helper()      {}
func (fakeTB) Name() string { return "fake agent" }

type fakeRun struct {
	Cwd  string   `json:"cwd"`
	Args []string `json:"args"`
}

const (
	mainTok   = "abm_MAIN-NEVER-ECHOED"
	enrollTok = "abe_ENROLL-NEVER-ECHOED"
)

type world struct {
	skew  atomic.Int64 // added to the queue's clock
	beats atomic.Int64 // attempt heartbeats control has been sent
	// takes counts the takes control has been sent; tookAfter is the
	// highest count a take had when it began, among those answered; and
	// cleanups counts the takes answered with a cleanup.
	takes, tookAfter, cleanups atomic.Int64
	jobsDB                     string // the queue's file
	q                          *queue.Queue
	st                         *store.Store
	eng                        *run.Engine
	plane                      *httptest.Server
	cancel                     context.CancelFunc
	done                       chan struct{}
	folder                     string // a folder for first jobs
	log                        string // the fake agent's log
	r                          *Runner
	// settings the runner reads for each turn's isolation. Empty dir, so it
	// answers the default (auto) unless a test writes a policy; a test can
	// SetPolicy to pin a backend (e.g. copy) before it queues turns.
	settings *settings.Files
}

// worldSink is the control plane's blob store as newWorld's runner sees it.
// A test may set it for its own world, and puts it back.
var worldSink = func(s *blobs.Store) blobs.Sink { return s }

// worldProbe is the wall probe of newWorld's runner, and worldWalled is told
// each wall its engine is asked to build. A test may set them for its own
// world, and puts them back.
var (
	worldProbe  = func() wall.Result { return wall.Result{Version: wall.Version, Levels: wall.Levels} }
	worldWalled = func(run.Wall) {}
)

// worldGrace is the engine's stop grace (run.Config.RunGrace) of newWorld's
// world, and worldTimeLimitFile the file whose making brings its turns' time
// limits (Config.TimeLimitFile). A test may set them for its own world, and
// puts them back.
var (
	worldGrace         = time.Second
	worldTimeLimitFile string
)

func newWorld(t *testing.T, capacity int, record ...bool) *world {
	t.Helper()
	// With a record, control keeps the turn's events and reads a review's
	// verdict from there, as agentbus up does; without one, the finish ends
	// the job directly and outcomes stay in its result.
	withRecord := len(record) > 0 && record[0]
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "fake.log")
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", RunGrace: worldGrace,
		Wire: func(agent, baseURL string, _ run.Access) (run.Launch, error) {
			return run.Launch{Path: self, Env: append(os.Environ(), "RUNNER_FAKE_AGENT=1", "RUNNER_FAKE_LOG="+log)}, nil
		},
		// A Copy turn runs in a wall; these tests are about the runner, so the
		// stand-in runs the agent as it is (run and wall test the wall).
		Wall: func(w run.Wall, argv []string) ([]string, string, error) {
			worldWalled(w)
			return argv, "stand-in", os.Mkdir(w.Dir, 0o700)
		}})
	if err != nil {
		t.Fatal(err)
	}
	w := &world{jobsDB: filepath.Join(dir, "jobs.db")}
	q, err := queue.Open(w.jobsDB, func() time.Time { return time.Now().Add(time.Duration(w.skew.Load())) }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := folders.Open(filepath.Join(dir, "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	bs, err := blobs.Open(filepath.Join(dir, "blobs"))
	if err != nil {
		t.Fatal(err)
	}
	setDir := filepath.Join(dir, "settings")
	if err := os.MkdirAll(setDir, 0o755); err != nil {
		t.Fatal(err)
	}
	set := settings.NewFiles(setDir)
	// The lease is control's own (jobs.Lease). The queue has one connection,
	// so a heartbeat waits for every write before it, and a slow commit under
	// the gate's parallel load held one past a 2 s lease: control failed a
	// running folder job (runner_lost) and refused its finish with 409
	// (2026-11-26; TestHeartbeatWaitsOutASlowQueue). A test that needs a
	// lease to lapse moves the queue's clock (skew), never waits.
	//
	// Control reads the same settings as the runner, as in agentbus up: a
	// turn runs under the rules control pins on its attempt.
	cfg := jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(mainTok), EnrollToken: enrollTok,
		Lease: jobs.Lease, Heartbeat: 50 * time.Millisecond, MaxWait: 200 * time.Millisecond, Blobs: bs,
		Settings: set}
	if withRecord {
		cfg.Record = st
	}
	s, err := jobs.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	plane := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/api/v0/runner/attempts/") && strings.HasSuffix(r.URL.Path, "/heartbeat"):
			w.beats.Add(1)
		case r.URL.Path == "/api/v0/runner/take":
			n := w.takes.Add(1)
			tee := &teeWriter{ResponseWriter: rw}
			s.ServeHTTP(tee, r)
			var tw jobs.TakenWork
			if json.Unmarshal(tee.body.Bytes(), &tw) == nil && tw.Cleanup != nil {
				w.cleanups.Add(1)
			}
			for cur := w.tookAfter.Load(); n > cur && !w.tookAfter.CompareAndSwap(cur, n); cur = w.tookAfter.Load() {
			}
			return
		}
		s.ServeHTTP(rw, r)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	// One runner holds the folders and does their jobs, as on every machine.
	conn := &connector.Connector{Folders: fr, Store: bs, State: filepath.Join(dir, "connector")}
	r, err := Enroll(ctx, Config{Queue: plane.URL, EnrollToken: enrollTok, Name: "test",
		Engine: eng, Store: st, StopWait: 5 * time.Second, TimeLimitFile: worldTimeLimitFile, Logf: t.Logf, Workdir: filepath.Join(dir, "worktrees"), Folders: fr,
		FolderSide: connector.Jobs{Connector: conn}, Lender: conn, Blobs: bs, BlobSink: worldSink(bs), Settings: set,
		Wall: func(context.Context) wall.Result { return worldProbe() }})
	if err != nil {
		t.Fatal(err)
	}
	// The machine's turns at once is set on its row on control (0.6.11);
	// 0 is the old default of 8, so the machine running the test does not
	// decide.
	if capacity == 0 {
		capacity = 8
	}
	if _, err := q.SetTurnsAtOnce(queue.DefaultTeam, r.ID(), &capacity); err != nil {
		t.Fatal(err)
	}
	w.q, w.st, w.eng, w.plane, w.cancel, w.done, w.folder, w.log, w.r, w.settings = q, st, eng, plane, cancel, make(chan struct{}), t.TempDir(), log, r, set
	go func() { r.Run(ctx); close(w.done) }()
	t.Cleanup(func() {
		w.release()
		cancel()
		<-w.done
		eng.StopAll()
		plane.Close()
		q.Close()
		st.Close()
	})
	if withRecord {
		// Control's one finisher writes each outcome to the record and ends
		// the job, as in agentbus up. Stopped before the store is closed.
		finStop, finDone := make(chan struct{}), make(chan struct{})
		go func() { s.RunFinisher(finStop); close(finDone) }()
		t.Cleanup(func() { close(finStop); <-finDone })
	}
	return w
}

// teeWriter keeps a copy of what it writes.
type teeWriter struct {
	http.ResponseWriter
	body bytes.Buffer
}

func (t *teeWriter) Write(b []byte) (int, error) {
	t.body.Write(b)
	return t.ResponseWriter.Write(b)
}

// tookOnce waits until a take that began after this call has been answered.
func (w *world) tookOnce(t *testing.T) {
	t.Helper()
	from := w.takes.Load()
	waitFor(t, "a take answered", func() bool { return w.tookAfter.Load() > from })
}

// release lets every held turn end, and every later one pass its hold.
func (w *world) release() { os.WriteFile(w.log+".go", nil, 0o600) }

// runs is what the fake agent logged: one entry a turn.
func (w *world) runs() []fakeRun {
	b, _ := os.ReadFile(w.log)
	var out []fakeRun
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var r fakeRun
		if json.Unmarshal([]byte(line), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

func (w *world) create(t *testing.T, spec queue.Spec) queue.Job {
	t.Helper()
	if spec.Folder == "" && spec.Repo == "" && spec.Session == "" {
		spec.Folder = w.folder
	}
	j, _, err := w.q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// createAsked makes a turn job an agent asked for: delegated work, in a new
// session of the tree person is the root of (queue/lanes.go).
func (w *world) createAsked(t *testing.T, spec queue.Spec) queue.Job {
	t.Helper()
	if spec.Folder == "" && spec.Repo == "" && spec.Session == "" {
		spec.Folder = w.folder
	}
	j, _, err := w.q.CreateTurnLinked(queue.DefaultTeam, "", spec,
		queue.Links{Chain: &queue.Chain{Root: "person", Depth: 1, By: queue.NewID("t_"), BySession: "person"}},
		queue.Limits{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func (w *world) job(t *testing.T, id string) queue.Job {
	t.Helper()
	j, err := w.q.Get(queue.DefaultTeam, id)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	testwait.Until(t, what, ok)
}

func result(t *testing.T, j queue.Job) queue.Result {
	t.Helper()
	var r queue.Result
	if err := json.Unmarshal(j.Result, &r); err != nil {
		t.Fatalf("result %s: %v", j.Result, err)
	}
	return r
}

// Three delegated jobs on a runner of capacity 2: two turns run at once and
// the third waits in the queue. The person's turns are not counted: two more,
// sent meanwhile, run beside them at once. Every job ends finished. Its
// attempt is its turn: the turn the record holds has the attempt's id, in the
// session the queue named when the job was made.
func TestJobsRunAsTurns(t *testing.T) {
	w := newWorld(t, 2)
	var ids []string
	for range 3 {
		ids = append(ids, w.createAsked(t, queue.Spec{Harness: "claude", Prompt: "hold", Model: "haiku"}).ID)
	}
	waitFor(t, "two turns", func() bool { return len(w.runs()) >= 2 })
	for range 2 {
		ids = append(ids, w.create(t, queue.Spec{Harness: "claude", Prompt: "hold", Model: "haiku"}).ID)
	}
	waitFor(t, "the person's two turns beside them", func() bool { return len(w.runs()) >= 4 })
	// The third delegated turn was queued before the person's two, and
	// still waits once they run: the capacity held it, not the order.
	if n, third := len(w.runs()), w.job(t, ids[2]); n != 4 || third.State != queue.Queued {
		t.Fatalf("%d turns run, the third delegated one %s: delegated turns past capacity 2", n, third.State)
	}
	w.release()
	for _, id := range ids {
		waitFor(t, "job "+id, func() bool { return w.job(t, id).Ended != nil })
		j := w.job(t, id)
		res := result(t, j)
		if j.State != queue.Finished || res.State != store.TurnCompleted || res.ExitCode == nil || *res.ExitCode != 0 ||
			len(j.Attempts) != 1 || res.Session != j.Session || j.Session == "" {
			t.Fatalf("job %s: %+v %s", id, j, j.Result)
		}
		turn := j.Turn
		if !strings.HasPrefix(turn, "t_") || turn == j.Attempts[0].ID {
			t.Fatalf("turn id %q, attempt %q: want the job's own turn id", turn, j.Attempts[0].ID)
		}
		list, err := w.st.Turns(store.TurnQuery{Session: j.Session, Turn: turn, Limit: 1})
		if err != nil || len(list.Turns) != 1 || list.Turns[0].State != store.TurnCompleted {
			t.Fatalf("the record has no finished turn %s in session %s: %+v", turn, j.Session, list)
		}
		evs, _ := w.q.Events(queue.DefaultTeam, j.Attempts[0].ID)
		var kinds []string
		for _, e := range evs {
			kinds = append(kinds, e.Kind)
		}
		// A folder used as it is (Direct) records no changes: no workspace.changes.
		if strings.Join(kinds, ",") != "attempt.started,turn.created,turn.ended" {
			t.Fatalf("events %v", kinds)
		}
	}
	if args := strings.Join(w.runs()[0].Args, " "); !strings.Contains(args, "--model haiku") {
		t.Fatalf("args %q", args)
	}
}

// A cancel while running stops the turn, and the job ends cancelled.
func TestCancelStopsTheTurn(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", Prompt: "hold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	if _, err := w.q.Cancel(queue.DefaultTeam, j.ID); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cancelled", func() bool { return w.job(t, j.ID).Ended != nil })
	got := w.job(t, j.ID)
	if res := result(t, got); got.State != queue.Cancelled || !res.Stopped {
		t.Fatalf("%+v %s", got, got.Result)
	}
}

// #487: a turn past its time limit is stopped and fails with reason timeout,
// also when its agent outlives the stop's SIGKILL wait. One whose agent had
// already exited when the limit came, its end still settling (here: a process
// it left that waits out a stop grace longer than the runner's StopWait),
// ended by itself and finishes as its agent did. One a person cancelled
// before the limit came stays cancelled. The test brings each limit by making
// the limit file once the fake agent's marker says it may.
func TestTimeLimit(t *testing.T) {
	defer func(g time.Duration, f string) { worldGrace, worldTimeLimitFile = g, f }(worldGrace, worldTimeLimitFile)
	for _, c := range []struct {
		name, prompt string
		grace        time.Duration // the stop grace; past the runner's StopWait (5 s), it gives up waiting first
		cancel       bool          // cancel, and bring the limit once the agent has the SIGTERM
		ready        string        // the fake agent's marker that lets the limit come
		state        string
		timedOut     bool
	}{
		{"running at the limit", "termnote\nhold", time.Second, false, ".ready", queue.Failed, true},
		{"running past the stop wait", "termnote\nhold", 6 * time.Second, false, ".ready", queue.Failed, true},
		{"exited before the limit", "outlive", 6 * time.Second, false, ".orphaned", queue.Finished, false},
		{"cancelled before the limit", "termnote\nhold", 4 * time.Second, true, ".termed", queue.Cancelled, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			worldGrace, worldTimeLimitFile = c.grace, filepath.Join(t.TempDir(), "limit")
			w := newWorld(t, 1)
			t.Cleanup(func() { os.WriteFile(w.log+".release", nil, 0o600) })
			marked := func(m string) func() bool {
				return func() bool { _, err := os.Stat(w.log + m); return err == nil }
			}
			j := w.create(t, queue.Spec{Harness: "claude", Prompt: c.prompt, TimeLimit: 60})
			if c.cancel {
				waitFor(t, "the agent to watch for SIGTERM", marked(".ready"))
				if _, err := w.q.Cancel(queue.DefaultTeam, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, "the fake agent's "+c.ready, marked(c.ready))
			if err := os.WriteFile(worldTimeLimitFile, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the job to end", func() bool { return w.job(t, j.ID).Ended != nil })
			got := w.job(t, j.ID)
			res := result(t, got)
			if got.State != c.state || res.TimedOut != c.timedOut || (c.timedOut && got.Reason != queue.ReasonTimeout) {
				t.Fatalf("ended %s (%s), timed_out %t; want %s, timed_out %t: %s", got.State, got.Reason, res.TimedOut, c.state, c.timedOut, got.Result)
			}
		})
	}
}

// A turn the engine refuses fails the job with reason setup, its words and
// its status. Here: a session no event names.
func TestRefusedTurnIsSetupFailure(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Session: "nosuch", Harness: "claude", Prompt: "hi"})
	waitFor(t, "failed", func() bool { return w.job(t, j.ID).Ended != nil })
	got := w.job(t, j.ID)
	res := result(t, got)
	if got.State != queue.Failed || got.Reason != queue.ReasonSetup || res.Refused != "no such session" || res.Status != 404 {
		t.Fatalf("%+v %s", got, got.Result)
	}
}

// A job of a kind the runner does not run, such as a "command" job an older
// control made (the person's "!" of 0.4, retired), fails as setup with
// words that name its kind, and runs no turn in its session.
func TestUnknownKindIsRefused(t *testing.T) {
	w := newWorld(t, 1)
	first := w.create(t, queue.Spec{Harness: "claude", Prompt: "hi"})
	waitFor(t, "the first turn", func() bool { return w.job(t, first.ID).Ended != nil })
	runs := len(w.runs())
	j, _, err := w.q.Create(queue.DefaultTeam, "command", "", queue.Spec{Session: ids.SessionID(first.Session)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "refused", func() bool { return w.job(t, j.ID).Ended != nil })
	got := w.job(t, j.ID)
	res := result(t, got)
	if got.State != queue.Failed || got.Reason != queue.ReasonSetup || !strings.Contains(res.Refused, `kind "command"`) {
		t.Fatalf("%+v %s", got, got.Result)
	}
	if n := len(w.runs()); n != runs {
		t.Errorf("%d agent runs, want %d: the command job ran as a turn", n, runs)
	}
}

// A turn whose agent exits with a failure fails the job with reason agent.
func TestAgentFailureFailsTheJob(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", Prompt: "exit 3"})
	waitFor(t, "failed", func() bool { return w.job(t, j.ID).Ended != nil })
	got := w.job(t, j.ID)
	if res := result(t, got); got.State != queue.Failed || got.Reason != queue.ReasonAgent || res.ExitCode == nil || *res.ExitCode != 3 {
		t.Fatalf("%+v %s", got, got.Result)
	}
}

// A runner shut down mid-turn interrupts the turn, as the service stopping
// does: not a stop by a person, so the turn's exit code says the signal. The
// job fails with reason runner_stopped.
func TestShutdownStopsTurns(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", Prompt: "hold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	w.cancel()
	<-w.done
	got := w.job(t, j.ID)
	if res := result(t, got); got.State != queue.Failed || got.Reason != ReasonRunnerStopped || res.Stopped ||
		res.ExitCode == nil || *res.ExitCode != 143 {
		t.Fatalf("%+v %s", got, got.Result)
	}
}

// A session's first job names a folder in a copy: the runner makes the copy,
// the turn runs in it, and the job's result lists what changed between the
// turn's checkpoints. The session's next job runs in the same copy on the
// same runner, and waits while the first one runs. Closing the session keeps
// the copy; a job's end never removes it.
func TestCopySession(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "app.txt"), "v1\n")

	w := newWorld(t, 2)
	pinCopy(t)
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write app.txt v2\nwrite test.log ran\nhold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	// The next job of the session is queued now, and waits for the first.
	next := w.create(t, queue.Spec{Session: ids.SessionID(first.Session), Harness: "claude", Folder: src, Isolate: true, Prompt: "write second.txt two"})
	// A job queued after it, in a folder of its own, runs in the free place:
	// the next job was there first and still waits.
	w.create(t, queue.Spec{Harness: "claude", Prompt: "hold"})
	waitFor(t, "the later job beside the first", func() bool { return len(w.runs()) >= 2 })
	if got := w.job(t, next.ID); got.State != queue.Queued || len(w.runs()) != 2 {
		t.Fatalf("the next job did not wait: %s, %d turns", got.State, len(w.runs()))
	}
	w.release()
	waitFor(t, "finished", func() bool { return w.job(t, first.ID).Ended != nil })
	got := w.job(t, first.ID)
	var res struct {
		Session string            `json:"session"`
		Folder  string            `json:"folder"`
		Changes workspace.Changes `json:"changes"`
	}
	if err := json.Unmarshal(got.Result, &res); err != nil {
		t.Fatal(err)
	}
	// The copy is named after its session.
	wantDir := filepath.Join(w.r.cfg.Workdir, first.Session)
	if res.Folder != "" || got.Workspace == nil || got.Workspace.Space != first.Session || w.runs()[0].Cwd != wantDir && !sameDir(w.runs()[0].Cwd, wantDir) {
		t.Fatalf("folder %q, turn ran in %q, want %q", res.Folder, w.runs()[0].Cwd, wantDir)
	}
	m := byPath(res.Changes)
	if res.Changes.Kind != "snapshot" || res.Changes.Count != 2 || m["app.txt"].Change != "modified" || m["app.txt"].Diff == nil ||
		m["test.log"].Change != "added" || res.Changes.From != isolation.Base || res.Changes.To != got.Turn {
		t.Fatalf("changes %+v", res.Changes)
	}
	if got.Workspace == nil || got.Workspace.Kind != queue.WorkspaceCopy || got.Workspace.Runner != w.r.ID() {
		t.Fatalf("workspace %+v", got.Workspace)
	}

	waitFor(t, "finished", func() bool { return w.job(t, next.ID).Ended != nil })
	n := w.job(t, next.ID)
	var res2 struct {
		Changes workspace.Changes `json:"changes"`
	}
	_ = json.Unmarshal(n.Result, &res2)
	if n.State != queue.Finished || !sameDir(w.runs()[2].Cwd, wantDir) || res2.Changes.Count != 1 || res2.Changes.Files[0].Path != "second.txt" {
		t.Fatalf("second: %s, ran in %q, changes %+v", n.State, w.runs()[2].Cwd, res2.Changes)
	}

	if _, err := w.q.CloseSession(queue.DefaultTeam, ids.WorkspaceID(first.Session)); err != nil {
		t.Fatal(err)
	}
	// Close is retired (B14): it marks the session closed and wakes the runner,
	// but hands it no cleanup, so the worktree is kept. A take that began
	// after the close is answered with no cleanup, and nothing was removed.
	w.tookOnce(t)
	if n := w.cleanups.Load(); n != 0 {
		t.Fatalf("%d takes answered with a cleanup after the close", n)
	}
	list, _ := w.q.Sessions(queue.DefaultTeam, 10)
	var closed []queue.Workspace
	for _, s := range list {
		if s.Session == first.Session {
			closed = append(closed, s)
		}
	}
	if len(closed) != 1 || closed[0].Closed == nil || closed[0].Removed != nil {
		t.Fatalf("session after close: %+v", list)
	}
	if _, err := os.Stat(wantDir); err != nil {
		t.Fatalf("the copy was removed by close: %v", err)
	}
}

func sameDir(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra != "" && ra == rb
}

// A continuation whose source folder was removed still loads its workspace copy
// and records its changeset. The copy is self-contained, so it needs no source
// folder: prepare loads it before it stats the folder the turn names (P2 #1).
// Without the fix the continuation fails setup when it stats the gone folder.
func TestContinuationWhoseSourceFolderIsGone(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "v1\n")
	w := newWorld(t, 2)
	// Pin the copy backend so the test reads one way on every platform (the
	// pick is overlay on Linux). Either backend makes an independent copy --
	// the copy backend duplicates the folder, overlay snapshots it into its
	// own layer -- so neither needs the source once the copy is made.
	pinCopy(t)
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt two\nhold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	// The continuation names the same folder and sandbox mode, as control stamps
	// them from the workspace record; it waits behind the first in the lane.
	next := w.create(t, queue.Spec{Session: ids.SessionID(first.Session), Harness: "claude", Folder: src, Isolate: true, Prompt: "write c.txt three"})
	// The copy exists now (the first turn made it), so the source folder is no
	// longer needed. Remove it before the continuation runs.
	if err := os.RemoveAll(src); err != nil {
		t.Fatal(err)
	}
	w.release()
	waitFor(t, "the continuation finished", func() bool { return w.job(t, next.ID).Ended != nil })
	n := w.job(t, next.ID)
	var res struct {
		Changeset string            `json:"changeset"`
		Changes   workspace.Changes `json:"changes"`
	}
	_ = json.Unmarshal(n.Result, &res)
	if n.State != queue.Finished {
		t.Fatalf("continuation state %s (reason %s): %s", n.State, n.Reason, n.Result)
	}
	if res.Changeset == "" || res.Changes.Count != 1 || len(res.Changes.Files) == 0 || res.Changes.Files[0].Path != "c.txt" {
		t.Fatalf("continuation changeset %q changes %+v", res.Changeset, res.Changes)
	}
}

// A discard whose workspace never made a copy (a lost or stopped first turn) is
// refused, not finished: so control records no workspace.discarded for a discard
// that reset nothing.
func TestDiscardWithNoCopyIsRefused(t *testing.T) {
	w := newWorld(t, 1)
	ws := ids.WorkspaceID("ws_0000000000000001")
	dj, _, err := w.q.Create(queue.DefaultTeam, queue.KindDiscard, "",
		queue.Spec{Workspace: ws, Session: ids.SessionID(ws)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the discard ended", func() bool { return w.job(t, dj.ID).Ended != nil })
	if d := w.job(t, dj.ID); d.State == queue.Finished {
		t.Fatalf("a discard with no copy finished (it would record a spurious workspace.discarded): %s", d.Result)
	}
}

// A discard resets the workspace's copy to base (nothing applied), through the
// copy's private git repo, dropping the turn's unapplied changes, and never
// touches the person's folder.
func TestDiscardResetsTheCopyAndLeavesTheFolder(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "a1")
	w := newWorld(t, 2)
	pinCopy(t)
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write a.txt a2\nwrite b.txt b1\nhold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	w.release()
	waitFor(t, "the turn finished", func() bool { return w.job(t, first.ID).Ended != nil })

	dj, _, err := w.q.Create(queue.DefaultTeam, queue.KindDiscard, "",
		queue.Spec{Session: ids.SessionID(first.Session), Workspace: ids.WorkspaceID(first.Session)},
		queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the discard finished", func() bool { return w.job(t, dj.ID).Ended != nil })
	if d := w.job(t, dj.ID); d.State != queue.Finished {
		t.Fatalf("discard %s: %s", d.State, d.Result)
	}

	rd := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			return "<missing>"
		}
		return string(b)
	}
	// The copy is reset to base: the turn's edits are gone.
	copyDir := filepath.Join(w.r.cfg.Workdir, first.Session)
	if a, b := rd(filepath.Join(copyDir, "a.txt")), rd(filepath.Join(copyDir, "b.txt")); a != "a1" || b != "<missing>" {
		t.Fatalf("copy not reset to base: a=%q b=%q", a, b)
	}
	// The person's folder is untouched.
	if a, b := rd(filepath.Join(src, "a.txt")), rd(filepath.Join(src, "b.txt")); a != "a1" || b != "<missing>" {
		t.Fatalf("the discard touched the person's folder: a=%q b=%q", a, b)
	}
}

// B15: TestReviewRunsInItsOwnCopy retired. A review is a normal turn (the
// review_turn app), running in a fresh copy like any asked turn and reading the
// reviewed turn's diff through call_api; there is no review kind or verdict.
// An attempt whose lease ran out is stale: its next heartbeat says so, and
// the runner stops its turn and finishes nothing, as the queue has already
// failed the job with runner_lost.
func TestStaleAttemptStopsTheTurn(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", Prompt: "hold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	turn := w.job(t, j.ID).Turn
	w.skew.Store(int64(time.Minute)) // the queue's clock passes the lease
	waitFor(t, "the turn stopped", func() bool {
		list, _ := w.st.Turns(store.TurnQuery{Turn: turn, Limit: 1})
		return len(list.Turns) == 1 && list.Turns[0].State != store.TurnWorking
	})
	got := w.job(t, j.ID)
	if got.State != queue.Failed || got.Reason != queue.ReasonRunnerLost {
		t.Fatalf("%+v", got)
	}
	list, _ := w.st.Turns(store.TurnQuery{Turn: turn, Limit: 1})
	if !list.Turns[0].Stopped {
		t.Fatalf("the turn ended without a stop: %+v", list.Turns[0])
	}
}

// A file written to a session's copy between turns, as by a turn whose
// runner was lost or what it left running, is in the next turn's diff: the
// diff starts at the copy's latest checkpoint, so nothing reaches an apply
// unseen.
func TestCopyWrittenBetweenTurnsIsInTheNextDiff(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "app.txt"), "v1\n")
	w := newWorld(t, 1)
	pinCopy(t)
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write app.txt v2"})
	waitFor(t, "finished", func() bool { return w.job(t, first.ID).Ended != nil })
	f := w.job(t, first.ID)
	if f.State != queue.Finished {
		t.Fatalf("first: %s %s", f.State, f.Reason)
	}
	write(t, filepath.Join(w.r.cfg.Workdir, first.Session, "stray.txt"), "left behind\n")
	next := w.create(t, queue.Spec{Session: ids.SessionID(first.Session), Harness: "claude", Folder: src, Isolate: true, Prompt: "write second.txt two"})
	waitFor(t, "finished", func() bool { return w.job(t, next.ID).Ended != nil })
	var res struct {
		Changes workspace.Changes `json:"changes"`
	}
	n := w.job(t, next.ID)
	_ = json.Unmarshal(n.Result, &res)
	m := byPath(res.Changes)
	if n.State != queue.Finished || res.Changes.Count != 2 || m["second.txt"].Change != "added" || m["stray.txt"].Change != "added" ||
		res.Changes.From != f.Turn {
		t.Fatalf("second: %s, changes %+v", n.State, res.Changes)
	}
}

// Folders typed at once are each listed once their jobs end: the runner's
// reports go one at a time, each read as it is sent, so an older list never
// reaches control after a newer one.
func TestFoldersTypedAtOnceAllListed(t *testing.T) {
	w := newWorld(t, 1)
	var paths []string
	for i := range queue.FolderCapacity {
		p := filepath.Join(t.TempDir(), fmt.Sprintf("typed-%d", i))
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, p)
	}
	for round := range 5 {
		var ids []string
		for _, p := range paths {
			// The folder is there before its job is queued, so a fast
			// runner never checks it first (codex, evt_18366367fd3ff929).
			if err := os.MkdirAll(fmt.Sprintf("%s-%d", p, round), 0o755); err != nil {
				t.Fatal(err)
			}
			j, _, err := w.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: w.r.cfg.Folders.Machine(), Paths: []string{fmt.Sprintf("%s-%d", p, round)}})
			if err != nil {
				t.Fatal(err)
			}
			ids = append(ids, j.ID)
		}
		for _, id := range ids {
			waitFor(t, "folder job "+id+" to end", func() bool { return w.job(t, id).Ended != nil })
			if j := w.job(t, id); j.State != queue.Finished {
				t.Fatalf("folder job %s ended %s: %s", id, j.State, j.Result)
			}
			w.q.ForgetFolder(queue.DefaultTeam, id)
		}
		list, err := w.q.Folders(queue.DefaultTeam)
		if err != nil {
			t.Fatal(err)
		}
		if want := (round + 1) * len(paths); len(list) != want {
			t.Fatalf("round %d: %d folders listed once every job ended, want %d", round, len(list), want)
		}
	}
}

// A runner newer than its control refuses to start, learning control's version
// from the enroll reply; against equal or newer control it starts. (Milestone
// A fix: upgrade control first.)
func TestEnrollRefusesOlderControl(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(controlVersion, runnerVersion, name, wt string) error {
		s, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(mainTok), EnrollToken: enrollTok, Version: controlVersion})
		if err != nil {
			t.Fatal(err)
		}
		plane := httptest.NewServer(s)
		defer plane.Close()
		_, err = Enroll(context.Background(), Config{Queue: plane.URL, EnrollToken: enrollTok, Name: name,
			Version: runnerVersion, Engine: eng, Store: st, Workdir: filepath.Join(dir, wt)})
		return err
	}
	// Control before 0.6 sends no version at all (as release v0.5.10 does not):
	// absent is older, so a 0.6 runner is refused.
	if err := enroll("", "0.6.0", "a", "wt_a"); err == nil || !strings.Contains(err.Error(), "upgrade control first") {
		t.Fatalf("a newer runner did not refuse pre-0.6 control: %v", err)
	}
	// A control that sends an older release is refused too.
	if err := enroll("0.6.0", "0.7.0", "a2", "wt_a2"); err == nil || !strings.Contains(err.Error(), "upgrade control first") {
		t.Fatalf("a newer runner did not refuse an older-release control: %v", err)
	}
	// Equal control: it starts.
	if err := enroll("0.6.0", "0.6.0", "b", "wt_b"); err != nil {
		t.Fatalf("a runner against equal control was refused: %v", err)
	}
	// Newer control (an old runner on new control): it starts.
	if err := enroll("0.7.0", "0.6.0", "c", "wt_c"); err != nil {
		t.Fatalf("a runner against newer control was refused: %v", err)
	}
}

// A saved identity (a restart, or agentbus login) checks control on the
// heartbeat path too: a 0.6 runner refuses a pre-0.6 control it heartbeats to.
func TestSavedIdentityRefusesOlderControl(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	// A runner control already knows, and its saved identity.
	tok := queue.NewID("abr_")
	rn, err := q.RegisterRunner(queue.DefaultTeam, "saved", nil, queue.HashToken(tok), nil)
	if err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(dir, "runner.state")
	if err := SaveIdentity(stateFile, rn, tok, int64(50), int64(2000)); err != nil {
		t.Fatal(err)
	}
	// Control before 0.6 (sends no version): the heartbeat succeeds, then the
	// runner refuses.
	s, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(mainTok), EnrollToken: enrollTok, Version: ""})
	if err != nil {
		t.Fatal(err)
	}
	plane := httptest.NewServer(s)
	defer plane.Close()
	_, err = Enroll(context.Background(), Config{Queue: plane.URL, EnrollToken: enrollTok, Name: "saved",
		Version: "0.6.0", StateFile: stateFile, Engine: eng, Store: st, Workdir: filepath.Join(dir, "wt")})
	if err == nil || !strings.Contains(err.Error(), "upgrade control first") {
		t.Fatalf("a saved-identity runner did not refuse pre-0.6 control: %v", err)
	}
}

// A close removes the workspace's copy to reclaim disk, leaving the person's
// folder untouched, and the next turn rebuilds a fresh copy from the folder.
func TestCloseRemovesTheCopyAndRebuilds(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "a1")
	w := newWorld(t, 2, true)
	pinCopy(t)
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt b1\nhold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	w.release()
	waitFor(t, "the turn finished", func() bool { return w.job(t, first.ID).Ended != nil })

	copyDir := filepath.Join(w.r.cfg.Workdir, first.Session)
	if _, err := os.Stat(copyDir); err != nil {
		t.Fatalf("the copy was not made: %v", err)
	}

	cj, _, err := w.q.Create(queue.DefaultTeam, queue.KindClose, "",
		queue.Spec{Session: ids.SessionID(first.Session), Workspace: ids.WorkspaceID(first.Session)},
		queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the close finished", func() bool { return w.job(t, cj.ID).Ended != nil })
	if c := w.job(t, cj.ID); c.State != queue.Finished {
		t.Fatalf("close %s: %s", c.State, c.Result)
	}
	// The copy is gone; the person's folder is untouched.
	if _, err := os.Stat(copyDir); !os.IsNotExist(err) {
		t.Fatalf("the copy was not removed: stat err %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(src, "a.txt")); err != nil || string(b) != "a1" {
		t.Fatalf("the close touched the person's folder: %q err %v", b, err)
	}

	// The next turn of the session rebuilds a fresh copy from the folder.
	second := w.create(t, queue.Spec{Session: ids.SessionID(first.Session), Harness: "claude", Folder: src, Isolate: true, Prompt: "write c.txt c1"})
	waitFor(t, "the second turn finished", func() bool { return w.job(t, second.ID).Ended != nil })
	if n := w.job(t, second.ID); n.State != queue.Finished {
		t.Fatalf("rebuilt turn %s (reason %s): %s", n.State, n.Reason, n.Result)
	}
	if _, err := os.Stat(copyDir); err != nil {
		t.Fatalf("the next turn did not rebuild the copy: %v", err)
	}
}

// awaySink is control's blob store while control is away for its first
// fails calls: it answers none of them.
type awaySink struct {
	blobs.Sink
	mu    sync.Mutex
	fails int
}

func (a *awaySink) away() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.fails > 0 {
		a.fails--
		return true
	}
	return false
}

func (a *awaySink) Missing(ctx context.Context, hs []string) ([]string, error) {
	if a.away() {
		return nil, blobs.ErrUnreachable
	}
	return a.Sink.Missing(ctx, hs)
}

// A turn's changes that could not go to control's blob store because control
// was away go once it answers again: the finish names its changeset, so an
// apply can read them (review t_2a49c2f954efcbb4 P2: the upload was not tried
// again, and the turn ended with no changeset).
func TestTurnChangesWaitForControlsBlobStore(t *testing.T) {
	sink := &awaySink{fails: 2}
	defer func(old func(*blobs.Store) blobs.Sink) { worldSink = old }(worldSink)
	worldSink = func(s *blobs.Store) blobs.Sink { sink.Sink = s; return sink }
	w := newWorld(t, 1)
	pinCopy(t)
	src := t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "v1\n")
	j := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt two"})
	w.release()
	waitFor(t, "the turn finished", func() bool { return w.job(t, j.ID).Ended != nil })
	n := w.job(t, j.ID)
	var res struct {
		Changeset string `json:"changeset"`
	}
	_ = json.Unmarshal(n.Result, &res)
	if n.State != queue.Finished || res.Changeset == "" {
		t.Fatalf("the turn %s with changeset %q, want finished with one: %s", n.State, res.Changeset, n.Result)
	}
	if sink.away() {
		t.Fatal("the blob store was asked fewer times than it was away")
	}
}

// cutSink is control's blob store behind a link that cuts the first replies
// to Missing after their headers, through the real client (blobs.Client), or
// refuses every call with an answer (refuse).
type cutSink struct {
	blobs.Sink
	mu     sync.Mutex
	cuts   int
	refuse bool
}

type cutTransport struct{}

func (cutTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		r.Body.Close()
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
		Body: io.NopCloser(io.MultiReader(strings.NewReader(`{"missing":["`), cutReader{})), Request: r}, nil
}

type cutReader struct{}

func (cutReader) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func (c *cutSink) Missing(ctx context.Context, hs []string) ([]string, error) {
	c.mu.Lock()
	cut, refuse := c.cuts > 0, c.refuse
	if cut {
		c.cuts--
	}
	c.mu.Unlock()
	switch {
	case refuse:
		return nil, errors.New("blobs: missing answered 413")
	case cut:
		return blobs.Client{URL: "http://control", Token: "t", HTTP: &http.Client{Transport: cutTransport{}}}.Missing(ctx, hs)
	}
	return c.Sink.Missing(ctx, hs)
}

// A turn never ends finished unless control holds its changeset (review
// t_f1724c4b98986fcb P1: a reply cut after its headers was not tried again,
// and the turn ended finished with no changeset, its edits never appliable).
// A cut reply is tried again and the turn finishes with its changeset; a
// store that keeps refusing ends the turn failed, saying why.
func TestTurnNeverFinishesWithoutItsChangeset(t *testing.T) {
	for _, tc := range []struct {
		name string
		sink *cutSink
		want string
	}{
		{"reply cut after its headers", &cutSink{cuts: 2}, queue.Finished},
		{"store refuses", &cutSink{refuse: true}, queue.Failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func(old func(*blobs.Store) blobs.Sink) { worldSink = old }(worldSink)
			worldSink = func(s *blobs.Store) blobs.Sink { tc.sink.Sink = s; return tc.sink }
			w := newWorld(t, 1)
			pinCopy(t)
			src := t.TempDir()
			write(t, filepath.Join(src, "a.txt"), "v1\n")
			j := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt two"})
			w.release()
			// A store that keeps refusing is asked maxRefusedSends times, a
			// backoff apart.
			waitFor(t, "the turn to end", func() bool { return w.job(t, j.ID).Ended != nil })
			n := w.job(t, j.ID)
			var res struct {
				Changeset string `json:"changeset"`
				Error     string `json:"error"`
			}
			_ = json.Unmarshal(n.Result, &res)
			if n.State != tc.want {
				t.Fatalf("the turn %s (%s), want %s: %s", n.State, n.Attempts[len(n.Attempts)-1].Reason, tc.want, n.Result)
			}
			if n.State == queue.Finished && res.Changeset == "" {
				t.Fatalf("the turn finished with no changeset: %s", n.Result)
			}
			if n.State == queue.Failed && (n.Attempts[len(n.Attempts)-1].Reason != ReasonChangesNotKept || !strings.Contains(res.Error, "cannot be applied")) {
				t.Fatalf("the failed turn does not say why: %+v %s", n.Attempts, n.Result)
			}
		})
	}
}

// Control decides that an attempt is lost on its own clock (runner/lease.go),
// and the runner hears of it at its next call: until its agent has stopped,
// the next turn of the same copy waits, so two agents never work in one copy
// at once. (Review evt_69f6f1c76f03b195 P1: control freed the session while
// the runner still ran the agent, and a second turn could enter the copy.)
func TestNextTurnWaitsForALostAttemptsAgent(t *testing.T) {
	w := newWorld(t, 2)
	opened := w.create(t, queue.Spec{Harness: "claude", Prompt: "write a.txt one"})
	waitFor(t, "the session's first turn", func() bool { return w.job(t, opened.ID).Ended != nil })
	session := ids.SessionID(w.job(t, opened.ID).Session)
	first := w.create(t, queue.Spec{Session: session, Harness: "claude", Prompt: "alone\nslowterm\nhold"})
	waitFor(t, "the lost turn's agent", func() bool { return len(w.runs()) == 2 })
	next := w.create(t, queue.Spec{Session: session, Harness: "claude", Prompt: "alone"})
	w.skew.Store(int64(time.Minute)) // control's clock passes the first attempt's lease
	waitFor(t, "the next turn ended", func() bool { return w.job(t, next.ID).Ended != nil })
	if got := w.job(t, first.ID); got.State != queue.Failed || got.Reason != queue.ReasonRunnerLost {
		t.Fatalf("the first turn: %s %s, want failed runner_lost", got.State, got.Reason)
	}
	if _, err := os.Stat(w.log + ".overlap"); err == nil {
		t.Fatal("the next turn's agent started in the copy while the lost attempt's agent still ran")
	}
	if got := w.job(t, next.ID); got.State != queue.Finished {
		t.Fatalf("the next turn: %s %s %s", got.State, got.Reason, got.Result)
	}
}

// A command (run_command) waits for every earlier attempt in its copy, a
// turn control declared lost whose agent has not stopped yet among them
// (holdCopy). (Review t_ac742ab9ec348359 P1: commands skipped the copy's
// line, and a queued command started while the lost turn's agent still ran.)
// The command runs this binary as the fake agent, which notes an overlap if
// the lost turn's agent still holds the copy's lock.
func TestCommandWaitsForALostAttemptsAgent(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	w := newWorld(t, 2)
	opened := w.create(t, queue.Spec{Harness: "claude", Prompt: "write a.txt one"})
	waitFor(t, "the session's first turn", func() bool { return w.job(t, opened.ID).Ended != nil })
	o := w.job(t, opened.ID)
	session := ids.SessionID(o.Session)
	// The workspace the session's turns use their copy in: a session with no
	// workspace id is its own (queue.CopyKey).
	ws := queue.CopyKey(o.Spec.Workspace, o.Session)
	first := w.create(t, queue.Spec{Session: session, Harness: "claude", Prompt: "alone\nslowterm\nhold"})
	waitFor(t, "the lost turn's agent", func() bool { return len(w.runs()) == 2 })
	line := "RUNNER_FAKE_AGENT=1 RUNNER_FAKE_LOG='" + w.log + "' '" + self + "' alone"
	cmd, _, err := w.q.CreateCommand(queue.DefaultTeam, "", queue.Spec{Workspace: ws, Command: line},
		queue.Links{Chain: &queue.Chain{By: o.Turn, BySession: o.Session, Root: o.Session, Depth: 1}},
		queue.Limits{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w.skew.Store(int64(time.Minute)) // control's clock passes the first attempt's lease
	waitFor(t, "the command ended", func() bool { return w.job(t, cmd.ID).Ended != nil })
	if got := w.job(t, first.ID); got.State != queue.Failed || got.Reason != queue.ReasonRunnerLost {
		t.Fatalf("the first turn: %s %s, want failed runner_lost", got.State, got.Reason)
	}
	if _, err := os.Stat(w.log + ".overlap"); err == nil {
		t.Fatal("the command ran in the copy while the lost turn's agent still ran")
	}
	if got := w.job(t, cmd.ID); got.State != queue.Finished {
		t.Fatalf("the command: %s %s %s", got.State, got.Reason, got.Result)
	}
}

// A Copy turn's wall is built in the shape the runner's probe named when it
// allowed the turn: the one reading goes with the turn to the wall's
// builder, which reads no probe itself (found in review 2026-11-29,
// t_f7f7177fbdaec80a: the builder read a flag every probe overwrote, so a
// failed probe during a turn's preparation gave it the open shape).
func TestCopyTurnsWallIsInTheShapeItsProbeReadingNamed(t *testing.T) {
	for _, noSockets := range []bool{true, false} {
		shapes := make(chan bool, 8)
		defer func(p func() wall.Result, w func(run.Wall)) { worldProbe, worldWalled = p, w }(worldProbe, worldWalled)
		worldProbe = func() wall.Result {
			return wall.Result{Version: wall.Version, Levels: wall.Levels, NoSockets: noSockets}
		}
		worldWalled = func(w run.Wall) { shapes <- w.NoSockets }
		w := newWorld(t, 1)
		src := t.TempDir()
		write(t, filepath.Join(src, "a.txt"), "v1\n")
		j := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt two"})
		w.release()
		waitFor(t, "the turn finished", func() bool { return w.job(t, j.ID).Ended != nil })
		if n := w.job(t, j.ID); n.State != queue.Finished {
			t.Fatalf("the turn %s: %s", n.State, n.Result)
		}
		select {
		case got := <-shapes:
			if got != noSockets {
				t.Errorf("the wall was built with sockets closed %v; the probe that allowed the turn said %v", got, noSockets)
			}
		default:
			t.Error("no wall was built for the Copy turn")
		}
	}
}

// A continuation of a Copy workspace runs in the wall's shape the probe
// names, even when its spec has no isolate field and control never stamped
// it for a wall (a job queued by an older build): the runner reads the probe
// from the workspace answer that makes the turn Copy, never from the stamp
// alone (found in review 2026-11-29, t_d30bb016c76d34ec).
func TestUnstampedContinuationRunsInTheClosedWall(t *testing.T) {
	shapes := make(chan bool, 8)
	defer func(p func() wall.Result, w func(run.Wall)) { worldProbe, worldWalled = p, w }(worldProbe, worldWalled)
	worldProbe = func() wall.Result {
		return wall.Result{Version: wall.Version, Levels: wall.Levels, NoSockets: true}
	}
	worldWalled = func(w run.Wall) { shapes <- w.NoSockets }
	w := newWorld(t, 1)
	src := t.TempDir()
	write(t, filepath.Join(src, "a.txt"), "v1\n")
	first := w.create(t, queue.Spec{Harness: "claude", Folder: src, Isolate: true, Prompt: "write b.txt two"})
	w.release()
	waitFor(t, "the first turn finished", func() bool { return w.job(t, first.ID).Ended != nil })
	if n := w.job(t, first.ID); n.State != queue.Finished {
		t.Fatalf("the first turn %s: %s", n.State, n.Result)
	}
	if got := <-shapes; !got {
		t.Fatal("the first turn's wall was built with Unix sockets open")
	}
	next := w.create(t, queue.Spec{Session: ids.SessionID(first.Session), Harness: "claude", Folder: src, Prompt: "write c.txt three"})
	if next.Spec.Wall != "" || next.Spec.Isolate {
		t.Fatalf("the continuation is stamped %q, isolate %v: the test needs one with neither", next.Spec.Wall, next.Spec.Isolate)
	}
	waitFor(t, "the continuation finished", func() bool { return w.job(t, next.ID).Ended != nil })
	if n := w.job(t, next.ID); n.State != queue.Finished {
		t.Fatalf("the continuation %s: %s", n.State, n.Result)
	}
	select {
	case got := <-shapes:
		if !got {
			t.Error("the continuation's wall was built with Unix sockets open; the probe needs them closed")
		}
	default:
		t.Error("the continuation ran with no wall")
	}
}

// A restarted runner (a saved identity) has probed nothing yet: before it
// takes work, control's report of the process before it is replaced, so no
// walled turn goes to it on the old wall report (found in review
// 2026-12-02). It counts its generation on from control's.
func TestSavedIdentityReplacesTheOldReport(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	tok := queue.NewID("abr_")
	rn, err := q.RegisterRunner(queue.DefaultTeam, "saved", nil, queue.HashToken(tok), nil)
	if err != nil {
		t.Fatal(err)
	}
	// The last process's report: a wall, generation 7.
	if _, err := q.RunnerBeat(rn.ID, queue.Beat{Generation: 7, Probed: true,
		Report: &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}}}}); err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(dir, "runner.state")
	if err := SaveIdentity(stateFile, rn, tok, int64(50), int64(2000)); err != nil {
		t.Fatal(err)
	}
	s, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(mainTok), EnrollToken: enrollTok})
	if err != nil {
		t.Fatal(err)
	}
	plane := httptest.NewServer(s)
	defer plane.Close()
	if _, err := Enroll(context.Background(), Config{Queue: plane.URL, EnrollToken: enrollTok, Name: "saved",
		StateFile: stateFile, Engine: eng, Store: st, Workdir: filepath.Join(dir, "wt")}); err != nil {
		t.Fatal(err)
	}
	got, err := q.GetRunner(queue.DefaultTeam, rn.ID)
	if err != nil || got.Caps == nil || got.Caps.Wall != nil || got.Generation != 8 {
		t.Fatalf("after the restart control holds %+v (generation %d), want no wall at generation 8: %v", got.Caps, got.Generation, err)
	}
}

// pinCopy makes every new copy of a folder with the copy backend until the
// test ends, as the pick is overlay on Linux and only copy discards and
// updates.
func pinCopy(t *testing.T) {
	t.Helper()
	pick = func() isolation.Backend { b, _ := isolation.Get(isolation.Copy); return b }
	t.Cleanup(func() { pick = isolation.Pick })
}
