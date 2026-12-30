package jobs

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// Control decides which login a plan turn runs on, and pins it on the
// attempt (home_login). #852: a plan turn of an agent whose home is its own
// runs on the home's login or not at all, whatever the machine's own login
// says and whichever its tool. Its runner's report (logins) reads that home
// signed out: the turn is refused with a sentence that names the machine and
// the line that signs it in. Read signed in or unknown, or with no row of
// its own yet, the turn goes to the runner on the home's login, which starts
// the tool only in a home that holds one. An agent with home person is
// judged by the machine's login alone.
func TestPlanTurnOnTheHomesOwnLogin(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	notSignedIn := func(label, line string) string {
		return label + " uses a login of this agent's own home on r, and it isn't signed in there. Sign it in, give this agent a key," +
			" or, to use your own login, create another agent with home person and start a new session with it." +
			" If you have just signed it in, send again in a minute. To sign it in, run this on r as you: " + line
	}
	for _, c := range []struct {
		name   string
		home   string
		logs   []queue.HomeLogin
		want   string
		onHome bool
	}{
		{"home yes", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginYes}}, "", true},
		{"home no", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginNo, Home: "/r/a",
			Line: "CLAUDE_CONFIG_DIR=/r/a/.claude claude auth login"}},
			notSignedIn("Claude Code", "CLAUDE_CONFIG_DIR=/r/a/.claude claude auth login"), true},
		{"home not looked at yet", queue.HomeAgent, nil, "", true},
		{"home unknown", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginUnknown}}, "", true},
		{"another agent's home", queue.HomeAgent, []queue.HomeLogin{{Agent: "a_fedcba9876543210", Harness: "claude", Login: harness.LoginNo}}, "", true},
		{"home person", "", []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginYes}},
			"Claude Code isn't logged in on r. Run `claude auth login` there, or give this agent a key.", false},
		// The machine is signed in to codex and agy: their agents' homes
		// are not.
		{"codex, not probed", queue.HomeAgent, nil, "", true},
		{"codex, no", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "codex", Login: harness.LoginNo, Home: "/r/a", Line: "CODEX_HOME=/r/a/.codex codex login"}},
			notSignedIn("Codex", "CODEX_HOME=/r/a/.codex codex login"), true},
		{"codex, home person", "", nil, "", false},
		// Round 1, P2: a home with a login of its own read no ends the turn,
		// naming its sign-in line; read unknown, it starts on the home's login.
		{"own, no", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginNo, Own: true,
			Home: "/r/a", Line: "CLAUDE_CONFIG_DIR=/r/a/.claude claude auth login"}},
			"Claude Code is signed out in this agent's own home on r. Sign it in again, or, to use your own login there, create another agent with home person and start a new session with it." +
				" If you have just signed it in, send again in a minute. To sign it in, run this on r as you: CLAUDE_CONFIG_DIR=/r/a/.claude claude auth login", true},
		{"own, unknown", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginUnknown, Own: true}}, "", true},
		{"agy, not probed", queue.HomeAgent, nil, "", true},
		{"agy, unknown", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "agy", Login: harness.LoginUnknown}}, "", true},
		{"agy, yes", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "agy", Login: harness.LoginYes}}, "", true},
		{"agy, no", queue.HomeAgent, []queue.HomeLogin{{Agent: agent, Harness: "agy", Login: harness.LoginNo, Home: "/r/a", Line: "env -u SSH_TTY HOME=/r/a agy"}},
			notSignedIn("Antigravity", "env -u SSH_TTY HOME=/r/a agy"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, q := newServerQ(t)
			e := enroll(t, srv, 1)
			body, _ := json.Marshal(RunnerBeat{Protocol: ProtocolVersion, Capacity: 1, Probed: true, HomesProbed: true, Generation: 1,
				Capabilities: &queue.Capabilities{OS: "linux", Machine: testConnector, Logins: c.logs,
					CLIs: []harness.Report{{Name: "claude", Installed: true, Login: harness.LoginNo}, {Name: "codex", Installed: true, Login: harness.LoginYes}, {Name: "agy", Installed: true, Login: harness.LoginYes}}}})
			if code, b := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat", string(body)); code != 200 {
				t.Fatalf("report: %d %s", code, b)
			}
			tool := "claude"
			for _, other := range []string{"codex", "agy"} {
				if strings.HasPrefix(c.name, other) {
					tool = other
				}
			}
			makeJob(t, q, queue.Spec{Harness: tool, AgentID: agent, AgentBox: "none", AgentHome: c.home, Folder: "/x", Prompt: "hi"})
			var taken TakenWork
			if code := send(t, srv, e.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
				t.Fatalf("take: %d", code)
			}
			var started AttemptStarted
			if code := send(t, srv, e.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1, Protocol: ProtocolVersion}, &started); code != 200 {
				t.Fatalf("start: %d", code)
			}
			if started.Signin != c.want {
				t.Fatalf("signin %q, want %q", started.Signin, c.want)
			}
			// Control's decision of which login, pinned on the attempt for
			// the runner to apply (round 2, finding 2).
			if !started.Attempt.OwnLogin || started.Attempt.HomeLogin != c.onHome {
				t.Fatalf("attempt own %v, home %v; want home %v", started.Attempt.OwnLogin, started.Attempt.HomeLogin, c.onHome)
			}
		})
	}
}

