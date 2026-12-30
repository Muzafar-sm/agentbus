//go:build integration

package api

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// A held turn outlives a sleep of the machine longer than its lease: control
// takes the time it slept off the lease, as the service does, so the turn's
// attempt stays current and its token keeps working. A Mac running this
// package sleeps for minutes between short wakes; before stackEnv took the
// slept time off, each wake ended every held turn of the tests that ran
// then ("its turn was stopped", "this token ended with its turn"), a
// different few each run (2026-12-18).
func TestSleepKeepsAHeldTurn(t *testing.T) {
	t.Parallel()
	e, dir := childEnv(t)
	sess := e.newSession(t, t.TempDir(), false)
	s := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"hold"}`)
	tok := childToken(t, dir, 0)
	path := "/api/v0/sessions/" + s.Session + "/events"
	if code, out := as(t, e, tok, "GET", path, ""); code != http.StatusOK {
		t.Fatalf("the turn's token before the sleep: %d %s", code, out)
	}

	// The machine sleeps for two leases: on waking, the queue's clock has
	// moved on and no heartbeat came in between.
	slept := 2 * jobs.Lease
	woke := time.Now().Add(slept)
	e.away.Add(int64(slept))

	// Wait until the queue has judged the attempt after the sleep: its lease
	// runs past the waking, or the attempt ended.
	var a queue.Attempt
	testwait.Until(t, "the queue to judge the attempt after the sleep", func() bool {
		j, err := e.q.JobByTurn(queue.DefaultTeam, s.Turn)
		if err != nil || len(j.Attempts) == 0 {
			t.Fatalf("the turn's job: %v", err)
		}
		a = j.Attempts[len(j.Attempts)-1]
		return (a.State != queue.Taken && a.State != queue.Running) || a.LeaseUntil.After(woke)
	})
	if a.State != queue.Running {
		t.Fatalf("the attempt after the sleep: %s (%s), want running", a.State, a.Reason)
	}
	if code, out := as(t, e, tok, "GET", path, ""); code != http.StatusOK {
		t.Fatalf("the turn's token after the sleep: %d %s", code, out)
	}

	// The turn runs on to its own end.
	os.WriteFile(filepath.Join(dir, "release"), nil, 0o600)
	waitRunEnded(t, e.store, s.Session)
	if end, err := e.store.TurnEnd(s.Session, s.Turn); err != nil || end.Stopped || end.ExitCode == nil || *end.ExitCode != 0 {
		t.Errorf("the turn after the sleep: %+v %v, want exit 0, not stopped", end, err)
	}
}
