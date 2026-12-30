package main

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// A start refuses a data folder of another release and says the one thing to do:
// 0.7.6 and its upgrade program for an older one, and neither for a later one's. A new folder, and one of this release, start.
func TestAnotherReleasesFolderIsRefused(t *testing.T) {
	home := t.TempDir()
	if err := upgraded(home); err != nil {
		t.Fatalf("a new folder: %v", err)
	}
	path := filepath.Join(home, "jobs.db")
	q, err := queue.Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	q.Close()
	if err := upgraded(home); err != nil {
		t.Fatalf("a folder of this release: %v", err)
	}
	for shape, want := range map[string]string{"0.7.4": "install 0.7.6 first and run its upgrade program", "0.7.3": "install 0.7.6 first and run its upgrade program", "": "install 0.7.6 first and run its upgrade program", "0.9.0": "start the release that wrote it"} {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		_, err = db.Exec(`DELETE FROM meta WHERE key = 'shape'`)
		if err == nil && shape != "" {
			_, err = db.Exec(`INSERT INTO meta(key, value) VALUES ('shape', ?)`, shape)
		}
		db.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := upgraded(home); err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), home) {
			t.Errorf("a folder of shape %q: %v, want %q", shape, err, want)
		}
	}
}
