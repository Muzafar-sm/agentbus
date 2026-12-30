//go:build integration

package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/testwait"
)

// trimHeld is a control that holds every question of what it lacks of a
// turn until released, and hands out one job, whose start it records.
type trimHeld struct {
	mu      sync.Mutex
	taken   bool
	asked   chan struct{} // closed at the first question of what it lacks
	started chan struct{} // closed when the job's attempt starts
	release chan struct{} // closed by the test to answer the questions
	once    sync.Once
}

func (c *trimHeld) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/record/held"):
		c.once.Do(func() { close(c.asked) })
		select {
		case <-c.release:
		case <-r.Context().Done():
			return
		}
		w.Write([]byte(`{}`))
	case strings.HasSuffix(r.URL.Path, "/take"):
		c.mu.Lock()
		first := !c.taken
		c.taken = true
		c.mu.Unlock()
		if !first {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		until := time.Now().Add(time.Hour)
		json.NewEncoder(w).Encode(jobs.TakenWork{
			Job:     &queue.Job{ID: "job_new", Kind: queue.KindTurn, Turn: "t_new", Session: "s_new"},
			Attempt: &queue.Attempt{ID: "att_new", Number: 1}, LeaseUntil: &until})
	case strings.HasSuffix(r.URL.Path, "/heartbeat"):
		// Control names its protocol in every beat's reply, and the runner
		// keeps the latest. A reply without it reads as protocol 0, and a
		// trim that starts after that reply skips itself (12-15: this test
		// waited 34 minutes in CI for a question that never came).
		json.NewEncoder(w).Encode(jobs.RunnerBeatReply{Protocol: jobs.ProtocolVersion})
	case strings.HasSuffix(r.URL.Path, "/attempts/att_new/start"):
		close(c.started)
		// No longer current: the job's work stops here.
		markControl(w)
		w.WriteHeader(http.StatusConflict)
		json.NewEncoder(w).Encode(jobs.JobError{Error: "stale", Stale: true})
	default:
		w.Write([]byte(`{}`))
	}
}

// A runner whose store holds turns to trim takes a job while the trim still
// runs: the trim runs beside the jobs, never before them, so a large store
// left by an older runner holds back no job after a restart.
func TestRunnerTakesAJobBeforeTheTrimEnds(t *testing.T) {
	w := newOutboxWorld(t)
	scratch := newStoreControl(t)
	relayedTurn(t, w.st, scratch.st, "s1", "t_old")
	c := &trimHeld{asked: make(chan struct{}), started: make(chan struct{}), release: make(chan struct{})}
	r := w.historyRunner(t, c)
	eng, err := run.New(run.Config{Store: w.st, BaseURL: "http://127.0.0.1:1", ToolsFiles: t.TempDir(), TurnTempRoot: t.TempDir() + "/ab", TurnTempOwner: "test", RunGrace: time.Second,
		Wire: func(string, string, run.Access) (run.Launch, error) { return run.Launch{}, nil }})
	if err != nil {
		t.Fatal(err)
	}
	r.cfg.Engine = eng
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()
	testwait.Recv(t, "the trim to ask control what it lacks of the stored turn", c.asked)
	// The trim waits on control's answer; the job is taken meanwhile.
	testwait.Recv(t, "the runner to take a job while the trim still runs", c.started)
	if n := eventsOf(t, w.st, "s1", "t_old"); n == 0 {
		t.Fatal("the stored turn went before control answered")
	}
	close(c.release)
}
