package queue

import (
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// The due marks are read at each tick and before each turn is handed out, and
// the next mark at each job made: each through its own partial index, never
// every job or on.
func TestDueMarksUseTheirIndexes(t *testing.T) {
	q, _ := open(t)
	for _, c := range []struct {
		sql  string
		args []any
	}{{dueSQL, []any{1}}, {"SELECT " + nextDue, nil}} {
		rows, err := q.db.Query("EXPLAIN QUERY PLAN "+c.sql, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		if err := closeRows(rows); err != nil {
			t.Fatal(err)
		}
		all := strings.Join(plan, " | ")
		for _, index := range []string{"jobs_asked_due", "jobs_taken_due", "ons_made_due", "ons_off_due", "ons_skip_due"} {
			if !strings.Contains(all, index) {
				t.Errorf("%s is not used:\n%s", index, all)
			}
		}
	}
}

// The put-away ons a release before 0.7.7 made for itself, which GET /api/v0/ons
// does not list, are not the record's to tell of.
func TestOldPutAwayOnsAreNotDue(t *testing.T) {
	q, _ := open(t)
	if _, err := q.db.Exec(`INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, action, cursor)
		VALUES('on_x', ?, 'workspace.applied', '', '', '{}', 'builtin/put_away/workspace.applied', 1, '{"queue":"put_away"}', 0)`, DefaultTeam); err != nil {
		t.Fatal(err)
	}
	if due, err := q.DueFacts(10); err != nil || len(due) != 0 {
		t.Fatalf("due: %+v %v", due, err)
	}
}

// RegisterOn says a fact came due, as every other write that makes one does.
func TestRegisterOnTells(t *testing.T) {
	q, _ := open(t)
	if _, err := q.RegisterOn(DefaultTeam, OnTurnCompleted, "t_x", "s_x", "", Maker{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-q.Told():
	default:
		t.Fatal("no signal")
	}
}

// A message no longer offered as a note is a turn from then on, and due then,
// once; and a mark is cleared only as it was read.
func TestShownJobIsDueAndMarksAreClearedAsRead(t *testing.T) {
	q, _ := open(t)
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"})
	msg, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "and this", Session: ids.SessionID(first.Session)}, Links{})
	if err != nil || !msg.Hidden() {
		t.Fatalf("the message: steer %q %v, want hidden", msg.Links.Steer, err)
	}
	due := func() []Due {
		t.Helper()
		d, err := q.DueFacts(10)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	d := due()
	if len(d) != 1 || d[0].ID != first.ID {
		t.Fatalf("due %+v, want the first job only", d)
	}
	if err := q.KeepDue(d[0]); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := q.db.Exec(`UPDATE jobs SET links = json_set(links, '$.steer', ?) WHERE id = ?`, SteerFull, msg.ID); err != nil {
			t.Fatal(err)
		}
	}
	if d = due(); len(d) != 1 || d[0].ID != msg.ID {
		t.Fatalf("due %+v, want the message, shown", d)
	}
	if _, err := q.db.Exec(`UPDATE jobs SET asked_due = 99 WHERE id = ?`, msg.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.KeepDue(d[0]); err != nil {
		t.Fatal(err)
	}
	if len(due()) != 1 {
		t.Fatal("a mark other than the one read was cleared")
	}
}

// A row that can never be read is set aside and told once; what came after
// it is written.
func TestUnreadableFactIsSetAside(t *testing.T) {
	q, _ := open(t)
	var ons []string
	for _, s := range []string{"s_1", "s_2", "s_3"} {
		o, err := q.RegisterOn(DefaultTeam, OnTurnCompleted, "t_x", s, "", Maker{})
		if err != nil {
			t.Fatal(err)
		}
		ons = append(ons, o.ID)
	}
	if _, err := q.db.Exec(`UPDATE ons SET maker = '{' WHERE id = ?`, ons[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := q.db.Exec(`UPDATE ons SET created = 'soon' WHERE id = ?`, ons[1]); err != nil {
		t.Fatal(err)
	}
	var wrote, aside []string
	for range 2 {
		if _, err := q.SettleDue(1, func(d Due) error { wrote = append(wrote, d.ID); return nil }, func(d Due) { aside = append(aside, d.ID) }); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(wrote, ons[2:]) || !slices.Equal(aside, ons[:2]) {
		t.Fatalf("wrote %v, set aside %v; want %v and %v", wrote, aside, ons[2:], ons[:2])
	}
}

// Marks set aside never count as due, in what is read or in the next number:
// with one of each kind set aside, a new fact of each kind is still due, in
// the order it came true.
func TestFactsAfterOnesSetAsideAreStillDue(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 2)
	each := func() (want []string) {
		t.Helper()
		j, _ := startedBy(t, q, r, "")
		o, err := q.RegisterOn(DefaultTeam, OnTurnCompleted, j.Turn, "s_x", "", Maker{})
		if err != nil {
			t.Fatal(err)
		}
		if err := q.RemoveOn(DefaultTeam, o.ID); err != nil {
			t.Fatal(err)
		}
		return []string{DueTurnAsked + " " + j.ID, DueTurnTaken + " " + j.ID, DueOnRegistered + " " + o.ID, DueOnRemoved + " " + o.ID}
	}
	pass := func(answer error) (seen []string) {
		t.Helper()
		if _, err := q.SettleDue(10, func(d Due) error { seen = append(seen, d.What+" "+d.ID); return answer }, nil); err != nil {
			t.Fatal(err)
		}
		return seen
	}
	for _, answer := range []error{ErrNeverRecorded, nil} {
		want := each()
		if got := pass(answer); !slices.Equal(got, want) {
			t.Fatalf("write answering %v: due %q, want %q", answer, got, want)
		}
	}
	if got := pass(nil); len(got) != 0 {
		t.Fatalf("still due: %q", got)
	}
}

// A fact whose own rows are gone, such as a turn.taken with no attempt that
// started, is set aside and told once; what came after it is written.
func TestFactWithNoRowsIsSetAside(t *testing.T) {
	q, _ := open(t)
	bad, a := startedBy(t, q, runner(t, q, 2), "")
	good := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"})
	if _, err := q.db.Exec(`UPDATE attempts SET started = NULL WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	var wrote, aside []string
	for range 2 {
		if _, err := q.SettleDue(10, func(d Due) error { wrote = append(wrote, d.What+" "+d.ID); return nil },
			func(d Due) { aside = append(aside, d.What+" "+d.ID) }); err != nil {
			t.Fatal(err)
		}
	}
	if want := []string{DueTurnAsked + " " + bad.ID, DueTurnAsked + " " + good.ID}; !slices.Equal(wrote, want) {
		t.Fatalf("wrote %q, want %q", wrote, want)
	}
	if want := []string{DueTurnTaken + " " + bad.ID}; !slices.Equal(aside, want) {
		t.Fatalf("set aside %q, want %q", aside, want)
	}
}
