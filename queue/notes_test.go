package queue

import (
	"database/sql"
	"testing"
)

// A note attached to a turn waits for its session's turn, which its
// attempt's answers carry until the record says a turn was given it; then
// no later attempt gets it again.
func TestNoteWaitsUntilDelivered(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 1)
	j := job(t, q, "k1")
	_, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	n, err := plainNote(q, j, "your folder changed")
	if err != nil {
		t.Fatal(err)
	}
	if n.Text != "your folder changed" || n.ID == 0 {
		t.Fatalf("note %+v", n)
	}
	got, err := q.AttemptNotes(r.ID, a.ID, a.Number)
	if err != nil || len(got) != 1 || got[0] != n {
		t.Fatalf("attempt notes %+v %v, want %+v", got, err, n)
	}
	// Another session's turn marks nothing.
	if err := q.NotesDelivered(DefaultTeam, "s_other", j.Turn, []int64{n.ID}); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.PendingNotes(DefaultTeam, j.Session); len(got) != 1 {
		t.Fatalf("pending %+v after another session's turn", got)
	}
	if err := q.NotesDelivered(DefaultTeam, j.Session, j.Turn, []int64{n.ID}); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.AttemptNotes(r.ID, a.ID, a.Number); len(got) != 0 {
		t.Fatalf("a delivered note is still sent: %+v", got)
	}
}

// plainNote leaves j's turn a note that is no message's, as a build before 0.7.7
// wrote its own. Nothing makes one any more; one that waits is still given.
func plainNote(q *Queue, j Job, text string) (Note, error) {
	n := Note{Text: text}
	err := q.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`INSERT INTO notes(team, session, turn, text, created) VALUES(?,?,?,?,?)`, j.Team, j.Session, j.Turn, text, nanos(q.now()))
		if err == nil {
			n.ID, err = res.LastInsertId()
		}
		return err
	})
	return n, err
}
