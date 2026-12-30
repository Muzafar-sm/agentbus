package api

// Turn tokens. POST /api/v0/turns gives each turn its own token, in its agent
// CLI's environment (harness.ToolsKeyEnv), the same for every agent: its tool
// server client sends it, and the agent calls AgentBus through tools. With it the
// agent does what the key it acts with may do, as that key was when the turn
// started (policy.Decide), and nothing else says what it may (authority.go).
// Each result it asks for comes back to a session as a later turn, delivered by
// an on row the ask path registers (queue/on.go, FireOns).
//
// No turn's token archives a session: an archive removes files, and only the
// person makes one (rename.go).
//
// Two things about a turn are no action a line could name. Where it sends work: its
// own session and those that belong to its agent's key (sendRefusal). And where its edits land,
// which its job says (jobs.TurnGrant): one that works in no folder puts work only
// in its own scratch and the workspaces its session made (worksIn), and makes no
// workspace (workspaceAuthority, workspaces.go). A turn that works in the folder as it is puts work anywhere,
// as the person does.
//
// A request tree is the person's session (its root) and every session work
// asked for from it, at any depth (queue.Chain). It decides no read.
//
// Control mints each token for one attempt of one job (jobs/tokens.go) and
// keeps none: it works while that attempt is current and the turn's child
// runs.

