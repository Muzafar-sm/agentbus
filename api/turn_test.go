package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

// resumableEnv is an API with a whole stack, whose engine's Wire calls wire,
// with session "s1" started by a run of claude and closed with a resume_id.
func resumableEnv(t *testing.T, wire run.Wire) *env {
	t.Helper()
	folder := t.TempDir()
	return stackEnv(t, stack{wire: wire, before: func(st *store.Store) {
		code := 0
		now := time.Now().UTC()
		seedWorkspace(t, st, "s1", folder, false)
		for _, e := range []event.Event{
			{ID: "evt_2", Kind: event.RunStarted, Time: now, Session: "s1", Hold: "hold_1", Harness: "claude", Folder: folder},
			{ID: "evt_3", Kind: event.RunEnded, Time: now, Session: "s1", Hold: "hold_1", ExitCode: &code, ResumeID: "abc-1"},
		} {
			if _, _, err := st.Append(e); err != nil {
				t.Fatal(err)
			}
		}
	}})
}

func postNext(t *testing.T, e *env) (int, string) {
	t.Helper()
	resp, body := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"agent":"claude","session":"s1","prompt":"next"}`)))
	return resp.StatusCode, body
}

// A turn sent while the session's turn is starting is queued behind it, not
// refused and not started beside it: the reply says queued at once, with one
// turn ahead, and the job runs once the first has ended. Its prompt is over
// the note limit, so it is a queued turn, never a message offered as a note
// (TestSteerHidesTheMessage).
func TestNextTurnQueuesWhileAnotherIsStarting(t *testing.T) {
	t.Parallel()
	entered, release := make(chan struct{}), make(chan struct{})
	// Only the first start waits; the queued one is refused at once (its
	// binary is not found) when its turn comes. POST answers at once for both.
	var once sync.Once
	var starts atomic.Int32
	e := resumableEnv(t, func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		starts.Add(1)
		first := false
		once.Do(func() { first = true; close(entered) })
		if first {
			<-release
		}
		return run.Launch{}, run.ErrNotFound
	})
	var releaseOnce sync.Once
	free := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(free)
	code, body := postNext(t, e)
	var head Started
	if code != http.StatusAccepted || json.Unmarshal([]byte(body), &head) != nil || head.State != "submitted" || head.Ahead != 0 {
		t.Fatalf("first turn: %d %s, want 202 queued at once with none ahead", code, body)
	}
	<-entered
	long := strings.Repeat("next ", queue.MaxNote/5+1)
	resp, body := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"agent":"claude","session":"s1","prompt":"`+long+`"}`)))
	code = resp.StatusCode
	var out Started
	if err := json.Unmarshal([]byte(body), &out); err != nil || code != http.StatusAccepted || out.State != "submitted" || out.Ahead != 1 ||
		out.Turn == "" || out.Session != "s1" || out.BaseURL != "" || out.Steer != queue.SteerTooLong {
		t.Fatalf("second turn while the first starts: %d %s, want 202 queued with ahead 1 and its turn id", code, body)
	}
	// The queued turn is known by its id from now on, and listed first.
	var one OneTurn
	if resp, b := do(t, e.req(t, "GET", "/api/v0/turns/"+out.Turn, nil)); resp.StatusCode != 200 || json.Unmarshal([]byte(b), &one) != nil ||
		one.Turn.State != "submitted" || one.Turn.Session != "s1" || one.Turn.Prompt != long || one.Turn.Ahead != 1 || one.Turn.Kind != "turn" || one.Turn.Asked == nil {
		t.Fatalf("GET the queued turn: %d %s", resp.StatusCode, b)
	}
	var list TurnList
	if resp, b := do(t, e.req(t, "GET", "/api/v0/turns?session=s1", nil)); resp.StatusCode != 200 || json.Unmarshal([]byte(b), &list) != nil ||
		len(list.Turns) == 0 || list.Turns[0].ID != out.Turn || list.Turns[0].State != "submitted" {
		t.Fatalf("GET /turns: %d %s, want the queued turn first", resp.StatusCode, b)
	}
	if n := starts.Load(); n != 1 {
		t.Fatalf("%d starts while the first runs, want 1", n)
	}
	free()
	if got := endedTurn(t, e, head.Turn); got.State != "failed" {
		t.Fatalf("first turn: %+v, want failed (its binary was not found)", got)
	}
	// The queued job runs next, and is refused the same way.
	var j queue.Job
	testwait.Until(t, "the queued job to end", func() bool {
		var err error
		j, err = e.q.JobByTurn(queue.DefaultTeam, out.Turn)
		if err != nil {
			t.Fatal(err)
		}
		return j.Ended != nil
	})
	if j.State != queue.Failed || j.Reason != queue.ReasonSetup {
		t.Fatalf("queued job ended %s %s, want failed setup", j.State, j.Reason)
	}
	if n := starts.Load(); n != 2 {
		t.Fatalf("%d starts, want 2", n)
	}
	// A turn that ended before it started says so, and why.
	if resp, b := do(t, e.req(t, "GET", "/api/v0/turns/"+out.Turn, nil)); resp.StatusCode != 200 || json.Unmarshal([]byte(b), &one) != nil ||
		one.Turn.State != "failed" || one.Turn.Error == "" || one.Turn.Ended == nil {
		t.Fatalf("GET the refused turn: %d %s", resp.StatusCode, b)
	}
	// Nothing is ahead now: a third turn is queued with none ahead, and is
	// refused the same way when it starts.
	var third Started
	if code, body := postNext(t, e); code != http.StatusAccepted || json.Unmarshal([]byte(body), &third) != nil || third.Ahead != 0 {
		t.Fatalf("after both ended: %d %s, want 202 with none ahead", code, body)
	}
	if got := endedTurn(t, e, third.Turn); got.State != "failed" {
		t.Fatalf("third turn: %+v, want failed", got)
	}
}

