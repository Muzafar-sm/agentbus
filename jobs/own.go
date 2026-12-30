package jobs

// Who records a turn's model calls: the gateway that sends them to the
// vendor (0.6.11, design section 5.1). A turn on its tool's own login sends
// its calls from the runner's gateway to the vendor, on the tool's own login
// on the runner's machine, and the runner records every one of them, its
// agent's probes too, and sends them with the turn's record
// (runner/record.go); control holds no credential for it and gives it no
// stand-in. Any other turn's calls carry its stand-in to control's relay,
// which adds the key and records them (relay.go). So no call is recorded
// twice or not at all.
//
// Which of the two a turn is, is decided once, when its attempt starts
// (start, ownLogin below), and pinned on the attempt (queue.PinLogin,
// queue.Attempt.OwnLogin). Control's record route, the runner, and a
// runner's kept end after a restart all read it from there; nothing decides
// it again. The runner closes the vendor to the turn when its agent ends,
// before it settles the turn's calls (runner.CloseOwnLogin).
//
// Since 0.6.11 every plan turn is one (design section 6): there is no
// fallback to a token stored on control, and control reads none. A plan turn
// whose machine's row says its tool is not logged in, or whose tool's own
// login AgentBus cannot use (its entry marks subscription not usable), ends
// failed before its agent starts, with a sentence that says what to do
// (loginOf, notOwnLogin). Unknown lets it start: the tool's own error then
// says what happened (design 4.1, rule 4). This is the part of slice 2's
// start check slice 5 needs; the runner does not yet check its own probe.

import (
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// ownLogin says j is a turn on its tool's own login: a turn on access
// subscription, of a harness whose registry entry offers it. Asked only by
// start, whose answer is pinned on the attempt.
func (s *Server) ownLogin(j queue.Job) bool {
	if j.Kind != queue.KindTurn {
		return false
	}
	sp, why := s.agentOf(j)
	if why != "" {
		return false
	}
	if sp.Access != "" && sp.Access != harness.Subscription {
		return false
	}
	h, ok := harness.Get(sp.Harness)
	return ok && harness.Offers(h.Info(), harness.Subscription)
}

// loginChoice is the whole of control's decision for j on rn, which start
// pins on the attempt once (queue.PinLogin): its tool's own login or a key
// (ownLogin), on its own login which one (loginOf), and why it cannot start
// now, on either (loginOf, signin).
func (s *Server) loginChoice(rn queue.Runner, j queue.Job) queue.LoginChoice {
	if !s.ownLogin(j) {
		return queue.LoginChoice{Refused: s.signin(j)}
	}
	home, why := s.loginOf(rn, j)
	return queue.LoginChoice{Own: true, Home: home, Refused: why}
}

// loginOf decides, once for an attempt (start pins it), which login j, a
// turn on its tool's own login, runs on rn: home, the login in its agent's
// own home, when that home is its own, or else the one of rn's user; and
// why, if anything, it cannot run there now ("" otherwise). It reads rn's
// report by its own clock (queue.Runner.HomeLogin, ReadCLI).
//
// One rule for every harness: a turn of an agent whose home is its own runs
// on the home's login or not at all, never on the person's. A home whose row
// reads no is refused, naming the tool's own line that signs it in
// (row.Line). Read yes or unknown, or not probed yet, the turn goes to the
// runner, which makes the home, and starts the tool only when the home holds
// a login of its own (run's setUpAgentHome): else it ends the turn with the
// same line, and its next probe reports the home.
//
// On the person's login, rn's row for the tool says whether it is logged in
// there; unknown lets it start, and the tool's own error then says what
// happened.
func (s *Server) loginOf(rn queue.Runner, j queue.Job) (home bool, why string) {
	sp, bad := s.agentOf(j)
	if bad != "" {
		return false, ""
	}
	h, ok := harness.Get(sp.Harness)
	if !ok {
		return false, ""
	}
	now := s.cfg.Queue.Now()
	if sp.AgentHome == queue.HomeAgent {
		row, _ := rn.HomeLogin(sp.AgentID, sp.Harness, now)
		switch {
		case row.Login != harness.LoginNo:
			return true, ""
		case row.Own:
			return true, run.SignedOutHome(h.Info(), rn.Name, row.Line)
		}
		return true, run.NotSignedInHome(h.Info(), rn.Name, row.Line)
	}
	switch rn.ReadCLI(sp.Harness, now).Login {
	case harness.LoginNo:
		return false, NotLoggedIn(h.Info(), rn.Name)
	case harness.LoginIneligible:
		return false, NotEligible(h.Info(), rn.Name)
	}
	return false, ""
}

// NotEligible is the sentence a plan turn ends with when its machine's row
// says the tool's vendor refuses the account logged in there: it names the
// tool and the machine.
func NotEligible(info harness.Info, machine string) string {
	return info.Label + " is logged in on " + machine + " with an account it says is not eligible. Log in there with another account, or give this agent a key."
}

// NotLoggedIn is the sentence a plan turn ends with when its machine's row
// says the tool is not logged in there (design 4.4): it names the tool, the
// machine and the tool's own login command (harness.Info.LoginCommand).
func NotLoggedIn(info harness.Info, machine string) string {
	how := "Log in to " + info.Label + " there"
	if info.LoginCommand != "" {
		how = "Run `" + info.LoginCommand + "` there"
	}
	return info.Label + " isn't logged in on " + machine + ". " + how + ", or give this agent a key."
}

// inOwnHome says j is a turn of an agent whose home is its own.
func (s *Server) inOwnHome(j queue.Job) bool {
	sp, bad := s.agentOf(j)
	return bad == "" && sp.AgentHome == queue.HomeAgent
}

// OlderLends is the sentence a turn of an agent whose home is its own ends
// with, on its tool's own login, on a runner that took it before control was
// updated and speaks an older protocol, whose runners lent the person's login
// to it (ProtocolVersion, 23).
func OlderLends(machine string) string {
	return "The AgentBus on " + machine + " is older than control's, and could run this agent on your own sign-in in place of its own. Update AgentBus there, then send again."
}

// NotOwnLogin is the sentence a plan turn ends with when its tool's own login
// cannot be used through AgentBus: its entry does not offer access
// subscription, or marks it not usable (harness.Offers).
func NotOwnLogin(info harness.Info) string {
	return info.Label + " can't use its own login through AgentBus yet. Give this agent a key."
}
