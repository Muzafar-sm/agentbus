package jobs

// A runner that is finishing (queue.Capabilities.Finishing) keeps a take it
// sent open to its answer, so a job control hands it in the moment it is told
// to stop is run by it, never left to its lease. Its report that it is
// finishing ends that take at once, with nothing, and no take hands it a job
// after (#851's runner, point 1 of the 0.7.7 fixes).

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

func TestFinishingRunnersTakeIsAnsweredAtOnceWithNothing(t *testing.T) {
	// A take's long poll far longer than the test may wait: only the report
	// can end it.
	srv, q := newServerQWait(t, time.Hour)
	e := enroll(t, srv, 2)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel) // runs before the server's close, which waits for the take
	take := func() <-chan int {
		got := make(chan int, 1)
		go func() {
			b, _ := json.Marshal(TakeRequest{WaitMS: time.Hour.Milliseconds(), Protocol: ProtocolVersion, Lane: queue.LaneInteractive})
			req, _ := http.NewRequestWithContext(ctx, "POST", srv.URL+"/api/v0/runner/take", bytes.NewReader(b))
			req.Header.Set("Authorization", "Bearer "+e.Token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				got <- 0
				return
			}
			resp.Body.Close()
			got <- resp.StatusCode
		}()
		return got
	}
	waiting := take()
	testwait.Until(t, "the take to wait for work", func() bool { return q.Listeners() == 1 })
	// The report as a runner of this build sends it once it retires.
	code, body := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat",
		`{"protocol":26,"capacity":2,"generation":1,"capabilities":{"os":"linux","finishing":{"turns":1}}}`)
	if code != http.StatusOK {
		t.Fatalf("the finishing report: %d %s", code, body)
	}
	if got := testwait.Recv(t, "the waiting take to be answered", waiting); got != http.StatusNoContent {
		t.Fatalf("the finishing runner's waiting take was answered %d, want 204", got)
	}
	j := makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	if got := testwait.Recv(t, "a take of the finishing runner", take()); got != http.StatusNoContent {
		t.Fatalf("a take of the finishing runner with a job queued was answered %d, want 204", got)
	}
	if _, _, ok, err := q.Take(e.Runner.ID, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("the queue handed the finishing runner a job: %v %v", ok, err)
	}
	if got, err := q.Get(queue.DefaultTeam, j.ID); err != nil || got.State != queue.Queued {
		t.Fatalf("the job is %+v (%v), want it queued", got.State, err)
	}
}