// A child the store shows running keeps the session busy too, even one this
// process did not start (such as one stored just before a restart).
func TestNextTurnRefusedWhileAChildIsOpen(t *testing.T) {
	t.Parallel()
	e := resumableEnv(t, func(agent, baseURL string, _ run.Access) (run.Launch, error) { return run.Launch{}, run.ErrNotFound })
	if _, _, err := e.store.Append(event.Event{ID: "evt_4", Kind: event.RunStarted, Time: time.Now().UTC(),
		Session: "s1", Hold: "hold_2"}); err != nil {
		t.Fatal(err)
	}
	if code, body := postNext(t, e); code != http.StatusConflict || !strings.Contains(body, "a turn is already running in this session") {
		t.Fatalf("%d %s, want 409", code, body)
	}
}

// GET /sessions/{id}/events?turn= keeps one session's events of a turn id
// that two sessions share, and a turn that is not an id shape is refused.
func TestSessionEventsTurnQuery(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	for _, s := range []string{"s1", "s2"} {
		for _, k := range []event.Kind{event.TurnStarted, event.ModelRequested} {
			if _, _, err := e.store.Append(event.Event{ID: s + string(k), Kind: k, Session: s, Turn: "t_same", Time: time.Now()}); err != nil {
				t.Fatal(err)
			}
		}
	}
	sessions := func(session string) []string {
		t.Helper()
		resp, body := do(t, e.req(t, "GET", "/api/v0/sessions/"+session+"/events?turn=t_same", nil))
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %d %s", session, resp.StatusCode, body)
		}
		var page struct{ Events []event.Event }
		if err := json.Unmarshal([]byte(body), &page); err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ev := range page.Events {
			out = append(out, ev.Session)
		}
		return out
	}
	if got := strings.Join(sessions("s1"), " "); got != "s1 s1" {
		t.Errorf("s1: %s", got)
	}
	if got := strings.Join(sessions("s2"), " "); got != "s2 s2" {
		t.Errorf("s2: %s", got)
	}
	if got := sessions("nobody"); len(got) != 0 {
		t.Errorf("nobody: %v", got)
	}
	if resp, body := do(t, e.req(t, "GET", "/api/v0/sessions/s1/events?turn=a.b", nil)); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("turn=a.b: %d %s, want 400", resp.StatusCode, body)
	}
}

