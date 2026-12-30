package queue

import (
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
)

// A key's name is known after it ends, and a key below a revoked one reads
// ended too.
func TestKeyNamesHoldEndedKeys(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	mk := func(name, madeBy string) string {
		k, err := q.CreateKey(DefaultTeam, name, policy.Spec{}, byRef(madeBy), "h-"+name, now)
		if err != nil {
			t.Fatal(err)
		}
		return k.ID
	}
	top, other := mk("top", ""), mk("other", "")
	below := mk("below", top)
	if _, err := q.RevokeKey(DefaultTeam, top); err != nil {
		t.Fatal(err)
	}
	names, err := q.KeyNames(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]NamedKey{top: {"top", true}, below: {"below", true}, other: {"other", false}} {
		if names[id] != want {
			t.Errorf("%s: %+v, want %+v", want.Name, names[id], want)
		}
	}
}
