package queue

// The logins section of a runner's report (protocol 18): for each agent
// home on the runner's machine that holds a tool's config folder, whether
// the tool is signed in there on a login of the home's own
// (harness.ProbeHome, DESIGN_login_folders L2). The runner probes; control
// only reads it, and never touches a home.

import (
	"regexp"
	"strings"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
)

// HomeLogin is one agent home's login of one tool, as its runner's probe
// read it.
type HomeLogin struct {
	Agent   ids.AgentID        `json:"agent" doc:"The saved agent whose home it is."`
	Harness string             `json:"harness" doc:"The tool, a harness of the registry whose entry keeps a login in an agent's home (claude, codex, agy)."`
	Login   harness.LoginState `json:"login" doc:"yes, no or unknown, by the tool's own status command run with its switch at the agent's home. A link to a login is no login of the home's own: the probe removes it, and the home reads no."`
	// Own: the home holds a login of its own for the tool (run.AgentHomes.
	// HoldsOwnLogin), whatever the probe reads now: the runner's probe once
	// read it signed in there, or the tool's login file is there. A login of
	// no is then one that was signed out, else one never signed in.
	Own bool `json:"own,omitempty" doc:"True when the home holds a login of its own for the tool: this machine's probe once read it signed in, or the tool's login file is there. A login of no then means it was signed out; false, that it was never signed in. Either way the agent's turns there on access subscription end failed, with a sentence naming line, until it is signed in. They never use your own login."`
	// Home and Line say where the home is on the machine and how the person
	// signs it in there: the tool's own sign-in with its switch at the home
	// (harness.HomeLoginLine). AgentBus runs no sign-in; the person does.
	Home string `json:"home,omitempty" doc:"The agent's home on the machine, its full path."`
	Line string `json:"line,omitempty" doc:"The one shell line that signs the agent in to the tool in its home, to run on the machine as you: the tool's own, unmodified sign-in with its config folder (or, for agy, HOME) set to the home, in the environment the agent's turns get there: every variable that would make the tool use another credential or store is removed with env -u, such as env -u CODEX_ACCESS_TOKEN -u CODEX_API_KEY -u OPENAI_API_KEY CODEX_HOME=/path/.codex codex -c 'cli_auth_credentials_store=\"file\"' login. Run it again when login reads no."`
}

// MaxHomeLogins bounds the logins one report carries.
const MaxHomeLogins = 256

var homeAgentShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// checkLogins says what is wrong with a report's logins, or "".
func checkLogins(ls []HomeLogin) string {
	if len(ls) > MaxHomeLogins {
		return "capabilities.logins lists too much"
	}
	seen := map[HomeLogin]bool{}
	for _, l := range ls {
		h, ok := harness.Get(l.Harness)
		if !homeAgentShape.MatchString(string(l.Agent)) || !ok || h.Info().HomeLogin == nil {
			return "each logins row names an agent id and a harness whose entry keeps a login in an agent's home"
		}
		if l.Login != harness.LoginYes && l.Login != harness.LoginNo && l.Login != harness.LoginUnknown {
			return "a logins row's login is yes, no or unknown"
		}
		if (l.Home != "" && !strings.HasPrefix(l.Home, "/")) || len(l.Home) > 4096 || len(l.Line) > 8192 ||
			strings.ContainsAny(l.Home+l.Line, "\x00\n\r") {
			return "a logins row's home is a full path and its line one line"
		}
		k := HomeLogin{Agent: l.Agent, Harness: l.Harness}
		if seen[k] {
			return "each logins row names its agent and harness once"
		}
		seen[k] = true
	}
	return ""
}

// HomeLogin is the row of harness in agent's home on r, now, by control's
// clock: its login reads unknown when r stands refused for an older
// protocol, when no beat has carried a probe of r's homes, or when the last
// one is older than StaleAfter intervals (Runner.HomesReported): the rows'
// own age, apart from the CLI rows'. ok is false when the report names no
// such row.
func (r Runner) HomeLogin(agent ids.AgentID, harnessName string, now time.Time) (row HomeLogin, ok bool) {
	if r.Caps == nil {
		return HomeLogin{}, false
	}
	for _, l := range r.Caps.Logins {
		if l.Agent == agent && l.Harness == harnessName {
			row, ok = l, true
		}
	}
	if !ok {
		return HomeLogin{}, false
	}
	if reason, _ := r.HomesState(now); reason != "" {
		row.Login = harness.LoginUnknown
	}
	return row, true
}

// HomesState says whether r's logins rows hold now: "" when they do, else
// why they read unknown, as ReportState says it of the CLI rows.
func (r Runner) HomesState(now time.Time) (reason string, since time.Time) {
	switch {
	case !r.ProtocolAt.IsZero():
		return ReasonOlderAgentBus, r.ProtocolAt
	case r.HomesReported.IsZero():
		return ReasonNotReported, time.Time{}
	}
	grace := r.HomesReported.Add(StaleAfter * r.Interval())
	if now.After(grace) {
		return ReasonStale, grace
	}
	return "", time.Time{}
}