// GET /turns carries facts only — no prompt or reply text — while GET
// /turns/{id} serves the whole prompt and reply, read from the record.
func TestSingleTurnWholePromptAndReply(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	prompt := strings.Repeat("p", 1200) // longer than any former 500-char preview
	reply := strings.Repeat("r", 1200)
	now := time.Now().UTC()
	for _, ev := range []event.Event{
		{ID: "evt_a", Kind: event.TurnStarted, Session: "sx", Turn: "t_whole", Time: now, Text: prompt},
		{ID: "evt_b", Kind: event.ModelRequested, Session: "sx", Turn: "t_whole", Time: now, Exchange: "x1", Model: "m"},
		{ID: "evt_c", Kind: event.ModelResponded, Session: "sx", Turn: "t_whole", Time: now, Exchange: "x1", Text: reply},
	} {
		if _, _, err := e.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	// The list carries facts only: no prompt or reply text, no truncated flags.
	resp, body := do(t, e.req(t, "GET", "/api/v0/turns?session=sx", nil))
	if resp.StatusCode != 200 {
		t.Fatalf("list: %d %s", resp.StatusCode, body)
	}
	for _, f := range []string{`"prompt"`, `"reply"`, "prompt_truncated", "reply_truncated"} {
		if strings.Contains(body, f) {
			t.Errorf("the turn list carries %s; it should carry facts only:\n%s", f, body)
		}
	}
	var list TurnList
	if json.Unmarshal([]byte(body), &list) != nil || len(list.Turns) != 1 || list.Turns[0].Model != "m" || list.Turns[0].ModelCalls != 1 {
		t.Fatalf("list facts: %s", body)
	}
	// The single turn serves the whole prompt and reply.
	var one OneTurn
	resp, body = do(t, e.req(t, "GET", "/api/v0/turns/t_whole", nil))
	if resp.StatusCode != 200 || json.Unmarshal([]byte(body), &one) != nil {
		t.Fatalf("single: %d %s", resp.StatusCode, body)
	}
	if one.Turn.Prompt != prompt || one.Turn.Reply != reply {
		t.Errorf("single turn prompt %d bytes, reply %d bytes; want %d and %d",
			len(one.Turn.Prompt), len(one.Turn.Reply), len(prompt), len(reply))
	}
}

// A session AgentBus created whose only turn ran no model (a person's "!"
// line) is resumable, and POST /api/v0/turns takes its next turn: AgentBus
// builds each turn's context from its own record, so no vendor resume id is
// needed (0.6.10: every session started with "!" was stuck). A session first
// seen from a terminal, with no session.created and no resume id, is not
// resumable, and its turn is still queued.
func TestSessionWhoseOnlyTurnIsAShellLineTakesTheNext(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	e := stackEnv(t, stack{wire: func(agent, baseURL string, _ run.Access) (run.Launch, error) { return run.Launch{}, run.ErrNotFound },
		before: func(st *store.Store) {
			code, no := 0, false
			now := time.Now().UTC()
			seedWorkspace(t, st, "s1", folder, false)
			for _, ev := range []event.Event{
				{ID: "evt_1", Kind: event.RunStarted, Time: now, Session: "s1", Turn: "t_1", Hold: "hold_1", Harness: "shell", Folder: folder, Continuity: run.ByNone},
				{ID: "evt_2", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_1", Harness: "shell", Folder: folder, Workspace: "s1", Text: "ls", Continuity: run.ByNone},
				{ID: "evt_3", Kind: event.RunEnded, Time: now, Session: "s1", Turn: "t_1", Hold: "hold_1", ExitCode: &code},
				// From a terminal: a run with no resume id, no session.created
				// (its workspace is its own id, as a migrated session's).
				{ID: "wc_term", Kind: event.WorkspaceCreated, Time: now, Workspace: "term", Folder: folder, Sandbox: &no},
				{ID: "evt_4", Kind: event.RunStarted, Time: now, Session: "term", Hold: "hold_2", Harness: "claude", Folder: folder},
				{ID: "evt_5", Kind: event.RunEnded, Time: now, Session: "term", Hold: "hold_2", ExitCode: &code},
			} {
				if _, _, err := st.Append(ev); err != nil {
					t.Fatal(err)
				}
			}
		}})
	resumable := func(id string) bool {
		t.Helper()
		resp, body := do(t, e.req(t, "GET", "/api/v0/sessions/"+id, nil))
		var v struct {
			Session struct {
				Resumable bool `json:"resumable"`
			} `json:"session"`
		}
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(body), &v) != nil {
			t.Fatalf("GET session %s: %d %s", id, resp.StatusCode, body)
		}
		return v.Session.Resumable
	}
	if !resumable("s1") {
		t.Fatal("a session AgentBus created, whose only turn was a shell line, is not resumable")
	}
	if resumable("term") {
		t.Fatal("a terminal session with no resume id is resumable")
	}
	if code, body := postNext(t, e); code != http.StatusAccepted {
		t.Fatalf("the next turn after a shell line: %d %s", code, body)
	}
	// POST /api/v0/turns queues the terminal session's turn too: a turn that
	// cannot start ends failed with its reason, on the record
	// (notmade_integration_test.go), never refused before it is queued.
	resp, body := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"agent":"claude","session":"term","prompt":"next"}`)))
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("a terminal session with no resume id: %d %s, want 202", resp.StatusCode, body)
	}
}

// A job whose agent has exited still holds the workspace until the job ends
// on control. ahead is Queue.TurnsAhead for that lane: the finishing job
// counts, and so do another session's turn and a queued close. POST, the
// turn detail and the turn list all read that one count.
func TestAheadCountsAFinishingJob(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	r := e.signIn(t, &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: machine})
	ws := e.makeWorkspace(t, ref, machine, false)
	sess := e.makeSession(t, ws)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(
		`{"session":"`+sess+`","agent":"claude","prompt":"first"}`)))
	var first Started
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &first) != nil || first.Turn == "" {
		t.Fatalf("first turn: %d %s", resp.StatusCode, raw)
	}
	j, a, ok, err := e.q.Take(r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || j.Turn != first.Turn {
		t.Fatalf("take: ok=%v turn=%s err=%v", ok, j.Turn, err)
	}
	if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	// turn.created is what marks the attempt's turn started. With run.ended
	// in the record, the old count dropped this job while it was still running.
	if _, _, err := e.q.AddEvents(r.ID, a.ID, a.Number, 1, []queue.AttemptEvent{{
		Seq: 1, Time: time.Now().UTC(), Kind: "turn.created",
		Data: json.RawMessage(`{"session":"` + j.Session + `","turn":"` + j.Turn + `"}`),
	}}); err != nil {
		t.Fatal(err)
	}
	now, exit, hold := time.Now().UTC(), 0, "hold_"+strings.Repeat("ab", 8)
	appendAll(t, e.store,
		event.Event{ID: "evt_ahead_started", Kind: event.TurnStarted, Time: now, Session: sess, Turn: first.Turn,
			Text: "first", Harness: "claude"},
		event.Event{ID: "evt_ahead_run", Kind: event.RunStarted, Time: now, Session: sess, Turn: first.Turn,
			Hold: hold, Harness: "claude"},
		event.Event{ID: "evt_ahead_end", Kind: event.RunEnded, Time: now.Add(time.Second), Session: sess, Turn: first.Turn,
			Hold: hold, ExitCode: &exit})

	post := func(session, prompt string, want int) string {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(
			`{"session":"`+session+`","agent":"claude","prompt":"`+prompt+`"}`)))
		var out Started
		if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &out) != nil ||
			out.State != queue.TurnSubmitted || out.Ahead != want {
			t.Fatalf("POST %q: %d %s, want 202 queued ahead %d", prompt, resp.StatusCode, raw, want)
		}
		resp, raw = do(t, e.req(t, "GET", "/api/v0/turns/"+out.Turn, nil))
		var one OneTurn
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &one) != nil ||
			one.Turn.State != queue.TurnSubmitted || one.Turn.Ahead != want {
			t.Fatalf("GET %s: %d %s, want queued ahead %d", out.Turn, resp.StatusCode, raw, want)
		}
		resp, raw = do(t, e.req(t, "GET", "/api/v0/turns?session="+session, nil))
		var page TurnList
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &page) != nil {
			t.Fatalf("list %s: %d %s", session, resp.StatusCode, raw)
		}
		found := false
		for _, turn := range page.Turns {
			if turn.ID == out.Turn {
				found = true
				if turn.State != queue.TurnSubmitted || turn.Ahead != want {
					t.Fatalf("list %s: %+v, want queued ahead %d", out.Turn, turn, want)
				}
			}
		}
		if !found {
			t.Fatalf("list omitted %s: %s", out.Turn, raw)
		}
		return out.Turn
	}
	var running OneTurn
	if resp, raw = do(t, e.req(t, "GET", "/api/v0/turns/"+first.Turn, nil)); resp.StatusCode != http.StatusOK ||
		json.Unmarshal([]byte(raw), &running) != nil || running.Turn.State != queue.TurnWorking {
		t.Fatalf("finishing turn: %d %s, want running until the job ends", resp.StatusCode, raw)
	}
	// Over the note limit, so this stays a submitted turn. A short prompt would
	// be offered to the working turn as a note and would not enter the lane.
	same := post(sess, strings.Repeat("n", queue.MaxNote+1), 1)
	otherSess := e.makeSession(t, ws)
	other := post(otherSess, "another session", 2)
	// The other session already has a turn waiting, so a short prompt would be
	// a note. Over the limit, it is another submitted turn in the lane.
	after := post(otherSess, strings.Repeat("a", queue.MaxNote+1), 3)

	// The finishing job leaving the lane drops exactly one from each count.
	if _, err := e.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		id   string
		want int
	}{{same, 0}, {other, 1}, {after, 2}} {
		resp, raw = do(t, e.req(t, "GET", "/api/v0/turns/"+tc.id, nil))
		var one OneTurn
		if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &one) != nil ||
			one.Turn.State != queue.TurnSubmitted || one.Turn.Ahead != tc.want {
			t.Fatalf("after the job ended, %s: %d %s, want queued ahead %d", tc.id, resp.StatusCode, raw, tc.want)
		}
	}
}
