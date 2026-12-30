package queue

import (
	"strings"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// The delivery path across an upgrade. A done on reads the record's
// turn.ended from its saved position (watch_cursors) and each turn once
// (on_fires), and a held result goes out once its session is idle
// (releaseHeld), so a fact told before the upgrade is read after it. These
// hold the cases an earlier 0.6.14 build got wrong (Codex review
// t_078486265064c3c3, P1: a result owed across an upgrade).

// as0613 makes x's queue file what 0.6.13 left: jobs with no end numbers and
// no end trigger. Then it opens it again, as the upgrade does.
func (x *reportRig) as0613() {
	x.t.Helper()
	x.reopen(`DROP TRIGGER jobs_end_n_on_update`, `DROP TRIGGER jobs_end_n_on_insert`, `DROP INDEX jobs_session_latest`,
		`DROP INDEX jobs_end_seq`, `ALTER TABLE jobs DROP COLUMN end_seq`)
}

// asStatusBuild adds what an earlier 0.6.14 build left in x's queue file: the
// session status tables, each on's status position and on_fires' settled
// mark, a start number and its trigger. The new build reads none of it and
// removes none of it (no deleting data). Then it opens it again.
func (x *reportRig) asStatusBuild() {
	x.t.Helper()
	for _, s := range []string{
		`CREATE TABLE session_status (team TEXT NOT NULL, session TEXT NOT NULL, n INTEGER NOT NULL, status TEXT NOT NULL, turn TEXT NOT NULL DEFAULT '', PRIMARY KEY (team, session))`,
		`CREATE TABLE status_changes (n INTEGER PRIMARY KEY AUTOINCREMENT, team TEXT NOT NULL, session TEXT NOT NULL, turn TEXT NOT NULL DEFAULT '', status TEXT NOT NULL, by TEXT, unanswered INTEGER NOT NULL DEFAULT 0, time INTEGER NOT NULL, recorded INTEGER NOT NULL DEFAULT 0)`,
		`INSERT INTO status_changes(team, session, turn, status, unanswered, time) VALUES('` + DefaultTeam + `', '` + string(x.builder.Session) + `', '` + x.builder.Turn + `', 'input-required', 1, 0)`,
		`ALTER TABLE ons ADD COLUMN status_cursor INTEGER`,
		`ALTER TABLE on_fires ADD COLUMN settled INTEGER`,
		`ALTER TABLE jobs ADD COLUMN start_seq INTEGER`,
		`CREATE TRIGGER jobs_start_n AFTER UPDATE OF attempt ON jobs BEGIN UPDATE jobs SET start_seq = 1 WHERE id = NEW.id; END`,
	} {
		if _, err := x.q.db.Exec(s); err != nil {
			x.t.Fatalf("%s: %v", s, err)
		}
	}
	x.reopen()
}

// oldHold is what an older build's tick left once it read the builder's
// turn.ended: the on holds the turn, and the shared position is past it.
func (x *reportRig) oldHold(turn string) {
	x.t.Helper()
	seq := x.last()
	for _, s := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO on_fires(on_id, key, job, error, created) VALUES(?,?,'','',0)`, []any{x.on.ID, turn}},
		{`UPDATE ons SET held = ?, cursor = ? WHERE id = ?`, []any{turn, seq, x.on.ID}},
		{`UPDATE watch_cursors SET seq = ? WHERE kind = 'turn.ended'`, []any{seq}},
	} {
		if _, err := x.q.db.Exec(s.sql, s.args...); err != nil {
			x.t.Fatal(err)
		}
	}
}

// onceHeard says the asker heard turn's result once, and nothing else.
func (x *reportRig) onceHeard(why, turn string) {
	x.t.Helper()
	got := x.heard()
	if len(got) != 1 || got[0].Links.ResultOf.Turn != turn || !strings.Contains(got[0].Spec.Prompt, "reply of "+turn) ||
		!strings.Contains(got[0].Spec.Prompt, "Turn: "+turn+", completed") {
		x.t.Fatalf("%s: the asker heard %+v, want %s's result once, with its state", why, got, turn)
	}
}

// A result held for the asker when the upgrade came is heard, once.
func TestUpgradeDeliversAHeldResult(t *testing.T) {
	for _, from := range []string{"0.6.13", "a 0.6.14 status build"} {
		t.Run(from, func(t *testing.T) {
			x := newReportRig(t, OnReportDone)
			b := x.start(x.builder)
			x.end(b, x.builder, Finished)
			x.oldHold(x.builder.Turn)
			if from == "0.6.13" {
				x.as0613()
			} else {
				x.asStatusBuild()
			}
			x.fire()
			x.fire()
			x.onceHeard("the held result after the upgrade", x.builder.Turn)
		})
	}
}

// A turn that ended before the upgrade, which the asker's on had not read
// yet, is heard after it, once.
func TestUpgradeDeliversAnUnreadResult(t *testing.T) {
	for _, from := range []string{"0.6.13", "a 0.6.14 status build"} {
		t.Run(from, func(t *testing.T) {
			x := newReportRig(t, OnReportDone)
			b := x.start(x.builder)
			x.end(b, x.builder, Finished)
			if from == "0.6.13" {
				x.as0613()
			} else {
				x.asStatusBuild()
			}
			x.fire()
			x.fire()
			x.onceHeard("the unread result after the upgrade", x.builder.Turn)
		})
	}
}

// A result delivered before the upgrade is not told again, and the next turn's
// is.
func TestUpgradeDoesNotRetellADeliveredResult(t *testing.T) {
	x := newReportRig(t, OnReportDone)
	b := x.start(x.builder)
	x.end(b, x.builder, Finished)
	x.oldHold(x.builder.Turn)
	// The older build's release: the result's job in the fire row, the hold
	// cleared.
	if _, err := x.q.db.Exec(`UPDATE on_fires SET job = 'j_old' WHERE on_id = ?`, x.on.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.q.db.Exec(`UPDATE ons SET held = NULL WHERE id = ?`, x.on.ID); err != nil {
		t.Fatal(err)
	}
	x.asStatusBuild()
	x.fire()
	x.fire()
	if got := x.heard(); len(got) != 0 {
		t.Fatalf("a result delivered before the upgrade was told again: %+v", got)
	}
	again, _, err := x.q.CreateTurnLinked(DefaultTeam, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: ids.SessionID(x.builder.Session), Prompt: "again"},
		asked(x.coord.Session, x.coord.Turn, x.coord.Session, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	a := x.start(again)
	x.end(a, again, Finished)
	x.fire()
	x.fire()
	x.onceHeard("the first result after the upgrade", again.Turn)
}
