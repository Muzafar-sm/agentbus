package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// An ask from a turn that names no place opens a new, empty scratch of its own
// on the asking turn's machine: from a turn in a folder and from one in a
// scratch, by one call and by ask_agent's session, for a copy agent too. Named,
// scratch asker shares the asker's scratch. (A command still runs where its caller works:
// TestACommandRunsWhereItsCallerWorks.) The result of the work reaches the
// asker.
func TestAnAskWithNoPlaceHasAScratchOfItsOwn(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Plain","harness":"claude","access":"subscription","mode":"direct"}`)
	ref, m := x.folderRef(t, namedDir(t, "home"))
	x.copyAgent(t, agentIDOf(t, x.env, "Writer")) // saved before Copy was retired
	// The asking turns, each at work on the folder's machine, as a turn that
	// asks is.
	atWorkOn := func(body string) Started {
		t.Helper()
		code, st, raw := postTurnBody(t, x.env, body)
		if code != http.StatusAccepted {
			t.Fatalf("%d %s", code, raw)
		}
		x.finish(t, turnJob(t, x.env, st.Turn), "", atWork)
		return st
	}
	direct := atWorkOn(fmt.Sprintf(`{"session":%q,"agent":"Plain","prompt":"hi"}`, x.makeSession(t, x.makeWorkspace(t, ref, m, false))))
	scratch := atWorkOn(`{"agent":"Plain","prompt":"hi"}`)

	ask := func(asker Started, body string) (Started, queue.Spec) {
		t.Helper()
		code, raw := with(t, x.env, "tok_"+asker.Turn, "POST", "/api/v0/turns", body)
		st := startedOf(t, code, raw)
		return st, turnJob(t, x.env, st.Turn).Spec
	}
	ownScratch := func(name string, asker Started, st Started, sp queue.Spec) {
		t.Helper()
		if st.Session == asker.Session || string(sp.Scratch) != st.Session || string(sp.Workspace) != st.Session || sp.FolderRef != "" || sp.Machine != m {
			t.Errorf("%s: %+v, want a scratch of %s's own on %s", name, sp, st.Session, m)
		}
		for _, ev := range kindEvents(t, x.env, event.SessionCreated) {
			if ev.Session == st.Session && (!ev.ScratchOwn || ev.Machine != m) {
				t.Errorf("%s: its session.created is %+v, want scratch own on %s", name, ev, m)
			}
		}
	}

	asked, sp := ask(direct, `{"agent":"Plain","prompt":"a"}`)
	ownScratch("from a folder", direct, asked, sp)
	st, sp := ask(direct, `{"agent":"Writer","prompt":"a"}`)
	ownScratch("a copy agent from a folder", direct, st, sp)
	if sp.AgentMode != settings.ModeCopy {
		t.Errorf("a copy agent from a folder runs as %q", sp.AgentMode)
	}
	code, raw := with(t, x.env, "tok_"+direct.Turn, "POST", "/api/v0/sessions", `{"agent":"Plain"}`)
	var made CreateSessionResponse
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil || made.Workspace != "" || made.Session == direct.Session {
		t.Fatalf("ask_agent's session from a folder: %d %s", code, raw)
	}
	st, sp = ask(direct, fmt.Sprintf(`{"session":%q,"agent":"Plain","prompt":"a"}`, made.Session))
	ownScratch("ask_agent's session from a folder", Started{Session: direct.Session}, Started{Session: made.Session}, sp)

	st, sp = ask(scratch, `{"agent":"Plain","prompt":"a"}`)
	ownScratch("from a scratch", scratch, st, sp)
	if _, sp = ask(scratch, `{"agent":"Plain","prompt":"a","scratch":"asker"}`); string(sp.Scratch) != scratch.Session {
		t.Errorf("scratch asker: %+v, want the asker's scratch %s", sp, scratch.Session)
	}

	// The asked work's result comes back to the asker's session.
	x.finish(t, turnJob(t, x.env, direct.Turn), "asked", "")
	x.finish(t, turnJob(t, x.env, asked.Turn), "the answer", "")
	x.loop(t)
	for _, j := range x.jobs(t) {
		if of := j.Links.ResultOf; of != nil && of.Turn == asked.Turn {
			if j.Session != direct.Session {
				t.Errorf("the result went to %s, want the asker's %s", j.Session, direct.Session)
			}
			return
		}
	}
	t.Errorf("no result of %s reached the asker", asked.Turn)
}

