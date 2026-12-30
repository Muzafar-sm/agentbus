package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/queue"
)

// A harness's name with no agent is refused, and the refusal names the package
// that makes one. Added, the name runs it; removed, the name is refused as before;
// and added again it runs again.
func TestAHarnessNameNeedsAnAgent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	turn := func(agent string) (int, string) {
		t.Helper()
		return with(t, e, token, "POST", "/api/v0/turns", `{"agent":"`+agent+`","prompt":"hi"}`)
	}
	refused := func(what, agent string, code int, want string) {
		t.Helper()
		if got, raw := turn(agent); got != code || !strings.Contains(raw, want) {
			t.Errorf("%s: %d %s, want %d with %q", what, got, raw, code, want)
		}
	}
	refused("opencode with no agent", "opencode", http.StatusBadRequest, `The package opencode makes one: POST /api/v0/agents with {\"from\":{\"package\":\"opencode\"}}`)
	refused("OpenCode with no agent", "OpenCode", http.StatusBadRequest, `The package opencode makes one: POST /api/v0/agents with {\"from\":{\"package\":\"opencode\"}}`)
	refused("a name of nothing", "nobody", http.StatusBadRequest, `GET /api/v0/agents lists them"`)

	const gone = `The package opencode makes one: POST /api/v0/agents with {\"from\":{\"package\":\"opencode\"}}`
	for range 2 {
		code, raw := with(t, e, token, "POST", "/api/v0/agents", `{"from":{"package":"opencode"}}`)
		var made struct{ ID string }
		if code != http.StatusCreated || json.Unmarshal([]byte(raw), &made) != nil {
			t.Fatalf("add the package: %d %s", code, raw)
		}
		for _, name := range []string{"opencode", "OpenCode"} {
			if code, raw := turn(name); code != http.StatusAccepted {
				t.Errorf("a turn naming %s once it is added: %d %s", name, code, raw)
			}
		}
		if code, raw := with(t, e, token, "DELETE", "/api/v0/agents/"+made.ID, ""); code != http.StatusNoContent {
			t.Fatalf("remove it: %d %s", code, raw)
		}
		refused("opencode, removed", "opencode", http.StatusBadRequest, gone)
	}
}

// A session on a harness by its name, from before 0.7.6, takes no turn and says to
// start a new one, also once an agent has the name. A timer that names the harness is
// skipped as refused, with why, until an agent has the name; one in such a session is
// refused for good.
func TestWhatABareHarnessNameLeft(t *testing.T) {
	t.Parallel()
	x := newTimerEnv(t)
	old := x.newSession(t, t.TempDir(), false)
	made := x.made(t, token, `{"every":"1h","key":"test","turn":{"agent":"Writer","prompt":"look"}}`)
	inOld := x.made(t, token, `{"every":"1h","key":"test","turn":{"agent":"Writer","session":"`+old+`","prompt":"look"}}`)
	// As an older release left them.
	if _, err := x.store.SetSessionAgent(ids.SessionID(old), "opencode", "opencode", x.at); err != nil {
		t.Fatal(err)
	}
	timer := func(id string) queue.On {
		t.Helper()
		on, err := x.q.GetOn(queue.DefaultTeam, id)
		if err != nil {
			t.Fatal(err)
		}
		return on
	}
	start := func(id, agent string) string {
		t.Helper()
		on := timer(id)
		on.Timer.Turn = json.RawMessage(strings.Replace(string(on.Timer.Turn), "Writer", agent, 1))
		why, err := x.api.StartTimer(on, queue.Firing{On: id, Due: time.Unix(0, on.Due)})
		if err != nil && why == "" && !strings.Contains(err.Error(), "not due") {
			t.Fatal(err)
		}
		return why
	}
	if why := start(made.ID, "opencode"); !strings.Contains(why, "The package opencode makes one") {
		t.Errorf("a timer that names it: %q, want its package", why)
	}
	x.after(t, time.Hour)
	if l := x.skips(t); len(l) != 1 || l[0].On.ID != inOld.ID || l[0].On.Reason != queue.SkipRefused || l[0].Error != sessionAgentGone {
		t.Errorf("a timer in the old session: %+v, want one skip that says why", l)
	}
	if code, raw := with(t, x.env, token, "POST", "/api/v0/agents", `{"from":{"package":"opencode"}}`); code != http.StatusCreated {
		t.Fatalf("add the package: %d %s", code, raw)
	}
	for what, body := range map[string]string{"with no agent": `"prompt":"hi"`, "by the name": `"agent":"opencode","prompt":"hi"`} {
		if code, raw := with(t, x.env, token, "POST", "/api/v0/turns", `{"session":"`+old+`",`+body+`}`); code != http.StatusConflict || !strings.Contains(raw, sessionAgentGone) {
			t.Errorf("a turn in the old session %s: %d %s", what, code, raw)
		}
	}
}

