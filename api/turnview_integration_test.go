//go:build integration

package api

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// A turn token reads any turn its key may by the turn id alone, as the person
// does, in its request tree or not. One named with a session it is not of is
// not found.
func TestTurnTokenReadsTreeTurnsByID(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	psess := e.newSession(t, t.TempDir(), false)
	p := startTurn(t, e, `{"session":"`+psess+`","agent":"claude","prompt":"parent"}`)
	ptok := tokenOf(t, dir, "parent")
	c := ask(t, e, ptok, `{"agent":"claude","prompt":"child"}`)
	// A separate tree: a turn the person started in its own workspace, so it runs
	// beside the child.
	qsess := e.newSession(t, t.TempDir(), false)
	q := startTurn(t, e, `{"session":"`+qsess+`","agent":"claude","prompt":"outside"}`)
	tokenOf(t, dir, "outside")
	// The asked child runs after the asker's turn ends (the workspace lane). Its
	// own token reads the parent's turns by id, and those of another
	// tree, and gets 404 for an unknown id.
	release(dir, "parent")
	ctok := tokenOf(t, dir, "child")
	for _, tc := range []struct {
		path string
		want int
	}{
		{"/api/v0/turns/" + p.Turn, 200},
		{"/api/v0/turns/" + p.Turn + "/record", 200},
		{"/api/v0/turns/" + q.Turn, 200},
		{"/api/v0/turns/" + q.Turn + "/record", 200},
		{"/api/v0/turns/" + p.Turn + "?session=" + q.Session, 404},
		{"/api/v0/turns/t_0000000000000000", 404},
	} {
		if code, out := as(t, e, ctok, "GET", tc.path, ""); code != tc.want {
			t.Errorf("child GET %s: %d %s, want %d", tc.path, code, out, tc.want)
		}
	}
	// The child's own turn, read by id from the record, names who asked it.
	if code, out := as(t, e, ctok, "GET", "/api/v0/turns/"+c.Turn, ""); code != 200 {
		t.Errorf("the child reads its own turn: %d %s", code, out)
	} else {
		var one OneTurn
		if json.Unmarshal([]byte(out), &one) != nil || one.Turn.Session != c.Session || one.Turn.Origin == nil || one.Turn.Origin.Turn != p.Turn {
			t.Errorf("the child's own turn: %s", out)
		}
	}
	release(dir, "child")
	release(dir, "outside")
}

