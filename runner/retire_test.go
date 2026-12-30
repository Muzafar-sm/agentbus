package runner

// A runner that retires (Config.Retire) takes no more jobs, and nothing else
// changes: what it took goes on exactly as on a runner that is not retiring,
// until it ends or the runner stops; only what is no job's (the take loops,
// the trim, the outbox's drain) ends at once. Up's built-in runner leaves
// control behind only when it gives up on it (Config.GiveUp). (#845, review
// of #856: closing Retire still meant "leaving now" in five places, where a
// runner with -finish-within has hours.)

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// closed is a channel already closed.
func closed() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}

// never is a clock for r's waits whose waits never end, so a test reads a
// wait under way for as long as it likes.
func never(time.Duration) <-chan time.Time { return nil }

// A runner that may retire still waits for control when control does not
// answer at its start; only up's built-in runner (Config.GiveUp) gives up at
// once, since up may be gone (#845: retiring and leaving when away were one
// setting, Retire).
func TestRetiringRunnerStillWaitsForControlAtItsStart(t *testing.T) {
	waits := &Runner{cfg: Config{Retire: closed(), Logf: t.Logf}}
	waits.clock = never
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- waits.waitDown(ctx, 0) }()
	testwait.Until(t, "the runner waits for control", func() bool {
		waits.down.mu.Lock()
		defer waits.down.mu.Unlock()
		return waits.down.delay > 0
	})
	cancel()
	if testwait.Recv(t, "the wait to end with the runner's stop", done) {
		t.Fatal("waitDown said it waited all of its wait, though the runner stopped")
	}

	leaves := &Runner{cfg: Config{Retire: closed(), GiveUp: make(chan struct{}), Logf: t.Logf}}
	leaves.clock = never
	if leaves.waitDown(context.Background(), 0) {
		t.Fatal("up's built-in runner waited for a control that did not answer at its start")
	}
	if leaves.down.delay != 0 {
		t.Fatal("up's built-in runner counted a retry it does not make")
	}
}

// heldStart is control for a turn's start whose first reply is lost: control
// has the start (and may have made the attempt running) when the runner
// retires, then the connection closes with no answer. Every later start is
// answered 409, which ends the job's work at once.
type heldStart struct {
	starts  atomic.Int32
	reached chan struct{}
	release chan struct{}
}

func (h *heldStart) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasSuffix(r.URL.Path, "/start") {
		markControl(w)
		w.Write([]byte(`{}`))
		return
	}
	if h.starts.Add(1) == 1 {
		close(h.reached)
		<-h.release
		hangUp(w)
		return
	}
	controlFails(w, http.StatusConflict)
}

// startRetiring runs a turn's work on a runner of control h, retires the
// runner (closing giveUp too when it is set) while control holds the first
// start, and lets that start's connection close with no answer.
func startRetiring(t *testing.T, giveUp chan struct{}) *heldStart {
	t.Helper()
	h := &heldStart{reached: make(chan struct{}), release: make(chan struct{})}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	retire := make(chan struct{})
	r := &Runner{cfg: Config{Queue: srv.URL, Logf: t.Logf, HTTP: srv.Client(), Retire: retire, GiveUp: giveUp}, token: "tok"}
	r.clock = noWait
	done := make(chan struct{})
	go func() {
		r.work(context.Background(), queue.Job{ID: "job_1", Kind: queue.KindTurn}, queue.Attempt{ID: "att_1", Number: 1})
		close(done)
	}()
	testwait.Recv(t, "control to get the start", h.reached)
	close(retire)
	if giveUp != nil {
		close(giveUp)
	}
	close(h.release)
	testwait.Recv(t, "the job's work to end", done)
	return h
}

// A start control has, whose answer has not arrived when the runner retires,
// is sent again until control answers, as on a runner that is not retiring:
// control may have made the attempt running, and a start given up ended the
// turn runner_lost without its agent ever running (CodeRabbit on #856,
// Major). Up's built-in runner that gives up on control drops it, as before.
func TestRetiringRunnerSendsAnUnansweredStartAgain(t *testing.T) {
	if n := startRetiring(t, nil).starts.Load(); n != 2 {
		t.Fatalf("a retiring runner sent the start %d times, want 2: again once its first reply was lost", n)
	}
	if n := startRetiring(t, make(chan struct{})).starts.Load(); n != 1 {
		t.Fatalf("up's runner that gave up on control sent the start %d times, want 1", n)
	}
}

