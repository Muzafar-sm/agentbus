package jobs

import (
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// Control makes a turn an agent asked for with the fixed time limit, with its
// settings and with none, and the person's own turn with no limit: no setting
// gives or takes one (0.7.4).
func TestAskedTurnsTakeTheFixedTimeLimit(t *testing.T) {
	db, err := settings.OpenDB(filepath.Join(t.TempDir(), settings.DBFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for name, st := range map[string]settings.Store{"settings": db, "no settings": nil} {
		t.Run(name, func(t *testing.T) {
			q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { q.Close() })
			if _, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Settings: st}); err != nil {
				t.Fatal(err)
			}
			person, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
			if err != nil || person.Spec.TimeLimit != 0 {
				t.Fatalf("the person's turn: %v, time limit %d, want none", err, person.Spec.TimeLimit)
			}
			links := queue.Links{Chain: &queue.Chain{Root: person.Session, Depth: 1, By: person.Turn, BySession: person.Session}}
			j, _, err := q.CreateTurnLinked(queue.DefaultTeam, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, links, nil)
			if err != nil || j.Spec.TimeLimit != 180*60 {
				t.Fatalf("asked work: %v, time limit %d, want %d", err, j.Spec.TimeLimit, 180*60)
			}
		})
	}
}
