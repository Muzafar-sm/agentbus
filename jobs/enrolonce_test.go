package jobs

import (
	"testing"

	"github.com/staysup/agentbus/queue"
)

// The enrollment token adds one runner. A second enroll with it is refused,
// on another machine too, and adds no runner. A new token (agentbus up makes
// one for each start of its runner) adds one more, and the old one stays
// spent.
func TestEnrollTokenAddsOneRunner(t *testing.T) {
	srv, q := newServerQ(t)
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 201 {
		t.Fatalf("the first enroll: %d", code)
	}
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 401 {
		t.Fatalf("a second enroll with the same token: %d, want 401", code)
	}
	if n := runnerCount(t, q); n != 1 {
		t.Fatalf("runners: %d, want 1", n)
	}
	const next = "abe_NEXT-ENROLL-TOKEN"
	srv.Config.Handler.(*Server).NewEnrollToken(next)
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 401 {
		t.Fatalf("the replaced token: %d, want 401", code)
	}
	if code := send(t, srv, next, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 201 {
		t.Fatalf("the new token: %d", code)
	}
	if code := send(t, srv, next, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 401 {
		t.Fatalf("the new token again: %d, want 401", code)
	}
	if n := runnerCount(t, q); n != 2 {
		t.Fatalf("runners: %d, want 2", n)
	}
}

// An enroll naming a machine whose runner is live is refused with 409, adds
// nothing, and leaves the token unspent; the machine's runner keeps its
// token and its jobs.
func TestEnrollRefusesALiveMachine(t *testing.T) {
	srv, q := newServerQ(t)
	owner := enroll(t, srv, 1)
	rearm(t, srv)
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", enrollBody(testConnector), nil); code != 409 {
		t.Fatalf("an enroll naming a live machine: %d, want 409", code)
	}
	if n := runnerCount(t, q); n != 1 {
		t.Fatalf("runners: %d, want 1", n)
	}
	if code := send(t, srv, owner.Token, "POST", "/api/v0/runner/heartbeat", RunnerBeat{Protocol: ProtocolVersion}, nil); code != 200 {
		t.Fatalf("the machine's own runner: %d", code)
	}
	// The refused enroll did not spend the token.
	if code := send(t, srv, enrollTok, "POST", "/api/v0/runner/register", enrollBody(queue.NewID("con_")), nil); code != 201 {
		t.Fatalf("the token after a refused enroll: %d", code)
	}
}

func enrollBody(machine string) EnrollRequest {
	return EnrollRequest{Name: "r", Capacity: 1, Protocol: ProtocolVersion,
		Capabilities: &queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: machine}}
}

func runnerCount(t *testing.T, q *queue.Queue) int {
	t.Helper()
	all, err := q.Runners(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}