// A turn's end that control's proxy refuses for longer than stopTries tries
// goes through on a retiring runner, as on any runner: the runner has hours
// left (-finish-within), and the next runner may be hours away. (Before,
// retiring gave the end up after five tries and kept it on disk.) Up's
// built-in runner that gives up on control keeps it on disk after them, as
// before, so it leaves.
func TestRetiringRunnerDeliversItsTurnsEnd(t *testing.T) {
	for _, giveUp := range []bool{false, true} {
		control := &flaky{oneCallFails: newOneCallFails("/finish"), first: stopTries + 2} // past stopTries, within a lease of tries
		r, at := endWorld(t, control)
		r.lease = 30 * time.Second
		r.cfg.Retire = closed()
		if giveUp {
			r.cfg.GiveUp = closed()
		}
		at.finish(context.Background(), queue.Finish{Status: queue.Finished, Session: "s1", Result: []byte(`{"state":"finished"}`)})
		_, kept := os.Stat(r.keptPath("att_1"))
		switch n := control.finishes.Load(); {
		case !giveUp && (n != 1 || kept == nil):
			t.Errorf("a retiring runner: control took %d finishes, kept on disk %v; want the finish through", n, kept == nil)
		case giveUp && (n != 0 || kept != nil):
			t.Errorf("up's runner that gave up on control: control took %d finishes, kept on disk %v; want it kept", n, kept == nil)
		}
	}
}

// A trim under way when the runner retires ends at once, the call it waits on
// cut: it is no job's work, and an idle runner that retires leaves at once.
// (Before, it waited for control's answer, up to the client's limit, 45 s.)
func TestTrimEndsAtOnceWhenTheRunnerRetires(t *testing.T) {
	w := newOutboxWorld(t)
	ctl := newStoreControl(t)
	reached := make(chan struct{}, 1)
	h := http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		if strings.HasSuffix(req.URL.Path, "/record/held") {
			select {
			case reached <- struct{}{}:
			default:
			}
			// The body read whole, so the server hears the runner hang up.
			_, _ = io.Copy(io.Discard, req.Body)
			<-req.Context().Done() // no answer until the runner hangs up
			return
		}
		ctl.ServeHTTP(rw, req)
	})
	r := w.historyRunner(t, h)
	retire := make(chan struct{})
	r.cfg.Retire = retire
	if _, _, err := w.st.Append(event.Event{ID: "ss_q1", Kind: event.SessionStatusChanged, Session: "s1", Turn: "t_status", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		r.trim(context.Background())
		close(done)
	}()
	testwait.Recv(t, "the trim to ask control", reached)
	close(retire)
	testwait.Recv(t, "the trim to end once the runner retires", done)
	if turns, err := w.st.RecordedTurns(); err != nil || len(turns) != 1 {
		t.Fatalf("the trim left %v (%v), want the turn it did not get to check", turns, err)
	}
}

// A runner that retires takes nothing more, so its jobs' own calls tell it that
// control went away: with no answer Away counts, and an answer ends it (Codex
// on #845: it stayed at zero, and up's retired runner waited for ever for a
// control that stopped). On a runner that still takes, its takes say it.
func TestRetiringRunnerHearsOfControlFromItsJobs(t *testing.T) {
	for _, c := range []struct {
		name   string
		retire chan struct{}
		want   bool
	}{{"retiring", closed(), true}, {"taking", make(chan struct{}), false}} {
		r := &Runner{cfg: Config{Retire: c.retire, Logf: t.Logf}}
		again := make(chan time.Time)
		r.clock = func(time.Duration) <-chan time.Time { return again }
		at := &attempt{r: r, stale: make(chan struct{})}
		answers := make(chan verdict)
		end := make(chan awaitEnd, 1)
		go func() {
			end <- at.await(context.Background(), forEnd, func(context.Context) verdict { return <-answers })
		}()
		answers <- noAnswer
		again <- time.Time{} // the wait after it is under way
		// Read a second on: the clock can give both readings the same time.
		if got := r.down.away(time.Now().Add(time.Second)) > 0; got != c.want {
			t.Errorf("%s, a call with no answer: away %v, want %v", c.name, got, c.want)
		}
		answers <- heard
		if e := testwait.Recv(t, "the wait ends", end); e != awaitHeard {
			t.Errorf("%s: the wait ended %v", c.name, e)
		}
		if r.Away() != 0 {
			t.Errorf("%s: control answered, and it still reads away", c.name)
		}
	}
}
