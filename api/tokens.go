package api

// Turn tokens. POST /api/v0/turns gives each turn its own token, in its agent
// CLI's environment (harness.ToolsKeyEnv), the same for every agent: its tool
// server client sends it, and the agent calls AgentBus through tools. With it the
// agent does what its owner may, narrowed by three things only (O2.3, his
// call 2026-11-25; authority.go): where it works, the owner's brakes, and
// never changing its own brakes. Each result it asks for comes back to a
// session as a later turn, delivered by an on row the ask path registers
// (queue/on.go, FireOns).
//
// What a Copy or Sandbox turn's token never does is the third: change the
// settings, the saved agents or the tools, see or make tokens (none is ever
// in a reply), follow a sign-in, or answer an approval (run.ActAdmin). A
// Direct turn's token is its owner's grant and does all of these.
//
// One rule decides where a turn token works (inAuthority, readsWorkspace):
// the sessions of the workspaces in its authority, by the turn's policy,
// which its job names (jobs.TurnGrant). A Direct turn's authority is the
// person's, every workspace, since it acts as the person with no wall. A
// Copy or Sandbox turn's is its own workspace and the workspaces its session
// made. Reads, search, asks, ons, rename, archive, stop, and a
// workspace's discard, update, close and apply all ask it.
//
// A request tree is the person's session (its root) and every session work
// asked for from it, at any depth (queue.Chain). It bounds the caps on asked
// work only (the cost cap); it decides no read.
//
// Every token resolves to a grant at one door (authority.go): the owner's
// authority minus the limits the owner set for the agent it acts through. A
// turn token's limits are the rules of this file: its reach (inAuthority,
// ownWorkspace), what it may ask for (askChecks) and what it may make
// (workspaceAuthority, workspaces.go).
//
// Control mints each token for one attempt of one job (jobs/tokens.go) and
// keeps none: it works while that attempt is current and the turn's child
// runs.

