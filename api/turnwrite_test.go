package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// 2026-12-21, the step after 3159c9b: POST /api/v0/turns still stood in the
// queue's one write line at its door when a turn sent it. Every request
// with a turn token read its attempt in a write transaction
// (queue.CurrentAttempt), so a turn asking for work waited behind every
// write ahead of it. Now it reads through the readers, and only a lease
// that ran out goes to the writer, to be settled. Held here: while a
// transaction holds the writer, POST /turns with a key and with a turn token
// answers from every step that only reads (the door, the asker's reach, the
// session's agent), here a 409 for naming another agent than the session's.
// What writes (a key's last_used, once a minute; a session's first agent,
// under WithLive; the job itself) still waits for the writer, as it must.
func TestTurnRouteDoesNotWaitForAWrite(t *testing.T) {
	t.Parallel()
	// One instant for the queue and the door: no lease runs out, and a key's
	// use is noted once, before the writer is held (noteKeyUse).
	at := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return at }
	e := newJobsEnvAt(t, now)
	e.api.cfg.Now = now
	e.api.cfg.RunnerTokens = e.api.cfg.Jobs.TurnGrant

	// The machine's runner, whose token the test holds, so it can start the
	// turn and be handed the turn's token.
	const runnerTok = "tok_route_runner"
	rn, err := e.q.RegisterRunner(queue.DefaultTeam, "mac", nil, queue.HashToken(runnerTok), &queue.Capabilities{Machine: e.fr.Machine()})
	if err != nil {
		t.Fatal(err)
	}
	sess := e.newSession(t, t.TempDir(), false)
	// The session's first turn binds its agent (a write) and queues its job.
	first := `{"session":"` + sess + `","agent":"claude","prompt":"hi","idempotency_key":"k-route-first"}`
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(first))); resp.StatusCode != http.StatusAccepted {
		t.Fatalf("first turn: %d %s", resp.StatusCode, raw)
	}
	_, att, ok, err := e.q.Take(rn.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	body, _ := json.Marshal(jobs.AttemptCall{Number: att.Number})
	r := e.req(t, "POST", "/api/v0/runner/attempts/"+att.ID+"/start", strings.NewReader(string(body)))
	r.Header.Set("Authorization", "Bearer "+runnerTok)
	resp, raw := do(t, r)
	var st jobs.AttemptStarted
	if resp.StatusCode != http.StatusOK || json.Unmarshal([]byte(raw), &st) != nil || st.Token == "" {
		t.Fatalf("start: %d %s", resp.StatusCode, raw)
	}

	// The writer, held by a transaction of the queue's own.
	holder, err := e.q.CreateKey(queue.DefaultTeam, "holder", policy.Root(), nil, HashOf("abp_route_holder"), at)
	if err != nil {
		t.Fatal(err)
	}
	entered, release, held := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		held <- e.q.WithLive(queue.DefaultTeam, queue.PersonBy(queue.Cause{}, holder.ID, "", ""), func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	testwait.Recv(t, "a transaction holds the writer", entered)

	// Another agent than the session's: refused after the reads, before any
	// write.
	other := `{"session":"` + sess + `","agent":"codex","prompt":"hi","idempotency_key":"k-route-other"}`
	type answer struct {
		code int
		body string
	}
	for _, c := range []struct{ name, bearer string }{{"a key", token}, {"a turn token", st.Token}} {
		got := make(chan answer, 1)
		go func() {
			req, err := http.NewRequest("POST", e.srv.URL+"/api/v0/turns", strings.NewReader(other))
			if err != nil {
				got <- answer{0, err.Error()}
				return
			}
			req.Header.Set("Authorization", "Bearer "+c.bearer)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				got <- answer{0, err.Error()}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			got <- answer{resp.StatusCode, string(b)}
		}()
		// On the writer, a turn token's check waits for the transaction,
		// which waits for this answer: the test binary's -timeout ends it.
		a := testwait.Recv(t, "POST /turns with "+c.name+", while a write is open", got)
		if a.code != http.StatusConflict || !strings.Contains(a.body, "this session's agent is") {
			t.Errorf("POST /turns with %s: %d %s, want 409 for another agent", c.name, a.code, a.body)
		}
	}

	close(release)
	if err := testwait.Recv(t, "the held transaction ends", held); err != nil {
		t.Fatal(err)
	}
}
