//go:build integration

package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/racetest"
	"github.com/staysup/agentbus/testwait"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/wall"
)

// The test binary doubles as the fake agent. With RUNNER_FAKE_AGENT set it
// appends its folder and arguments to $RUNNER_FAKE_LOG, then follows its
// prompt, one instruction a line. The prompt is on stdin, where claude reads
// it (harness.StdinPrompter), not on the command line:
//
//	write <path> <text>   writes text to path, in its folder
//	hold                  waits until the file $RUNNER_FAKE_LOG.go exists
//	exit <n>              exits with n
//	slowterm              ignores SIGTERM: only the stop's SIGKILL ends it
//	alone                 holds $RUNNER_FAKE_LOG.copy locked until it exits;
//	                      when another agent holds it, writes $RUNNER_FAKE_LOG.overlap
//	burn                  touches 64 MiB, a byte a page, and spends 50 ms of user CPU
//
// While the file $RUNNER_FAKE_LOG.hold exists, every turn holds first, as
// hold does: for a turn whose prompt the test does not write, a review's.
func TestMain(m *testing.M) {
	// Every fake agent skips the race exit pause (racetest).
	racetest.Setenv()
	if os.Getenv("RUNNER_FAKE_AGENT") == "1" {
		fakeAgent()
	}
	// A harness program for the probe's test, and what it leaves running
	// (probe_integration_test.go).
	if f := os.Getenv(fakeProbeEnv); f != "" {
		fakeProbe(f)
	}
	if how := os.Getenv(fakeProbeLeftEnv); how != "" {
		fakeProbeLeft(how)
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
	in, _ := io.ReadAll(os.Stdin)
	prompt := string(in)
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
		case "burn":
			fakeBurn()
		case "slowterm":
			signal.Ignore(syscall.SIGTERM)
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
	// highest count a take had when it began, among those answered.
	takes, tookAfter atomic.Int64
	jobsDB           string // the queue's file
	q                *queue.Queue
	st               *store.Store
	eng              *run.Engine
	plane            *httptest.Server
	cancel           context.CancelFunc
	done             chan struct{}
	folder           string // a folder for first jobs
	log              string // the fake agent's log
	r                *Runner
	// settings the runner reads for each turn's isolation. Empty dir, so it
	// answers the default (auto) unless a test writes a policy; a test can
	// SetPolicy to pin a backend (e.g. copy) before it queues turns.
	settings *settings.Files
}

// worldProbe is the wall probe of newWorld's runner, and worldWalled is told
// each wall its engine is asked to build. A test may set them for its own
// world, and puts them back. newWorld reads both once, as it starts: its
// runner probes on a goroutine of its own until the test's cleanup stops
// it, after the test's defers have put them back and while a later world
// of the same test sets them for itself (a data race, CI 2026-12-16 at
// 4dd0230, TestABoxedTurnsWallIsInTheShapeItsProbeReadingNamed).
var (
	worldProbe  = func() wall.Result { return wall.Result{Version: wall.Version, Levels: wall.Levels} }
	worldWalled = func(run.Wall) {}
	// worldProbeEvery is the probe interval newWorld's control gives its
	// runner; 0 is control's own default (harness.ProbeEvery).
	worldProbeEvery time.Duration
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
	probe, walled := worldProbe, worldWalled
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: filepath.Join(t.TempDir(), "ab"), TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(agent, baseURL string, _ run.Access) (run.Launch, error) {
			return run.Launch{Path: self, Env: append(os.Environ(), "RUNNER_FAKE_AGENT=1", "RUNNER_FAKE_LOG="+log)}, nil
		},
		// A Copy turn runs in a wall; these tests are about the runner, so the
		// stand-in runs the agent as it is (run and wall test the wall).
		Wall: func(w run.Wall, argv []string) ([]string, string, error) {
			walled(w)
			return argv, "stand-in", os.Mkdir(w.Dir, 0o700)
		}})
	if err != nil {
		t.Fatal(err)
	}
	w := &world{jobsDB: filepath.Join(dir, "jobs.db")}
	q, err := openQueue(w.jobsDB, func() time.Time { return time.Now().Add(time.Duration(w.skew.Load())) }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	fr, err := folders.Open(filepath.Join(dir, "folders.json"))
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
		Lease: jobs.Lease, Heartbeat: 50 * time.Millisecond, MaxWait: 200 * time.Millisecond,
		Settings: set, ProbeEvery: worldProbeEvery}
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
			s.ServeHTTP(rw, r)
			for cur := w.tookAfter.Load(); n > cur && !w.tookAfter.CompareAndSwap(cur, n); cur = w.tookAfter.Load() {
			}
			return
		}
		s.ServeHTTP(rw, r)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	// One runner holds the folders and does their jobs, as on every machine.
	r, err := Enroll(ctx, Config{Queue: plane.URL, EnrollToken: enrollTok, Name: "test",
		Engine: eng, Store: st, StopWait: 5 * time.Second, Logf: t.Logf, Workdir: filepath.Join(dir, "worktrees"), Folders: fr,
		Settings: set,
		Wall:     func(context.Context) wall.Result { return probe() }})
	if err != nil {
		t.Fatal(err)
	}
	// The machine's turns at once is set on its row on control (0.6.11);
	// 0 is the old default of 8, so the machine running the test does not
	// decide.
	if capacity == 0 {
		capacity = 8
	}
	// Control names the machine by its own id, never the runner's sign-in
	// (queue/machines.go), as PUT /api/v0/runners/{id}/turns-at-once does.
	if _, err := q.SetTurnsAtOnce(queue.DefaultTeam, fr.Machine(), &capacity); err != nil {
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
		nil)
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
		ids = append(ids, w.createAsked(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold", Model: "haiku"}).ID)
	}
	waitFor(t, "two turns", func() bool { return len(w.runs()) >= 2 })
	for range 2 {
		ids = append(ids, w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold", Model: "haiku"}).ID)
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
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold"})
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

// A turn the engine refuses fails the job with reason setup, its words and
// its status. Here: a session no event names.
func TestRefusedTurnIsSetupFailure(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Session: "nosuch", Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hi"})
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
	first := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hi"})
	waitFor(t, "the first turn", func() bool { return w.job(t, first.ID).Ended != nil })
	runs := len(w.runs())
	j, _, err := w.q.Create(queue.DefaultTeam, "command", "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(first.Session)}, queue.Links{})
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
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "exit 3"})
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
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	w.cancel()
	<-w.done
	got := w.job(t, j.ID)
	if res := result(t, got); got.State != queue.Failed || got.Reason != ReasonRunnerStopped || res.Stopped ||
		res.ExitCode == nil || *res.ExitCode != 143 {
		t.Fatalf("%+v %s", got, got.Result)
	}
}

// The turns of one session run one at a time, in the order they were asked for,
// and one that waits holds up no other session's.
func TestASessionsTurnsRunOneAtATime(t *testing.T) {
	src := t.TempDir()
	w := newWorld(t, 2)
	session := ids.SessionID(queue.NewID(""))
	first := w.create(t, queue.Spec{Session: session, Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: src, Prompt: "write app.txt v2\nhold"})
	waitFor(t, "a turn", func() bool { return len(w.runs()) == 1 })
	// The next job of the session is queued now, and waits for the first.
	next := w.create(t, queue.Spec{Session: session, Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: src, Prompt: "write second.txt two"})
	// A job queued after it, in a folder of its own, runs in the free place:
	// the next job was there first and still waits.
	w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold"})
	waitFor(t, "the later job beside the first", func() bool { return len(w.runs()) >= 2 })
	if got := w.job(t, next.ID); got.State != queue.Queued || len(w.runs()) != 2 {
		t.Fatalf("the next job did not wait: %s, %d turns", got.State, len(w.runs()))
	}
	w.release()
	waitFor(t, "finished", func() bool { return w.job(t, next.ID).Ended != nil })
	if a, b := w.job(t, first.ID), w.job(t, next.ID); a.State != queue.Finished || b.State != queue.Finished {
		t.Fatalf("the first %s, the next %s, want both finished", a.State, b.State)
	}
	if !sameDir(w.runs()[2].Cwd, src) {
		t.Fatalf("the next turn ran in %q, want the session's folder", w.runs()[2].Cwd)
	}
}

func sameDir(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra != "" && ra == rb
}

// B15: TestReviewRunsInItsOwnCopy retired. A review is a normal turn (asked
// with ask_agent), running in a fresh copy like any asked turn and reading the
// reviewed turn's diff through call_api; there is no review kind or verdict.
// An attempt whose lease ran out is stale: its next heartbeat says so, and
// the runner stops its turn and finishes nothing, as the queue has already
// failed the job with runner_lost.
func TestStaleAttemptStopsTheTurn(t *testing.T) {
	w := newWorld(t, 1)
	j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "hold"})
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
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: filepath.Join(t.TempDir(), "ab"), TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := openQueue(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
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
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: filepath.Join(t.TempDir(), "ab"), TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := openQueue(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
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

// Control decides that an attempt is lost on its own clock (runner/lease.go),
// and the runner hears of it at its next call: until its agent has stopped,
// the next turn of the same copy waits, so two agents never work in one copy
// at once. (Review evt_69f6f1c76f03b195 P1: control freed the session while
// the runner still ran the agent, and a second turn could enter the copy.)
func TestNextTurnWaitsForALostAttemptsAgent(t *testing.T) {
	w := newWorld(t, 2)
	opened := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "write a.txt one"})
	waitFor(t, "the session's first turn", func() bool { return w.job(t, opened.ID).Ended != nil })
	session := ids.SessionID(w.job(t, opened.ID).Session)
	first := w.create(t, queue.Spec{Session: session, Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "alone\nslowterm\nhold"})
	waitFor(t, "the lost turn's agent", func() bool { return len(w.runs()) == 2 })
	next := w.create(t, queue.Spec{Session: session, Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "alone"})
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
	opened := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "write a.txt one"})
	waitFor(t, "the session's first turn", func() bool { return w.job(t, opened.ID).Ended != nil })
	o := w.job(t, opened.ID)
	session := ids.SessionID(o.Session)
	// The workspace the session's turns use their copy in: a session with no
	// workspace id is its own (queue.CopyKey).
	ws := queue.CopyKey(o.Spec.Workspace, o.Session)
	first := w.create(t, queue.Spec{Session: session, Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "alone\nslowterm\nhold"})
	waitFor(t, "the lost turn's agent", func() bool { return len(w.runs()) == 2 })
	line := "RUNNER_FAKE_AGENT=1 RUNNER_FAKE_LOG='" + w.log + "' '" + self + "' alone"
	cmd, _, err := w.q.CreateCommand(queue.DefaultTeam, "", queue.Spec{Workspace: ws, Command: line},
		queue.Links{Chain: &queue.Chain{By: o.Turn, BySession: o.Session, Root: o.Session, Depth: 1}},
		nil)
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

