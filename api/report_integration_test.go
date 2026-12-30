//go:build integration

package api

import (
	"encoding/json"
	"testing"

	"github.com/staysup/agentbus/queue"
)

// The per-ask choice of when an asker hears back (his call, 0.6.11): a turn
// that opens a session says report done (the default: once, when the
// session's work is done), every (each turn) or none (no on; read the record).
// POST /api/v0/ons takes done or every, and GET /api/v0/ons shows it.
func TestOpenerChoosesWhenItHears(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	p := e.firstTurn(t, gitRepo(t), "claude", "parent")
	ptok := tokenOf(t, dir, "parent")
	open := func(body string) string {
		t.Helper()
		code, out := as(t, e, ptok, "POST", "/api/v0/sessions", body)
		var sc SessionCreated
		if code != 201 || json.Unmarshal([]byte(out), &sc) != nil {
			t.Fatalf("open a session with %s: %d %s", body, code, out)
		}
		return sc.Session
	}
	over := func(session string) []OnView {
		t.Helper()
		code, out := as(t, e, ptok, "GET", "/api/v0/ons", "")
		var ons OnList
		if code != 200 || json.Unmarshal([]byte(out), &ons) != nil {
			t.Fatalf("list ons: %d %s", code, out)
		}
		var got []OnView
		for _, o := range ons.Ons {
			if o.Filter != nil && o.Filter.Session == session {
				got = append(got, o)
			}
		}
		return got
	}
	for _, c := range []struct{ body, want string }{
		{`{}`, queue.OnReportDone},
		{`{"report":"done"}`, queue.OnReportDone},
		{`{"report":"every"}`, queue.OnReportEvery},
	} {
		s := open(c.body)
		if ons := over(s); len(ons) != 1 || ons[0].Report != c.want || ons[0].Session != p.Session {
			t.Fatalf("a session opened with %s: ons %+v, want one reporting %s to %s", c.body, ons, c.want, p.Session)
		}
	}
	none := open(`{"report":"none"}`)
	if ons := over(none); len(ons) != 0 {
		t.Fatalf("a session opened with report none has ons %+v, want none", ons)
	}
	if code, out := as(t, e, ptok, "POST", "/api/v0/sessions", `{"report":"sometimes"}`); code != 400 {
		t.Fatalf("an unknown report: %d %s, want 400", code, out)
	}
	// The opener of the silent session may still choose to hear it, as any
	// on over a session it may read.
	code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+none+`"},"report":"every"}`)
	var on OnView
	if code != 201 || json.Unmarshal([]byte(out), &on) != nil || on.Report != queue.OnReportEvery {
		t.Fatalf("an on reporting every: %d %s", code, out)
	}
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+none+`"}}`); code != 409 {
		t.Fatalf("a second on to the same session reporting otherwise: %d %s, want 409", code, out)
	}
	if code, out := as(t, e, ptok, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+none+`"},"report":"none"}`); code != 400 {
		t.Fatalf("an on reporting none: %d %s, want 400", code, out)
	}
	release(dir, "parent")
	waitEnded(t, e, p.Turn)
}

// Whoever asks hears (gap b26f4f7, 2026-12-12): a turn's turn into a session
// another session opened registers an on that reports done to the asking
// session, besides the opener's own. The opener's choice at the open stands:
// its later turns there add no on, report none included, and neither does a
// turn an API key sends.
func TestAskerHearsASessionItDidNotOpen(t *testing.T) {
	t.Parallel()
	e, dir := askEnv(t)
	// A Direct parent, so b can have a workspace of its own: a turn in the
	// parent's would wait for the parent's turn to end.
	p := e.firstTurn(t, gitRepo(t), "claude", "parent")
	ptok := tokenOf(t, dir, "parent")
	ref, machine := e.folderRef(t, gitRepo(t))
	other := e.makeWorkspace(t, ref, machine, false)
	open := func(tok, body string) string {
		t.Helper()
		code, out := as(t, e, tok, "POST", "/api/v0/sessions", body)
		var sc SessionCreated
		if code != 201 || json.Unmarshal([]byte(out), &sc) != nil {
			t.Fatalf("open a session with %s: %d %s", body, code, out)
		}
		return sc.Session
	}
	ask := func(tok, session, prompt string) {
		t.Helper()
		if code, out := as(t, e, tok, "POST", "/api/v0/turns", `{"session":"`+session+`","agent":"claude","prompt":"`+prompt+`"}`); code != 202 {
			t.Fatalf("a turn into %s: %d %s", session, code, out)
		}
	}
	over := func(session string) map[string]string {
		t.Helper()
		code, out := as(t, e, ptok, "GET", "/api/v0/ons", "")
		var ons OnList
		if code != 200 || json.Unmarshal([]byte(out), &ons) != nil {
			t.Fatalf("list ons: %d %s", code, out)
		}
		got := map[string]string{}
		for _, o := range ons.Ons {
			if o.Filter != nil && o.Filter.Session == session {
				if _, twice := got[o.Session]; twice {
					t.Fatalf("two ons over %s to %s: %+v", session, o.Session, ons.Ons)
				}
				got[o.Session] = o.Report
			}
		}
		return got
	}

	// The parent opens b and asks there; b's turn opens c. c
	// belongs to the parent's key, and the parent asks into it twice.
	b := open(ptok, `{"workspace":"`+other+`"}`)
	ask(ptok, b, "child")
	ctok := tokenOf(t, dir, "child")
	c := open(ctok, `{"report":"every"}`)
	ask(ptok, c, "quick")
	ask(ptok, c, "quick")
	if got := over(c); len(got) != 2 || got[b] != queue.OnReportEvery || got[p.Session] != queue.OnReportDone {
		t.Fatalf("ons over c: %v, want b's (every) and the parent's (done)", got)
	}
	// b's opener asking again adds nothing.
	if got := over(b); len(got) != 1 || got[p.Session] != queue.OnReportDone {
		t.Fatalf("ons over b: %v, want the parent's alone", got)
	}
	// An opener that chose none stays unheard, and so does a person's turn.
	none := open(ptok, `{"report":"none"}`)
	ask(ptok, none, "quick")
	ask(token, none, "quick")
	if got := over(none); len(got) != 0 {
		t.Fatalf("ons over a session opened with report none: %v, want none", got)
	}
	release(dir, "child")
	release(dir, "parent")
	waitEnded(t, e, p.Turn)
}
