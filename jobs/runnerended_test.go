package jobs

import (
	"slices"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// POST /api/v0/runner/ended names a turn once its runner's attempt ended,
// to that runner only. It needs a runner's token and a body within bounds.
func TestRunnerEnded(t *testing.T) {
	srv, q := newServerQ(t)
	a, b := enroll(t, srv, 1), enrollOther(t, srv, 1)
	j := makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	ask := EndedAsk{Turns: []string{j.Turn, "t_0000000000000000"}}
	ended := func(tok string) []string {
		t.Helper()
		var rep EndedReply
		if code := send(t, srv, tok, "POST", "/api/v0/runner/ended", ask, &rep); code != 200 || rep.Ended == nil {
			t.Fatalf("ended: %d %+v", code, rep)
		}
		return rep.Ended
	}
	if got := ended(a.Token); len(got) != 0 {
		t.Fatalf("a queued turn read as ended: %q", got)
	}
	var taken TakenWork
	if code := send(t, srv, a.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 || taken.Job.ID != j.ID {
		t.Fatalf("take: %d %+v", code, taken)
	}
	att := "/api/v0/runner/attempts/" + taken.Attempt.ID
	if code := send(t, srv, a.Token, "POST", att+"/start", AttemptCall{Number: 1}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	if got := ended(a.Token); len(got) != 0 {
		t.Fatalf("a running turn read as ended: %q", got)
	}
	if code := send(t, srv, a.Token, "POST", att+"/finish", Finishing(1, queue.Finish{Status: queue.Finished}), nil); code/100 != 2 {
		t.Fatalf("finish: %d", code)
	}
	if got := ended(a.Token); !slices.Equal(got, []string{j.Turn}) {
		t.Fatalf("ended for its runner = %q, want %s", got, j.Turn)
	}
	if got := ended(b.Token); len(got) != 0 {
		t.Fatalf("ended for a runner that did not run it = %q", got)
	}
	tooMany := EndedAsk{Turns: make([]string, queue.MaxSweepTurns+1)}
	for _, c := range []struct {
		tok  string
		body any
		want int
	}{
		{mainTok, ask, 401},
		{enrollTok, ask, 401},
		{a.Token, tooMany, 400},
		{a.Token, map[string]any{"turns": []string{}, "x": 1}, 400},
	} {
		if got := send(t, srv, c.tok, "POST", "/api/v0/runner/ended", c.body, nil); got != c.want {
			t.Errorf("ended: %d, want %d", got, c.want)
		}
	}
}