// A turn token's search leaves out its own turn, so the search call itself is
// never a hit. The main token's search finds every turn.
func TestSearchLeavesOutTheSearchingTurn(t *testing.T) {
	t.Parallel()
	e, dir := childEnv(t)
	sess := e.newSession(t, t.TempDir(), false)
	s := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"the first needle"}`)
	tok := childToken(t, dir, 0)
	appendAll(t, e.store, event.Event{ID: "prev", Kind: event.TurnStarted, Time: time.Now().UTC(), Session: s.Session, Turn: "t_prev", Text: "an older needle"})
	turns := func(tok string) []string {
		t.Helper()
		code, out := as(t, e, tok, "GET", "/api/v0/sessions/"+s.Session+"/search?q=needle", "")
		var res store.SearchResult
		if code != 200 || json.Unmarshal([]byte(out), &res) != nil {
			t.Fatalf("search: %d %s", code, out)
		}
		var got []string
		for _, h := range res.Hits {
			got = append(got, h.Turn)
		}
		return got
	}
	if got := turns(tok); len(got) != 1 || got[0] != "t_prev" {
		t.Errorf("the turn token's search: %v, want t_prev only", got)
	}
	got := turns(token)
	if len(got) != 2 || !strings.Contains(strings.Join(got, " "), s.Turn) {
		t.Errorf("the main token's search: %v, want both turns", got)
	}
}

// B15: TestReviewIsATurn retired with the review route and kind. A review is
// ask_agent with a prompt that names what to review, and its turn shows as an
// ordinary turn with no verdict or findings field on it.

// PATCH /sessions/{id} closed true is the retired close: it now archives the
// session (B14) by recording a session.archived event. This
// fixture's record is read here before any machine removes its home: the session
// stays resumable
// and can still take a turn, archiving is never refused for a running turn,
// and the default list hides it while archived=true still shows it.
func TestCloseSession(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	ws := e.makeWorkspace(t, ref, machine, false)
	sess := e.makeSession(t, ws)
	s := startTurn(t, e, `{"session":"`+sess+`","agent":"claude","prompt":"hold"}`)
	tokenOf(t, dir, "hold")
	// Archive while the turn is still running: what it removes goes once
	// the turn ends, so it is never refused for busy work. closed:true maps to archive; the response
	// says archived, not closed, and adds the title.
	if code, out := as(t, e, token, "PATCH", "/api/v0/sessions/"+s.Session, `{"closed":true,"title":"Done"}`); code != 200 ||
		!strings.Contains(out, `"archived":true`) || strings.Contains(out, `"closed":true`) || !strings.Contains(out, `"title":"Done"`) {
		t.Fatalf("archive while a turn runs: %d %s", code, out)
	}
	// The turn runs on and finishes normally: archiving did not stop it.
	release(dir, "hold")
	waitEnded(t, e, s.Turn)
	// It is archived, not closed, and stays resumable.
	var one OneSession
	if code := getJSON(t, e, "/api/v0/sessions/"+s.Session, &one); code != 200 || one.Session.ID != s.Session || one.Session.Archived == nil || one.Session.Closed != nil || !one.Session.Resumable {
		t.Fatalf("GET the archived session: %d %+v", code, one.Session)
	}
	// The default list hides it; archived=true shows it.
	// Each list read uses a fresh Snapshot: a reused one keeps a field the next
	// response omits (archived is omitempty), which would hide a real change.
	var hidden Snapshot
	if code := getJSON(t, e, "/api/v0/sessions", &hidden); code != 200 || len(hidden.Sessions) != 0 {
		t.Fatalf("default list hides the archived session: %d %+v", code, hidden.Sessions)
	}
	var shown Snapshot
	if code := getJSON(t, e, "/api/v0/sessions?archived=true", &shown); code != 200 || len(shown.Sessions) != 1 ||
		shown.Sessions[0].ID != s.Session || shown.Sessions[0].Archived == nil || !shown.Sessions[0].Resumable {
		t.Fatalf("archived=true shows it: %d %+v", code, shown.Sessions)
	}
	// Un-archive is reversible: it puts the session back in the default list.
	if code, out := as(t, e, token, "PATCH", "/api/v0/sessions/"+s.Session, `{"archived":false}`); code != 200 || strings.Contains(out, `"archived":true`) {
		t.Fatalf("un-archive: %d %s", code, out)
	}
	var back Snapshot
	if code := getJSON(t, e, "/api/v0/sessions", &back); code != 200 || len(back.Sessions) != 1 ||
		back.Sessions[0].ID != s.Session || back.Sessions[0].Archived != nil {
		t.Fatalf("default list shows the un-archived session: %d %+v", code, back.Sessions)
	}
	// An archived session still takes a turn (it brings the session back). Done
	// last, as a new turn leaves the session open.
	if code, out := as(t, e, token, "PATCH", "/api/v0/sessions/"+s.Session, `{"archived":true}`); code != 200 {
		t.Fatalf("re-archive: %d %s", code, out)
	}
	if code, out := as(t, e, token, "POST", "/api/v0/turns", `{"agent":"claude","session":"`+s.Session+`","prompt":"more"}`); code/100 != 2 {
		t.Errorf("a turn of an archived session: %d %s", code, out)
	}
	if code, out := as(t, e, token, "PATCH", "/api/v0/sessions/nobody", `{"closed":true}`); code != 404 {
		t.Errorf("archive of no session: %d %s", code, out)
	}
}

// A workspace id is not a session: the session routes (GET and PATCH
// /sessions/{id}) answer 404 for a workspace id and write nothing, so a
// workspace id cannot masquerade as a session and mint a phantom session in the
// record (his rule, 2026-11-22). The workspace's own routes (its /changes) take
// a workspace id and are the one way to reach it.
func TestWorkspaceIDIsNotASession(t *testing.T) {
	t.Parallel()
	e, _ := diffEnv(t, filepath.Join(t.TempDir(), settings.PolicyFile))
	folder := t.TempDir()
	os.WriteFile(filepath.Join(folder, "a.txt"), []byte("one\ntwo\n"), 0o644)
	first := e.firstTurn(t, folder, "claude", "edit1")
	waitEnded(t, e, first.Turn)
	ws, found, err := e.store.WorkspaceOf(ids.SessionID(first.Session))
	if err != nil || !found {
		t.Fatalf("resolve workspace: found=%v err=%v", found, err)
	}
	if string(ws) == first.Session {
		t.Fatalf("workspace id equals the session id, so the test cannot tell them apart: %s", ws)
	}
	// The session routes read it as no session: 404, never a synthesized 200.
	if code, out := as(t, e, token, "GET", "/api/v0/sessions/"+string(ws), ""); code != 404 {
		t.Fatalf("GET /sessions/{workspace id}: %d %s, want 404", code, out)
	}
	if code, out := as(t, e, token, "GET", "/api/v0/sessions/"+string(ws)+"/context", ""); code != 404 {
		t.Fatalf("GET /sessions/{workspace id}/context: %d %s, want 404", code, out)
	}
	if code, out := as(t, e, token, "GET", "/api/v0/sessions/"+string(ws)+"/search?q=one", ""); code != 404 {
		t.Fatalf("GET /sessions/{workspace id}/search: %d %s, want 404", code, out)
	}
	code, out := as(t, e, token, "GET", "/api/v0/sessions", "")
	var list struct {
		Sessions []struct {
			ID string `json:"id"`
		} `json:"sessions"`
	}
	if code != 200 || json.Unmarshal([]byte(out), &list) != nil {
		t.Fatalf("GET /sessions: %d %s", code, out)
	}
	for _, s := range list.Sessions {
		if s.ID == string(ws) {
			t.Fatalf("GET /sessions lists the workspace id as a phantom session: %s", out)
		}
	}
	// Archiving a workspace id as a session is 404 too, and writes no
	// session.archived -- SessionHasWork is session-scoped, so the workspace's
	// open jobs do not make its id pass as a session.
	if code, out := as(t, e, token, "PATCH", "/api/v0/sessions/"+string(ws), `{"archived":true}`); code != 404 {
		t.Fatalf("PATCH /sessions/{workspace id} archived: %d %s, want 404", code, out)
	}
	if known, err := e.store.Known(string(ws)); err != nil || known {
		t.Fatalf("the workspace id became a known session after archive: known=%v err=%v", known, err)
	}
}
