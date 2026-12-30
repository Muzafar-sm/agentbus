package runner

// What the runner knows of its running attempts by their turns: its gateway asks
// it whose a call is.

import (
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
)

// registerAttempt records a running attempt by its turn, so what a gateway or a
// note asks of the turn finds it; unregisterAttempt removes it at the turn's end. A turn runs one
// attempt at a time, so by-turn is enough; a retry replaces the earlier one,
// and unregister removes only its own entry.
func (r *Runner) registerAttempt(at *attempt) {
	if at.job.Turn == "" {
		return
	}
	r.attemptsMu.Lock()
	if r.attempts == nil {
		r.attempts = map[string]*attempt{}
	}
	r.attempts[at.job.Turn] = at
	r.attemptsMu.Unlock()
}

func (r *Runner) unregisterAttempt(at *attempt) {
	if at.job.Turn == "" {
		return
	}
	r.attemptsMu.Lock()
	if r.attempts[at.job.Turn] == at {
		delete(r.attempts, at.job.Turn)
	}
	r.attemptsMu.Unlock()
}

func (r *Runner) attemptForTurn(turn string) *attempt {
	if turn == "" {
		return nil
	}
	r.attemptsMu.Lock()
	defer r.attemptsMu.Unlock()
	return r.attempts[turn]
}

// CallOwner says whether a model call on the path of session's turn, carrying
// token as its credential, is that turn's own: a turn this runner runs now,
// in that session, whose stand-in the call carries. A runner's gateway asks it
// before it holds or records a call, so a stand-in sent on another turn's path
// is refused there and recorded nowhere (cmd/agentbus turnGate). known is
// false when the token is no running turn's stand-in at all.
func (r *Runner) CallOwner(session, turn, token string) (own, known bool) {
	if token == "" {
		return false, false
	}
	r.attemptsMu.Lock()
	defer r.attemptsMu.Unlock()
	for _, at := range r.attempts {
		at.mu.Lock()
		standIn := at.standIn
		at.mu.Unlock()
		if standIn != token {
			continue
		}
		return at.job.Kind == queue.KindTurn && at.job.Turn == turn && at.job.Session == session && turn != "", true
	}
	return false, false
}

// OwnLoginTurn says session and turn name a turn this runner runs now on its
// tool's own login (queue.Attempt.OwnLogin) whose agent has not ended
// (CloseOwnLogin), the harness it runs, and the account key this runner's
// latest probe read for that harness (harness.Report.Account), or "". The
// path alone ties such a turn's call to it: the call carries the tool's own
// credential, not a stand-in.
//
// Control is not asked here. Such a call never passes it, so one made after the turn
// was stopped, and before this runner hears of it at its next heartbeat, still goes to
// the vendor, and so does each one made after a key the turn belongs to ended, which
// stops no turn. Nothing of it goes out through AgentBus, which asks first
// (queue.Live).
func (r *Runner) OwnLoginTurn(session, turn string) (harnessName, account string, ok bool) {
	if turn == "" {
		return "", "", false
	}
	r.attemptsMu.Lock()
	for _, at := range r.attempts {
		at.mu.Lock()
		own := at.a.OwnLogin && !at.ownClosed
		at.mu.Unlock()
		if own && at.job.Kind == queue.KindTurn && at.job.Turn == turn && at.job.Session == session {
			harnessName, ok = at.job.Spec.Harness, true
			break
		}
	}
	r.attemptsMu.Unlock()
	if !ok {
		return "", "", false
	}
	r.probeMu.Lock()
	for _, h := range r.probed {
		if h.Name == harnessName && h.Login == harness.LoginYes {
			account = h.Account
		}
	}
	r.probeMu.Unlock()
	return harnessName, account, true
}

// ProgramVersion is the version this runner's latest probe read of harness
// name's program (harness.Report.Version): "" before the first probe, for a
// program the probe did not find, and for one that gave no version.
func (r *Runner) ProgramVersion(name string) string {
	r.probeMu.Lock()
	defer r.probeMu.Unlock()
	for _, h := range r.probed {
		if h.Name == name {
			return h.Version
		}
	}
	return ""
}

// CloseOwnLogin closes the vendor to the own-login turn session and turn
// names: its agent has ended. Call it before the turn's calls are settled
// (gateway.Settle): a call the gateway let through was held open before it
// asked (OwnLoginTurn), so the settle waits for it, and any call after this
// gets no own login, so it is refused and goes nowhere. No call of the turn
// can then reach the vendor after its record was sent.
func (r *Runner) CloseOwnLogin(session, turn string) {
	r.attemptsMu.Lock()
	defer r.attemptsMu.Unlock()
	for _, at := range r.attempts {
		at.mu.Lock()
		if at.job.Kind == queue.KindTurn && at.job.Turn == turn && at.job.Session == session {
			at.ownClosed = true
		}
		at.mu.Unlock()
	}
}
