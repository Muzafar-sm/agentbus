package jobs

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A turn that fails because its model's vendor could not be reached is
// continued, not ended for good (queue/retry.go; the outage of 2026-12-03,
// turns t_ae182954813f7d94, t_e9c43f14edea93c5 and t_ef80c84dea79a705).

type retryEnv struct {
	q  *queue.Queue
	st *store.Store
	r  queue.Runner
	// skew moves the queue's clock ahead of its fixed start, in nanoseconds,
	// so a test makes a held turn due by moving the clock, never by waiting,
	// and a slow run cannot make one due early. Every read also moves it one
	// microsecond, so a wait of a few nanoseconds is over by the next read.
	skew  atomic.Int64
	start time.Time
}

// now is the queue's clock.
func (e *retryEnv) now() time.Time {
	return e.start.Add(time.Duration(e.skew.Add(int64(time.Microsecond))))
}

func newRetryEnv(t *testing.T) *retryEnv {
	t.Helper()
	e := &retryEnv{start: time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)}
	q, err := queue.Open(filepath.Join(t.TempDir(), "jobs.db"), e.now, retryOwner)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	q.ReadRetryLimitsWith(func() (queue.Limits, error) { return queue.Limits{}, nil })
	q.ReadCostWith(func([]string) (float64, error) { return 0, nil })
	// Its report names its default turns at once, as every runner's does
	// (protocol 11): control makes up none for a machine that reports none.
	r, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash",
		&queue.Capabilities{Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}, FolderJobs: queue.Class{Total: queue.FolderCapacity}}})
	if err != nil {
		t.Fatal(err)
	}
	e.q, e.st, e.r = q, st, r
	return e
}

// call records one model call of turn j: its request, and its reply with
// status and error.
func (e *retryEnv) call(t *testing.T, j queue.Job, n int, status int, msg string) {
	t.Helper()
	x := j.Turn + "-x" + string(rune('0'+n))
	for _, ev := range []event.Event{
		{ID: "evt_rq_" + x, Kind: event.ModelRequested, Session: j.Session, Turn: j.Turn, Exchange: x},
		{ID: "evt_rs_" + x, Kind: event.ModelResponded, Session: j.Session, Turn: j.Turn, Exchange: x, Status: status, Error: msg},
	} {
		if _, err := e.st.AppendOnce(ev); err != nil {
			t.Fatal(err)
		}
	}
}