// A report's logins name an agent and a harness that keeps a login in an
// agent's home, with a known login, once each.
func TestReportLoginsChecked(t *testing.T) {
	for _, ls := range [][]queue.HomeLogin{
		{{Agent: "a_1", Harness: "opencode", Login: harness.LoginYes}},
		{{Agent: "../x", Harness: "claude", Login: harness.LoginYes}},
		{{Agent: "a_1", Harness: "claude", Login: harness.LoginIneligible}},
		{{Agent: "a_1", Harness: "claude", Login: harness.LoginYes}, {Agent: "a_1", Harness: "claude", Login: harness.LoginNo}},
	} {
		if msg := (queue.Capabilities{Logins: ls}).Check(); msg == "" {
			t.Errorf("logins %+v were taken", ls)
		}
	}
	if msg := (queue.Capabilities{Logins: []queue.HomeLogin{{Agent: "a_1", Harness: "codex", Login: harness.LoginUnknown}}}).Check(); msg != "" {
		t.Errorf("a good row was refused: %s", msg)
	}
}

// P3 (2026-12-21): a home's row counts only while the runner's probe of its
// homes is fresh, by its own age: a report whose beat carried a CLI probe
// only reads the row unknown, so a no in it refuses nothing, and the turn
// goes to the runner on the home's login, never the machine's (#852).
func TestPlanTurnHomeLoginNeedsItsOwnProbe(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	srv, q := newServerQ(t)
	e := enroll(t, srv, 1)
	body, _ := json.Marshal(RunnerBeat{Protocol: ProtocolVersion, Capacity: 1, Probed: true, Generation: 1,
		Capabilities: &queue.Capabilities{OS: "linux", Machine: testConnector,
			Logins: []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: harness.LoginNo}},
			CLIs:   []harness.Report{{Name: "claude", Installed: true, Login: harness.LoginYes}}}})
	if code, b := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat", string(body)); code != 200 {
		t.Fatalf("report: %d %s", code, b)
	}
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: agent, AgentBox: "none", AgentHome: queue.HomeAgent, Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
		t.Fatalf("take: %d", code)
	}
	var started AttemptStarted
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1, Protocol: ProtocolVersion}, &started); code != 200 {
		t.Fatalf("start: %d", code)
	}
	if started.Signin != "" || !started.Attempt.HomeLogin {
		t.Fatalf("signin %q, home %v, want none on the home's login: a home row no probe of homes carried read no", started.Signin, started.Attempt.HomeLogin)
	}
}

// Round 2, finding 2 (2026-12-21): control is the one owner of the
// decision. A home that holds its own login, read no, then not probed for
// StaleAfter intervals, reads unknown by control's clock, and control sends
// the turn on the home's login; a start of the same attempt sent again gets
// the first decision, whatever the report says by then.
func TestPlanTurnLoginDecidedOnceByControl(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	var clock atomic.Int64
	clock.Store(time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC).UnixNano())
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return time.Unix(0, clock.Load()).UTC() }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	every := 2 * time.Second
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: 200 * time.Millisecond, ProbeEvery: every})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close() })
	e := enroll(t, srv, 1)
	beat := func(gen int64, login harness.LoginState) {
		t.Helper()
		body, _ := json.Marshal(RunnerBeat{Protocol: ProtocolVersion, Capacity: 1, Probed: true, HomesProbed: true, Generation: gen,
			Capabilities: &queue.Capabilities{OS: "linux", Machine: testConnector,
				Logins: []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: login, Own: true}},
				CLIs:   []harness.Report{{Name: "claude", Installed: true, Login: harness.LoginNo}}}})
		if code, b := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat", string(body)); code != 200 {
			t.Fatalf("report: %d %s", code, b)
		}
	}
	beat(1, harness.LoginNo)
	// No beat for StaleAfter intervals and more: the row reads unknown.
	clock.Add(int64((queue.StaleAfter + 1) * every))
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: agent, AgentBox: "none", AgentHome: queue.HomeAgent, Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
		t.Fatalf("take: %d", code)
	}
	start := func() AttemptStarted {
		t.Helper()
		var started AttemptStarted
		if code := send(t, srv, e.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1, Protocol: ProtocolVersion}, &started); code != 200 {
			t.Fatalf("start: %d", code)
		}
		return started
	}
	if st := start(); st.Signin != "" || !st.Attempt.HomeLogin {
		t.Fatalf("a stale no of a home with its own login: signin %q, home %v; want the home's login", st.Signin, st.Attempt.HomeLogin)
	}
	// The report moves to a fresh yes; the attempt keeps the first decision.
	beat(2, harness.LoginYes)
	if st := start(); !st.Attempt.HomeLogin {
		t.Fatalf("a start sent again: home %v, want the first decision", st.Attempt.HomeLogin)
	}
}

