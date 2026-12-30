package queue

import (
	"path/filepath"
	"sort"
	"testing"
)

// Decision 1 (0.6.14): every job that ends gets an end number, counting up in
// the order jobs end, in the transaction that ends it, whatever path ends it.
// Ends at one clock reading still get distinct, ordered numbers: a timestamp
// ties, the counter does not.
func TestEndNumbersCountUpInEndOrder(t *testing.T) {
	q, _ := open(t) // the test clock does not move: every end has one time
	r := runner(t, q, 5)
	finished := job(t, q, "")
	_, a := take(t, q, r)
	if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
		t.Fatal(err)
	}
	cancelled := job(t, q, "")
	if _, err := q.Cancel(DefaultTeam, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(r.ID, a.ID, a.Number, Finish{Status: Failed}); err != nil {
		t.Fatal(err)
	}
	running := job(t, q, "")
	var seqs []int64
	for _, id := range []string{cancelled.ID, finished.ID} {
		j, err := q.Get(DefaultTeam, id)
		if err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, j.EndSeq)
	}
	if seqs[0] < 1 || seqs[1] != seqs[0]+1 {
		t.Fatalf("end numbers %v: want the cancel's, then the end's, one apart", seqs)
	}
	if j, err := q.Get(DefaultTeam, running.ID); err != nil || j.EndSeq != 0 {
		t.Fatalf("a job not ended has end number %d (%v)", j.EndSeq, err)
	}
	// Ending again (a repeated finish) keeps the number.
	if _, err := q.End(r.ID, a.ID, a.Number, Finish{Status: Failed}); err != nil {
		t.Fatal(err)
	}
	if j, _ := q.Get(DefaultTeam, finished.ID); j.EndSeq != seqs[1] {
		t.Fatalf("a repeated end moved the number from %d to %d", seqs[1], j.EndSeq)
	}
}

// A queue from before 0.6.14 has ended jobs with no end number: the upgrade
// gives them theirs (in the order they ended, then by id), and later ones
// count on from there. A file an earlier 0.6.14 build made keeps its
// start_seq column, but its start trigger goes.
func TestEndNumbersFilledOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for range 3 {
		j := job(t, q, "")
		if _, err := q.Cancel(DefaultTeam, j.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, j.ID)
	}
	sort.Strings(ids)
	// By id the order is ids[0], ids[1], ids[2]; by end it is ids[2] first,
	// then ids[0] and ids[1] at one time (tied, so by id).
	for i, ended := range []int64{200, 200, 100} {
		if _, err := q.db.Exec(`UPDATE jobs SET ended = ? WHERE id = ?`, ended, ids[i]); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range []string{`DROP TRIGGER jobs_end_n_on_update`, `DROP TRIGGER jobs_end_n_on_insert`,
		`DROP INDEX jobs_end_seq`, `ALTER TABLE jobs DROP COLUMN end_seq`,
		// What an earlier 0.6.14 build left: a start number and its trigger.
		`ALTER TABLE jobs ADD COLUMN start_seq INTEGER`,
		`CREATE TRIGGER jobs_start_n AFTER UPDATE OF attempt ON jobs BEGIN UPDATE jobs SET start_seq = 1 WHERE id = NEW.id; END`} {
		if _, err := q.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	q, err = openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	got := map[string]int64{}
	for _, id := range ids {
		j, err := q.Get(DefaultTeam, id)
		if err != nil {
			t.Fatal(err)
		}
		got[id] = j.EndSeq
	}
	if got[ids[2]] != 1 || got[ids[0]] != 2 || got[ids[1]] != 3 {
		t.Fatalf("filled end numbers %v: want %s 1, then %s 2 and %s 3", got, ids[2], ids[0], ids[1])
	}
	var triggers int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name = 'jobs_start_n'`).Scan(&triggers); err != nil || triggers != 0 {
		t.Fatalf("an earlier build's start trigger is still there (%d, %v)", triggers, err)
	}
	next := job(t, q, "")
	if _, err := q.Cancel(DefaultTeam, next.ID); err != nil {
		t.Fatal(err)
	}
	if j, _ := q.Get(DefaultTeam, next.ID); j.EndSeq != 4 {
		t.Fatalf("the next end after the upgrade: %d, want 4", j.EndSeq)
	}
}