// run takes the next due job, lets calls record its turn's model calls, and
// ends it with finish f as control's finisher does.
func (e *retryEnv) run(t *testing.T, f queue.Finish, calls func(j queue.Job)) queue.Job {
	t.Helper()
	j, a, ok, _, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive)
	if err == nil && !ok {
		j, a, ok, _, err = e.q.Take(e.r.ID, time.Minute, queue.LaneDelegated)
	}
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(e.r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	if calls != nil {
		calls(j)
	}
	// As a runner's finish says where the turn's session runs.
	f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceCopy}
	if _, _, err := e.q.Accept(e.r.ID, a.ID, a.Number, f); err != nil {
		t.Fatal(err)
	}
	got, err := endAccepted(e.st, e.q, queue.AcceptedFinish{Runner: e.r.ID, Attempt: a.ID, Number: a.Number, Job: j, Finish: f})
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// queued is the session's turn jobs that have not ended.
func (e *retryEnv) queued(t *testing.T, session string) []queue.Job {
	t.Helper()
	all, err := e.q.Waiting(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	var out []queue.Job
	for _, j := range all {
		if j.Session == session {
			out = append(out, j)
		}
	}
	return out
}

var agentFailed = queue.Finish{Status: queue.Failed, Reason: queue.ReasonAgent}

// retryOwner is the owner every job of a retryEnv is made for.
const retryOwner = "own_00000000000000aa"

// The failed turn ends continued, and the turn that continues it is queued in
// its session in the same write, held back by the policy's first wait, with
// the continue prompt and the same tree.
func TestUnreachedTurnIsContinued(t *testing.T) {
	e := newRetryEnv(t)
	chain := &queue.Chain{Root: "s_root", Depth: 1, By: "t_asker", BySession: "s_root"}
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "build it"},
		queue.Links{Chain: chain}); err != nil {
		t.Fatal(err)
	}
	before := e.now()
	first := e.run(t, agentFailed, func(j queue.Job) {
		e.call(t, j, 1, 200, "")                // work done before the outage
		e.call(t, j, 2, 502, gateway.Unreached) // then the vendor was away
		e.call(t, j, 3, 502, gateway.Unreached) // and stayed away
	})
	if first.State != queue.Failed || first.Reason != queue.ReasonContinued {
		t.Fatalf("the failed turn ended %s (%s), want failed (%s)", first.State, first.Reason, queue.ReasonContinued)
	}
	next := e.queued(t, first.Session)
	if len(next) != 1 {
		t.Fatalf("%d turns queued in the session, want 1 that continues it", len(next))
	}
	n := next[0]
	if r := n.Links.Retry; r == nil || r.Of != first.Turn || r.First != first.Turn || r.Try != 1 {
		t.Fatalf("the next turn's retry link: %+v", n.Links.Retry)
	}
	if n.Spec.Prompt != queue.ContinuePrompt || string(n.Spec.Session) != first.Session || n.Spec.Harness != "claude" {
		t.Fatalf("the next turn's spec: %+v", n.Spec)
	}
	if n.Links.ResultOf != nil || n.Links.Chain == nil || n.Links.Chain.Root != "s_root" || n.Links.Chain.By != "t_asker" {
		t.Fatalf("the next turn's links: %+v", n.Links)
	}
	// It acts for the owner the failed turn did (0.6.15).
	if first.Owner != retryOwner || n.Owner != retryOwner {
		t.Fatalf("owners %q, %q, want %q", first.Owner, n.Owner, retryOwner)
	}
	// It repeats the failed turn's message, so it keeps that message's id.
	if first.Links.Message == "" || n.Links.Message != first.Links.Message {
		t.Fatalf("the next turn's message %q, want the failed turn's %q", n.Links.Message, first.Links.Message)
	}
	// turn.ended names the message too: control writes it from the job.
	if ev, ok, err := e.st.EventByID("", first.Turn, endedID(first.ID)); err != nil || !ok || ev.Message != first.Links.Message {
		t.Fatalf("turn.ended's message: %+v %v %v", ev.Message, ok, err)
	}
	if n.NotBefore == nil || n.NotBefore.Before(before.Add(queue.DefaultRetry.First)) {
		t.Fatalf("the next turn may start at %v, want after the first wait", n.NotBefore)
	}
	if _, _, ok, _, err := e.q.Take(e.r.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("the next turn was taken before its wait: %v %v", ok, err)
	}
	// turn.ended carries the reason, for a reader of the record.
	if ev, ok, err := e.st.EventByID("", first.Turn, endedID(first.ID)); err != nil || !ok || ev.Error != queue.ReasonContinued {
		t.Fatalf("turn.ended: %+v %v %v", ev, ok, err)
	}
}

// Only a failure whose newest call never reached the vendor is continued: a
// vendor's own error, a call that reached the vendor last, a timed-out or
// stopped turn, a turn with no calls.
func TestOnlyAnUnreachedVendorIsContinued(t *testing.T) {
	cases := []struct {
		name   string
		finish queue.Finish
		calls  [][2]any // status, error, oldest first
	}{
		{"vendor error", agentFailed, [][2]any{{502, "the vendor could not be reached (read)"}}},
		{"vendor 500", agentFailed, [][2]any{{500, ""}}},
		{"reached after an unreached call", agentFailed, [][2]any{{502, gateway.Unreached}, {200, ""}}},
		{"no calls", agentFailed, nil},
		{"timed out", queue.Finish{Status: queue.Failed, Reason: queue.ReasonTimeout}, [][2]any{{502, gateway.Unreached}}},
		{"stopped", queue.Finish{Status: queue.Cancelled}, [][2]any{{502, gateway.Unreached}}},
		{"finished", queue.Finish{Status: queue.Finished}, [][2]any{{502, gateway.Unreached}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRetryEnv(t)
			if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "x"}, queue.Links{}); err != nil {
				t.Fatal(err)
			}
			got := e.run(t, tc.finish, func(j queue.Job) {
				for i, c := range tc.calls {
					e.call(t, j, i, c[0].(int), c[1].(string))
				}
			})
			if got.Reason == queue.ReasonContinued || got.Reason == queue.ReasonUnreachable {
				t.Fatalf("ended with reason %s", got.Reason)
			}
			if q := e.queued(t, got.Session); len(q) != 0 {
				t.Fatalf("%d turns queued after it, want none", len(q))
			}
		})
	}
}