// A command is no agent: none is saved on the shell or called by its name, no
// package makes one, and no list has it.
func TestAShellIsNoAgent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for what, c := range map[string]struct{ path, body, want string }{
		"an agent on it":       {"/api/v0/agents", `{"name":"Runs","harness":"shell","access":"none","mode":"direct"}`, "runs commands, and no agent is saved on it"},
		"an agent of its name": {"/api/v0/agents", `{"name":"Shell","harness":"claude","access":"subscription","mode":"direct"}`, "is a command's"},
	} {
		if code, raw := with(t, e, token, "POST", c.path, c.body); code != http.StatusBadRequest || !strings.Contains(raw, c.want) {
			t.Errorf("%s: %d %s, want 400 with %q", what, code, raw, c.want)
		}
	}
	_, raw := with(t, e, token, "POST", "/api/v0/packages/check", "package: sh\nkind: agent\nversion: 1\ntitle: Sh\ndescription: Runs.\nspec: {name: Sh, harness: shell, access: none}")
	if !strings.Contains(raw, `"valid":false`) || !strings.Contains(raw, "spec.harness") {
		t.Errorf("a package on it: %s, want spec.harness refused", raw)
	}
	if _, raw := with(t, e, token, "GET", "/api/v0/agents", ""); strings.Contains(raw, "shell") {
		t.Errorf("the agents list it: %s", raw)
	}
	if code, raw := with(t, e, token, "POST", "/api/v0/turns", `{"command":"ls"}`); code != http.StatusAccepted {
		t.Errorf("a command: %d %s", code, raw)
	}
}

// commandCaller is a turn that works in place (direct or scratch) on a new
// agent whose key has policy, with its start on the record saying limit of its
// commands ("" for none). It answers the turn's job; its token is tok_<turn>.
func commandCaller(t *testing.T, e *env, place, policy, limit string) queue.Job {
	t.Helper()
	ag := saveAgentBody(t, e, `{"name":"`+fmt.Sprint(place, len(limit), len(policy))+`","harness":"claude","access":"subscription","mode":"direct"`+policy+`}`)
	var turn string
	if place == "scratch" {
		code, _, raw := postTurnBody(t, e, `{"agent":"`+string(ag)+`","prompt":"hi"}`)
		turn = startedOf(t, code, raw).Turn
	} else {
		turn = startTurnOf(t, e, e.newSession(t, t.TempDir(), false), ag)
	}
	j := turnJob(t, e, turn)
	if _, _, err := e.store.Append(event.Event{ID: "ts_" + turn, Kind: event.TurnStarted, Session: j.Session, Turn: turn, Time: time.Now().UTC(),
		CommandsRun: limit == "", CommandLimit: limit}); err != nil {
		t.Fatal(err)
	}
	return j
}