// A boxed turn's wall is built in the shape the runner's probe named when it
// allowed the turn: the one reading goes with the turn to the wall's
// builder, which reads no probe itself (found in review 2026-11-29,
// t_f7f7177fbdaec80a: the builder read a flag every probe overwrote, so a
// failed probe during a turn's preparation gave it the open shape).
func TestABoxedTurnsWallIsInTheShapeItsProbeReadingNamed(t *testing.T) {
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
		j := w.create(t, queue.Spec{Harness: "claude", AgentID: "claude", Folder: src, Prompt: "write b.txt two"}) // in the box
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
			t.Error("no wall was built for the boxed turn")
		}
	}
}

// A world's runner probes with the probe its world started with, for its
// whole life: worldProbe set later, by a later world of the same test or by
// the test's deferred restore, reaches no runner already running. It did,
// as a data race that failed TestABoxedTurnsWallIsInTheShapeItsProbeReadingNamed
// in CI (2026-12-16, at 4dd0230): the runner read the variable on every probe
// until the test's cleanup stopped it, which runs after the test's defers.
func TestWorldKeepsTheProbeItStartedWith(t *testing.T) {
	var mine, later atomic.Int64
	defer func(p func() wall.Result, every time.Duration) { worldProbe, worldProbeEvery = p, every }(worldProbe, worldProbeEvery)
	// Probes come one interval apart: a short one, so the next comes soon.
	worldProbeEvery = 50 * time.Millisecond
	worldProbe = func() wall.Result {
		mine.Add(1)
		return wall.Result{Version: wall.Version, Levels: wall.Levels}
	}
	newWorld(t, 1)
	waitFor(t, "the runner's first wall probe", func() bool { return mine.Load() > 0 })
	worldProbe = func() wall.Result {
		later.Add(1)
		return wall.Result{Version: wall.Version, Levels: wall.Levels}
	}
	from := mine.Load()
	waitFor(t, "the runner's next wall probe", func() bool { return mine.Load() > from || later.Load() > 0 })
	if later.Load() > 0 {
		t.Fatal("the runner probed with a worldProbe set after its world started")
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
	eng, err := run.New(run.Config{Store: st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: filepath.Join(t.TempDir(), "ab"), TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	q, err := openQueue(filepath.Join(dir, "jobs.db"), time.Now, "own_0123456789abcdef")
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
