package agents

import (
	"encoding/json"
	"testing"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// An agent made, changed and removed through As names its caller on each
// change, so the record says who did it, and its key is made by the caller's.
func TestEditorNamesItsCaller(t *testing.T) {
	s, db := openAt(t, t.TempDir())
	k, err := db.CreateKey(queue.DefaultTeam, "deploy", policy.Spec{}, nil, "h-deploy", fixed())
	if err != nil {
		t.Fatal(err)
	}
	by := json.RawMessage(`{"kind":"person","key_id":"` + k.ID + `","key_name":"deploy"}`)
	asker := queue.PersonBy(queue.Cause{}, k.ID, "", "")
	ed := s.As(asker, by)
	a, err := ed.Create(Fields{Name: "builder", Harness: Claude, Access: "subscription", Mode: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	made := false
	ks, err := db.Keys(queue.DefaultTeam)
	for _, got := range ks {
		made = made || got.ID == a.KeyID && got.Agent == a.ID && got.MadeBy == k.ID
	}
	if err != nil || !made {
		t.Errorf("the agent's key %s is not one made by %s: %+v %v", a.KeyID, k.ID, ks, err)
	}
	if _, err := ed.Update(a.ID, Fields{Name: "builder two", Harness: Claude, Access: "subscription", Mode: "direct"}); err != nil {
		t.Fatal(err)
	}
	if err := ed.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if len(db.changes) != 3 {
		t.Fatalf("changes: %d", len(db.changes))
	}
	for _, c := range db.changes {
		if string(c.By) != string(by) || c.Asker != asker {
			t.Errorf("change %v by %s (%v), want %s", c.Keys, c.By, c.Asker, by)
		}
	}
}
