package queue

import (
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// 0.6.15 step 1: every job records the owner it acts for, written once by
// the one door that makes jobs. A queue file of 0.6.14 has no owner column:
// opening it adds the column and gives every older job the queue's owner, so
// no job's owner is ever empty and nothing reads an empty one as anybody.
func TestJobsCarryTheirOwnerAcrossTheUpgrade(t *testing.T) {
	const owner ids.OwnerID = "own_0123456789abcdef"
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := openRooted(path, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	old := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x"})
	// What 0.6.14 left: no owner column.
	if _, err := q.db.Exec(`ALTER TABLE jobs DROP COLUMN owner`); err != nil {
		t.Fatal(err)
	}
	q.Close()

	q, err = openRooted(path, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	if j, err := q.Get(DefaultTeam, old.ID); err != nil || j.Owner != owner {
		t.Fatalf("the older job after the upgrade: owner %q %v, want %q", j.Owner, err, owner)
	}
	made := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/y"})
	if made.Owner != owner {
		t.Fatalf("a new job's owner %q, want %q", made.Owner, owner)
	}
	var empty int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE owner = ''`).Scan(&empty); err != nil || empty != 0 {
		t.Fatalf("%d jobs with no owner (%v)", empty, err)
	}
}

// A queue makes jobs from the moment it opens, so it never opens without an
// owner: before, a queue opened without one made jobs that named none, and
// their tokens' grants carried an empty owner (found in review 2026-12-08,
// t_f712813f68f84d63).
func TestQueueNeverOpensWithoutAnOwner(t *testing.T) {
	if q, err := Open(filepath.Join(t.TempDir(), "jobs.db"), nil, ""); err == nil {
		q.Close()
		t.Fatal("a queue opened with no owner")
	}
}
