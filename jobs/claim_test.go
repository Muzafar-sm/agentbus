package jobs

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// Two turns' batches sent at once, each naming the same model call: one is
// stored and the other refused, every time, and the call is the stored
// one's (Codex t_a95d6b80727ee643 P1: each passed a read of the record made
// before either wrote, so both turns named the call).
func TestTwoTurnsAtOnceClaimOneCall(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: 200 * time.Millisecond, Record: st})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); st.Close() })
	startFinisher(t, s)
	type turn struct {
		token, att string
		job        *queue.Job
	}
	var turns []turn
	// One runner, two turns: a second runner of the same machine would be
	// its sign-in again (queue/machines.go).
	a := enroll(t, srv, 2)
	for range 2 {
		makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
		var taken TakenWork
		if code := send(t, srv, a.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
			t.Fatalf("take: %d", code)
		}
		att := "/api/v0/runner/attempts/" + taken.Attempt.ID
		if code := send(t, srv, a.Token, "POST", att+"/start", AttemptCall{Number: 1}, &AttemptStarted{}); code != 200 {
			t.Fatalf("start: %d", code)
		}
		turns = append(turns, turn{a.Token, att, taken.Job})
	}
	for round := range 40 {
		x := fmt.Sprintf("x-race-%d", round)
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for i, tu := range turns {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ev, _ := json.Marshal(event.Event{ID: fmt.Sprintf("evt_%d_%d", round, i), Kind: event.ModelRequested, Time: time.Now().UTC(),
					Session: tu.job.Session, Turn: tu.job.Turn, Exchange: x, Vendor: "anthropic"})
				codes[i] = send(t, srv, tu.token, "POST", tu.att+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{ev}}, nil)
			}()
		}
		wg.Wait()
		won := -1
		for i, c := range codes {
			if c == 200 {
				won = i
			}
		}
		if (codes[0] == 200) == (codes[1] == 200) || codes[0]+codes[1] != 600 {
			t.Fatalf("round %d: the two batches answered %v, want one 200 and one 400", round, codes)
		}
		for i, tu := range turns {
			other, err := st.ExchangeElsewhere(x, tu.job.Session, tu.job.Turn)
			if err != nil || other != (i != won) {
				t.Fatalf("round %d: the call is claimed by turn %d: %v %v", round, i, other, err)
			}
		}
	}
}
