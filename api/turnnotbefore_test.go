package api

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// A queued turn with a start time says it, the same in the list and on its
// own, also once that time is past; a turn a runner took, one that ended and
// one with no start time have no not_before.
func TestQueuedTurnSaysItsStartTime(t *testing.T) {
	t.Parallel()
	start := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	var skew atomic.Int64
	e := newJobsEnvAt(t, func() time.Time { return start.Add(time.Duration(skew.Load())) })
	r, err := e.q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash",
		&queue.Capabilities{Machine: "con_aaaaaaaaaaaaaaaa", Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	// check reads turn's not_before as each route sends it: want nil is no
	// field at all.
	check := func(when, turn string, want *time.Time) {
		t.Helper()
		var one struct {
			Turn map[string]json.RawMessage `json:"turn"`
		}
		if code := getJSON(t, e, "/api/v0/turns/"+turn, &one); code != http.StatusOK {
			t.Fatalf("%s: GET the turn: %d", when, code)
		}
		views := map[string]map[string]json.RawMessage{"/turns/{id}": one.Turn}
		var list struct {
			Turns []map[string]json.RawMessage `json:"turns"`
		}
		if code := getJSON(t, e, "/api/v0/turns", &list); code != http.StatusOK {
			t.Fatalf("%s: GET the list: %d", when, code)
		}
		for _, v := range list.Turns {
			if string(v["id"]) == `"`+turn+`"` {
				views["/turns"] = v
			}
		}
		if len(views) != 2 {
			t.Fatalf("%s: the list does not hold turn %s", when, turn)
		}
		for route, v := range views {
			raw, has := v["not_before"]
			if want == nil {
				if has {
					t.Errorf("%s: %s has not_before %s, want none", when, route, raw)
				}
				continue
			}
			var got time.Time
			if !has || json.Unmarshal(raw, &got) != nil || !got.Equal(*want) {
				t.Errorf("%s: %s has not_before %s, want %s", when, route, raw, want)
			}
		}
	}
	// failOnVendor takes the due turn and ends it as one whose vendor could
	// not be reached, and answers it and the turn that continues it.
	failOnVendor := func() (failed, next queue.Job) {
		t.Helper()
		j, a, ok, err := e.q.Take(r.ID, time.Hour, queue.LaneInteractive)
		if err != nil || !ok {
			t.Fatalf("take: %v %v", ok, err)
		}
		check("taken", j.Turn, nil)
		if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Hour); err != nil {
			t.Fatal(err)
		}
		appendAll(t, e.store, event.Event{ID: "evt_start_" + j.Turn, Kind: event.TurnStarted, Time: j.Created, Session: j.Session, Turn: j.Turn, Harness: "claude"})
		check("running", j.Turn, nil)
		failed, err = e.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonAgent, Unreached: true,
			Session: j.Session, Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder}})
		if err != nil || failed.Reason != queue.ReasonContinued {
			t.Fatalf("ended %s (%s) %v, want continued", failed.State, failed.Reason, err)
		}
		check("ended", j.Turn, nil)
		waiting, err := e.q.Waiting(queue.DefaultTeam)
		if err != nil || len(waiting) != 1 {
			t.Fatalf("waiting: %+v %v, want the continue", waiting, err)
		}
		return failed, waiting[0]
	}

	first, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	check("queued with no start time", first.Turn, nil)

	_, next := failOnVendor()
	due := start.Add(queue.DefaultRetry.First)
	check("a continue, before its time", next.Turn, &due)
	skew.Store(int64(queue.DefaultRetry.First + time.Second))
	check("a continue, past its time and still queued", next.Turn, &due)

	// The continue has a start time of its own: taken, running and ended, it
	// shows none.
	failed, last := failOnVendor()
	if failed.Turn != next.Turn || failed.NotBefore == nil {
		t.Fatalf("took %s (not before %v), want the continue %s", failed.Turn, failed.NotBefore, next.Turn)
	}
	due = start.Add(time.Duration(skew.Load()) + 2*queue.DefaultRetry.First)
	check("the second continue", last.Turn, &due)
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+last.Turn+"/stop", nil)); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("stop: %d %s", resp.StatusCode, raw)
	}
	check("stopped while queued", last.Turn, nil)
}
