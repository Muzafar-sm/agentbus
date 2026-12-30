package runner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A folder of outbox entries or kept ends that is there and cannot be
// listed counts as unreadable, so the rewrite refuses rather than miss the
// turns it names; a folder that is not there counts for nothing.
func TestWaitingTurnsCountsAnUnlistableFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root lists any folder")
	}
	dir := t.TempDir()
	outbox, finishes := filepath.Join(dir, "outbox"), filepath.Join(dir, "finishes")
	if _, n := WaitingTurns(outbox, finishes); n != 0 {
		t.Fatalf("folders that are not there: %d unreadable", n)
	}
	for _, d := range []string{outbox, finishes} {
		if err := os.Mkdir(d, 0o000); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(d, 0o700) })
	}
	if _, n := WaitingTurns(outbox, finishes); n != 2 {
		t.Fatalf("two folders that cannot be listed: %d unreadable, want 2", n)
	}
}

// writeJSON writes v as JSON at path.
func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A kept end or an outbox entry that names a session but no turn protects
// nothing, so it counts as unreadable and the rewrite refuses; whole ones
// name their turns.
func TestWaitingTurnsCountsATurnlessEntry(t *testing.T) {
	dir := t.TempDir()
	outbox, finishes := filepath.Join(dir, "outbox"), filepath.Join(dir, "finishes")
	for _, d := range []string{outbox, finishes} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(t, filepath.Join(outbox, "a1.json"), outboxEntry{Attempt: "a1", Session: "s1", Turn: "t1"})
	writeJSON(t, filepath.Join(finishes, "a2.json"), kept{Attempt: queue.Attempt{ID: "a2"}, Job: queue.Job{Kind: queue.KindTurn, Session: "s2", Turn: "t2"}})
	turns, n := WaitingTurns(outbox, finishes)
	if n != 0 || !turns[store.TurnRef{Session: "s1", Turn: "t1"}] || !turns[store.TurnRef{Session: "s2", Turn: "t2"}] {
		t.Fatalf("whole entries: %v, %d unreadable", turns, n)
	}
	writeJSON(t, filepath.Join(outbox, "a3.json"), outboxEntry{Attempt: "a3", Session: "s3"})
	writeJSON(t, filepath.Join(finishes, "a4.json"), kept{Attempt: queue.Attempt{ID: "a4"}, Job: queue.Job{Kind: queue.KindTurn, Session: "s4"}})
	if _, n := WaitingTurns(outbox, finishes); n != 2 {
		t.Fatalf("an entry and a kept end with no turn: %d unreadable, want 2", n)
	}
}

// Each folder is listed once, and its turns come from that listing: a
// listing that would fail the second time cannot hide a turn the first one
// found, and a listing that fails counts as unreadable.
func TestWaitingTurnsListsEachFolderOnce(t *testing.T) {
	dir := t.TempDir()
	outbox, finishes := filepath.Join(dir, "outbox"), filepath.Join(dir, "finishes")
	for _, d := range []string{outbox, finishes} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeJSON(t, filepath.Join(finishes, "a1.json"), kept{Attempt: queue.Attempt{ID: "a1"}, Job: queue.Job{Kind: queue.KindTurn, Session: "s1", Turn: "t1"}})
	calls := map[string]int{}
	once := func(d string) ([]os.DirEntry, error) {
		if calls[d]++; calls[d] > 1 {
			return nil, errors.New("a listing that fails")
		}
		return os.ReadDir(d)
	}
	turns, n := waitingTurnsIn(outbox, finishes, once)
	if calls[outbox] != 1 || calls[finishes] != 1 {
		t.Fatalf("listings: %v, want each folder once", calls)
	}
	if n != 0 || !turns[store.TurnRef{Session: "s1", Turn: "t1"}] {
		t.Fatalf("a kept end the one listing found: %v, %d unreadable", turns, n)
	}
	failing := func(d string) ([]os.DirEntry, error) {
		if d == finishes {
			return nil, errors.New("a listing that fails")
		}
		return os.ReadDir(d)
	}
	if _, n := waitingTurnsIn(outbox, finishes, failing); n != 1 {
		t.Fatalf("a finishes folder that cannot be listed: %d unreadable, want 1", n)
	}
}

// The end of a folder job names no turn and holds nothing
// of the record: it is passed over, neither a turn nor unreadable.
func TestWaitingTurnsPassesOverFolderJobs(t *testing.T) {
	dir := t.TempDir()
	finishes := filepath.Join(dir, "finishes")
	if err := os.Mkdir(finishes, 0o700); err != nil {
		t.Fatal(err)
	}
	writeJSON(t, filepath.Join(finishes, "a1.json"), kept{Attempt: queue.Attempt{ID: "a1"}, Job: queue.Job{Kind: queue.KindFolder, Session: "s1"}})
	turns, n := WaitingTurns("", finishes)
	if n != 0 || len(turns) != 0 {
		t.Fatalf("a folder job's kept end: %v, %d unreadable", turns, n)
	}
	// One that names no kind is read as a turn's, and protects its turn.
	writeJSON(t, filepath.Join(finishes, "a2.json"), kept{Attempt: queue.Attempt{ID: "a2"}, Job: queue.Job{Session: "s2", Turn: "t2"}})
	if turns, n := WaitingTurns("", finishes); n != 0 || !turns[store.TurnRef{Session: "s2", Turn: "t2"}] {
		t.Fatalf("a kept end that names no kind: %v, %d unreadable", turns, n)
	}
}
