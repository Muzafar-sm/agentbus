//go:build integration

package jobs

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// A runner's outbox (runner/outbox.go) sends an attempt's record until
// control holds it all, after the attempt ended too: a call that outlasted
// its turn's settle, or what a runner stopped mid-turn had recorded. Control
// takes it from the runner that ran the attempt, and stores each event once,
// so a batch sent again after one control took stores nothing twice.
func TestRecordAfterTheAttemptEnded(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, base := e.take(t, queue.KindTurn)
	ev := func(id string, kind event.Kind) json.RawMessage {
		b, _ := json.Marshal(event.Event{ID: id, Kind: kind, Time: time.Now().UTC(), Session: j.Session, Turn: j.Turn, Exchange: "x-" + id})
		return b
	}
	var ack RecordAck
	if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_call", event.ToolRequested)}}, &ack); code != 200 || ack.Stored != 1 {
		t.Fatalf("record: %d %+v", code, ack)
	}
	if code := e.finish(t, base, queue.Finished, "", queue.Result{}); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	testwait.Until(t, "the job to finish", func() bool {
		job, err := e.q.Get(queue.DefaultTeam, j.ID)
		return err == nil && job.State == queue.Finished
	})
	late := RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_call", event.ToolRequested), ev("evt_late", event.ToolCompleted)}}
	if code := send(t, e.srv, e.tok, "POST", base+"/record", late, &ack); code != 200 || ack.Stored != 1 {
		t.Fatalf("a late batch after the attempt ended: %d %+v, want the one new event stored", code, ack)
	}
	if code := send(t, e.srv, e.tok, "POST", base+"/record", late, &ack); code != 200 || ack.Stored != 0 {
		t.Fatalf("the same batch again: %d %+v, want nothing stored", code, ack)
	}
	if k := e.kinds(t, j.Session); k[event.ToolRequested] != 1 || k[event.ToolCompleted] != 1 {
		t.Fatalf("the record holds %v", k)
	}
}