// A command is one call with no agent. From a turn it runs where that turn works:
// a new session in the same workspace, or the same scratch, with no workspace
// made, behind the turn that asked, on that turn's key. The same key sent twice
// makes one, and its end is watched for the asking session.
func TestACommandRunsWhereItsCallerWorks(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	for _, place := range []string{"direct", "scratch"} {
		asker := commandCaller(t, e, place, "", "")
		tok, before := "tok_"+asker.Turn, leftNow(t, e)
		const body = `{"command":"make gate","idempotency_key":"k-1"}`
		code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", body)
		st := startedOf(t, code, raw)
		if st.State != queue.TurnSubmitted || st.Ahead != 1 {
			t.Errorf("%s: %s, want it to wait for the one turn that asked", place, raw)
		}
		code, raw = callAs(t, e, tok, "POST", "/api/v0/turns", body)
		if again := startedOf(t, code, raw); again.Turn != st.Turn || !again.Existing {
			t.Errorf("%s: sent again: %s, want turn %s", place, raw, st.Turn)
		}
		if code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", strings.Replace(body, "gate", "test", 1)); code != http.StatusConflict {
			t.Errorf("%s: the key with another line: %d %s", place, code, raw)
		}
		if now := leftNow(t, e); now != (left{before.sessions + 1, before.workspaces, before.ons + 1}) {
			t.Errorf("%s: left %+v, was %+v: want one session, no workspace and one on more", place, now, before)
		}
		j := turnJob(t, e, st.Turn)
		if s := j.Spec; s.Workspace != asker.Spec.Workspace || s.Scratch != asker.Spec.Scratch || s.Fork != nil ||
			s.Harness != harness.Shell || s.AgentID != "" || s.Prompt != "make gate" || s.AgentKey == "" || s.AgentKey != asker.Spec.AgentKey || s.TimeLimit != DefaultCommandMinutes*60 {
			t.Errorf("%s: the job %+v\nits asker's %+v", place, s, asker.Spec)
		}
		if j.Session == asker.Session || j.Links.Chain == nil || j.Links.Chain.By != asker.Turn {
			t.Errorf("%s: session %s, links %+v", place, j.Session, j.Links)
		}
	}
}

