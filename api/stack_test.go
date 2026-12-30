package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/runner"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
	"github.com/staysup/agentbus/wall"
)

// stack is what a turn needs behind the API, as agentbus up has it: the job
// queue, the jobs API, the engine and a runner that takes jobs over HTTP.
type stack struct {
	wire run.Wire
	// capacity is the machine's turns at once, set on its row; 0: 8, the
	// old default, so the machine running the test does not decide.
	capacity    int
	permissions string
	grace       time.Duration
	turnWait    time.Duration
	outputGrace time.Duration // run.Config.OutputGrace; zero is its default
	// before runs on the store before the engine opens it.
	before func(st *store.Store)
	// settings, when set, is the settings store, in place of permissions.
	settings settings.Store
	homes    string
	// userHome is run.Config.UserHome, the machine's home folder as the
	// runner sees it; "" is the process's.
	userHome string
	// wrap, when set, stands between every caller, the runner among them,
	// and the API: a test holds a request there to make an order happen.
	wrap func(http.Handler) http.Handler
	// holdsReport says wrap holds the runner's first report back, so
	// stackEnv returns without it.
	holdsReport bool
}

// passWall is a stand-in for the wall that runs the harness as it is.
func passWall(_ run.Wall, argv []string) ([]string, string, error) { return argv, "stand-in", nil }

// stackEnv is an API on loopback with a whole stack behind it.
// holdUntil is a shell loop a fake agent holds in until file exists, or
// until releaseAllAtEnd ends every fake as the test ends. It has no time
// limit: a fake that ended by itself ended a turn the test was still using
// (TestAskCaps on loaded CI under -race, 2026-12-04).
func holdUntil(file string) string {
	return `while [ ! -e "` + file + `" ] && [ ! -e "$D/release-all" ]; do sleep 0.02; done`
}

// releaseAllAtEnd lets every fake of dir that still holds end when the test
// ends. Call it after stackEnv: cleanups run last first, so the fakes end
// before the runner stops.
func releaseAllAtEnd(t *testing.T, dir string) {
	t.Cleanup(func() { os.WriteFile(filepath.Join(dir, "release-all"), nil, 0o600) })
}

func stackEnv(t *testing.T, s stack) *env {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	if s.before != nil {
		s.before(st)
	}
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	base := "http://127.0.0.1:" + port
	// permissions is a permissions.toml path: its folder is the settings'.
	var cfgStore settings.Store
	if s.permissions != "" {
		cfgStore = settings.NewFiles(filepath.Dir(s.permissions))
	}
	if s.settings != nil {
		cfgStore = s.settings
	}
	// A boxed turn runs in a wall. These tests are not about the wall, so the
	// stand-in runs the harness as it is (run/wall_integration_test.go and
	// package wall test the wall itself).
	runCfg := run.Config{Store: st, BaseURL: base, ToolsFiles: t.TempDir(), TurnTempRoot: t.TempDir() + "/ab", TurnTempOwner: "test", Wire: s.wire, Settings: cfgStore,
		RunGrace: s.grace, OutputGrace: s.outputGrace, Wall: passWall,
		// Its turns' scripts print a result line first and then hold, which
		// no harness does: the done grace would end every held turn.
		DoneGrace: time.Hour, UserHome: s.userHome}
	if s.homes != "" {
		runCfg.Homes = s.homes
	}
	eng, err := run.New(runCfg)
	if err != nil {
		t.Fatal(err)
	}
	// The queue's clock is the wall clock plus away, which a test moves to
	// stand for time the machine slept (TestSleepKeepsAHeldTurn).
	away := new(atomic.Int64)
	q, err := queue.Open(filepath.Join(dir, "jobs.db"), func() time.Time { return time.Now().Add(time.Duration(away.Load())) },
		ids.OwnerID(st.Owner()))
	if err != nil {
		t.Fatal(err)
	}
	// As control does when it starts (cmd/agentbus/main.go): time the
	// machine slept is taken off the leases. A Mac running these tests
	// sleeps between short wakes, for minutes, longer than a lease, and
	// on waking every held turn's attempt had run out of lease and
	// stopped while its test still used it (2026-12-18). The service
	// never stops a turn for that; neither may its tests.
	q.ExtendLeasesWhenAway(jobs.Lease)
	// A folder answer (a folder check, a home's files, a turn's processes)
	// waits for what the test does, as a turn's route does (turnWait): a
	// loaded machine's runner that answers late is no refusal.
	q.SetFolderLimit(time.Hour)
	fr, err := folders.Open(filepath.Join(dir, "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	// New work wakes a waiting take and cleanup cancels it. Keep the normal
	// long poll so idle lanes don't reopen their requests every half second.
	js, err := jobs.New(jobs.Config{Queue: q, TurnKeys: jobs.TurnKeysOf(token), EnrollToken: enrollTok, Heartbeat: 50 * time.Millisecond,
		Record: st, Settings: cfgStore})
	if err != nil {
		t.Fatal(err)
	}
	// A route that waits for work waits for what the test does: no limit,
	// unless a test is about the limit.
	turnWait := s.turnWait
	if turnWait == 0 {
		turnWait = time.Hour
	}
	keys := keysIn(q, token)
	cfg := Config{Store: st, Keys: keys, Agents: savedIn(t, q, st.Owner()), Port: port, BaseURL: base, Queue: q, Jobs: js, Engine: eng, TurnWait: turnWait,
		Settings: cfgStore, RunnerTokens: js.TurnGrant, Packages: builtIns(t)}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	if s.wrap != nil {
		srv.Config.Handler = s.wrap(a)
	}
	srv.Start()
	ctx, cancel := context.WithCancel(context.Background())
	// As in agentbus up: one runner holds the folders.
	rn, err := runner.Enroll(ctx, runner.Config{Queue: base, EnrollToken: enrollTok, Name: "test",
		Engine: eng, Store: st, Workdir: filepath.Join(dir, "sessions"), Scratch: filepath.Join(dir, "scratch"), Settings: cfgStore, Logf: t.Logf, Folders: fr,
		Wall: func(context.Context) wall.Result { return wall.Result{Version: wall.Version, Levels: wall.Levels} }})
	if err != nil {
		t.Fatal(err)
	}
	atOnce := s.capacity
	if atOnce == 0 {
		atOnce = 8
	}
	if _, err := q.SetTurnsAtOnce(queue.DefaultTeam, fr.Machine(), &atOnce); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{}, 1)
	go func() { rn.Run(ctx); done <- struct{}{} }()
	// Control's finisher stops after the runner, as in the service: the
	// runner finishes its jobs as it stops.
	finStop, finDone := make(chan struct{}), make(chan struct{})
	go func() { js.RunFinisher(finStop); close(finDone) }()
	t.Cleanup(func() {
		cancel()
		<-done
		close(finStop)
		<-finDone
		eng.StopAll()
		srv.Close()
		q.Close()
		st.Close()
	})
	e := &env{srv: srv, api: a, store: st, port: port, q: q, eng: eng, fr: fr, jobsDB: filepath.Join(dir, "jobs.db"), workdir: filepath.Join(dir, "sessions"), runs: true, away: away}
	// The runner's first report is the last event the stack writes of its
	// own. A test that began before it saw one event more than it made
	// (TestGetTurn, 2026-12-23).
	if s.holdsReport {
		return e
	}
	testwait.Until(t, "the runner's first report in the record", func() bool {
		evs, err := st.EventsOfKind(string(event.RunnerReported), 0, 1)
		return err == nil && len(evs) == 1 && st.Last() >= evs[0].Seq
	})
	return e
}
