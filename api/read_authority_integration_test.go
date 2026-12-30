//go:build integration

package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// A turn token reads, renames, stops and watches what the key it acts with may,
// wherever its edits land: neither the mode nor the request tree decides one
// (DESIGN_one_permission_system.md, section 2).
func TestTurnTokenReadsWhatItsKeyMay(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	defer func() {
		for _, p := range []string{"elsewhere", "walled", "coord", "builder", "reviewer"} {
			release(dir, p)
		}
	}()
	f1, f3 := t.TempDir(), t.TempDir()

	reads := func(who, tok, method, path string) {
		t.Helper()
		if code, out := as(t, e, tok, method, path, ""); code != 200 {
			t.Errorf("%s: %s %s: %d %s, want 200", who, method, path, code, out)
		}
	}
	refused := func(who, tok, method, path, body, want string) {
		t.Helper()
		if code, out := as(t, e, tok, method, path, body); code != 403 || !strings.Contains(out, want) {
			t.Errorf("%s: %s %s: %d %s, want 403 %q", who, method, path, code, out, want)
		}
	}

	// The person's other sessions on this machine, each its own request tree:
	// one working in f3 as it is, one in a scratch.
	elsewhere := e.firstTurn(t, f3, "claude", "elsewhere")
	walled := startTurn(t, e, `{"agent":"claude","prompt":"walled"}`)

	// Case 1: a Direct coordinator reads the person's other sessions through
	// the API, as it can read the same store on disk.
	e.firstTurn(t, f1, "claude", "coord")
	coord := tokenOf(t, dir, "coord")
	for _, s := range []Started{elsewhere, walled} {
		reads("direct coordinator", coord, "GET", "/api/v0/sessions/"+s.Session)
		reads("direct coordinator", coord, "GET", "/api/v0/sessions/"+s.Session+"/events")
		reads("direct coordinator", coord, "GET", "/api/v0/sessions/"+s.Session+"/search?q=x")
		reads("direct coordinator", coord, "GET", "/api/v0/turns?session="+s.Session)
		reads("direct coordinator", coord, "GET", "/api/v0/turns/"+s.Turn)
	}
	// Watching follows its key, as reading does.
	if code, out := as(t, e, coord, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+elsewhere.Session+`"}}`); code != 201 {
		t.Errorf("direct coordinator watches another tree's session: %d %s", code, out)
	}
	// It stops any turn it may read, as its owner may (O2.3): a turn the
	// person started too.
	if code, out := as(t, e, coord, "POST", "/api/v0/turns/"+elsewhere.Turn+"/stop", ""); code == 403 {
		t.Errorf("direct coordinator stops a turn on its machine: %d %s", code, out)
	}

	// Case 2: the coordinator runs a builder in a scratch of its own, then
	// asks a reviewer. The reviewer reads the builder's turn.
	code, out := as(t, e, coord, "POST", "/api/v0/turns", `{"agent":"claude","prompt":"builder"}`)
	if code != 202 {
		t.Fatalf("start the builder: %d %s", code, out)
	}
	var builder Started
	if err := json.Unmarshal([]byte(out), &builder); err != nil {
		t.Fatal(err)
	}

	// Case 3: the builder, in a scratch, reads what its key may, as a turn
	// anywhere does: the coordinator's session and the person's others. It
	// renames and stops there too, and watches; a reply it asks for goes only
	// where its edits may land.
	btok := tokenOf(t, dir, "builder")
	for _, s := range []Started{elsewhere, walled} {
		reads("builder in a scratch", btok, "GET", "/api/v0/sessions/"+s.Session+"/events")
		reads("builder in a scratch", btok, "GET", "/api/v0/turns/"+s.Turn)
		reads("builder in a scratch", btok, "GET", "/api/v0/turns?session="+s.Session)
		if code, out := as(t, e, btok, "PATCH", "/api/v0/sessions/"+s.Session, `{"title":"x"}`); code != 200 {
			t.Errorf("builder in a scratch renames %s: %d %s, want 200", s.Session, code, out)
		}
		if code, out := as(t, e, btok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+s.Session+`"}}`); code != 201 {
			t.Errorf("builder in a scratch watches %s: %d %s, want 201", s.Session, code, out)
		}
		refused("builder in a scratch", btok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+builder.Session+`"},"session":"`+s.Session+`"}`, turnDeliverRefused)
	}
	if code, out := as(t, e, btok, "POST", "/api/v0/turns/"+walled.Turn+"/stop", ""); code != 202 && code != 200 && code != 409 {
		t.Errorf("builder in a scratch stops another session's turn: %d %s", code, out)
	}
	// Review P1, 2026-11-25: an empty place is a missing place, refused at
	// the door for every token, never read as "no place" and allowed. The
	// event stream with ?session= streamed the events of no session, the
	// changes.previewed diffs of every workspace among them. Review P2 of
	// O2.3: the owner's token skipped the check (it reaches everywhere) and
	// got a stream; the shape is now 400 for every token, the owner's too.
	for who, tok := range map[string]string{"builder in a scratch": btok, "direct coordinator": coord, "owner": token} {
		// A stream the door lets through stays open: its status is read
		// from its head, and its body is closed unread.
		r := e.req(t, "GET", "/api/v0/events?session=", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Errorf("%s: GET /api/v0/events?session=: %v, want 400", who, err)
			continue
		}
		if resp.StatusCode != 400 {
			resp.Body.Close()
			t.Errorf("%s: GET /api/v0/events?session=: %d, want 400", who, resp.StatusCode)
			continue
		}
		resp.Body.Close()
	}

	release(dir, "builder")
	waitEnded(t, e, builder.Turn)
	ask(t, e, coord, `{"agent":"claude","prompt":"reviewer"}`)
	release(dir, "coord")
	rtok := tokenOf(t, dir, "reviewer")
	reads("reviewer", rtok, "GET", "/api/v0/turns/"+builder.Turn)
	reads("reviewer", rtok, "GET", "/api/v0/turns/"+builder.Turn+"/record")
	reads("reviewer", rtok, "GET", "/api/v0/turns/"+builder.Turn+"/tools")
	reads("reviewer", rtok, "GET", "/api/v0/sessions/"+builder.Session+"/events")
}
