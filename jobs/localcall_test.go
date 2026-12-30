package jobs

import (
	"context"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// localWorld is control, and a runner that runs one turn.
type localWorld struct {
	t    *testing.T
	s    *Server
	srv  *httptest.Server
	q    *queue.Queue
	tok  string
	turn string
	at   string // the attempt's path
}

func newLocalWorld(t *testing.T) *localWorld {
	t.Helper()
	srv, q := newServerQ(t)
	w := &localWorld{t: t, s: srv.Config.Handler.(*Server), srv: srv, q: q, tok: enroll(t, srv, 1).Token}
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	var got TakenWork
	if code := send(t, srv, w.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 200 || got.Job == nil {
		t.Fatalf("take: %d", code)
	}
	w.turn, w.at = got.Job.Turn, "/api/v0/runner/attempts/"+got.Attempt.ID
	if code := send(t, srv, w.tok, "POST", w.at+"/start", AttemptCall{Number: 1, Protocol: ProtocolVersion}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	return w
}

type localGot struct {
	ans    integration.LocalAnswer
	runner string
	err    error
}

// ask makes one local call of the turn, and returns once it waits.
func (w *localWorld) ask(ctx context.Context) <-chan localGot { return w.askOf(ctx, nil) }

func (w *localWorld) askOf(ctx context.Context, may integration.Live) <-chan localGot {
	w.t.Helper()
	attempt := strings.TrimPrefix(w.at, "/api/v0/runner/attempts/")
	was, done := len(w.s.local.waiting(attempt)), make(chan localGot, 1)
	go func() {
		a, r, err := w.s.LocalCall(ctx, w.turn, integration.LocalCall{Integration: "box", Endpoint: "http://127.0.0.1:9/mcp", Tool: "look", Live: may})
		done <- localGot{a, r, err}
	}()
	testwait.Until(w.t, "the call to wait", func() bool { return len(w.s.local.waiting(attempt)) > was })
	return done
}

func (w *localWorld) beat(protocol int) []string {
	w.t.Helper()
	var b AttemptBeat
	if code := send(w.t, w.srv, w.tok, "POST", w.at+"/heartbeat", AttemptCall{Number: 1, Protocol: protocol}, &b); code != 200 {
		w.t.Fatalf("heartbeat: %d", code)
	}
	return b.LocalCalls
}

// A heartbeat names a call until it has ended; the runner reads it and answers it
// once, and nobody but the runner that holds the attempt does either.
func TestALocalCallGoesToTheTurnsRunner(t *testing.T) {
	w := newLocalWorld(t)
	done := w.ask(context.Background())
	ids := w.beat(ProtocolVersion)
	if len(ids) != 1 || len(w.beat(ProtocolVersion)) != 1 {
		t.Fatalf("named %v", ids)
	}
	rearm(t, w.srv)
	other := enrollOther(t, w.srv, 1).Token
	at, answer := w.at+"/calls/"+ids[0], LocalAnswered{Number: 1, Answer: integration.LocalAnswer{Text: "seen", Status: 200}}
	if a, b := send(t, w.srv, other, "GET", at+"?number=1", nil, nil), send(t, w.srv, other, "POST", at, answer, nil); a != 404 || b != 404 {
		t.Fatalf("another runner: %d %d", a, b)
	}
	if code := send(t, w.srv, w.tok, "GET", at+"?number=2", nil, nil); code != 409 {
		t.Fatalf("another attempt's number: %d", code)
	}
	var c integration.LocalCall
	if code := send(t, w.srv, w.tok, "GET", at+"?number=1", nil, &c); code != 200 || c.Tool != "look" || c.Endpoint != "http://127.0.0.1:9/mcp" {
		t.Fatalf("read: %d %+v", code, c)
	}
	if code := send(t, w.srv, w.tok, "POST", at, answer, nil); code != 204 {
		t.Fatalf("answer: %d", code)
	}
	if g := testwait.Recv(t, "the call's end", done); g.err != nil || g.ans.Text != "seen" || g.runner == "" {
		t.Fatalf("%+v", g)
	}
	if code := send(t, w.srv, w.tok, "POST", at, answer, nil); code != 404 || len(w.beat(ProtocolVersion)) != 0 {
		t.Fatalf("a second answer: %d", code)
	}
}

func refusedWhy(t *testing.T, g localGot) *integration.Refused {
	t.Helper()
	ref, ok := g.err.(*integration.Refused)
	if !ok {
		t.Fatalf("%+v", g)
	}
	return ref
}

// A call never waits for a runner that cannot make it: one too old, which still holds
// a turn from before control was updated, ends it by its next heartbeat, and so does
// a turn that ends, or has no runner.
func TestALocalCallNeverHangs(t *testing.T) {
	w := newLocalWorld(t)
	done := w.ask(context.Background())
	if ids := w.beat(MinProtocol - 1); ids != nil {
		t.Fatalf("an older runner is named %v", ids)
	}
	if r := refusedWhy(t, testwait.Recv(t, "an older runner's end", done)); !r.NotSent || !strings.Contains(r.Why, "runs an older AgentBus") {
		t.Fatalf("%+v", r)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done = w.ask(ctx)
	cancel()
	if r := refusedWhy(t, testwait.Recv(t, "the agent's own end", done)); !r.NotSent {
		t.Fatalf("%+v", r)
	}
	if ids := w.beat(ProtocolVersion); ids != nil {
		t.Fatalf("a call nobody waits for is named: %v", ids)
	}

	done = w.ask(context.Background())
	id := w.beat(ProtocolVersion)[0]
	send(t, w.srv, w.tok, "GET", w.at+"/calls/"+id+"?number=1", nil, nil)
	if code := send(t, w.srv, w.tok, "POST", w.at+"/finish", FinishCall{Number: 1, Status: queue.Finished}, nil); code/100 != 2 {
		t.Fatalf("finish: %d", code)
	}
	if r := refusedWhy(t, testwait.Recv(t, "the turn's end", done)); r.NotSent || !strings.Contains(r.Why, "stopped running this turn") || !strings.Contains(r.Why, "may have been made") {
		t.Fatalf("%+v", r)
	}
	if _, _, err := w.s.LocalCall(context.Background(), w.turn, integration.LocalCall{}); err == nil || !strings.Contains(err.Error(), "no runner runs this turn now") {
		t.Fatalf("a turn that ended: %v", err)
	}
}

// A read of a call whose caller may send nothing more is refused, and ends the call: before
// the runner has it, nothing was sent; read again before a later request, no more is.
func TestAStoppedLocalCallIsReadNoMore(t *testing.T) {
	w := newLocalWorld(t)
	for _, reads := range []int{0, 2} {
		var stopped atomic.Bool
		done := w.askOf(context.Background(), func() string {
			if stopped.Load() {
				return "it was stopped"
			}
			return ""
		})
		at := w.at + "/calls/" + w.beat(ProtocolVersion)[0] + "?number=1"
		for range reads {
			var c integration.LocalCall
			if code := send(t, w.srv, w.tok, "GET", at, nil, &c); code != 200 {
				t.Fatalf("read: %d %+v", code, c)
			}
		}
		stopped.Store(true)
		if code := send(t, w.srv, w.tok, "GET", at, nil, nil); code != 404 {
			t.Fatalf("after %d reads and a stop: %d", reads, code)
		}
		if r := refusedWhy(t, testwait.Recv(t, "the call's end", done)); r.NotSent != (reads == 0) || !strings.Contains(r.Why, "was stopped") {
			t.Errorf("after %d reads: %+v", reads, r)
		}
		if ids := w.beat(ProtocolVersion); ids != nil {
			t.Errorf("still named: %v", ids)
		}
	}
}
