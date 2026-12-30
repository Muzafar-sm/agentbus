package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// getJSON GETs path with the main token into v, and answers the status.
func getJSON(t *testing.T, e *env, path string, v any) int {
	t.Helper()
	resp, out := do(t, e.req(t, "GET", path, nil))
	if resp.StatusCode == http.StatusOK && v != nil {
		if err := json.Unmarshal([]byte(out), v); err != nil {
			t.Fatalf("GET %s: %v %s", path, err, out)
		}
	}
	return resp.StatusCode
}

// A turn is known from the moment it is asked for: with no runner, POST
// /turns answers its id and state queued, GET /turns/{id} answers it queued,
// GET /turns lists it first, and a stop makes it read stopped at once.
func TestQueuedTurnIsKnownAndStops(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, "/tmp", false)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"wait for a runner"}`)))
	var st Started
	if resp.StatusCode != 202 || json.Unmarshal([]byte(raw), &st) != nil || st.State != "submitted" || st.Turn == "" || st.Session == "" || st.BaseURL != "" {
		t.Fatalf("POST /turns: %d %s", resp.StatusCode, raw)
	}
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/"+st.Turn, &one); code != 200 || one.Turn.State != "submitted" || one.Turn.Session != st.Session ||
		one.Turn.Prompt != "wait for a runner" || one.Turn.Kind != "turn" || one.Turn.Asked == nil || one.Turn.Number != 0 || !one.Turn.Started.IsZero() {
		t.Fatalf("GET the queued turn: %d %+v", code, one.Turn)
	}
	// It has not started, so it has no started; asked says when it was asked.
	if _, raw := do(t, e.req(t, "GET", "/api/v0/turns/"+st.Turn, nil)); strings.Contains(raw, `"started"`) || !strings.Contains(raw, `"asked"`) {
		t.Errorf("the queued turn: %s", raw)
	}
	appendAll(t, e.store, event.Event{ID: "e1", Kind: event.TurnStarted, Time: time.Now().UTC(), Session: "other", Turn: "t_old", Text: "older"})
	var list TurnList
	if code := getJSON(t, e, "/api/v0/turns", &list); code != 200 || len(list.Turns) != 2 || list.Turns[0].ID != st.Turn || list.Turns[1].ID != "t_old" {
		t.Fatalf("GET /turns: %d %+v, want the queued turn first", code, list.Turns)
	}
	if code := getJSON(t, e, "/api/v0/turns?session="+st.Session, &list); code != 200 || len(list.Turns) != 1 || list.Turns[0].ID != st.Turn {
		t.Fatalf("GET /turns?session=: %d %+v", code, list.Turns)
	}
	if code := getJSON(t, e, "/api/v0/turns?session=other", &list); code != 200 || len(list.Turns) != 1 || list.Turns[0].ID != "t_old" {
		t.Fatalf("GET /turns?session=other: %d %+v", code, list.Turns)
	}
	resp, raw = do(t, e.req(t, "POST", "/api/v0/turns/"+st.Turn+"/stop", nil))
	var stopping Stopping
	if resp.StatusCode != 202 || json.Unmarshal([]byte(raw), &stopping) != nil || stopping.Turn != st.Turn || stopping.Session != st.Session {
		t.Fatalf("stop the queued turn: %d %s", resp.StatusCode, raw)
	}
	if code := getJSON(t, e, "/api/v0/turns/"+st.Turn, &one); code != 200 || one.Turn.State != "canceled" || !one.Turn.Stopped || one.Turn.Ended == nil {
		t.Fatalf("the stopped queued turn: %d %+v", code, one.Turn)
	}
	// Once ended it is still listed, as stopped, and a second stop is 409.
	if code := getJSON(t, e, "/api/v0/turns?session="+st.Session, &list); code != 200 || len(list.Turns) != 1 ||
		list.Turns[0].ID != st.Turn || list.Turns[0].State != "canceled" {
		t.Fatalf("GET /turns after the stop: %d %+v", code, list.Turns)
	}
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+st.Turn+"/stop", nil)); resp.StatusCode != 409 {
		t.Fatalf("a second stop: %d %s", resp.StatusCode, raw)
	}
}

// A turn stopped while queued never started, so the record holds none: the
// list shows it where it was asked for, among the turns that started, on
// exactly one page.
func TestStoppedQueuedTurnIsListed(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, "/tmp", false)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"stop me"}`)))
	var st Started
	if resp.StatusCode != 202 || json.Unmarshal([]byte(raw), &st) != nil || st.State != "submitted" {
		t.Fatalf("POST /turns: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+st.Turn+"/stop", nil)); resp.StatusCode != 202 {
		t.Fatalf("stop: %d %s", resp.StatusCode, raw)
	}
	now := time.Now().UTC()
	appendAll(t, e.store,
		event.Event{ID: "e1", Kind: event.TurnStarted, Time: now.Add(-time.Hour), Session: st.Session, Turn: "t_old", Text: "older"},
		event.Event{ID: "e2", Kind: event.TurnStarted, Time: now.Add(time.Hour), Session: st.Session, Turn: "t_new", Text: "newer"})
	ids := func(l TurnList) []string {
		var out []string
		for _, tn := range l.Turns {
			out = append(out, tn.ID+":"+tn.State)
		}
		return out
	}
	var list TurnList
	for _, path := range []string{"/api/v0/turns", "/api/v0/turns?session=" + st.Session} {
		if code := getJSON(t, e, path, &list); code != 200 || len(list.Turns) != 3 || list.Turns[0].ID != "t_new" ||
			list.Turns[1].ID != st.Turn || list.Turns[1].State != "canceled" || list.Turns[2].ID != "t_old" {
			t.Fatalf("GET %s: %d %v", path, code, ids(list))
		}
	}
	if code := getJSON(t, e, "/api/v0/turns?session=other", &list); code != 200 || len(list.Turns) != 0 {
		t.Fatalf("another session: %d %v", code, ids(list))
	}
	// One turn a page: the stopped turn is on the second page only.
	var seen []string
	path := "/api/v0/turns?limit=1&session=" + st.Session
	for range 4 {
		if code := getJSON(t, e, path, &list); code != 200 {
			t.Fatalf("GET %s: %d", path, code)
		}
		seen = append(seen, ids(list)...)
		if list.NextBefore == nil {
			break
		}
		path = "/api/v0/turns?limit=1&session=" + st.Session + "&before=" + strconv.FormatInt(*list.NextBefore, 10)
	}
	if want := []string{"t_new:working", st.Turn + ":canceled", "t_old:working"}; strings.Join(seen, " ") != strings.Join(want, " ") {
		t.Errorf("pages: %v, want %v", seen, want)
	}
}