import (
	"net/http"
	"slices"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// Refusals a turn token gets. Fixed wording: they never quote the request.
const (
	// turnDeliverRefused: a place that is not the turn's own
	// (worksIn).
	turnDeliverRefused = "a turn that works in no folder has replies delivered only to sessions of its own scratch and of the workspaces its session made: each reply starts a turn there"
	turnSessionTwice   = "send session once: it names the one session the turn is read in"
	// The refusals of a turn sent to a session that is not the asker's to send
	// to (sendRefusal): each says the one rule that refused it.
	//
	// turnSendRefused: no session is named, the turn has none of its own, or it
	// may not read the one it names (toldRefusal).
	turnSendRefused = "a turn token sends work only to its own session and the sessions that belong to its agent's key: those its agent's turns opened, and those opened by the work they asked for. " +
		"To ask another agent, open a new session with ask_agent"
	// turnSendNotKeys: the session belongs to keys, none of them the agent's.
	turnSendNotKeys = "this session belongs to other keys: a turn token sends work only to its own session and the sessions that belong to its agent's key, those its agent's turns opened and those opened by the work they asked for. " +
		"To ask another agent, open a new session with ask_agent"
	// turnSendNoOwner: the session belongs to no key, as one opened before
	// session.created recorded its owners (0.7.6).
	turnSendNoOwner = "this session was opened before AgentBus recorded who owns a session, so it has no owner and no agent may send it work. Open a new session instead: ask_agent with no session opens one"
	// turnSendCopy: work from under a copy, to a session under none
	// (keepsCopy).
	turnSendCopy = "work that began in a copy goes only to sessions opened from a copy, and this session was not. To ask another agent, open a new session with ask_agent"
	// turnSendFolder: a turn that works in no folder, to a session that works
	// in one (withinMode).
	turnSendFolder = "a turn that works in no folder sends no work to a session that works in a folder. To ask another agent, open a new session with ask_agent"
	// turnSendNoSession: no workspace the record knows holds the session.
	turnSendNoSession = "no such session to send work to: send a session id from GET /api/v0/sessions, or ask_agent with no session to open one"
)

// ownWorkspace says workspace id is g's own: the workspace of g's session, or
// one g's session made (POST /api/v0/workspaces records who made it). Which
// session made a workspace is read from the record, never held: one owner per
// fact.
func (a *API) ownWorkspace(g run.Grant, id string) (bool, error) {
	own, found, err := a.workspaceOf(g.Session)
	if err != nil || !found {
		return false, err
	}
	if string(own) == id {
		return true, nil
	}
	maker, err := a.cfg.Store.WorkspaceMaker(ids.WorkspaceID(id))
	return err == nil && maker == g.Session, err
}

// askedLinks are the links of work g's turn asks for: the request tree it is
// in, one level deeper, naming g's turn and session as who asked (Chain.By/
// BySession). That is the job's recorded origin; its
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

// worksInSession says g may put work in session: its own, or one whose
// workspace g works in (worksIn), under the copy g is under (keepsCopy).
func (a *API) worksInSession(g run.Grant, session string) (bool, error) {
	if session == "" {
		return false, nil
	}
	if session == g.Session {
		return true, nil
	}
	if keeps, err := a.keepsCopy(g, session); err != nil || !keeps || g.InFolder {
		return keeps, err
	}
	ws, found, err := a.workspaceOf(session)
	if err != nil || !found {
		return false, err
	}
	return a.worksIn(g, ws)
}

// worksIn says g may put work in workspace ws: open a session there. It decides no
// read, and nothing about a session itself. A turn that works in a folder, and an
// API key, work anywhere. One that works in none, in scratch, works in its own
// place and the workspaces its session made (ownWorkspace): no line says "my own"
// (DESIGN_one_permission_system.md, section 9).
func (a *API) worksIn(g run.Grant, ws ids.WorkspaceID) (bool, error) {
	if g.InFolder {
		return true, nil
	}
	return a.ownWorkspace(g, string(ws))
}

// mayWorkIn is worksIn for a handler: it has answered 403 with why, or 500, when
// it says no.
func (a *API) mayWorkIn(w http.ResponseWriter, c *caller, ws ids.WorkspaceID, why string) bool {
	in, err := a.worksIn(c.Grant, ws)
	switch {
	case err != nil:
		a.internal(w)
	case !in:
		writeError(w, http.StatusForbidden, why)
	}
	return err == nil && in
}

// machineOf is the machine a workspace's folders are on, as its record names
// it. Control has no machine of its own, so a workspace recorded with none
// (one made before machines were named) is on no machine a turn's folders are.
func (a *API) machineOf(ws store.Workspace) string {
	return ws.Machine
}

// askChecks checks a turn token's POST /api/v0/turns body: the turn runs in
// a session the asker may send to (sendRefusal), a new one or one that already
// ran, its own too. A turn that names no session opens one (firstTurn), and
// never gets here. A message to a session whose turn is running steers into
// it, as the person's do; to an idle one, it is that session's next turn, in
// the same workspace with its earlier work. It says why not, and has then answered.
func (a *API) askChecks(w http.ResponseWriter, g run.Grant, body *TurnRequest) (queue.Links, bool) {
	refuse := func(msg string) (queue.Links, bool) {
		writeError(w, http.StatusForbidden, msg)
		return queue.Links{}, false
	}
	why, err := a.toldRefusal(g, g, body.Session)
	if err != nil {
		a.internal(w)
		return queue.Links{}, false
	}
	if why != "" {
		return refuse(why)
	}
	return askedLinks(g), true
}

// toldRefusal is sendRefusal in the words reader may hear: the one rule for g's
// own session or one reader may read (getSession), and turnSendRefused for any
// other, whether that session is there or not, so a refusal tells nobody of a
// session their key hides. reader is who asks, with its chain: the turn itself,
// or, for a timer a turn made, the timer's key (jobs.TurnGrant has no chain).
// Every refusal of a send goes through here.
func (a *API) toldRefusal(reader, g run.Grant, session string) (string, error) {
	why, err := a.sendRefusal(g, session)
	if err != nil || why == "" || session == g.Session {
		return why, err
	}
	if !reader.Decide(policy.Ask{Action: "getSession", On: policy.Named(policy.Session, session)}).Allow {
		return turnSendRefused, nil
	}
	return why, nil
}

// sendRefusal is the one rule for which sessions a turn may send work to: its own, and
// one that belongs to the key it acts with, its agent's (event.Owners): what a turn of
// that agent opened, in whichever session, and what work it asked for opened. The keys
// above its agent's give it nothing, so two agents of one person never reach each
// other's. And a turn that works in no folder sends no work to a
// session that works in one (withinMode), and one under a copy none to a session that is not (keepsCopy). It decides no
// read. It answers "" when g may send to session, else why not: the one rule
// that refused it, in fixed words. A session that belongs to no key, as one
// opened before 0.7.6, takes work from no agent.
func (a *API) sendRefusal(g run.Grant, session string) (string, error) {
	if session == "" || g.Session == "" {
		return turnSendRefused, nil
	}
	ws, found, err := a.workspaceOf(session)
	if err != nil {
		return "", err
	}
	if !found {
		return turnSendNoSession, nil
	}
	if session != g.Session {
		_, owners, err := a.cfg.Store.SessionOpening(session)
		switch {
		case err != nil:
			return "", err
		case len(owners) == 0:
			return turnSendNoOwner, nil
		case g.Acts == "" || !slices.Contains(owners, g.Acts):
			return turnSendNotKeys, nil
		}
		if keeps, err := a.keepsCopy(g, session); err != nil || !keeps {
			return turnSendCopy, err
		}
	}
	w, _, _, _, found, err := a.place(ws)
	if err != nil {
		return "", err
	}
	if !found {
		return turnSendNoSession, nil
	}
	if !withinMode(g, w) {
		return turnSendFolder, nil
	}
	return "", nil
}

// keepsCopy says work g starts in session stays under the copy g is under, if any
// (store.UnderCopy). What a session is under is read from where it was opened, not
// from who sent to it later, so work from under a copy goes to no session that is
// under none: in a scratch there it could ask an agent with no box.
func (a *API) keepsCopy(g run.Grant, session string) (bool, error) {
	from, err := a.cfg.Store.UnderCopy(g.Session)
	if err != nil || !from {
		return err == nil, err
	}
	return a.cfg.Store.UnderCopy(session)
}

// withinMode says work g sends may run in place w: a turn that works in no folder
// sends none to a session that works in one. It is asked of a session that is there (sendRefusal) and
// of one a first turn opens (firstTurn).
func withinMode(g run.Grant, w store.Workspace) bool {
	return g.InFolder || w.Mode != store.ModeDirect
}
