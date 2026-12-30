package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// One call asks an agent: a turn's POST /api/v0/turns with an agent and a prompt
// does what its POST /api/v0/sessions and then POST /api/v0/turns do.

// askOneEnv is scratchEnv with a token of a turn in each place an asker works:
// tok_direct and tok_scratch.
func askOneEnv(t *testing.T) (*env, map[string]run.Grant) {
	t.Helper()
	e, grants := scratchEnv(t)
	e.q.ReadMadeWith(e.store.Made) // as control wires it (jobs.New)
	// Each asker's turn runs on a machine, as every turn that asks does, so a
	// scratch of its own, the default of an ask, opens there.
	var ra string
	give := func(tok, session string) {
		grants[tok] = asTurnOn(t, e, run.Grant{Session: session, Root: session}, "Writer", ra)
	}
	one, m := e.folderRef(t, namedDir(t, "one"))
	ra = folderRunner(t, e)
	give("tok_direct", e.makeSession(t, e.makeWorkspace(t, one, m, false)))
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	// The scratch's own first turn asks: a second would wait behind it.
	top := startedOf(t, code, raw)
	takenBy(t, e, ra, top.Turn)
	grants["tok_scratch"] = jobs.TurnGrant(turnJob(t, e, top.Turn))
	return e, grants
}

// asTurnOn is asTurn's grant, of a turn that runner has taken: that is what
// names its machine (queue.TurnMachine). The test starts it no further.
func asTurnOn(t *testing.T, e *env, g run.Grant, agent, runner string) run.Grant {
	t.Helper()
	ag, ok := e.api.cfg.Agents.Named(agent)
	if !ok {
		t.Fatalf("no agent %s", agent)
	}
	j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: ag.Harness, AgentID: ag.ID, AgentBox: "asker", Folder: "/x", Prompt: "asks",
		Session: ids.SessionID(g.Session)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	takenBy(t, e, runner, j.Turn)
	g.Turn, g.Acts = j.Turn, j.Spec.AgentKey
	return g
}

// takenBy has runner take queued jobs until it takes the one of turn.
func takenBy(t *testing.T, e *env, runner, turn string) {
	t.Helper()
	for {
		got, _, ok, err := e.q.Take(runner, time.Minute, queue.LaneInteractive)
		if err != nil || !ok {
			t.Fatalf("take: %v %v, before turn %s was taken", ok, err, turn)
		}
		if got.Turn == turn {
			return
		}
	}
}

// agentIDOf is the id of the saved agent named name.
func agentIDOf(t *testing.T, e *env, name string) ids.AgentID {
	t.Helper()
	ag, ok := e.api.cfg.Agents.Named(name)
	if !ok {
		t.Fatalf("no agent %s", name)
	}
	return ag.ID
}

