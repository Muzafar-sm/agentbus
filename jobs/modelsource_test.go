package jobs

import (
	"encoding/json"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// The reason a model was chosen is on the turn (his ruling, 2026-12-10,
// 0.6.16 recording): turn.started names it, from the turn's job, whatever
// the runner sent. Four turns record the four sources; a command line runs
// no model and names none. Before, whether the model came from the request
// or the agent was dropped before the job was stored.
func TestTurnStartedNamesWhyItsModel(t *testing.T) {
	e := newOutcomeEnv(t)
	for _, c := range []struct {
		name  string
		spec  queue.Spec
		links queue.Links
		want  string
	}{
		{"named in the request", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x", Model: "claude-opus-5-5", AgentModel: "claude-haiku-5-5"}, queue.Links{}, queue.ModelFromRequest},
		{"the agent's", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x", AgentModel: "claude-haiku-5-5"}, queue.Links{}, queue.ModelFromAgent},
		{"kept by a retry", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x", Model: "claude-opus-5-5"}, queue.Links{Retry: &queue.Retry{Of: "t_failed", First: "t_failed", Try: 1}}, queue.ModelFromSession},
		{"the harness's default", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}, queue.ModelFromHarness},
		{"a command line", queue.Spec{Harness: "shell", Prompt: "ls"}, queue.Links{}, ""},
	} {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", c.spec, c.links); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		j, base := e.take(t, queue.KindTurn)
		start, _ := json.Marshal(event.Event{ID: "e-start-" + j.Turn, Kind: event.TurnStarted, Session: j.Session, Turn: j.Turn, ModelSource: "forged"})
		other, _ := json.Marshal(event.Event{ID: "e-tool-" + j.Turn, Kind: event.ToolRequested, Session: j.Session, Turn: j.Turn, ModelSource: "forged"})
		if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{start, other}}, nil); code != 200 {
			t.Fatalf("%s: record: %d", c.name, code)
		}
		ev, ok, err := e.st.EventByID(j.Session, j.Turn, "e-start-"+j.Turn)
		if err != nil || !ok {
			t.Fatalf("%s: turn.started: %v %v", c.name, ok, err)
		}
		if ev.ModelSource != c.want {
			t.Errorf("%s: model_source %q, want %q", c.name, ev.ModelSource, c.want)
		}
		if ev, _, _ := e.st.EventByID(j.Session, j.Turn, "e-tool-"+j.Turn); ev.ModelSource != "" {
			t.Errorf("%s: a tool call names model_source %q, want none", c.name, ev.ModelSource)
		}
		if code := e.finish(t, base, queue.Finished, "", queue.Result{Session: j.Session}); code != 200 {
			t.Fatalf("%s: finish: %d", c.name, code)
		}
	}
}
