package queue

import (
	"path/filepath"
	"sync"
	"testing"
)

// Two handles on one queue file, as control and a second process that writes
// to its database: each one's writes wait for the other's, and none fails
// with "database is locked". A transaction that read before it wrote met
// the other's commit in between and failed at once, SQLITE_BUSY_SNAPSHOT
// (517), which no busy timeout waits out (TestXProcNoteLife on Ubuntu CI,
// 2026-11-28 to 2026-12-03). Write transactions now take the lock as they
// begin.
func TestTwoHandlesWriteWithoutLocked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	a, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close() })
	r := runner(t, a, 1)
	j := job(t, a, "k1")
	_, at := take(t, a, r)
	if _, _, err := a.Start(r.ID, at.ID, at.Number, lease); err != nil {
		t.Fatal(err)
	}
	b, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { b.Close() })
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, q := range []*Queue{a, b} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				n, err := plainNote(q, j, "a note")
				if err != nil {
					errs <- err
					return
				}
				// Delivered at once, so the session's notes stay under their
				// cap.
				if err := q.NotesDelivered(DefaultTeam, j.Session, j.Turn, []int64{n.ID}); err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}
