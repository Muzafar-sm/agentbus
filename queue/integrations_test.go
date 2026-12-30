package queue

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/integrationrow"
	"github.com/staysup/agentbus/policy"
)

func keepIntegration(q *Queue, ref, kind, name string) error {
	return q.ChangeIntegration(byRef(ref), func() (*integrationrow.Change, error) {
		return &integrationrow.Change{Kind: kind, Name: name, Data: json.RawMessage(`{"name":"` + name + `"}`)}, nil
	})
}

// A stop after the change and before its event: the queue opened again owes the
// record each add and removal, in order, under the id it had, and once told
// owes it no more.
func TestIntegrationEventsOutliveAStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{integrationrow.Added, integrationrow.Set, integrationrow.Removed, integrationrow.Added} {
		if err := keepIntegration(q, "", kind, "gh"); err != nil {
			t.Fatal(kind, err)
		}
	}
	was, err := q.DueFacts(10)
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	if q, err = Open(path, nil, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var told []Due
	for range 2 {
		if _, err := q.SettleDue(1, func(d Due) error { told = append(told, d); return nil }, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{integrationrow.Added, integrationrow.Removed, integrationrow.Added}
	if len(told) != len(want) || len(was) != len(want) {
		t.Fatalf("told %+v, want %v", told, want)
	}
	for i, d := range told {
		if d.Integration.Kind != want[i] || d.Integration.Name != "gh" || d.ID != was[i].ID || d.At == 0 {
			t.Errorf("told %+v, want %s gh as %s", d, want[i], was[i].ID)
		}
	}
}

// A caller whose key has ended changes nothing, and what it would run is not run.
func TestARevokedKeyChangesNoIntegration(t *testing.T) {
	q, _ := open(t)
	now := time.Now()
	k, err := q.CreateKey(DefaultTeam, "script", policy.Spec{}, nil, "h-script", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := keepIntegration(q, k.ID, integrationrow.Added, "gh"); err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	ran := false
	err = q.ChangeIntegration(byRef(k.ID), func() (*integrationrow.Change, error) {
		ran = true
		return &integrationrow.Change{Kind: integrationrow.Removed, Name: "gh"}, nil
	})
	if rows, _ := q.Integrations(); !errors.Is(err, ErrTreeRevoked) || ran || len(rows) != 1 {
		t.Fatalf("a revoked key: %v, ran %v, %d kept", err, ran, len(rows))
	}
}

// A folder an earlier build made has the shape's mark and no table of
// integrations. It is of this shape, and whole once it is opened.
func TestAFileWithNoIntegrationsTableIsMadeWhole(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"integrations", "integration_changes"} {
		if _, err := q.db.Exec(`DROP TABLE ` + table); err != nil {
			t.Fatal(err)
		}
	}
	q.Close()
	if err := CheckShape(path); err != nil {
		t.Fatalf("its shape: %v", err)
	}
	if q, err = Open(path, nil, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if err := keepIntegration(q, "", integrationrow.Added, "gh"); err != nil {
		t.Fatal(err)
	}
	if due, err := q.DueFacts(10); err != nil || len(due) != 1 {
		t.Fatalf("due %+v %v, want the add", due, err)
	}
}
