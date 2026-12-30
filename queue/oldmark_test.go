package queue

import (
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/ids"
)

// A 0.6.14 development build let an agent mark its own turn input-required,
// in jobs.input_required. His call (2026-12-08): every turn state is
// AgentBus's own, so no build reads the mark. A queue file that holds one
// opens, keeps it (no deleting data), and each turn reads its job's state:
// submitted while queued, completed once it ended well, failed or canceled as
// it ended.
func TestAnOldInputRequiredMarkIsNotRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	mk := func(session string) Job {
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: ids.SessionID("s-" + session), Prompt: "hi"}, Links{})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	queued, done, failed := mk("queued"), mk("done"), mk("failed")
	for _, s := range []string{
		`ALTER TABLE jobs ADD COLUMN input_required INTEGER`,
		`UPDATE jobs SET input_required = 1`,
		`UPDATE jobs SET state = 'finished', ended = 1 WHERE id = '` + done.ID + `'`,
		`UPDATE jobs SET state = 'failed', ended = 1 WHERE id = '` + failed.ID + `'`,
	} {
		if _, err := q.db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	q.Close()
	q, err = openRooted(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	latest, err := q.LatestTurns(DefaultTeam, []string{string(queued.Session), string(done.Session), string(failed.Session)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		j    Job
		want string
	}{{queued, TurnSubmitted}, {done, TurnCompleted}, {failed, TurnFailed}} {
		if got := TurnState(latest[string(c.j.Session)].State); got != c.want {
			t.Errorf("a marked turn %s reads %s, want %s", c.j.ID, got, c.want)
		}
	}
	var kept int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM jobs WHERE input_required IS NOT NULL`).Scan(&kept); err != nil || kept != 3 {
		t.Fatalf("%d marks kept, %v; want the 3, untouched", kept, err)
	}
}