// Pages go down by seq, and a later turn can carry an earlier clock (another
// session, another runner): a turn that never started is still on exactly one
// page of the unfiltered list (agy review round 2, 2026-11-11).
func TestNeverStartedOnOnePageAcrossClocks(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, "/tmp", false)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(`{"session":"`+sess+`","agent":"claude","prompt":"stop me"}`)))
	var st Started
	if resp.StatusCode != 202 || json.Unmarshal([]byte(raw), &st) != nil {
		t.Fatalf("POST /turns: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+st.Turn+"/stop", nil)); resp.StatusCode != 202 {
		t.Fatalf("stop: %d %s", resp.StatusCode, raw)
	}
	// The stopped turn was asked for now. In seq order the started turns'
	// clocks go: 2h ago, 2h ahead, 1h ago, and equal to another.
	now := time.Now().UTC()
	appendAll(t, e.store,
		event.Event{ID: "e1", Kind: event.TurnStarted, Time: now.Add(-2 * time.Hour), Session: "sa", Turn: "t_1", Text: "one"},
		event.Event{ID: "e2", Kind: event.TurnStarted, Time: now.Add(2 * time.Hour), Session: "sb", Turn: "t_2", Text: "two"},
		event.Event{ID: "e3", Kind: event.TurnStarted, Time: now.Add(-time.Hour), Session: "sa", Turn: "t_3", Text: "three"},
		event.Event{ID: "e4", Kind: event.TurnStarted, Time: now.Add(-time.Hour), Session: "sc", Turn: "t_4", Text: "four"})
	for limit := 1; limit <= 4; limit++ {
		seen := map[string]int{}
		path := "/api/v0/turns?limit=" + strconv.Itoa(limit)
		for range 10 {
			var list TurnList
			if code := getJSON(t, e, path, &list); code != 200 {
				t.Fatalf("GET %s: %d", path, code)
			}
			for _, tn := range list.Turns {
				seen[tn.ID]++
			}
			if list.NextBefore == nil {
				break
			}
			path = "/api/v0/turns?limit=" + strconv.Itoa(limit) + "&before=" + strconv.FormatInt(*list.NextBefore, 10)
		}
		for _, id := range []string{st.Turn, "t_1", "t_2", "t_3", "t_4"} {
			if seen[id] != 1 {
				t.Errorf("limit %d: %s listed %d times: %v", limit, id, seen[id], seen)
			}
		}
	}
}