// Each try waits longer, and after the policy's tries the turn ends failed
// for good, saying so in the result its asker hears.
func TestUnreachedTriesEndAtTheLimit(t *testing.T) {
	e := newRetryEnv(t)
	e.q.SetRetry(queue.RetryPolicy{First: time.Nanosecond, Most: 4 * time.Nanosecond, Tries: 3})
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	unreached := func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) }
	var first string
	for try := 0; try <= 3; try++ {
		got := e.run(t, agentFailed, unreached)
		if try == 0 {
			first = got.Turn
		} else if r := got.Links.Retry; r == nil || r.Try != try || r.First != first {
			t.Fatalf("try %d's link: %+v", try, got.Links.Retry)
		}
		want := queue.ReasonContinued
		if try == 3 {
			want = queue.ReasonUnreachable
		}
		if got.Reason != want {
			t.Fatalf("try %d ended %s, want %s", try, got.Reason, want)
		}
		if try == 3 {
			if q := e.queued(t, got.Session); len(q) != 0 {
				t.Fatalf("%d turns queued past the limit", len(q))
			}
			p := queue.ResultPrompt(got, nil, "", nil)
			if !strings.Contains(p, "could not be reached") || !strings.Contains(p, "continued this work 3 times") || !strings.Contains(p, first) {
				t.Fatalf("the result at the limit does not say so:\n%s", p)
			}
		}
	}
}

// Asked work is continued only within its tree's cost cap, read from the
// policy then (Codex review t_46bf58671145ab4b, P1: a tree that had spent $5
// against a $1 cap got a retry).
func TestUnreachedAskedWorkHeldToTheCostCap(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cap   float64
		spent float64
		want  string
	}{
		{"under the cap", 1, 0.5, queue.ReasonContinued},
		{"cap reached", 1, 5, queue.ReasonUnreachable},
		{"cap off", 0, 5, queue.ReasonContinued},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRetryEnv(t)
			e.q.ReadRetryLimitsWith(func() (queue.Limits, error) { return queue.Limits{MaxCostUSD: tc.cap}, nil })
			e.q.ReadCostWith(func([]string) (float64, error) { return tc.spent, nil })
			chain := &queue.Chain{Root: "s_root", Depth: 1, By: "t_asker", BySession: "s_root"}
			if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "x"},
				queue.Links{Chain: chain}); err != nil {
				t.Fatal(err)
			}
			got := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
			if got.Reason != tc.want {
				t.Fatalf("ended %s, want %s", got.Reason, tc.want)
			}
		})
	}
}

// A retry of a delivered result keeps the result's lane: delegated work stays
// delegated (Codex review t_46bf58671145ab4b, P2: it became interactive work,
// which no concurrency cap binds).
func TestUnreachedRetryOfDeliveredResultStaysDelegated(t *testing.T) {
	e := newRetryEnv(t)
	// A session an agent started: its first turn is asked work, in another
	// tree than the session.
	chain := &queue.Chain{Root: "s_root", Depth: 1, By: "t_asker", BySession: "s_root"}
	first, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "x"}, queue.Links{Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	e.run(t, queue.Finish{Status: queue.Finished}, nil)
	// A result the main token's on delivers into it, in the session's own
	// tree (deliverResult): delegated, with no By.
	res, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "the result",
		Session: ids.SessionID(first.Session)}, queue.Links{Chain: &queue.Chain{Root: "s_root", Depth: 1},
		ResultOf: &queue.ResultOf{Job: "job_x", Kind: queue.KindTurn, Turn: "t_x"}})
	if err != nil {
		t.Fatal(err)
	}
	if d, err := e.q.JobDelegated(queue.DefaultTeam, res.ID); err != nil || !d {
		t.Fatalf("the delivered result is delegated: %v %v; want true", d, err)
	}
	got := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
	if got.Reason != queue.ReasonContinued {
		t.Fatalf("ended %s", got.Reason)
	}
	next := e.queued(t, first.Session)
	if len(next) != 1 {
		t.Fatalf("%d queued", len(next))
	}
	if d, err := e.q.JobDelegated(queue.DefaultTeam, next[0].ID); err != nil || !d {
		t.Fatalf("the retry is delegated: %v %v; want true", d, err)
	}
	// It repeats the result's message, and answers what the result did: the
	// ask that opened the session, never the result (CodeRabbit, major).
	if first.Answering() == "" || res.Answering() != first.Answering() ||
		next[0].Links.Message != res.Links.Message || next[0].Answering() != first.Answering() {
		t.Fatalf("the ask answers %q; the result %q; the retry carries %q and answers %q", first.Answering(), res.Answering(), next[0].Links.Message, next[0].Answering())
	}
}

