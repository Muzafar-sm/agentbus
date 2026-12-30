package queue

import (
	"testing"

	"github.com/staysup/agentbus/ids"
)

// Every turn job records its request tree when it is made: the person's own
// turn roots its session's, asked work is in its chain's root, whatever
// session it runs in.
func TestTurnRecordsItsTree(t *testing.T) {
	q, _ := open(t)
	parent := job(t, q, "")
	if parent.Tree != parent.Session {
		t.Fatalf("the person's turn is in tree %q, want its session %s", parent.Tree, parent.Session)
	}
	other := job(t, q, "")
	// An asked turn that continues another session belongs to the asker's
	// tree; that session's own turn stays in its own.
	cont, _, err := q.CreateTurnLinked(DefaultTeam, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Session: ids.SessionID(other.Session), Prompt: "go on"},
		asked(parent.Session, parent.Turn, parent.Session, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cont.Tree != parent.Session || cont.Session != other.Session {
		t.Fatalf("the continuation is in tree %q, session %q; want tree %s in session %s", cont.Tree, cont.Session, parent.Session, other.Session)
	}
	if o, _ := q.Get(DefaultTeam, other.ID); o.Tree != other.Session {
		t.Fatalf("the other session's own turn moved to tree %q", o.Tree)
	}
}
