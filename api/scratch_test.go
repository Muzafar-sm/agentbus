package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// scratchEnv is a jobs env with an agent in the box and one that asks for no box,
// and the token of a turn in a folder (tok_direct).
func scratchEnv(t *testing.T) (e *env, grants map[string]run.Grant) {
	t.Helper()
	e = newJobsEnv(t)
	withAgents(t, e)
	grants = map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	saveWorker(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct"}`)
	saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Open","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	held, m := e.folderRef(t, namedDir(t, "held"))
	s := e.makeSession(t, e.makeWorkspace(t, held, m, false))
	grants["tok_direct"] = asTurn(t, e, run.Grant{Session: s, Root: s}, "Writer")
	return e, grants
}

func startedOf(t *testing.T, code int, raw string) Started {
	t.Helper()
	var st Started
	if code != http.StatusAccepted || json.Unmarshal([]byte(raw), &st) != nil || st.Session == "" || st.Turn == "" {
		t.Fatalf("start: %d %s", code, raw)
	}
	return st
}

// An agent and a prompt start work: one call, no workspace, no folder and no
// machine. The session goes on by its id, and its key answers a retry.
func TestAFirstTurnNeedsOnlyAnAgentAndAPrompt(t *testing.T) {
	t.Parallel()
	e, _ := scratchEnv(t)
	before := leftNow(t, e)
	body := `{"agent":"Writer","prompt":"hi","idempotency_key":"k1"}`
	code, _, raw := postTurnBody(t, e, body)
	st := startedOf(t, code, raw)
	j := turnJob(t, e, st.Turn)
	if s := j.Spec; string(s.Scratch) != st.Session || string(s.Workspace) != st.Session || s.FolderRef != "" || s.Folder != "" || s.Machine != "" || s.Isolate || s.Wall != queue.WallCopy {
		t.Fatalf("the job's place: %+v", s)
	}
	if now := leftNow(t, e); now.workspaces != before.workspaces || now.sessions != before.sessions+1 {
		t.Fatalf("made %d workspaces and %d sessions, want none and one", now.workspaces-before.workspaces, now.sessions-before.sessions)
	}
	code, again, raw := postTurnBody(t, e, body)
	if code != http.StatusAccepted || again.Turn != st.Turn || !again.Existing {
		t.Fatalf("the same request again: %d %s", code, raw)
	}
	code, next, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"prompt":"more"}`, st.Session))
	if code != http.StatusAccepted || string(turnJob(t, e, next.Turn).Spec.Scratch) != st.Session {
		t.Fatalf("a later turn: %d %s", code, raw)
	}
	if owner, ok, err := e.store.ScratchOf(ids.SessionID(st.Session)); err != nil || !ok || string(owner) != st.Session {
		t.Fatalf("the record's place: %q %v %v", owner, ok, err)
	}
}

// The session's row, in the list and alone, says its runner once its first turn
// started, and no workspace, mode or copy.
func TestARowWithNoFolder(t *testing.T) {
	t.Parallel()
	e, _ := scratchEnv(t)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	st := startedOf(t, code, raw)
	rows := func(runner string) {
		t.Helper()
		var list struct{ Sessions []map[string]any }
		var one struct{ Session map[string]any }
		_, raw := do(t, e.req(t, "GET", "/api/v0/sessions", nil))
		if err := json.Unmarshal([]byte(raw), &list); err != nil {
			t.Fatal(err)
		}
		_, raw = do(t, e.req(t, "GET", "/api/v0/sessions/"+st.Session, nil))
		if err := json.Unmarshal([]byte(raw), &one); err != nil {
			t.Fatal(err)
		}
		found := []map[string]any{one.Session}
		for _, s := range list.Sessions {
			if s["id"] == st.Session {
				found = append(found, s)
			}
		}
		if len(found) != 2 {
			t.Fatalf("the list does not show the session: %v", list.Sessions)
		}
		for _, s := range found {
			got, _ := s["runner"].(string)
			if s["workspace"] != nil || s["mode"] != nil || s["copy"] != nil || s["sandbox"] != nil || got != runner {
				t.Errorf("the row, want runner %q: %v", runner, s)
			}
		}
	}
	rows("")
	const machine = "con_00000000000000aa"
	q := e.api.cfg.Queue
	r, err := q.RegisterRunner(queue.DefaultTeam, "one", nil, queue.HashToken("tok_scratch_row"), &queue.Capabilities{Machine: machine, Scratch: true,
		Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}})
	if err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := q.Take(r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || j.Turn != st.Turn {
		t.Fatalf("take: %+v %v", j, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	rows(machine)
}

// What is missing is named, and nothing is made.
func TestAFirstTurnRefused(t *testing.T) {
	t.Parallel()
	e, _ := scratchEnv(t)
	before := leftNow(t, e)
	for body, want := range map[string]string{
		`{"prompt":"hi"}`:                               turnNoAgent,
		`{"agent":"Nobody","prompt":"hi"}`:              "not a saved agent",
		`{"agent":"Writer","prompt":""}`:                "prompt must be",
		`{"agent":"Writer","prompt":"hi","on":"here"}`:  turnOnAlone,
		`{"agent":"Writer","prompt":"hi","session":""}`: "session is required",
	} {
		if code, _, raw := postTurnBody(t, e, body); code != http.StatusBadRequest || !strings.Contains(raw, want) {
			t.Errorf("%s: %d %s, want 400 %q", body, code, raw, want)
		}
	}
	if now := leftNow(t, e); now != before {
		t.Errorf("a refused turn left %+v, was %+v", now, before)
	}
}

// A session opened by asking from one with no folder with scratch asker shares
// its scratch, by the one call and by ask_agent's two.
func TestAskedFromScratchSharesIt(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	top := startedOf(t, code, raw)
	grants["tok_scratch"] = asTurn(t, e, run.Grant{Session: top.Session, Root: top.Session}, "Writer")

	place := func(tok, body string) (Started, queue.Spec) {
		t.Helper()
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", body)
		st := startedOf(t, code, raw)
		return st, turnJob(t, e, st.Turn).Spec
	}
	child, sp := place("tok_scratch", `{"agent":"Writer","prompt":"help","scratch":"asker"}`)
	if child.Session == top.Session || string(sp.Scratch) != top.Session || string(sp.Workspace) != top.Session {
		t.Fatalf("a child by one call: %+v", sp)
	}
	writer := turnJob(t, e, top.Turn).Spec.AgentID
	code, raw = callAs(t, e, "tok_scratch", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"asker"}`, writer))
	var made CreateSessionResponse
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil {
		t.Fatalf("ask_agent's session: %d %s", code, raw)
	}
	if made.Workspace != "" {
		t.Errorf("ask_agent's session names a workspace, %q", made.Workspace)
	}
	if _, sp = place("tok_scratch", fmt.Sprintf(`{"session":%q,"agent":"Writer","prompt":"help"}`, made.Session)); string(sp.Scratch) != top.Session {
		t.Fatalf("a child by ask_agent: %+v", sp)
	}
	grants["tok_child"] = run.Grant{Session: child.Session, Turn: child.Turn, Root: top.Session, Depth: 1}
	if _, sp = place("tok_child", `{"agent":"Writer","prompt":"deeper","scratch":"asker"}`); string(sp.Scratch) != top.Session {
		t.Fatalf("a child's child: %+v", sp)
	}
	// The session above it is the person's, in scratch too.
	if code, raw := callAs(t, e, "tok_child", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"prompt":"up"}`, top.Session)); code != http.StatusForbidden {
		t.Errorf("a turn to its asker: %d %s", code, raw)
	}
}

// A asks B. What B opens for A belongs to A's key too, so A goes on with it. What B
// opens as it answers the person, in that same session, is the person's and B's: A
// does not send there, though it is below A's session.
func TestWhatAnAskedAgentOpensForThePerson(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	grants["tok_direct"] = asTurnOn(t, e, grants["tok_direct"], "Writer", folderRunner(t, e))
	code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/turns", `{"agent":"Open","prompt":"for A"}`)
	b := startedOf(t, code, raw)
	code, person, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"prompt":"for me"}`, b.Session))
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, raw)
	}
	for turn, want := range map[string]int{b.Turn: http.StatusAccepted, person.Turn: http.StatusForbidden} {
		grants["tok_b"] = jobs.TurnGrant(turnJob(t, e, turn))
		code, raw := callAs(t, e, "tok_b", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"dig","scratch":"asker"}`)
		c := startedOf(t, code, raw)
		if code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"prompt":"more"}`, c.Session)); code != want {
			t.Errorf("asked by A %v: A sends there: %d %s, want %d", turn == b.Turn, code, raw, want)
		}
	}
}

// No route takes or gives a scratch as a workspace.
func TestAScratchIsNoWorkspace(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	st := startedOf(t, code, raw)
	grants["tok_scratch"] = run.Grant{Session: st.Session, Turn: st.Turn, Root: st.Session}
	resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(fmt.Sprintf(`{"workspace":%q}`, st.Session))))
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a session in it by its id: %d %s", resp.StatusCode, raw)
	}
}
