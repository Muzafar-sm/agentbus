package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// A session in a scratch that a turn in an old copy opened still takes turns
// after Copy was retired. It is held to that copy's promise as before: it asks no
// agent with no box, nor does what is below it.
func TestWorkBelowAnOldCopyAsksNoUnboxedAgent(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	ref, m := e.folderRef(t, namedDir(t, "copied"))
	above := e.makeSession(t, e.copyWorkspace(t, ref, m))
	id := queue.NewID("")
	if _, _, err := e.store.Append(event.Event{ID: "sc_" + id, Kind: event.SessionCreated, Time: time.Now().UTC(), Session: id, Workspace: id,
		Origin: &event.Origin{Kind: event.OriginAsked, Session: above, Turn: "t_of_the_copy"}}); err != nil {
		t.Fatal(err)
	}
	tok := "tok_below"
	grants[tok] = asTurn(t, e, run.Grant{Session: id, Root: above, Depth: 1}, "Writer")
	for range 2 {
		before := leftNow(t, e)
		if code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Open","prompt":"hi","scratch":"asker"}`); code != http.StatusForbidden || !strings.Contains(raw, turnUnboxedRefused) {
			t.Errorf("%s asks an agent with no box: %d %s", tok, code, raw)
		}
		if now := leftNow(t, e); now != before {
			t.Errorf("the refused ask left %+v, was %+v", now, before)
		}
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"asker"}`)
		st := startedOf(t, code, raw)
		tok += "+"
		grants[tok] = run.Grant{Session: st.Session, Turn: st.Turn, Root: above, Depth: 2}
	}
}

// A timer that a turn in a scratch makes reaches what the turn does and no more:
// no folder, and no session of the person's.
func TestATimerOfAScratchTurnStaysInItsReach(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	ref, m := x.folderRef(t, namedDir(t, "own"))
	person := x.makeSession(t, x.makeWorkspace(t, ref, m, false))
	code, st, raw := postTurnBody(t, x.env, `{"agent":"Writer","prompt":"hi"}`)
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	key := turnJob(t, x.env, st.Turn).Spec.AgentKey
	timer := func(turn string) string {
		return `{"every":"1h","key":"` + key + `","turn":{"prompt":"hi",` + turn + `}}`
	}
	for _, turn := range []string{
		fmt.Sprintf(`"agent":"Writer","session":%q`, person),
		fmt.Sprintf(`"agent":"Writer","folder_ref":%q`, ref),
		fmt.Sprintf(`"agent":"Open","folder_ref":%q`, ref),
	} {
		if code, _, raw := x.register(t, "tok_"+st.Turn, timer(turn)); code != http.StatusForbidden {
			t.Errorf("%s: %d %s, want 403", turn, code, raw)
		}
	}
	if v := x.made(t, "tok_"+st.Turn, timer(`"agent":"Writer"`)); v.By == nil || v.By.Turn != st.Turn {
		t.Errorf("made by %+v", v.By)
	}
	if x.after(t, time.Hour) != 1 {
		t.Errorf("a timer in its reach did not start: %+v", x.skips(t))
	}
}

// A run that a turn in a scratch starts reaches what the turn does and no more,
// also once the turn has ended, which a run outlives. What it may start says who
// asked, and reports to the run and not to the turn.
func TestARunOfAScratchTurnStaysInItsReach(t *testing.T) {
	t.Parallel()
	x := newAutoEnv(t)
	x.add(t, askFile)
	ref, _ := x.folderRef(t, namedDir(t, "own"))
	code, st, raw := postTurnBody(t, x.env, `{"agent":"Writer","prompt":"hi"}`)
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	x.finish(t, turnJob(t, x.env, st.Turn), "", atWork)
	folderRunner(t, x.env) // its machine reports the folder
	tok := "tok_" + st.Turn
	// It is told of no folder it may not reach (namedFolder). The person's own key
	// reaches this one.
	unlisted := "no machine reports folder_ref " + ref
	refused := func(when string) {
		t.Helper()
		for _, in := range []string{
			`{"agent":"Writer","folder":"` + ref + `"}`,
			`{"agent":"Open","folder":"` + ref + `"}`,
		} {
			run := x.run(t, tok, "ask", `{"inputs":`+in+`}`)
			v := x.want(t, run, "failed", "failed")
			if len(x.stepJobs(t, run, "ask")) != 0 || !strings.Contains(v.Error, unlisted) {
				t.Errorf("%s, %s: %+v", when, in, v)
			}
		}
	}
	refused("while it works")
	x.want(t, x.run(t, token, "ask", `{"inputs":{"agent":"Writer","folder":"`+ref+`"}}`), "working", "working")
	ons := len(x.list(t))
	run := x.run(t, tok, "ask", `{"inputs":{"agent":"Writer"}}`)
	x.want(t, run, "working", "working")
	j := x.theTurn(t, run, "ask")
	if by, _, err := x.store.SessionOpening(j.Session); err != nil || by.Session != "" || by.MadeIn != st.Session {
		t.Errorf("opened below %q, made in %q, want below none, made in %q", by.Session, by.MadeIn, st.Session)
	}
	if j.Links.Chain == nil || j.Links.Chain.By != st.Turn {
		t.Errorf("the turn: %+v", j.Links)
	}
	if now := len(x.list(t)); now != ons {
		t.Errorf("%d ons, was %d: the step's turn reports to the caller", now, ons)
	}
	if code, raw := with(t, x.env, "tok_"+j.Turn, "POST", "/api/v0/turns", `{"agent":"Open","prompt":"hi","folder_ref":"`+ref+`"}`); code != http.StatusBadRequest || !strings.Contains(raw, unlisted) {
		t.Errorf("from the step's turn: %d %s", code, raw)
	}

	x.r.stopAt = func(point, _ string) bool { return point == pointStarted }
	late := x.run(t, tok, "ask", `{"inputs":{"agent":"Open","folder":"`+ref+`"}}`)
	if _, err := x.q.Cancel(queue.DefaultTeam, turnJob(t, x.env, st.Turn).ID); err != nil {
		t.Fatal(err)
	}
	x.restart(t, nil)
	x.want(t, late, "failed", "failed")
}