// A turn's command never names where it runs, in either form: not a session, its
// own or an empty one it opened on another folder, nor a folder. Nothing is left,
// and the key is unused: the same key then runs the command where the turn works.
// A request of the key that made a command gets that command, whatever it named.
func TestATurnNeverPlacesItsCommand(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	asker := commandCaller(t, e, "direct", "", "")
	tok := "tok_" + asker.Turn
	elsewhere := e.newSession(t, t.TempDir(), false)
	for _, form := range []string{`"command":"ls"`, `"agent":"shell","prompt":"ls"`} {
		for _, place := range []string{`"session":"` + elsewhere + `"`, `"session":"` + asker.Session + `"`, `"session":""`, `"folder":"held"`,
			`"folder_ref":"fld_0123456789abcdef"`, `"folder":"held","on":"box"`, `"on":"box"`} {
			before := leftNow(t, e)
			code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{`+form+`,`+place+`,"idempotency_key":"k-1"}`)
			if want := commandElsewhere; code != http.StatusBadRequest || !strings.Contains(raw, want) && !strings.Contains(raw, commandNoFolder) {
				t.Errorf("%s with %s: %d %s, want 400", form, place, code, raw)
			}
			if now := leftNow(t, e); now != before {
				t.Errorf("%s with %s: left %+v, was %+v", form, place, now, before)
			}
		}
	}
	code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"shell","prompt":"ls","idempotency_key":"k-1"}`)
	st := startedOf(t, code, raw)
	if j := turnJob(t, e, st.Turn); j.Spec.Workspace != asker.Spec.Workspace {
		t.Errorf("it runs in %s, want its caller's %s", j.Spec.Workspace, asker.Spec.Workspace)
	}
	if code, raw := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"shell","prompt":"ls","session":"`+elsewhere+`","idempotency_key":"k-1"}`); code != http.StatusConflict {
		t.Errorf("the key with a session: %d %s, want 409", code, raw)
	}
}

// What refused a command still does, and leaves nothing: a key's line, and a turn
// that may do less than the command would. A person's is a turn of the session
// they name.
func TestACommandRefused(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	const line = `{"command":"ls","idempotency_key":"k"}`
	held := commandCaller(t, e, "direct", `,"policy":{"forbid":[{"action":"runCommand"}]}`, "")
	narrow := commandCaller(t, e, "direct", "", "your turn runs read-only")
	for name, c := range map[string]struct {
		who, body string
		code      int
		want      string
	}{
		"a line of the key":    {"tok_" + held.Turn, line, http.StatusForbidden, "runCommand"},
		"a turn that reads":    {"tok_" + narrow.Turn, line, http.StatusForbidden, commandBeyondTurn + "your turn runs read-only"},
		"with a prompt":        {token, `{"command":"ls","prompt":"hi"}`, http.StatusBadRequest, commandAlone},
		"with an agent":        {token, `{"command":"ls","agent":"claude"}`, http.StatusBadRequest, commandAlone},
		"with a model":         {token, `{"command":"ls","model":"haiku"}`, http.StatusBadRequest, commandAlone},
		"with a folder":        {token, `{"command":"ls","folder":"held"}`, http.StatusBadRequest, commandNoFolder},
		"empty":                {token, `{"command":" "}`, http.StatusBadRequest, commandBadLine},
		"empty with an agent":  {token, `{"command":"","agent":"claude","prompt":"hi"}`, http.StatusBadRequest, commandAlone},
		"a NUL byte":           {token, `{"command":"a\u0000b"}`, http.StatusBadRequest, commandBadLine},
		"too long":             {token, `{"command":"` + strings.Repeat("x", MaxCommandLine+1) + `"}`, http.StatusBadRequest, commandBadLine},
		"over the time limit":  {token, `{"command":"ls","timeout_minutes":241}`, http.StatusBadRequest, commandBadTimeout},
		"in no session at all": {token, `{"command":"ls","session":""}`, http.StatusBadRequest, "session is required"},
	} {
		before := leftNow(t, e)
		code, raw := callAs(t, e, c.who, "POST", "/api/v0/turns", c.body)
		var said Error
		if json.Unmarshal([]byte(raw), &said) != nil || code != c.code || !strings.Contains(said.Error+said.Rule, c.want) {
			t.Errorf("%s: %d %s, want %d %q", name, code, raw, c.code, c.want)
		}
		if now := leftNow(t, e); now != before {
			t.Errorf("%s: left %+v, was %+v", name, now, before)
		}
	}
	code, raw := callAs(t, e, token, "POST", "/api/v0/turns", `{"session":"`+held.Session+`","command":"ls"}`)
	st := startedOf(t, code, raw)
	if j := turnJob(t, e, st.Turn); st.Session != held.Session || j.Spec.Harness != harness.Shell || j.Spec.Workspace != held.Spec.Workspace {
		t.Errorf("the person's: %s, job %+v", raw, j.Spec)
	}
	if ag, _, err := e.store.SessionAgent(ids.SessionID(held.Session)); err != nil || ag == harness.Shell {
		t.Errorf("the person's line made the session's agent %q (%v)", ag, err)
	}
}

// What the tool's text says of the time limit is the route's.
func TestRunCommandsTextIsTheRoutes(t *testing.T) {
	t.Parallel()
	p, _ := builtIns(t).Get(packages.KindTool, "run_command")
	in := p.Inputs.Properties["timeout_minutes"]
	if *in.Maximum != MaxCommandMinutes || *in.Minimum != 1 || !strings.Contains(in.Description, "Absent: 30.") || DefaultCommandMinutes != 30 {
		t.Errorf("run_command's limit: %+v", in)
	}
}
