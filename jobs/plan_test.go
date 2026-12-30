package jobs

import (
	"encoding/json"
	"strconv"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// A runner sends plan.usage only for a turn on its tool's own login, and only
// of that tool's plan. A codex reading on a claude turn was taken (200) and
// became the shown value; so was one on a key turn before 0.6.11. Both
// batches are refused whole, and the record holds none.
func TestRunnerPlanUsageRefused(t *testing.T) {
	e := newOutcomeEnv(t)
	for i, spec := range []queue.Spec{{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, {Harness: "codex", AgentID: "codex", AgentBox: "asker", Access: "api", Prompt: "x"}} {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		j, base := e.take(t, queue.KindTurn)
		forged, _ := json.Marshal(event.Event{ID: "e-forged-" + strconv.Itoa(i), Kind: event.PlanUsage, Session: j.Session, Turn: j.Turn, Vendor: "openai",
			Plan: &event.Plan{Subscription: "codex", Window: "primary", WindowMinutes: 300, UsedPercent: 99}})
		if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{forged}}, nil); code != 400 {
			t.Fatalf("%s: a runner's plan.usage: %d, want 400", spec.Harness, code)
		}
		if k := e.kinds(t, j.Session); k[event.PlanUsage] != 0 {
			t.Fatalf("the record holds %v", k)
		}
	}
	if plans, err := e.st.PlanUsage(); err != nil || len(plans) != 0 {
		t.Fatalf("plan usage: %+v %v", plans, err)
	}
}

// A runner sends only the kinds it writes for a turn (RunnerKinds). A
// control-only kind, a program's x.* kind and a retired kind are refused
// whole with 400, and the record holds none of them; every listed kind is
// taken.
func TestRunnerRecordAllowList(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, base := e.take(t, queue.KindTurn)
	refused := []event.Kind{event.ToolsListed, event.SessionRenamed, event.PlanUsage, event.EventsDropped, event.TurnChanged,
		event.TurnApplied, event.SettingsChanged, event.RunnerEnrolled, event.SessionRegistered, event.CommandRan, "x.review.verdict", "made.up"}
	for i, k := range refused {
		ev, _ := json.Marshal(event.Event{ID: "e-refused-" + strconv.Itoa(i), Kind: k, Session: j.Session, Turn: j.Turn})
		if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{ev}}, nil); code != 400 {
			t.Errorf("a runner's %s: %d, want 400", k, code)
		}
	}
	var all []json.RawMessage
	n := 0
	for k := range RunnerKinds {
		if k == event.RunEnded {
			continue // a turn's end settles it, tested with the outcome
		}
		ev, _ := json.Marshal(event.Event{ID: "e-taken-" + strconv.Itoa(n), Kind: k, Session: j.Session, Turn: j.Turn})
		all = append(all, ev)
		n++
	}
	if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: all}, nil); code != 200 {
		t.Fatalf("the runner's own kinds: %d, want 200", code)
	}
	got := e.kinds(t, j.Session)
	for _, k := range refused {
		if got[k] != 0 {
			t.Errorf("the record holds %s", k)
		}
	}
	for k := range RunnerKinds {
		if k != event.RunEnded && got[k] == 0 {
			t.Errorf("the record lacks %s", k)
		}
	}
}
