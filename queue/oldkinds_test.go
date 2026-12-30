package queue

import (
	"strings"
	"testing"
	"time"
)

// TestOldKindsEndAtTheStart: a job of a kind this build does not do, queued, or
// taken and not started, ends failed with its reason when control starts, with
// no runner and whatever its time. One that ran is never handed out again. A
// folder's check and a turn go on.
func TestOldKindsEndAtTheStart(t *testing.T) {
	q, c := open(t)
	r := runner(t, q, 8)
	put := func(id, kind, state string, notBefore any) {
		t.Helper()
		var attempt any
		if state != Queued {
			attempt = "t_" + id
		}
		if _, err := q.db.Exec(`INSERT INTO jobs(id, team, kind, state, attempt, request_hash, spec, links, created, updated, not_before)
			VALUES(?1,?2,?3,?4,?5,'h','{"workspace":"ws_1","machine":"con_gone"}','{}',?7,?7,?6)`, id, DefaultTeam, kind, state, attempt, notBefore, nanos(c.now())); err != nil {
			t.Fatal(err)
		}
		if state == Queued {
			return
		}
		if _, err := q.db.Exec(`INSERT INTO attempts(id, job, number, runner, state, lease_until, taken) VALUES(?,?,1,?,?,?,1)`,
			attempt, id, r.ID, state, nanos(c.now().Add(time.Hour))); err != nil {
			t.Fatal(err)
		}
	}
	old := []string{"apply", "preview", "discard", "update", "close", "put_away"}
	unknown := []string{"snapshot", "command", "review", "levitate"}
	for _, k := range append(append([]string{}, old...), unknown...) {
		put("queued_"+k, k, Queued, nanos(c.now().Add(time.Hour)))
		put("taken_"+k, k, Taken, nil)
	}
	put("ran", "apply", Running, nil)
	put("folder", KindFolder, Queued, nil)
	turn := job(t, q, "a")

	if _, err := q.RenewLeases(lease); err != nil {
		t.Fatal(err)
	}
	check := func(id, want string) {
		t.Helper()
		j, err := q.Get(DefaultTeam, id)
		if err != nil {
			t.Fatal(err)
		}
		if j.State != Failed || j.Ended == nil || j.Reason != ReasonSetup || !strings.Contains(string(j.Result), want) {
			t.Errorf("%s: %s %s %s, want it failed, saying %q", id, j.State, j.Reason, j.Result, want)
		}
	}
	for _, k := range old {
		check("queued_"+k, "Copy is retired")
		check("taken_"+k, "Copy is retired")
	}
	for _, k := range unknown {
		check("queued_"+k, `kind \"`+k+`\"`)
		check("taken_"+k, `kind \"`+k+`\"`)
	}
	for _, id := range []string{"folder", turn.ID} {
		if j, err := q.Get(DefaultTeam, id); err != nil || j.State != Queued {
			t.Errorf("%s: %s (%v), want it still queued", id, j.State, err)
		}
	}
	// The one that ran: its runner is gone, so its lease runs out.
	c.add(2 * time.Hour)
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if j, err := q.Get(DefaultTeam, "ran"); err != nil || j.State != Failed || j.Reason != ReasonRunnerLost {
		t.Errorf("the one that ran: %s %s (%v), want it failed, its runner lost", j.State, j.Reason, err)
	}
}

// An outcome a release before 0.7.7 left due for a job of a copy is not control's
// to write any more: it never comes back on a tick.
func TestAnOldOutcomeDueIsPassedOver(t *testing.T) {
	q, _ := open(t)
	if _, err := q.db.Exec(`INSERT INTO jobs(id, team, kind, state, request_hash, spec, links, result, created, updated, ended)
		VALUES('job_old', ?, 'apply', 'failed', 'h', '{}', '{"applies_turn":"t_1"}', '{"outcome_due":true}', 1, 1, 1)`, DefaultTeam); err != nil {
		t.Fatal(err)
	}
	if due, err := q.OutcomesDue(nil, 10); err != nil || len(due) != 0 {
		t.Fatalf("due: %+v %v, want none", due, err)
	}
}