import (
	"errors"
	"net/http"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// Refusals a turn token gets. Fixed wording: they never quote the request.
const (
	turnWriteRefused = "a turn token cannot call this route; it takes an API key. " +
		"A turn token reads the sessions and turns of the workspaces in its authority, lists agents, " +
		"and asks for work with POST /api/v0/turns"
	turnSessionRefused = "a turn token reads only the sessions of the workspaces in its authority: " +
		"every workspace when it is a Direct agent's, else its own workspace and the workspaces its session made"
	turnCallRefused = "a turn token reads only the calls of the sessions of the workspaces in its authority"
	turnStopRefused = "a turn token stops only turns in the sessions it may read"
	turnNoSession   = "a turn needs a session: create one in your workspace with POST /api/v0/sessions, then run its turn"
	// turnBranchRefused: a turn sent to a session outside the asker's
	// branch (inBranch).
	turnBranchRefused = "a turn token sends work only to its own session and the sessions in its branch: those its session opened, and those below them. " +
		"To ask another agent, open a new session with ask_agent"
)

// The refusal when [agent_api] turns a kind of call off, naming the
// switch as the cockpit's Settings shows it. Fixed wording.
func turnSwitchedOff(what, label string) string {
	return "a turn token may not " + what + " here: " + label + " is off in Settings (Permissions)"
}

// turnPolicyBroken is the refusal when the policy cannot be used. It names
// where the policy is, never what is wrong with it.
func turnPolicyBroken(err error) string {
	where := "the permissions"
	var se *settings.Error
	if errors.As(err, &se) {
		where = se.Where
	}
	return where + " cannot be used, so a turn token's requests are refused; fix it"
}

// rulesOf is the policy turn grant g is held to: the rules its turn took at
// its start (O2.4), so its calls to the API are decided by the same rules as
// its commands and tools at the gateway, and a change of the permissions
// applies from the next turn. A turn whose token names no rules started before
// they were kept (an attempt from an older control): it is held to the
// policy as it is now, as it was then. Where this service runs turns, its
// folders must be folders here, as a turn's are: a policy a turn could not
// start under refuses its token's requests too. Rules that are not kept any
// more refuse them as well: nothing is decided by other rules in their place.
func (a *API) rulesOf(g run.Grant) (settings.Policy, error) {
	if a.cfg.Settings == nil {
		return settings.DefaultPolicy(), nil
	}
	var p settings.Policy
	var err error
	if g.Rules == "" {
		p, _, err = a.cfg.Settings.Policy()
	} else {
		var found bool
		p, found, err = settings.RulesOf(a.cfg.Settings, g.Rules)
		if err == nil && !found {
			err = &settings.Error{Setting: settings.SettingPermissions, Where: "the rules this turn started under",
				Why: "they are no longer kept", Fix: "Stop the turn and start it again"}
		}
	}
	if err != nil || a.cfg.Engine == nil {
		return p, err
	}
	return p.Resolve(a.cfg.Engine.UserHome())
}

// queueLimits are [limits] as the queue takes them. The queue checks them
// where it makes a job (queue/budget.go), whichever path asks.
func queueLimits(p settings.Policy) queue.Limits {
	return queue.Limits{MaxCostUSD: *p.Limits.MaxCostUSDPerTree, MaxTurnMinutes: *p.Limits.MaxMinutesPerAskedTurn}
}

// mayReadTurn is the one check of whether g may read turn id: the turn's
// session (session when sent, else the turn's newest) is in g's authority
// (inAuthority). found is false when there is no such turn. Reading a turn
// (atTurn) and watching one (POST /api/v0/ons) both ask it, so what a turn
// token may watch is what it may read, and a wider read widens both.
func (a *API) mayReadTurn(g run.Grant, id, session string) (found, ok bool, err error) {
	session, err = a.sessionOfTurn(id, session)
	if err != nil || session == "" {
		return false, false, err
	}
	ok, err = a.inAuthority(g, session)
	return true, ok, err
}

// How a workspace stands to a turn token (ownWorkspace).
const (
	notOwn        = iota // not one of the token's workspaces
	ownSession           // the workspace of the token's own session
	madeBySession        // made by the token's session
)

// ownWorkspace says how workspace id stands to g: the workspace of g's session,
// one g's session made (POST /api/v0/workspaces records who made it), or
// neither. Which session made a workspace is read from the record, never
// held: one owner per fact.
func (a *API) ownWorkspace(g run.Grant, id string) (int, error) {
	own, found, err := a.workspaceOf(g.Session)
	if err != nil || !found {
		return notOwn, err
	}
	if string(own) == id {
		return ownSession, nil
	}
	maker, err := a.cfg.Store.WorkspaceMaker(ids.WorkspaceID(id))
	if err != nil || maker != g.Session {
		return notOwn, err
	}
	return madeBySession, nil
}

// askedLinks are the links of work g's turn asks for: the request tree it is
// in, one level deeper, naming g's turn and session as who asked (Chain.By/
// BySession). That is the job's recorded origin and the caps' provenance; its
// result is delivered by an on row the ask path registers (on.go), not from
// these links.
func askedLinks(g run.Grant) queue.Links {
	return queue.Links{Chain: &queue.Chain{Root: g.Root, Depth: g.Depth + 1, By: g.Turn, BySession: g.Session}}
}

// queueJob reads a job of the default team.
func (a *API) queueJob(id string) (queue.Job, error) {
	if a.cfg.Queue == nil {
		return queue.Job{}, queue.ErrNotFound
	}
	return a.cfg.Queue.Get(queue.DefaultTeam, id)
}

// inAuthority is the one rule for which sessions g reads: session is g's own,
// or its workspace is in g's authority (readsWorkspace). The request tree
// decides nothing here (his call, 2026-11-25): it held reads to one tree, so a
// Direct coordinator could not read the person's other sessions through the
// API though it reads the same store on disk, and a reviewer opened beside a
// coordinator could not read the builder's turn in the copy the coordinator
// made. Every read, search, on, rename and stop of a turn token asks this.
func (a *API) inAuthority(g run.Grant, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	if session == g.Session {
		return true, nil
	}
	ws, found, err := a.workspaceOf(session)
	if err != nil || !found {
		return false, err
	}
	return a.readsWorkspace(g, ws)
}

// readsWorkspace says ws is in g's authority, by g's policy. A Direct turn
// holds the person's grant (run.FromPolicy, his call 2026-12-10): every
// workspace. A Copy or Sandbox turn has its own workspace and the workspaces
// its session made (ownWorkspace), so work in a narrower copy never reaches
// back into the wider folders' sessions.
func (a *API) readsWorkspace(g run.Grant, ws ids.WorkspaceID) (bool, error) {
	if g.Direct() {
		return true, nil
	}
	rel, err := a.ownWorkspace(g, string(ws))
	return rel != notOwn, err
}

// machineOf is the machine a workspace's folders are on, as its record names
// it. Control has no machine of its own, so a workspace recorded with none
// (one made before machines were named) is on no machine a reach holds.
func (a *API) machineOf(ws store.Workspace) string {
	return ws.Machine
}

// askChecks checks a turn token's POST /api/v0/turns body: the turn runs in
// a session in the asker's branch (inBranch), a new one or one that already
// ran, its own too. A message to a session whose turn is running steers into
// it, as the person's do; to an idle one, it is that session's next turn, in
// the same workspace with its earlier work. The cost cap (limit 2) is
// the queue's, checked where it makes the job (queue/budget.go).
// It says why not, and has then answered.
func (a *API) askChecks(w http.ResponseWriter, g run.Grant, body *TurnRequest) (queue.Links, bool) {
	refuse := func(msg string) (queue.Links, bool) {
		writeError(w, http.StatusForbidden, msg)
		return queue.Links{}, false
	}
	if body.Session == "" {
		return refuse(turnNoSession)
	}
	in, err := a.inBranch(g, body.Session)
	if err != nil {
		a.internal(w)
		return queue.Links{}, false
	}
	if !in {
		return refuse(turnBranchRefused)
	}
	return askedLinks(g), true
}

// inBranch is the tree rule for which sessions a turn may send work to (his
// call, 2026-12-10): its own session, a session its session opened, or one
// that sits below those, at any depth, and only one whose policy is within
// the turn's (policy.Policy.Within, the one narrowing check). A sibling's
// session, the asker's own asker, and another root's sessions are outside
// it, whatever the turn may read.
func (a *API) inBranch(g run.Grant, session string) (bool, error) {
	if session == "" || g.Session == "" {
		return false, nil
	}
	// Up the openers to the top, at any depth: a session seen twice is a
	// loop no record should hold, and ends the walk outside the branch.
	below, seen := session == g.Session, map[string]bool{session: true}
	for s := session; !below; {
		opener, found, err := a.cfg.Store.SessionAsker(s)
		if err != nil || !found || opener == "" || seen[opener] {
			return false, err
		}
		seen[opener] = true
		below, s = opener == g.Session, opener
	}
	if !below {
		return false, nil
	}
	ws, found, err := a.workspaceOf(session)
	if err != nil || !found {
		return false, err
	}
	w, _, _, found, err := a.workspaceOrPending(ws)
	if err != nil || !found {
		return false, err
	}
	return policy.Of(w.Mode).Within(g.Policy), nil
}
