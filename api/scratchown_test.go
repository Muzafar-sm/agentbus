package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// Two machines the tests of scratch own put turns on.
const (
	machineA = "con_00000000000000a1"
	machineB = "con_00000000000000b2"
)

// runnerOf registers a runner on machine that makes scratch folders and builds
// the copy wall, and answers its id.
func runnerOf(t *testing.T, e *env, machine string) string {
	t.Helper()
	r, err := e.q.RegisterRunner(queue.DefaultTeam, "r-"+machine, nil, queue.HashToken("tok_runner_"+machine), &queue.Capabilities{Machine: machine, Scratch: true,
		Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}})
	if err != nil {
		t.Fatal(err)
	}
	return r.ID
}

// folderRunner makes the runner row of the env's folder machine one that makes
// scratch folders and builds the copy wall, with its folders, and answers its id.
func folderRunner(t *testing.T, e *env) string {
	t.Helper()
	c := &queue.Capabilities{Machine: e.fr.Machine(), Scratch: true,
		Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}}
	for _, f := range e.fr.List(queue.MaxFolders) {
		c.Folders = append(c.Folders, queue.FolderInfo{Ref: f.Ref, Name: f.Name})
	}
	e.gen++
	if _, err := e.q.RunnerBeat(e.reporter, queue.Beat{Generation: e.gen, Report: c, Probed: true}); err != nil {
		t.Fatal(err)
	}
	return e.reporter
}

// startedOn has machine's runner take and start queued jobs until it starts the
// one of turn: the turn then runs on machine, as queue.TurnMachine reads it.
func startedOn(t *testing.T, e *env, runner, turn string) {
	t.Helper()
	startedIn(t, e, runner, turn, queue.LaneInteractive)
}

// startedIn is startedOn for a turn of lane.
func startedIn(t *testing.T, e *env, runner, turn string, lane queue.Lane) {
	t.Helper()
	for {
		j, a, ok, err := e.q.Take(runner, time.Minute, lane)
		if err != nil || !ok {
			t.Fatalf("take: %v %v, before turn %s started", ok, err, turn)
		}
		if _, _, err := e.q.Start(runner, a.ID, a.Number, time.Minute); err != nil {
			t.Fatal(err)
		}
		if j.Turn == turn {
			return
		}
	}
}

// turnOn is g as the grant of a turn of agent in g's session, queued as the
// person's and running on runner's machine now.
func turnOn(t *testing.T, e *env, g run.Grant, agent, runner string) run.Grant {
	t.Helper()
	code, _, raw := postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":"asks"}`, g.Session, agent))
	j := turnJob(t, e, startedOf(t, code, raw).Turn)
	startedOn(t, e, runner, j.Turn)
	g.Turn, g.Acts = j.Turn, j.Spec.AgentKey
	return g
}

// sessionMachine is the machine session's session.created names.
func sessionMachine(t *testing.T, e *env, session string) string {
	t.Helper()
	for _, ev := range kindEvents(t, e, event.SessionCreated) {
		if ev.Session == session {
			return ev.Machine
		}
	}
	t.Fatalf("no session.created of %s", session)
	return ""
}

