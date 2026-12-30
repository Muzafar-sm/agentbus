package jobs

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// A runner of 0.7.5 that was cut off with a checkpoint's answer not sent hears
// that its attempt is over, as any runner does: its heartbeat is read, and the
// answer dropped.
func TestAnOlderRunnersCheckpointAnswerIsDropped(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "a_0123456789abcdef", AgentBox: "none", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, base := e.take(t, queue.KindTurn)
	beat := map[string]any{"number": 1, "protocol": MinProtocol, "checkpoints": []map[string]any{{"id": "cpa_1", "checkpoint": "cp_1"}}}
	if code := send(t, e.srv, e.tok, "POST", base+"/heartbeat", beat, nil); code != http.StatusOK {
		t.Errorf("the heartbeat of a running attempt: %d, want 200", code)
	}
	if code := send(t, e.srv, e.tok, "POST", base+"/finish", FinishCall{Number: 1, Status: queue.Failed}, nil); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	waitEnded(t, e.q, j.ID)
	b, _ := json.Marshal(beat)
	if code, said := raw(t, e.srv.URL, e.tok, base+"/heartbeat", string(b)); code != http.StatusConflict || !strings.Contains(said, `"stale":true`) {
		t.Errorf("the heartbeat of one that is over: %d %s, want it told so", code, said)
	}
}
