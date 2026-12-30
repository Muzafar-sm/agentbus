package api

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"path/filepath"
	"slices"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/run"
)

// GET /api/v0/ons lists the ons waiting to react, the ones the caller may
// remove (O3, 2026-11-26): every turn's on for the main token; for a turn
// token, those its own turn registered and those that deliver to a session in
// its reach. Finding the ons that deliver to a session took a read of jobs.db.
// Control's own on over the record is listed to no one.
func TestListOns(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{"abr_copy": {Session: "s_asker", Turn: "t_copy", Root: "s_asker"}}
	e, _ := rulesEnv(t, grants)
	seedReach(t, e.store)
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := queuetest.Open(path, nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	e.api.cfg.Queue = q
	e.api.cfg.Keys = keysIn(q, token)
	register := func(subject, session string, maker queue.Maker) string {
		t.Helper()
		on, err := q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, subject, session, "", maker)
		if err != nil {
			t.Fatal(err)
		}
		return on.ID
	}
	outside := register("t_x", "s_other", queue.Maker{})                               // the owner's, of another workspace
	inReach := register("t_y", "s_mine", queue.Maker{})                                // the owner's, of the agent's workspace
	own := register("t_z", "s_other", queue.Maker{Session: "s_asker", Turn: "t_copy"}) // the agent's own, delivering outside
	gone := register("t_w", "s_mine", queue.Maker{})                                   // removed: not listed
	if err := q.RemoveOn(queue.DefaultTeam, gone); err != nil {
		t.Fatal(err)
	}
	oldPutAwayOn(t, path) // not listed
	list := func(tok, query string, want ...string) {
		t.Helper()
		code, out := callAs(t, e, tok, "GET", "/api/v0/ons"+query, "")
		var l OnList
		if code != http.StatusOK || json.Unmarshal([]byte(out), &l) != nil {
			t.Fatalf("%s GET /api/v0/ons%s: %d %s", tok, query, code, out)
		}
		var got []string
		for _, on := range l.Ons {
			got = append(got, on.ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s GET /api/v0/ons%s: %v, want %v (%s)", tok, query, got, want, out)
		}
	}
	list(token, "", outside, inReach, own)
	list(token, "?session=s_mine", inReach)
	list("abr_copy", "", outside, inReach, own)
	list("abr_copy", "?session=s_other", outside, own)
	list("abr_copy", "?session=s_e")
	// Who registered it is shown; the owner's names no turn.
	code, out := callAs(t, e, "abr_copy", "GET", "/api/v0/ons?session=s_other", "")
	var l OnList
	if code != http.StatusOK || json.Unmarshal([]byte(out), &l) != nil || len(l.Ons) != 2 || l.Ons[0].By != nil || l.Ons[1].By == nil ||
		l.Ons[1].By.Turn != "t_copy" || l.Ons[1].By.Session != "s_asker" || l.Ons[1].Turn != "t_z" {
		t.Errorf("the agent's own on: %d %s", code, out)
	}
	for _, query := range []string{"?session=", "?session=s_mine&session=s_other"} {
		if code, out := callAs(t, e, "abr_copy", "GET", "/api/v0/ons"+query, ""); code != http.StatusBadRequest {
			t.Errorf("GET /api/v0/ons%s: %d %s, want 400", query, code, out)
		}
	}
	// The list is what DELETE allows: whatever the caller's key does, in its own
	// workspace or not.
	for _, id := range []string{outside, inReach} {
		if code, out := callAs(t, e, "abr_copy", "DELETE", "/api/v0/ons/"+id, ""); code != http.StatusNoContent {
			t.Errorf("remove an on: %d %s, want 204", code, out)
		}
	}
	list("abr_copy", "", own)
}

// oldPutAwayOn writes, in the jobs.db at path, one of the ons a release before
// 0.7.7 made for itself to put copies away, and answers its id. Nothing fires it.
func oldPutAwayOn(t *testing.T, path string) string {
	t.Helper()
	// The service may be writing now: wait for it, as its own writers do.
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(60000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO ons(id, team, event, subject, session, maker, idem_key, created, action, cursor)
		VALUES('on_0123456789abcdef', ?, 'workspace.applied', '', '', '{}', 'builtin/put_away/workspace.applied', 1, '{"queue":"put_away"}', 0)`, queue.DefaultTeam); err != nil {
		t.Fatal(err)
	}
	return "on_0123456789abcdef"
}