// askTwo is an ask by the two calls: the first refusal, or the turn's answer.
func askTwo(t *testing.T, e *env, tok string, agent ids.AgentID, report string) (int, string) {
	t.Helper()
	code, raw := callAs(t, e, tok, "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"report":%q}`, agent, report))
	if code != http.StatusCreated {
		return code, raw
	}
	var made CreateSessionResponse
	if err := json.Unmarshal([]byte(raw), &made); err != nil {
		t.Fatal(err)
	}
	return callAs(t, e, tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"help"}`, made.Session, agent))
}

// asked is what an ask made, with what names only this ask left out.
type asked struct {
	Spec      queue.Spec
	Chain     queue.Chain
	Workspace event.Event // the workspace made for it, if any
	Created   event.Event
	Agent     ids.AgentID
	Report    string
	Ons       int
}

func askedOf(t *testing.T, e *env, raw string) asked {
	t.Helper()
	st := startedOf(t, http.StatusAccepted, raw)
	j := turnJob(t, e, st.Turn)
	out := asked{Spec: j.Spec, Chain: *j.Links.Chain}
	made := string(j.Spec.Workspace)
	mine := false
	recs, err := e.store.After(0, store.Filter{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	// The workspace's event is written before its session's.
	for _, r := range recs {
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		ev.ID, ev.Seq, ev.Time = "", 0, time.Time{}
		switch {
		case ev.Kind == event.WorkspaceCreated && ev.Workspace == made && ev.Origin != nil:
			mine, ev.Workspace = true, "new"
			out.Workspace = ev
		case ev.Kind == event.SessionCreated && ev.Session == st.Session:
			if mine {
				ev.Workspace = "new"
			}
			ev.Session = "asked"
			out.Created = ev
		}
	}
	if mine {
		out.Spec.Workspace = "new"
	}
	if string(out.Spec.Scratch) == st.Session {
		// A scratch of its own is named by its session.
		out.Spec.Scratch, out.Spec.Workspace, out.Created.Workspace = "asked", "asked", "asked"
	}
	out.Spec.Session, out.Spec.RecordSeq = "asked", 0
	if out.Agent, _, err = e.store.SessionAgent(ids.SessionID(st.Session)); err != nil {
		t.Fatal(err)
	}
	ons, err := e.q.ListOns(queue.DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	for _, on := range ons {
		if on.Filter.Session == st.Session {
			out.Report = on.Report + " to " + on.Session + " by " + on.Maker.Turn
			out.Ons++
		}
	}
	return out
}

// From every place an asker works, for an agent of each mode, one call makes what the two make, or is refused as they are.
func TestOneCallAsksAsTheTwoDo(t *testing.T) {
	t.Parallel()
	e, grants := askOneEnv(t)
	// Where each ask runs, as POST /api/v0/sessions has it: a scratch of its own.
	where := map[string]string{
		"tok_direct Writer": "scratch", "tok_direct Open": "scratch",
		"tok_scratch Writer": "scratch", "tok_scratch Open": "scratch",
	}
	for _, tok := range []string{"tok_direct", "tok_scratch"} {
		for _, name := range []string{"Writer", "Open"} {
			for _, report := range []string{"done", "every", "none"} {
				t.Run(tok+" "+name+" "+report, func(t *testing.T) {
					id := agentIDOf(t, e, name)
					twoCode, two := askTwo(t, e, tok, id, report)
					before := leftNow(t, e)
					code, one := callAs(t, e, tok, "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":%q,"prompt":"help","report":%q}`, id, report))
					if code != twoCode {
						t.Fatalf("one call: %d %s\nthe two: %d %s", code, one, twoCode, two)
					}
					want := where[tok+" "+name]
					if code != http.StatusAccepted {
						if want != "refused" {
							t.Fatalf("refused: %d %s", code, one)
						}
						if one != two {
							t.Errorf("one call is refused with %s, the two with %s", one, two)
						}
						if now := leftNow(t, e); now != before {
							t.Errorf("the refused call left %+v, was %+v", now, before)
						}
						return
					}
					a, b := askedOf(t, e, one), askedOf(t, e, two)
					aj, _ := json.MarshalIndent(a, "", " ")
					bj, _ := json.MarshalIndent(b, "", " ")
					if string(aj) != string(bj) {
						t.Errorf("one call made\n%s\nthe two made\n%s", aj, bj)
					}
					home, _, err := e.store.WorkspaceOf(ids.SessionID(grants[tok].Session))
					if err != nil {
						t.Fatal(err)
					}
					if own := a.Spec.Workspace == home; own != (want == "own") || (a.Spec.Scratch == "asked") != (want == "scratch") || a.Spec.Workspace == "new" {
						t.Errorf("it runs in %s (scratch %q), want %s (the asker's is %s)", a.Spec.Workspace, a.Spec.Scratch, want, home)
					}
					if want == "scratch" && a.Spec.Machine != e.fr.Machine() {
						t.Errorf("its scratch is on %q, want the asker's machine %s", a.Spec.Machine, e.fr.Machine())
					}
					if n := map[bool]int{true: 0, false: 1}[report == "none"]; a.Ons != n {
						t.Errorf("report %s made %d ons, want %d", report, a.Ons, n)
					}
				})
			}
		}
	}
}