// A queued turn says who asked for it, as its turn.started will once it
// starts, without the queue's job id.
func TestQueuedTurnOrigin(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	// The asking turn is the person's turn in s_ask: who asked is stored once,
	// as that turn, and its session is read from its own job.
	asker, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Session: "s_ask", Prompt: "ask"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	asked, _, err := e.q.CreateTurnLinked(queue.DefaultTeam, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "asked"},
		queue.Links{Chain: &queue.Chain{Root: "s_ask", Depth: 1, By: asker.Turn, BySession: "s_ask"}},
		nil)
	if err != nil {
		t.Fatal(err)
	}
	result, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "shell", Session: "s_ask", Prompt: "[AgentBus] done"},
		queue.Links{ResultOf: &queue.ResultOf{Job: "job_x", Kind: queue.KindTurn, Session: "s_work", Turn: "t_work", Agent: "codex"}})
	if err != nil {
		t.Fatal(err)
	}
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/"+asked.Turn, &one); code != 200 || one.Turn.Origin == nil ||
		*one.Turn.Origin != (event.Origin{Kind: event.OriginAsked, Session: "s_ask", Turn: asker.Turn}) {
		t.Fatalf("an asked turn, queued: %d %+v", code, one.Turn.Origin)
	}
	if code := getJSON(t, e, "/api/v0/turns/"+result.Turn, &one); code != 200 || one.Turn.Origin == nil ||
		*one.Turn.Origin != (event.Origin{Kind: event.OriginResult, Session: "s_work", Turn: "t_work", TurnKind: queue.KindTurn, Agent: "codex"}) {
		t.Fatalf("a delivered result, queued: %d %+v", code, one.Turn.Origin)
	}
}

