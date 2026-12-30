package main

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A data folder of 0.6.14 (0.6.15 step 1): its jobs.db has no owner column.
// The first start of this build adds it and gives every older job the
// record's owner, so a turn's grant, built from its job, always names one.
func TestUpgradeGivesOlderJobsTheOwner(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := startService(t, home, "http://127.0.0.1:1")
	svc.stop()

	// What 0.6.14 left: a job, and no owner column.
	jobsDB := filepath.Join(home, "jobs.db")
	q, err := queue.Open(jobsDB, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	old, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
	q.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", jobsDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`ALTER TABLE jobs DROP COLUMN owner`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	svc = startService(t, home, "http://127.0.0.1:1")
	svc.stop()

	st, err := store.Open(filepath.Join(home, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	owner := ids.OwnerID(st.Owner())
	st.Close()
	q, err = queue.Open(jobsDB, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	j, err := q.Get(queue.DefaultTeam, old.ID)
	if err != nil || owner == "" || j.Owner != owner {
		t.Fatalf("the older job's owner after the upgrade: %q %v, want the record's %q", j.Owner, err, owner)
	}
}
