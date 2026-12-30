package jobs

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// A model call of a turn is refused from the moment the key that asked for the turn has
// ended, in words that name no key; another turn's goes on.
func TestARelayedCallAsksTheTurnsKeys(t *testing.T) {
	srv, q := newServerQ(t)
	s := srv.Config.Handler.(*Server)
	k, err := q.CreateKey(queue.DefaultTeam, "asks", policy.Spec{}, nil, "h-asks", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	turn := func(l queue.Links) queue.Job {
		j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, l)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	of, other := turn(queue.Links{KeyID: k.ID}), turn(queue.Links{})
	if no := s.mayStillSend(of); no != nil {
		t.Fatalf("before the end: %s", no.Body)
	}
	if _, err := q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	if no := s.mayStillSend(of); no == nil || no.Status != http.StatusForbidden || !strings.Contains(string(no.Body), turnKeyEnded) {
		t.Errorf("after it: %+v", no)
	}
	if no := s.mayStillSend(other); no != nil {
		t.Errorf("the other turn's: %s", no.Body)
	}
}