// A turn's number is its place in its session, from 1, in the order its
// turns started; each session counts its own.
func TestTurnNumber(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	now := time.Now().UTC()
	appendAll(t, e.store,
		event.Event{ID: "e1", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_a", Text: "one"},
		event.Event{ID: "e2", Kind: event.TurnStarted, Time: now, Session: "s2", Turn: "t_x", Text: "other"},
		event.Event{ID: "e3", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_b", Text: "two"},
		event.Event{ID: "e4", Kind: event.TurnStarted, Time: now, Session: "s1", Turn: "t_c", Text: "three"})
	var list TurnList
	if code := getJSON(t, e, "/api/v0/turns", &list); code != 200 {
		t.Fatal(code)
	}
	got := map[string]int{}
	for _, tn := range list.Turns {
		got[tn.ID] = tn.Number
	}
	if got["t_a"] != 1 || got["t_b"] != 2 || got["t_c"] != 3 || got["t_x"] != 1 {
		t.Errorf("numbers %v", got)
	}
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/t_b", &one); code != 200 || one.Turn.Number != 2 || one.Turn.Kind != "turn" {
		t.Errorf("GET /turns/t_b: %d %+v", code, one.Turn)
	}
}

// B15: TestReviewRefusals retired with the review route; review_turn, which
// took its place, is gone too (12-28).
// The runner protocol is described on its own, never in the client API's
// description, and both pages and both plain files are served without the
// token.
func TestRunnerProtocolDescribedApart(t *testing.T) {
	t.Parallel()
	doc, rdoc := loadSpec(t), loadRunnerSpec(t)
	for p := range doc.Paths.Map() {
		if strings.HasPrefix(p, "/api/v0/runner/") {
			t.Errorf("the client API describes %s", p)
		}
	}
	for _, tg := range doc.Tags {
		if tg.Name == "Runners" || tg.Name == "Attempts" {
			t.Errorf("the client API has the tag %s", tg.Name)
		}
	}
	n := 0
	for p, item := range rdoc.Paths.Map() {
		if !strings.HasPrefix(p, "/api/v0/runner/") {
			t.Errorf("the runner protocol describes %s", p)
		}
		for m, op := range item.Operations() {
			n++
			public := op.Security != nil && len(*op.Security) == 0
			// The protocol's description, and a machine's first ask to sign
			// in (agentbus login), which has no token yet.
			if public != (p == "/api/v0/runner/openapi.json" || (p == "/api/v0/runner/login" && m == "POST")) {
				t.Errorf("%s %s: public = %v", m, p, public)
			}
		}
	}
	// 19: the snapshot route is retired in 0.5.1, and the attempts/{id}/calls
	// route in 0.5.10 with -gateway local (a runner sends no model calls of
	// its own; the relay records them); the attempts/{id}/decision read is
	// added in 0.6.1 for H1 (a holding gateway polls a person's answer). 20
	// with attempts/{id}/notes/claim in 0.6.15 (a message's note is claimed
	// before a call carries it). 21 with ended in 0.6.16 (the process sweep
	// asks which turns ended on its runner). 23 with attempts/{id}/read and
	// record/held in protocol 15 (a runner reads its sessions' history from
	// control, and asks what control lacks of a turn before removing it).
	// 24 with DELETE runner/login in 0.7.2 (agentbus join withdraws its
	// request on Ctrl-C, so the record says so: runner.declined).
	// 26 with GET and POST attempts/{id}/calls/{call} in protocol 20 (a runner
	// makes its turn's call of a server on its own machine). 25 without
	// attempts/{id}/decision (0.7.4): no call waits for a person. 19 without the
	// five blob routes and runner/removed (0.7.7): Copy is retired.
	if n != 19 {
		t.Errorf("the runner protocol has %d operations, want 19", n)
	}
	e := newEnv(t)
	for p, want := range map[string]string{
		"/api/v0/openapi.json":        "agentbus client API",
		"/api/v0/runner/openapi.json": "agentbus runner protocol",
		"/docs":                       "/api/v0/openapi.json",
		"/docs/runner":                "/api/v0/runner/openapi.json",
		"/docs/llms.txt":              "/api/v0/turns",
	} {
		r, _ := http.NewRequest("GET", e.srv.URL+p, nil)
		resp, out := do(t, r)
		if resp.StatusCode != 200 || !strings.Contains(out, want) {
			t.Errorf("GET %s without a token: %d, want 200 with %q", p, resp.StatusCode, want)
		}
	}
}

// A turn runs until its job has ended: the record says finished as the agent
// exits, and the turn still reads running until its runner reports its
// changes. A stopped turn reads stopped at once, but one with a time limit
// that no person stopped reads running until its job ends, since its limit
// may have stopped it (#487).
func TestTurnRunsUntilItsJobEnds(t *testing.T) {
	t.Parallel()
	a := &API{}
	now := time.Now()
	ended := now.Add(time.Second)
	for _, c := range []struct {
		record   string
		jobEnded *time.Time
		limit    int64
		stopped  bool
		want     string
	}{
		{store.TurnCompleted, nil, 0, false, queue.TurnWorking},
		{store.TurnFailed, nil, 0, false, queue.TurnWorking},
		{store.TurnCanceled, nil, 0, false, queue.TurnCanceled},
		{store.TurnCompleted, &ended, 0, false, store.TurnCompleted},
		{store.TurnCanceled, &ended, 0, false, store.TurnCanceled},
		{store.TurnCanceled, nil, 60, false, queue.TurnWorking},
		{store.TurnCanceled, nil, 60, true, queue.TurnCanceled},
	} {
		j := queue.Job{Kind: queue.KindTurn, Created: now, Ended: c.jobEnded, Spec: queue.Spec{TimeLimit: c.limit}, CancelRequested: c.stopped}
		v := a.view(store.Turn{ID: "t_1", State: c.record, Ended: &ended}, &j)
		if v.State != c.want || (v.State == queue.TurnWorking) != (v.Ended == nil) {
			t.Errorf("record %s, job ended %v, limit %d, stopped %v: state %s, ended %v; want %s", c.record, c.jobEnded != nil, c.limit, c.stopped, v.State, v.Ended, c.want)
		}
	}
}

// A turn's state is what the queue knows of it: working while it works, and an
// ended turn reads how it ended. Every state is AgentBus's own.
func TestTurnStateIsTheQueues(t *testing.T) {
	t.Parallel()
	a := &API{}
	ended := time.Now()
	for _, c := range []struct {
		name     string
		jobState string
		ended    bool
		want     string
	}{
		{"working", queue.Running, false, queue.TurnWorking},
		{"completed", queue.Finished, true, queue.TurnCompleted},
		{"failed", queue.Failed, true, queue.TurnFailed},
		{"canceled", queue.Cancelled, true, queue.TurnCanceled},
	} {
		j := queue.Job{Kind: queue.KindTurn, Turn: "t_1", State: c.jobState}
		if c.ended {
			j.Ended = &ended
		}
		rec := store.Turn{ID: "t_1", State: store.TurnWorking}
		if got := a.view(rec, &j).State; got != c.want {
			t.Errorf("%s: the turn reads %s, want %s", c.name, got, c.want)
		}
	}
}