// The same ask sent again with its key, at once or later, opens one session, in
// one workspace, with one on.
func TestOneCallAskSentTwiceOpensOneSession(t *testing.T) {
	t.Parallel()
	e, _ := askOneEnv(t)
	for _, tok := range []string{"tok_direct", "tok_scratch"} {
		before := leftNow(t, e)
		body := `{"agent":"Writer","prompt":"help","idempotency_key":"k-twice"}`
		var wg sync.WaitGroup
		got := make([]string, 4)
		for i := range got {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, _ := http.NewRequest("POST", e.srv.URL+"/api/v0/turns", strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("Authorization", "Bearer "+tok)
				resp, err := http.DefaultClient.Do(r)
				if err != nil {
					return
				}
				defer resp.Body.Close()
				var st Started
				if resp.StatusCode == http.StatusAccepted && json.NewDecoder(resp.Body).Decode(&st) == nil {
					got[i] = st.Session + " " + st.Turn
				}
			}()
		}
		wg.Wait()
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", body)
		last := startedOf(t, code, raw)
		for i, g := range got {
			if g != last.Session+" "+last.Turn {
				t.Errorf("%s: send %d answered %q, want %s %s", tok, i, g, last.Session, last.Turn)
			}
		}
		want := left{before.sessions + 1, before.workspaces, before.ons + 1}
		if now := leftNow(t, e); now != want || !last.Existing {
			t.Errorf("%s: five sends left %+v (existing %v), want %+v", tok, now, last.Existing, want)
		}
		if code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", strings.Replace(body, `"prompt"`, `"report":"every","prompt"`, 1)); code != http.StatusConflict {
			t.Errorf("%s: the key with another report: %d %s", tok, code, raw)
		}
	}
}

// A refused ask leaves no session, workspace or on, and its key unused: by the
// request's own checks, and by the queue's, which come after the plan.
func TestOneCallAskRefusedLeavesNothing(t *testing.T) {
	t.Parallel()
	e, grants := askOneEnv(t)
	scope := queue.Asked{Key: "k-no", Scope: "session/" + grants["tok_direct"].Session}
	refused := func(name, body string, want int, says string) {
		t.Helper()
		before := leftNow(t, e)
		if code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/turns", body); code != want || !strings.Contains(raw, says) {
			t.Errorf("%s: %d %s, want %d %q", name, code, raw, want, says)
		}
		leftNothingAs(t, e, name, before, scope)
	}
	refused("a report that is none", `{"agent":"Writer","prompt":"hi","report":"often","idempotency_key":"k-no"}`, http.StatusBadRequest, "report must be")
	refused("a session with report", `{"session":"`+grants["tok_direct"].Session+`","prompt":"hi","report":"done","idempotency_key":"k-no"}`, http.StatusBadRequest, "report is for a first turn")
	refused("no such agent", `{"agent":"Nobody","prompt":"hi","idempotency_key":"k-no"}`, http.StatusBadRequest, "not a saved agent")
	for i := 0; ; i++ {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "fill"}, queue.Links{}); err == queue.ErrFull {
			break
		} else if err != nil || i > queue.MaxQueued {
			t.Fatalf("filling the queue: %v after %d", err, i)
		}
	}
	refused("a full queue", `{"agent":"Writer","prompt":"hi","idempotency_key":"k-no"}`, http.StatusTooManyRequests, "too many turns")
}

// An ask needs what both calls ask of the turn's key: createSession, and
// startTurn on the agent. One that names a folder has needed startTurn alone
// since 0.7.1, and still does.
func TestOneCallAskNeedsWhatTheTwoNeed(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		forbid string
		folder int
	}{
		"createSession": {`{"action":"createSession"}`, http.StatusAccepted},
		"startTurn":     {`{"action":"startTurn","on":"Agent::Writer"}`, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := newJobsEnv(t)
			withAgents(t, e)
			jobTurnTokens(e)
			saveWorker(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct"}`)
			lead := saveWorker(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","policy":{"forbid":[`+c.forbid+`]}}`).ID
			ref, m := e.folderRef(t, namedDir(t, "held"))
			tok := "tok_" + startTurnOf(t, e, e.makeSession(t, e.makeWorkspace(t, ref, m, false)), lead)
			takenBy(t, e, folderRunner(t, e), strings.TrimPrefix(tok, "tok_")) // its machine is known
			before := leftNow(t, e)
			twoCode, two := askTwo(t, e, tok, agentIDOf(t, e, "Writer"), "done")
			if name == "startTurn" {
				before = leftNow(t, e) // the two leave a session with no turn
			}
			code, one := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"help"}`)
			if code != http.StatusForbidden || twoCode != code || one != two || !strings.Contains(one, name) {
				t.Errorf("one call: %d %s\nthe two: %d %s", code, one, twoCode, two)
			}
			if now := leftNow(t, e); now != before {
				t.Errorf("the refused ask left %+v, was %+v", now, before)
			}
			if code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Writer","folder":"held","prompt":"help"}`); code != c.folder {
				t.Errorf("an ask that names a folder: %d %s, want %d", code, raw, c.folder)
			}
		})
	}
}