// A default adds nothing to a request's hash: an ask that left its place out,
// whose session was made beside the asker under the default before, finds that
// session when it is sent again, by either route, and makes no second one.
func TestAnAskSentAgainFindsItsSessionFromTheDefaultBefore(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	plain := saveAgent(t, x.env, "POST", "/api/v0/agents", `{"name":"Plain","harness":"claude","access":"subscription","mode":"direct"}`)
	ref, m := x.folderRef(t, namedDir(t, "home"))
	home := x.makeWorkspace(t, ref, m, false)
	code, asker, raw := postTurnBody(t, x.env, fmt.Sprintf(`{"session":%q,"agent":"Plain","prompt":"hi"}`, x.makeSession(t, home)))
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	x.finish(t, turnJob(t, x.env, asker.Turn), "", atWork)
	created := func(session string) event.Event {
		t.Helper()
		for _, ev := range kindEvents(t, x.env, event.SessionCreated) {
			if ev.Session == session {
				return ev
			}
		}
		t.Fatalf("no session.created of %s", session)
		return event.Event{}
	}
	// hashed is the agent as the route hashes it: a session's as sent, a first
	// turn's by its id.
	for i, c := range []struct{ path, body, hashed string }{
		{"/api/v0/sessions", `{"agent":"Plain","idempotency_key":"KEY"}`, "Plain"},
		{"/api/v0/turns", `{"agent":"Plain","prompt":"a","idempotency_key":"KEY"}`, string(plain.ID)},
	} {
		send := func(key string) (int, string, string) {
			t.Helper()
			code, raw := with(t, x.env, "tok_"+asker.Turn, "POST", c.path, strings.Replace(c.body, "KEY", key, 1))
			var got struct {
				Session string `json:"session"`
			}
			_ = json.Unmarshal([]byte(raw), &got)
			return code, got.Session, raw
		}
		// One sent now shows how this route writes its key.
		_, now, raw := send("k-now")
		if now == "" {
			t.Fatalf("%s: %s", c.path, raw)
		}
		ev := created(now)
		if !ev.ScratchOwn {
			t.Fatalf("%s: %+v, want a scratch of its own", c.path, ev)
		}
		// The session the default before made for k-old: in the asker's folder.
		old := fmt.Sprintf("%016x", 0xabc0+i)
		if _, _, err := x.store.Append(event.Event{ID: "sc_" + old, Kind: event.SessionCreated, Time: ev.Time, Session: old, Workspace: home,
			Origin: ev.Origin, Owners: ev.Owners, IdempotencyKey: strings.Replace(ev.IdempotencyKey, "k-now", "k-old", 1),
			RequestHash: requestHash(home, "", asker.Session, "report=done", "agent="+c.hashed, "narrow")}); err != nil {
			t.Fatal(err)
		}
		before := len(kindEvents(t, x.env, event.SessionCreated))
		code, got, raw := send("k-old")
		if code >= 300 || got != old {
			t.Errorf("%s sent again: %d %s, want the session %s", c.path, code, raw, old)
			continue
		}
		if n := len(kindEvents(t, x.env, event.SessionCreated)); n != before {
			t.Errorf("%s sent again made %d sessions", c.path, n-before)
		}
		if c.path == "/api/v0/turns" {
			var st Started
			_ = json.Unmarshal([]byte(raw), &st)
			if sp := turnJob(t, x.env, st.Turn).Spec; string(sp.Workspace) != home || sp.Scratch != "" {
				t.Errorf("its turn runs in %+v, want the folder's workspace %s", sp, home)
			}
		}
	}
}