// A turn's scratch own is a new scratch of the new session's own, on the asking
// turn's machine, named as the session is made: its first turn's job and every
// later one name that machine, by the one call and by ask_agent's two. A turn
// that works in the folder as it is may send it to another machine.
func TestScratchOwnOpensOnTheAskersMachine(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	ra, rb := runnerOf(t, e, machineA), runnerOf(t, e, machineB)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	top := startedOf(t, code, raw)
	startedOn(t, e, ra, top.Turn)
	grants["tok_top"] = jobs.TurnGrant(turnJob(t, e, top.Turn))

	code, raw = callAs(t, e, "tok_top", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"alone","scratch":"own"}`)
	own := startedOf(t, code, raw)
	sp := turnJob(t, e, own.Turn).Spec
	if own.Session == top.Session || string(sp.Scratch) != own.Session || string(sp.Workspace) != own.Session || sp.Machine != machineA || sp.FolderRef != "" {
		t.Fatalf("scratch own by one call: %+v, want a scratch of %s on %s", sp, own.Session, machineA)
	}
	if m := sessionMachine(t, e, own.Session); m != machineA {
		t.Errorf("its session.created names machine %q, want %q", m, machineA)
	}
	code, raw = callAs(t, e, "tok_top", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"prompt":"more"}`, own.Session))
	if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; string(sp.Scratch) != own.Session || sp.Machine != machineA {
		t.Errorf("its next turn: %+v", sp)
	}

	writer := turnJob(t, e, top.Turn).Spec.AgentID
	code, raw = callAs(t, e, "tok_top", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"own"}`, writer))
	var made CreateSessionResponse
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil || made.Workspace != "" || made.Session == top.Session {
		t.Fatalf("scratch own by ask_agent's session: %d %s", code, raw)
	}
	code, raw = callAs(t, e, "tok_top", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"agent":"Writer","prompt":"go"}`, made.Session))
	if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; string(sp.Scratch) != made.Session || sp.Machine != machineA {
		t.Errorf("its first turn: %+v", sp)
	}
	// A session asked from it with scratch asker shares it, on its machine.
	grants["tok_own"] = run.Grant{Session: own.Session, Turn: own.Turn, Root: top.Session, Depth: 1}
	code, raw = callAs(t, e, "tok_own", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"help","scratch":"asker"}`)
	if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; string(sp.Scratch) != own.Session || sp.Machine != machineA {
		t.Errorf("asked from it: %+v", sp)
	}

	// From the folder as it is, on: sends it elsewhere, by its name or its id.
	ref, m := e.folderRef(t, namedDir(t, "open"))
	d := turnOn(t, e, run.Grant{Session: e.makeSession(t, e.makeWorkspace(t, ref, m, false))}, "Open", folderRunner(t, e))
	d.Root = d.Session
	grants["tok_direct"] = d
	for _, on := range []string{machineB, "r-" + machineB} {
		code, raw = callAs(t, e, "tok_direct", "POST", "/api/v0/turns", fmt.Sprintf(`{"agent":"Writer","prompt":"there","scratch":"own","on":%q}`, on))
		if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; sp.Scratch == "" || sp.Machine != machineB {
			t.Errorf("on %s: %+v", on, sp)
		}
	}
	code, raw = callAs(t, e, "tok_direct", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"own","machine":%q}`, writer, machineB))
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil || sessionMachine(t, e, made.Session) != machineB {
		t.Errorf("machine on POST /api/v0/sessions: %d %s", code, raw)
	}
	_ = rb
}

// A key's scratch own is today's scratch of its own: on the machine that takes its
// first turn, with no machine named. With machine it is on that machine.
func TestScratchOwnOfAKey(t *testing.T) {
	t.Parallel()
	e, _ := scratchEnv(t)
	runnerOf(t, e, machineB)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi","scratch":"own"}`)
	st := startedOf(t, code, raw)
	if sp := turnJob(t, e, st.Turn).Spec; string(sp.Scratch) != st.Session || sp.Machine != "" {
		t.Errorf("a key's scratch own: %+v, want today's scratch, on no machine yet", sp)
	}
	code, _, raw = postTurnBody(t, e, fmt.Sprintf(`{"agent":"Writer","prompt":"hi","scratch":"own","on":%q}`, machineB))
	st = startedOf(t, code, raw)
	if sp := turnJob(t, e, st.Turn).Spec; string(sp.Scratch) != st.Session || sp.Machine != machineB {
		t.Errorf("a key's scratch own on %s: %+v", machineB, sp)
	}
}

