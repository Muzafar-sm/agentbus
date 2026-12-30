package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A stop of a turn that failed because its vendor could not be reached stops
// the turn that waits to go on with it, and names that one. Read, it says it
// was not needed. With none left, a stop is refused as for any ended turn.
func TestStopOfAFailedTurnStopsItsContinue(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	r, err := e.q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash",
		&queue.Capabilities{Machine: "con_aaaaaaaaaaaaaaaa", Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(r.ID, time.Hour, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Hour); err != nil {
		t.Fatal(err)
	}
	failed, err := e.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonAgent, Unreached: true,
		Session: j.Session, Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder}})
	if err != nil || failed.Reason != queue.ReasonContinued {
		t.Fatalf("ended %s (%s) %v, want continued", failed.State, failed.Reason, err)
	}
	waiting, err := e.q.Waiting(queue.DefaultTeam)
	if err != nil || len(waiting) != 1 {
		t.Fatalf("waiting: %+v %v, want the continue", waiting, err)
	}
	stop := "/api/v0/turns/" + failed.Turn + "/stop"
	resp, raw := do(t, e.req(t, "POST", stop, nil))
	var s Stopping
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &s) != nil || s.Turn != waiting[0].Turn || s.Session != j.Session {
		t.Fatalf("stop: %d %s, want 202 naming %s", resp.StatusCode, raw, waiting[0].Turn)
	}
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/"+waiting[0].Turn, &one); code != 200 || one.Turn.State != queue.TurnCanceled ||
		!strings.Contains(one.Turn.Error, "not needed") || !strings.Contains(one.Turn.Error, failed.Turn) {
		t.Fatalf("the continue: %d %s %q", code, one.Turn.State, one.Turn.Error)
	}
	if resp, raw := do(t, e.req(t, "POST", stop, nil)); resp.StatusCode != http.StatusConflict {
		t.Fatalf("a second stop: %d %s, want 409", resp.StatusCode, raw)
	}
}

// The agent has exited and the record says the turn ended, but its job has
// not: its runner still reports. A stop sent then is recorded on the job, so
// the turn that failed on its vendor gets no continue. A turn that ended well
// is refused the stop, as any ended turn, and ends as it did.
func TestStopBetweenTheAgentsExitAndTheJobsEnd(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name string
		exit int
		code int
		end  queue.Finish
	}{
		{"failed on its vendor", 1, http.StatusAccepted, queue.Finish{Status: queue.Failed, Reason: queue.ReasonAgent, Unreached: true}},
		{"ended well", 0, http.StatusConflict, queue.Finish{Status: queue.Finished}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newJobsEnv(t)
			r, err := e.q.RegisterRunner(queue.DefaultTeam, "r", nil, "hash",
				&queue.Capabilities{Machine: "con_aaaaaaaaaaaaaaaa", Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
				t.Fatal(err)
			}
			j, a, ok, err := e.q.Take(r.ID, time.Hour, queue.LaneInteractive)
			if err != nil || !ok {
				t.Fatalf("take: %v %v", ok, err)
			}
			if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, _, err := e.q.AddEvents(r.ID, a.ID, a.Number, 1, []queue.AttemptEvent{{Seq: 1, Time: j.Created, Kind: "turn.created",
				Data: json.RawMessage(`{"session":"` + j.Session + `","turn":"` + j.Turn + `"}`)}}); err != nil {
				t.Fatal(err)
			}
			for _, ev := range []event.Event{
				{ID: "evt_run_" + j.Turn, Kind: event.RunStarted, Time: j.Created, Session: j.Session, Turn: j.Turn, Hold: "hold_1", Harness: "claude"},
				{ID: "evt_start_" + j.Turn, Kind: event.TurnStarted, Time: j.Created, Session: j.Session, Turn: j.Turn, Hold: "hold_1"},
				{ID: "evt_end_" + j.Turn, Kind: event.RunEnded, Time: j.Created.Add(time.Second), Session: j.Session, Turn: j.Turn, Hold: "hold_1", ExitCode: &c.exit},
			} {
				if _, err := e.store.AppendOnce(ev); err != nil {
					t.Fatal(err)
				}
			}
			if l, err := e.store.Turns(store.TurnQuery{Turn: j.Turn, Limit: 1}); err != nil || len(l.Turns) != 1 || l.Turns[0].Ended == nil {
				t.Fatalf("the record does not say the turn ended: %+v %v", l.Turns, err)
			}
			if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns/"+j.Turn+"/stop", nil)); resp.StatusCode != c.code {
				t.Errorf("stop: %d %s, want %d", resp.StatusCode, raw, c.code)
			}
			f := c.end
			f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder}
			got, err := e.q.End(r.ID, a.ID, a.Number, f)
			if err != nil || got.State != c.end.Status || got.Reason != c.end.Reason {
				t.Errorf("ended %s (%s) %v, want %s (%s)", got.State, got.Reason, err, c.end.Status, c.end.Reason)
			}
			if got.CancelRequested != (c.code == http.StatusAccepted) {
				t.Errorf("the stop is recorded on the job: %v", got.CancelRequested)
			}
			if w, err := e.q.Waiting(queue.DefaultTeam); err != nil || len(w) != 0 {
				t.Errorf("queued after the stop: %+v %v, want nothing", w, err)
			}
		})
	}
}