// At most one go-on turn per session at a time (2026-12-07: an outage queued
// ten go-on turns in session 2bcc782f239aa890, one run of tries for every turn
// that failed there). Turns that fail on the vendor while one is queued or
// running are continued by it; once the vendor answers, the session goes on.
func TestOneGoOnTurnPerSession(t *testing.T) {
	e := newRetryEnv(t)
	unreached := func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) }
	goOns := func(session string) []queue.Job {
		t.Helper()
		var out []queue.Job
		for _, j := range e.queued(t, session) {
			if j.Links.Retry != nil {
				out = append(out, j)
			}
		}
		return out
	}
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "build it"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	first := e.run(t, agentFailed, unreached)
	session := first.Session
	if g := goOns(session); len(g) != 1 {
		t.Fatalf("%d go-on turns after the first failure, want 1", len(g))
	}
	goOn := goOns(session)[0]

	// While the go-on turn waits, more turns come into the session (results
	// delivered to it, a person's message) and fail on the vendor too.
	var lastAsk ids.MessageID
	// The last one is a result that fails after the person's message
	// (CodeRabbit, P2): it must not take the go-on turn back to the first ask.
	for i := 0; i < 4; i++ {
		links := queue.Links{}
		if i != 2 {
			links.ResultOf = &queue.ResultOf{Job: "job_x" + string(rune('0'+i)), Kind: queue.KindTurn, Turn: "t_x" + string(rune('0'+i))}
		}
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", Prompt: "more",
			Session: ids.SessionID(session)}, links); err != nil {
			t.Fatal(err)
		}
		got := e.run(t, agentFailed, unreached)
		if links.ResultOf == nil {
			lastAsk = got.Links.Message
		}
		if got.ID == goOn.ID {
			t.Fatalf("attempt %d took the go-on turn before its wait", i)
		}
		if got.Reason != queue.ReasonContinued {
			t.Fatalf("attempt %d ended %s, want %s: the queued go-on turn continues it", i, got.Reason, queue.ReasonContinued)
		}
		if g := goOns(session); len(g) != 1 || g[0].ID != goOn.ID {
			t.Fatalf("attempt %d: go-on turns queued %+v, want only %s", i, g, goOn.ID)
		}
	}

	// The go-on turn now goes on with the person's later message, so it
	// answers that message, not the first one (Codex review, P2): an answer
	// it gives replies to the latest ask. The results it also continues are
	// no caller's messages.
	if goOn, err := e.q.Get(queue.DefaultTeam, goOn.ID); err != nil || lastAsk == "" {
		t.Fatalf("the go-on turn: %v, the later ask %q", err, lastAsk)
	} else if goOn.Answering() != lastAsk {
		t.Fatalf("the go-on turn answers %q, want the later ask %q", goOn.Answering(), lastAsk)
	}

	// The go-on turn runs and the vendor is still away: it makes the next
	// try, still one.
	e.skew.Add(int64(time.Hour))
	got := e.run(t, agentFailed, unreached)
	if got.ID != goOn.ID || got.Reason != queue.ReasonContinued {
		t.Fatalf("ran %s (%s), want the go-on turn %s, continued", got.ID, got.Reason, goOn.ID)
	}
	g := goOns(session)
	if len(g) != 1 || g[0].Links.Retry.Try != 2 || g[0].Links.Retry.First != first.Turn {
		t.Fatalf("go-on turns after the go-on failed: %+v, want one, try 2", g)
	}
	if n := len(e.queued(t, session)); n != 1 {
		t.Fatalf("%d turns queued in the session, want 1", n)
	}

	// The vendor answers: the session goes on, and nothing is left queued.
	e.skew.Add(int64(time.Hour))
	done := e.run(t, queue.Finish{Status: queue.Finished}, func(j queue.Job) { e.call(t, j, 1, 200, "") })
	if done.ID != g[0].ID || done.State != queue.Finished || done.Spec.Prompt != queue.ContinuePrompt {
		t.Fatalf("ran %s ended %s, want the go-on turn %s finished", done.ID, done.State, g[0].ID)
	}
	if done.Answering() != lastAsk {
		t.Fatalf("the turn that went on answers %q, want the later ask %q", done.Answering(), lastAsk)
	}
	if q := e.queued(t, session); len(q) != 0 {
		t.Fatalf("%d turns queued after the session went on, want none", len(q))
	}
}