// scratch asker is the asker's scratch, as with scratch left out; there is none to
// share for an API key, or for a turn that works in a folder.
func TestScratchAsker(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	top := startedOf(t, code, raw)
	grants["tok_top"] = run.Grant{Session: top.Session, Turn: top.Turn, Root: top.Session}
	code, raw = callAs(t, e, "tok_top", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"help","scratch":"asker"}`)
	if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; string(sp.Scratch) != top.Session || sp.Machine != "" {
		t.Errorf("scratch asker: %+v, want the asker's scratch", sp)
	}
	before := leftNow(t, e)
	if code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi","scratch":"asker"}`); code != http.StatusBadRequest || !strings.Contains(raw, scratchNoAsker) {
		t.Errorf("an API key's scratch asker: %d %s", code, raw)
	}
	if code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"asker"}`); code != http.StatusConflict || !strings.Contains(raw, scratchAskerFolder) {
		t.Errorf("scratch asker from a folder: %d %s", code, raw)
	}
	if now := leftNow(t, e); now != before {
		t.Errorf("a refused scratch asker left %+v, was %+v", now, before)
	}
}

// What scratch is refused with, by both routes, and nothing is made.
func TestScratchRefused(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	runnerOf(t, e, machineA)
	runnerOf(t, e, machineB)
	grants["tok_on"] = turnOn(t, e, grants["tok_direct"], "Writer", folderRunner(t, e))
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi"}`)
	top := startedOf(t, code, raw)
	grants["tok_waits"] = run.Grant{Session: top.Session, Turn: top.Turn, Root: top.Session}
	writer := turnJob(t, e, top.Turn).Spec.AgentID
	ws, _, err := e.store.WorkspaceOf(ids.SessionID(grants["tok_direct"].Session))
	if err != nil {
		t.Fatal(err)
	}
	before := leftNow(t, e)
	for _, c := range []struct {
		tok, path, body string
		code            int
		want            string
	}{
		{"", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"mine"}`, 400, scratchBad},
		{"", "/api/v0/turns", fmt.Sprintf(`{"agent":"Writer","prompt":"hi","scratch":"own","session":%q}`, top.Session), 400, scratchBeside},
		{"", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"own","session":""}`, 400, scratchBeside},
		{"", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"own","folder":"held"}`, 400, scratchBeside},
		{"", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"own","on":"nowhere"}`, 400, "no machine has the name or id"},
		{"", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"asker","on":"nowhere"}`, 400, turnOnNoScratch},
		{"", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"own","workspace":%q}`, writer, ws), 400, scratchBeside},
		{"", "/api/v0/sessions", `{"scratch":"own"}`, 400, scratchNoAgent},
		{"", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"asker","machine":%q}`, writer, machineA), 400, "machine goes with"},
		{"", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"own","machine":"con_00000000000000ff"}`, writer), 400, scratchNoSuchMachine},
		{"", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"scratch":"own","machine":"here"}`, writer), 400, "machine must be"},
		// A turn no runner has taken has no machine to put it on.
		{"tok_waits", "/api/v0/turns", `{"agent":"Writer","prompt":"hi","scratch":"own"}`, 409, scratchNoMachine},
		// A turn's command runs where the turn works.
		{"tok_on", "/api/v0/turns", `{"command":"true","scratch":"own"}`, 400, commandElsewhere},
	} {
		var code int
		var raw string
		if c.tok == "" {
			var resp *http.Response
			resp, raw = do(t, e.req(t, "POST", c.path, strings.NewReader(c.body)))
			code = resp.StatusCode
		} else {
			code, raw = callAs(t, e, c.tok, "POST", c.path, c.body)
		}
		if code != c.code || !strings.Contains(raw, c.want) {
			t.Errorf("%s %s %s: %d %s, want %d %q", c.tok, c.path, c.body, code, raw, c.code, c.want)
		}
	}
	if now := leftNow(t, e); now != before {
		t.Errorf("a refused scratch left %+v, was %+v", now, before)
	}
}
