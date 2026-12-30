package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// Archiving over the API takes the sessions below, though the one named is
// archived already and the key may not touch those below: who may archive is
// asked of the session named. The key may not archive one below by its name.
func TestArchiveOverTheAPITakesTheSessionsBelow(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	parent := e.newSession(t, t.TempDir(), false)
	child := "s_below_it"
	if _, _, err := e.store.Append(event.Event{ID: "sc_" + child, Kind: event.SessionCreated, Session: child, Workspace: "ws_below", Time: time.Unix(1, 0),
		Origin: &event.Origin{Kind: event.OriginAsked, Session: parent, Turn: "t_1"}}); err != nil {
		t.Fatal(err)
	}
	k := keyWith(t, e, token, "not the child", `"policy":{"forbid":[{"action":"updateSession","on":"Session::`+child+`"}]}`)
	archived := func(id string) bool {
		t.Helper()
		m, err := e.store.ArchiveOf(id)
		if err != nil {
			t.Fatal(err)
		}
		return m.Archived
	}
	if code, out := callAs(t, e, k.Key, "PATCH", "/api/v0/sessions/"+child, `{"archived":true}`); code != http.StatusForbidden || archived(child) {
		t.Fatalf("the child by its name: %d %s", code, out)
	}
	for _, why := range []string{"open", "already archived"} {
		if code, out := callAs(t, e, k.Key, "PATCH", "/api/v0/sessions/"+parent, `{"archived":true}`); code != 200 || !archived(parent) || !archived(child) {
			t.Fatalf("the parent, %s: %d %s; archived: parent %v, child %v", why, code, out, archived(parent), archived(child))
		}
		if code, out := callAs(t, e, token, "PATCH", "/api/v0/sessions/"+child, `{"archived":false}`); code != 200 || archived(child) || !archived(parent) {
			t.Fatalf("the child brought back: %d %s; archived: parent %v, child %v", code, out, archived(parent), archived(child))
		}
	}
}