// A model named for one turn is a name of that turn's harness and access, so
// the turn that continues it keeps it only while the agent stays on both.
func TestContinuedTurnKeepsItsModelOnlyOnItsHarnessAndAccess(t *testing.T) {
	for _, c := range []struct{ harness, access, want string }{
		{"claude", "subscription", "m-turn"},
		{"codex", "subscription", ""},
		{"claude", "openrouter", ""},
	} {
		e := newRetryEnv(t)
		e.q.ReadRetryAgentWith(func(ids.SessionID, queue.Spec) (queue.Spec, string, error) {
			return queue.Spec{Harness: c.harness, AgentID: "a_builder", Access: c.access}, "", nil
		})
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "",
			queue.Spec{Harness: "claude", AgentID: "a_builder", Access: "subscription", Model: "m-turn", Prompt: "build it"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		first := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
		next := e.queued(t, first.Session)
		if len(next) != 1 {
			t.Fatalf("%s %s: %d turns queued, want 1", c.harness, c.access, len(next))
		}
		if got := next[0].Spec.Model; got != c.want {
			t.Errorf("%s %s: the next turn's model is %q, want %q", c.harness, c.access, got, c.want)
		}
	}
}

// The turn that continues a failed one runs on its session's agent as it is
// then (0.6.14): an agent edited since the failed turn was asked continues
// on its new harness and model, and one removed continues nothing. One
// narrowed since to a mode its session's workspace gives more room than
// (0.6.15: a Copy agent in a folder used as it is) continues nothing either.
// Nor does a session whose agent is shell: the go-on prompt is no command
// line.
func TestUnreachedTurnContinuesOnTheSessionsAgentNow(t *testing.T) {
	for _, c := range []struct{ removed, narrowed, shell bool }{{}, {removed: true}, {narrowed: true}, {shell: true}} {
		removed, narrowed := c.removed, c.narrowed
		e := newRetryEnv(t)
		var saw ids.SessionID
		e.q.ReadRetryAgentWith(func(session ids.SessionID, _ queue.Spec) (queue.Spec, string, error) {
			saw = session
			if c.removed {
				return queue.Spec{}, "the session's agent was removed", nil
			}
			if c.shell {
				return queue.Spec{Harness: "shell", AgentID: "shell", Access: "none"}, "", nil
			}
			mode := queue.ModeDirect
			if narrowed {
				mode = queue.ModeCopy
			}
			return queue.Spec{Harness: "codex", AgentID: "a_builder", Access: "subscription", AgentModel: "m-new", AgentMode: mode}, "", nil
		})
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "",
			queue.Spec{Harness: "claude", AgentID: "a_builder", Access: "subscription", AgentModel: "m-old", AgentMode: queue.ModeDirect, Prompt: "build it"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		first := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
		if string(saw) != first.Session {
			t.Fatalf("the agent was read for session %q, want %q", saw, first.Session)
		}
		next := e.queued(t, first.Session)
		if removed || narrowed || c.shell {
			if first.Reason != queue.ReasonUnreachable || len(next) != 0 {
				t.Fatalf("%+v: ended %s with %d queued, want %s and none", c, first.Reason, len(next), queue.ReasonUnreachable)
			}
			continue
		}
		if len(next) != 1 {
			t.Fatalf("%d turns queued, want 1", len(next))
		}
		if sp := next[0].Spec; sp.Harness != "codex" || sp.AgentID != "a_builder" || sp.AgentModel != "m-new" || sp.Prompt != queue.ContinuePrompt {
			t.Fatalf("the next turn's spec: %+v", sp)
		}
	}
}

// #487: the turn that continues an asked turn keeps the time limit the asked
// turn was made with (queue.Limits.MaxTurnMinutes): a retry never runs
// unbounded.
func TestContinuedTurnKeepsItsTimeLimit(t *testing.T) {
	e := newRetryEnv(t)
	chain := &queue.Chain{Root: "s_root", Depth: 1, By: "t_asker", BySession: "s_root"}
	asked, _, err := e.q.CreateTurnLinked(queue.DefaultTeam, "", queue.Spec{Harness: "claude", Prompt: "build it"},
		queue.Links{Chain: chain}, queue.Limits{MaxTurnMinutes: 30}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := e.q.Get(queue.DefaultTeam, asked.ID); got.Spec.TimeLimit != 30*60 {
		t.Fatalf("the asked turn's time limit %d, want %d", got.Spec.TimeLimit, 30*60)
	}
	first := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
	if first.Reason != queue.ReasonContinued {
		t.Fatalf("the failed turn ended %s, want %s", first.Reason, queue.ReasonContinued)
	}
	next := e.queued(t, first.Session)
	if len(next) != 1 || next[0].Spec.TimeLimit != 30*60 {
		t.Fatalf("the turn that continues it: %+v, want one with the same 30 minute limit", next)
	}
}