// Round 4, P3 (2026-12-21): which login and why the turn cannot start are
// one decision, pinned at the attempt's first start. The first start reads
// the home signed out and refuses the turn; the report then reads it signed
// in; a start of the same attempt sent again gets the first answer, all of
// it, never the login kept and the refusal decided again.
func TestStartRetryKeepsTheWholeLoginChoice(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	srv, q := newServerQ(t)
	e := enroll(t, srv, 1)
	beat := func(gen int64, login harness.LoginState) {
		t.Helper()
		body, _ := json.Marshal(RunnerBeat{Protocol: ProtocolVersion, Capacity: 1, Probed: true, HomesProbed: true, Generation: gen,
			Capabilities: &queue.Capabilities{OS: "linux", Machine: testConnector,
				Logins: []queue.HomeLogin{{Agent: agent, Harness: "claude", Login: login, Own: true}},
				CLIs:   []harness.Report{{Name: "claude", Installed: true, Login: harness.LoginNo}}}})
		if code, b := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat", string(body)); code != 200 {
			t.Fatalf("report: %d %s", code, b)
		}
	}
	beat(1, harness.LoginNo)
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: agent, AgentBox: "none", AgentHome: queue.HomeAgent, Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, e.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
		t.Fatalf("take: %d", code)
	}
	start := func() AttemptStarted {
		t.Helper()
		var st AttemptStarted
		if code := send(t, srv, e.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1, Protocol: ProtocolVersion}, &st); code != 200 {
			t.Fatalf("start: %d", code)
		}
		return st
	}
	first := start()
	if first.Signin == "" || !first.Attempt.HomeLogin {
		t.Fatalf("first start: signin %q, home %v; want refused", first.Signin, first.Attempt.HomeLogin)
	}
	beat(2, harness.LoginYes)
	again := start()
	if again.Signin != first.Signin || again.Attempt.HomeLogin != first.Attempt.HomeLogin || again.Attempt.OwnLogin != first.Attempt.OwnLogin {
		t.Fatalf("a start sent again: signin %q, home %v; want the first start's %q, %v",
			again.Signin, again.Attempt.HomeLogin, first.Signin, first.Attempt.HomeLogin)
	}
}

// A runner that took a turn before control was updated may still speak the
// protocol before (22), which lent the person's login to an agent whose home is
// its own. It starts none of those, however its report reads the home, and a
// turn on the person's own login starts there as before.
func TestAnOlderRunnerStartsNoTurnInAnAgentsHome(t *testing.T) {
	const agent = ids.AgentID("a_0123456789abcdef")
	for _, c := range []struct {
		home, want string
		chosen     bool // an older control had chosen the person's login, and its answer was lost
	}{
		{queue.HomeAgent, OlderLends("r"), false},
		{queue.HomeAgent, OlderLends("r"), true},
		{"", "", false},
	} {
		srv, q := newServerQ(t)
		e := enroll(t, srv, 1)
		body, _ := json.Marshal(RunnerBeat{Protocol: ProtocolVersion, Capacity: 1, Probed: true, HomesProbed: true, Generation: 1,
			Capabilities: &queue.Capabilities{OS: "linux", Machine: testConnector,
				Logins: []queue.HomeLogin{{Agent: agent, Harness: "codex", Login: harness.LoginYes, Own: true}},
				CLIs:   []harness.Report{{Name: "codex", Installed: true, Login: harness.LoginYes}}}})
		if code, b := raw(t, srv.URL, e.Token, "/api/v0/runner/heartbeat", string(body)); code != 200 {
			t.Fatalf("report: %d %s", code, b)
		}
		makeJob(t, q, queue.Spec{Harness: "codex", AgentID: agent, AgentBox: "none", AgentHome: c.home, Folder: "/x", Prompt: "hi"})
		var taken TakenWork
		if code := send(t, srv, e.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
			t.Fatalf("take: %d", code)
		}
		if c.chosen {
			if _, _, err := q.Start(e.Runner.ID, taken.Attempt.ID, 1, Lease); err != nil {
				t.Fatal(err)
			}
			if _, err := q.PinLogin(e.Runner.ID, taken.Attempt.ID, 1, queue.LoginChoice{Own: true}); err != nil {
				t.Fatal(err)
			}
		}
		var started AttemptStarted
		if code := send(t, srv, e.Token, "POST", "/api/v0/runner/attempts/"+taken.Attempt.ID+"/start", AttemptCall{Number: 1, Protocol: 22}, &started); code != 200 {
			t.Fatalf("start: %d", code)
		}
		if started.Signin != c.want {
			t.Fatalf("home %s: signin %q, want %q", c.home, started.Signin, c.want)
		}
	}
}
