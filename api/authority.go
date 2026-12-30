package api

// The one check. Every token resolves to a grant at one door (api.go,
// authorized): a key's chain (its lines and those of every key above it), or
// a turn's (the chain of the key it acts with, as it was when the turn
// started). Every route names its action (route.op), the type of object it
// acts on (route.res) and where the door finds its session (route.at). The
// door (allow) asks policy.Decide whether the action may happen on the object
// the path names. No route branches on what kind of token it was sent, and
// nothing but Decide says what a grant may do (DESIGN_policy.md, section 5).
// A route whose body names the object asks Decide again in its handler, about
// it (caller.decide); a list asks about each item (caller.keeps). A thing
// inside a session (a turn, its events, an on) is asked once, on its session.
//
// Every refusal by Decide is answered with one 403 shape and recorded once as
// action.refused (refuse).
//
// A call through an integration is one action, use, on Integration::<name>, at
// the level of the call's kind (integrations.go, useOf).
//
// A turn works in a folder of the person's or in none (run.Grant.InFolder). One
// that works in none, in scratch, puts work only in its own scratch and the
// workspaces its session made (worksIn), and has no folder of a machine
// (agentLimits.machines).

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// Where the door finds the session a route acts in (route.at).
const (
	// atNone: nowhere in the path or the query. The route is of no session, or
	// its handler finds each one in the body, the record or a list.
	atNone = iota
	// atSession: {id} is a session.
	atSession
	// atSessionQuery: the session query names the session. Absent, the
	// request is on every session, and the handler leaves out each item of
	// one the caller may not read.
	atSessionQuery
	// atTurn: {id} is a turn, of the session query's session when sent, else
	// of the turn's newest.
	atTurn
	// atJob: {id} is a turn with a job, in the job's session, to stop.
	atJob
	// atWorkspace: {id} is a workspace.
	atWorkspace
	// atRun: {id} is a run of an automation. It is of no session: the door
	// asks about its automation.
	atRun
)

// callerKey carries a request's caller from the door to its handler.
type callerKey struct{}

// caller is a request's grant as the door resolved it, with the limits it
// carries.
type caller struct {
	run.Grant
	limits limits
	// step, for the caller of a step of an automation's run (reactor.go).
	step *stepOf
	// from is what causes what the caller makes, beside its turn: the run of a step,
	// or a due timer's on.
	from queue.Cause
	// saved says that what it is told goes into the record, where others read it: a
	// step's caller and a due timer's. So it is told no key and no agent (endedWhy,
	// refusalOf).
	saved bool
}

// maker is who c is to an on it registers. One a key registers is made by that
// key: what it delivers is made by it too, and goes with it when it is revoked
// (queue.Live).
func (c *caller) maker() queue.Maker {
	key := ""
	if c.Turn == "" {
		key = c.Acts
	}
	return queue.MakerOf(c.cause(), c.Session, c.Turn, key).Through(c.SignIn)
}

// ownersOf are the keys a session c opens belongs to.
func (a *API) ownersOf(c *caller) ([]string, error) {
	if a.cfg.Queue == nil {
		return nil, nil
	}
	return a.cfg.Queue.Owners(queue.DefaultTeam, c.maker())
}

// cause is what causes what c makes. This, runCause and timerCause are where a
// queue.Cause is made (queue/carries.go).
func (c *caller) cause() queue.Cause {
	by := c.from
	by.Turns = append([]string{c.Turn, c.KeyID}, by.Turns...)
	return by
}

// runCause is what is below runs, the run of or those above it: a step of it is
// below them all, and its result as far as the run itself. The run's automation is
// on the way there.
func (a *API) runCause(of *event.Automation, runs []string) (queue.Cause, error) {
	keys, err := a.runKeys(runs)
	return queue.Cause{Runs: runs, Via: append([]string{of.Name}, of.Via...), Owners: keys}, err
}

// timerCause is what caused the turn or the run firing f starts: whatever its on
// is below. A turn whose end it is, it only follows.
func timerCause(f queue.Firing) queue.Cause {
	return queue.Cause{Ons: []string{f.On}, After: []string{f.Turn}}
}

// callerOf is r's caller. A request the door did not pass holds no grant: it
// may do nothing.
func callerOf(r *http.Request) *caller {
	if c, ok := r.Context().Value(callerKey{}).(*caller); ok {
		return c
	}
	return &caller{limits: noLimits{}}
}

// actor is who acts through c, as the record names it: the agent's turn, or
// the owner when c is the owner's own hand.
func (c *caller) actor() *queue.By {
	if c.Turn == "" {
		// The person, through the API key named from control's table
		// (never from the request), and the sign-in of it, if one.
		return queue.PersonBy(c.cause(), c.KeyID, c.KeyName, c.SignIn)
	}
	return queue.AgentBy(c.cause(), c.Session, c.Turn, c.Agent)
}

// origin is the origin of what c makes (a session, a workspace): the agent's
// turn that made it, the step of a run that did, or none for the owner's own.
func (c *caller) origin() *event.Origin {
	if s := c.step; s != nil {
		return event.StepOrigin(s.Automation, s.Run, s.StepAsk.Step.Step, c.Session, c.Turn)
	}
	if c.Turn == "" {
		return nil
	}
	return &event.Origin{Kind: event.OriginAsked, Session: c.Session, Turn: c.Turn}
}

// keeps says a list keeps an item: c's policy lets it do action (the list's
// op) on the object on, the item (policy.Named). An item left out is not
// recorded as a refusal: the list was allowed, and shows what it may.
func (c *caller) keeps(action, on string) bool {
	return c.Decide(policy.Ask{Action: action, On: on}).Allow
}

// decide asks policy.Decide whether c may do action on the object on ("" for
// an untyped action), for a handler that finds it in the body or the record:
// it says yes, or answers 403, records action.refused, and says no.
func (c *caller) decide(a *API, w http.ResponseWriter, action, on string) bool {
	return c.decideAsk(a, w, policy.Ask{Action: action, On: on})
}

func (c *caller) decideAsk(a *API, w http.ResponseWriter, ask policy.Ask) bool {
	d := c.Decide(ask)
	if !d.Allow {
		a.refuse(w, c, ask, d)
	}
	return d.Allow
}

// inSessionOn is the object a thing of session is asked as: the session
// itself, or, for a thing of no session, no typed object.
func inSessionOn(session string) string {
	if session == "" {
		return ""
	}
	return policy.Named(policy.Session, session)
}

// decideIn is decide of a thing of session: its session decides it, once.
// Every route whose object belongs to a session asks through it, at the door
// or in its handler (route.in, TestEveryRouteAsksItsSession).
func (c *caller) decideIn(a *API, w http.ResponseWriter, action, session string) bool {
	return c.decide(a, w, action, inSessionOn(session))
}

// keepsIn says a list or a stream keeps an item of session, or of none. An
// item left out is not recorded as a refusal.
func (c *caller) keepsIn(action, session string) bool {
	return c.keeps(action, inSessionOn(session))
}

// The sides of a refusal: whose act was refused.
const (
	// sideAsker: a key acting for itself, or a turn asking for a turn.
	sideAsker = "asker"
	// sideAgent: a turn's own action.
	sideAgent = "agent"
)

// refuse answers a refusal by policy.Decide with 403, in one shape: the
// action, the object, the line and the key that hold it, whose act it was and
// the chain. It records the same as an action.refused event, a refused read too,
// but for one like it within a minute (refusalCounts). The line is the policy's own words and the object a name the route
// checked: neither quotes a header, and no secret is in either.
func (a *API) refuse(w http.ResponseWriter, c *caller, ask policy.Ask, d policy.Decision) {
	a.recordRefusal(c, ask, d, "")
	writeJSON(w, http.StatusForbidden, a.refusalOf(c, ask, d))
}

// refusalOf is the body of refuse's answer.
func (a *API) refusalOf(c *caller, ask policy.Ask, d policy.Decision) Error {
	what := ask.Action
	if what == policy.Use {
		_, name, _ := strings.Cut(ask.On, "::")
		what = "use " + name + " at level " + ask.Level.String()
	}
	why := d.Rule
	switch {
	case d.Key == "":
	case strings.HasPrefix(d.Rule, d.Key+" forbid "):
		why = d.Key + " forbids it"
	case strings.HasSuffix(d.Rule, ": no allow matches"):
		why = d.Key + " does not allow it"
	}
	if c.saved {
		why = "a key it acts with does not allow it"
	}
	out := Error{Error: a.calls(c) + " may not " + what + ": " + why + ".", Action: ask.Action, On: ask.On, Rule: d.Rule, Side: sideAsker}
	if c.Turn != "" && ask.Action != "startTurn" {
		out.Side = sideAgent
	}
	for i := len(c.Chain) - 1; i >= 0; i-- {
		out.Chain = append(out.Chain, c.Chain[i].Key)
	}
	return out
}

// calls is c by name, for a sentence: its agent's, or its key's. A text that is kept
// names neither.
func (a *API) calls(c *caller) string {
	if c.saved {
		return "This caller"
	}
	if c.Turn == "" {
		if c.KeyName != "" {
			return "The key " + c.KeyName
		}
		return "This caller"
	}
	if a.cfg.Agents != nil && c.Agent != "" {
		if ag, err := a.cfg.Agents.Get(c.Agent); err == nil && ag.Name != "" {
			return ag.Name
		}
	}
	return "This turn"
}

// recordRefusal records a refusal by policy.Decide as action.refused, for
// refuse, and for a route that answers without the refused part, such as a
// models list asked to refresh that serves what is kept. tool is the call of a use,
// such as github_git_push, or "".
func (a *API) recordRefusal(c *caller, ask policy.Ask, d policy.Decision, tool string) {
	if a.cfg.Store == nil {
		return
	}
	r := a.refusalOf(c, ask, d)
	who, kind := c.Turn, ""
	if who == "" {
		who = c.KeyID
	}
	if ask.Action == policy.Use {
		kind = "tool:" + ask.Level.String()
	}
	a.refused.note(a.cfg.Now(), func(left int) error {
		return a.recordChanged(event.Event{Kind: event.ActionRefused, Action: r.Action, Resource: r.On, Rule: r.Rule, PolicySide: r.Side, PolicyChain: r.Chain, ToolName: tool, IntegrationKind: kind, Repeats: left, By: jobs.EventBy(c.actor())},
			"action.refused action=%s", ask.Action)
	}, who, r.Action, r.On, r.Rule, tool, kind)
}

// lists says a tool on rt is in the list c sees: a route c's policy may
// call on some resource (askOf with no place known: every item of its
// type). Only discovery: the route decides each call.
func (c *caller) lists(rt *route) bool {
	res := ""
	if rt.res != "" {
		res = policy.Every(rt.res)
	}
	return c.keeps(rt.asks(), res)
}

// limits are what a turn's request is held to beyond its key's lines: its
// place in its request tree, and where its edits land. None is an action a
// line could name: what the caller may do is policy.Decide's.
type limits interface {
	// ask checks a POST /api/v0/turns body, and gives the links of the job
	// it makes. ok false has answered.
	ask(a *API, w http.ResponseWriter, body *TurnRequest) (links queue.Links, ok bool)
	// watch checks a POST /api/v0/ons body, and gives the session the
	// replies go to and who made the on. ok false has answered.
	watch(a *API, w http.ResponseWriter, body *OnRequest) (to string, ok bool)
	// machines is the machine reach of the grant, for what is a machine's
	// rather than a workspace's (its folders, its home): every machine, one
	// machine, or only the folders of its own workspace: none, for a turn in
	// scratch.
	machines(a *API) (machineReach, error)
	// makes checks a workspace the body asks for. ok false has answered.
	makes(a *API, w http.ResponseWriter, body *WorkspaceRequest) bool
	// home is the workspace a session opens in when the body names none, or
	// "" when the grant has none. ok false has answered.
	home(a *API, w http.ResponseWriter) (ids.WorkspaceID, bool)
}

// noLimits are the owner's own: none.
type noLimits struct{}

func (noLimits) ask(*API, http.ResponseWriter, *TurnRequest) (queue.Links, bool) {
	return queue.Links{}, true
}
func (noLimits) watch(_ *API, w http.ResponseWriter, body *OnRequest) (string, bool) {
	if body.Session == "" {
		writeError(w, http.StatusBadRequest, "session is required: where to deliver the replies")
		return "", false
	}
	return body.Session, true
}
func (noLimits) machines(*API) (machineReach, error) { return machineReach{every: true}, nil }
func (noLimits) makes(*API, http.ResponseWriter, *WorkspaceRequest) bool {
	return true
}
func (noLimits) home(*API, http.ResponseWriter) (ids.WorkspaceID, bool) { return "", true }

// agentLimits are an agent turn's: the limits of tokens.go.
type agentLimits struct {
	a *API
	g run.Grant
}

func (l agentLimits) ask(a *API, w http.ResponseWriter, body *TurnRequest) (queue.Links, bool) {
	return a.askChecks(w, l.g, body)
}

// watch: an agent may watch any session its key lets it, and have the replies
// delivered to its own when the body names none. A delivered reply starts a
// turn there, so the session it goes to is held as any work it sends is
// (worksInSession). Registering it is free; each turn it delivers is work its
// turn asked for (queue/asked.go, deliverResult).
func (l agentLimits) watch(a *API, w http.ResponseWriter, body *OnRequest) (string, bool) {
	to := body.Session
	if to == "" {
		to = l.g.Session
	}
	in, err := a.worksInSession(l.g, to)
	switch {
	case err != nil:
		a.internal(w)
	case !in:
		writeError(w, http.StatusForbidden, turnDeliverRefused)
	}
	return to, err == nil && in
}

// machines: a turn that works in the folder as it is has every machine, as the
// person does. One in scratch has the folders of its own workspace only,
// so none, and never the machine's home: a runner looks at a disk with no
// box, so this is what keeps the box's folders the turn's own there too.
func (l agentLimits) machines(a *API) (machineReach, error) {
	if l.g.InFolder {
		return machineReach{every: true}, nil
	}
	ownID, found, err := a.workspaceOf(l.g.Session)
	if err != nil || !found {
		return machineReach{}, err
	}
	own, found, err := a.cfg.Store.Workspace(ownID)
	if err != nil || !found {
		return machineReach{}, err
	}
	refs := map[string]bool{}
	for _, f := range own.Folders {
		if f.FolderRef != "" {
			refs[f.FolderRef] = true
		}
	}
	if own.FolderRef != "" {
		refs[own.FolderRef] = true
	}
	return machineReach{machine: a.machineOf(own), folders: refs}, nil
}

// machineReach is a grant's reach over what is a machine's: every machine;
// one machine, whole (folders nil); or, on that machine, only the folders
// named.
type machineReach struct {
	every   bool
	machine string
	folders map[string]bool
}

// folder says the reach holds the folder ref on machine.
func (m machineReach) folder(machine, ref string) bool {
	if m.every {
		return true
	}
	if m.machine == "" || machine != m.machine {
		return false
	}
	return m.folders == nil || m.folders[ref]
}

// home says the reach holds machine's home: the whole machine.
func (m machineReach) home(machine string) bool {
	return m.every || m.folders == nil && m.machine != "" && machine == m.machine
}

func (l agentLimits) makes(a *API, w http.ResponseWriter, body *WorkspaceRequest) bool {
	return a.workspaceAuthority(w, l.g, body)
}

// home: an ask opens its session beside the asker, in its own workspace.
func (l agentLimits) home(a *API, w http.ResponseWriter) (ids.WorkspaceID, bool) {
	ws, found, err := a.cfg.Store.WorkspaceOf(ids.SessionID(l.g.Session))
	if err != nil {
		a.internal(w)
		return "", false
	}
	if !found {
		writeError(w, http.StatusForbidden, "a turn token has no workspace to create a session in")
		return "", false
	}
	return ws, true
}

// callerFor is the caller grant g makes, with its limits: none for an API key's,
// and an agent's for any other.
func (a *API) callerFor(g run.Grant) *caller {
	if g.KeyID != "" {
		return &caller{Grant: g, limits: noLimits{}}
	}
	return &caller{Grant: g, limits: agentLimits{a: a, g: g}}
}

// allow is the one door: it asks policy.Decide whether r's grant may do rt's
// action on the object r names (askOf), and says why not. The request it returns
// carries the caller, for the handler.
func (a *API) allow(w http.ResponseWriter, r *http.Request, rt *route, id string, g run.Grant) (*http.Request, bool) {
	c, step := r.Context().Value(stepKey{}).(*caller)
	if !step {
		c = a.callerFor(g)
	}
	// The session query's shape is checked for every grant: the resource
	// is read from it.
	if rt.at == atSessionQuery {
		if _, _, ok := sessionQuery(w, r); !ok {
			return nil, false
		}
	}
	ask, ok := a.askOf(w, r, rt, id, c)
	switch {
	case !ok:
		return nil, false
	case rt.always:
	case rt.in == inWorkspace:
		if !a.decideWorkspace(w, c, rt.op, ids.WorkspaceID(id)) {
			return nil, false
		}
	case !c.decideAsk(a, w, ask):
		return nil, false
	}
	return r.WithContext(context.WithValue(r.Context(), callerKey{}, c)), true
}

// grantOwner is the owner id every grant names: the record's one owner.
func (a *API) grantOwner() ids.OwnerID {
	if a.cfg.Store == nil {
		return ""
	}
	return ids.OwnerID(a.cfg.Store.Owner())
}

// asks is the action rt is decided as: its op, or the one it names.
func (rt *route) asks() string {
	if rt.action != "" {
		return rt.action
	}
	return rt.op
}

// askOf is what the door asks Decide for request r on rt: the object the path names (a session's {id}; a turn's session; a
// key's {id}, with its name; an agent's {id}, by its name; the session
// query), or every item of rt's type (policy.Every) for a list, a create or a
// route whose body names the item, whose handler then asks about the item
// itself; no object for a route on none. A workspace is asked by its sessions
// (decideWorkspace), not here. A turn the record and the queue do not hold is
// answered 404 here; ok is false once it has answered.
func (a *API) askOf(w http.ResponseWriter, r *http.Request, rt *route, id string, c *caller) (ask policy.Ask, ok bool) {
	ask.Action = rt.asks()
	failed := func(err error) (policy.Ask, bool) {
		if err == nil || errors.Is(err, queue.ErrNotFound) {
			writeError(w, http.StatusNotFound, noTurn)
		} else {
			a.internal(w)
		}
		return ask, false
	}
	in := func(session string) (policy.Ask, bool) {
		ask.On = inSessionOn(session)
		return ask, true
	}
	switch rt.at {
	case atSession:
		return in(id)
	case atTurn:
		asked := ""
		if q := r.URL.Query(); q.Has("session") {
			if vs := q["session"]; len(vs) != 1 {
				writeError(w, http.StatusForbidden, turnSessionTwice)
				return ask, false
			}
			asked = q.Get("session")
		}
		s, err := a.sessionOfTurn(id, asked)
		if err != nil || s == "" {
			return failed(err)
		}
		return in(s)
	case atJob:
		if a.cfg.Queue == nil {
			writeError(w, http.StatusNotFound, noTurns)
			return ask, false
		}
		j, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, id)
		if err != nil {
			return failed(err)
		}
		return in(string(j.Spec.Session))
	case atWorkspace:
		return ask, true
	case atRun:
		name, found, err := a.automationOfRun(id)
		if err != nil {
			a.internal(w)
			return ask, false
		}
		// One that is not there is asked as every automation's, and its handler
		// answers 404.
		if ask.On = policy.Every(policy.Automation); found {
			ask.On = policy.Named(policy.Automation, name)
		}
		return ask, true
	case atSessionQuery:
		if q := r.URL.Query(); q.Has("session") {
			return in(q.Get("session"))
		}
	}
	switch {
	case rt.res == "":
	case rt.fresh:
		ask.On = policy.New(rt.res)
	case rt.in == inBody || rt.in == inItems, id == "" || !strings.Contains(rt.path, "{id}"), rt.res == policy.Model:
		// {id} of a route whose handler finds the session names an on, not a
		// session.
		ask.On = policy.Every(rt.res)
	case rt.res == policy.Agent:
		ask.On = a.agentResource(ids.AgentID(id))
	case rt.res == policy.KeyType:
		if policy.Everything(c.Chain) {
			ask.On = policy.Named(policy.KeyType, id)
		} else {
			var err error
			if ask.On, ask.Also, err = a.keyNames(id); err != nil {
				a.internal(w)
				return ask, false
			}
		}
	default:
		ask.On = policy.Named(rt.res, id)
	}
	return ask, true
}

// keyNames are key id as a line names it: by its id, and by its name when it
// is kept, a revoked one's too (GET /keys/{id}/made answers for one).
func (a *API) keyNames(id string) (on, also string, err error) {
	on = policy.Named(policy.KeyType, id)
	if a.cfg.Keys == nil {
		return on, "", nil
	}
	name, err := a.cfg.Keys.KeyName(queue.DefaultTeam, id)
	if errors.Is(err, queue.ErrNotFound) {
		return on, "", nil
	}
	if err != nil {
		return "", "", err
	}
	also = policy.Named(policy.KeyType, name)
	return on, also, nil
}

// decideWorkspace asks policy.Decide whether c may do action on workspace ws:
// it holds its sessions' work (its changes, its applies), so each of them is
// asked, and one that refuses refuses it. A workspace of no session is no
// typed object: only a line with no on matches it. One read of the record
// names them.
func (a *API) decideWorkspace(w http.ResponseWriter, c *caller, action string, ws ids.WorkspaceID) bool {
	sessions, err := a.cfg.Store.SessionsIn(ws)
	if err != nil {
		a.internal(w)
		return false
	}
	if len(sessions) == 0 {
		return c.decideIn(a, w, action, "")
	}
	for _, s := range sessions {
		if !c.decideIn(a, w, action, s) {
			return false
		}
	}
	return true
}

// agentResource is saved agent id as a line names it: Agent::<name>. One
// that is not saved is named by its id, which its route then answers 404.
func (a *API) agentResource(id ids.AgentID) string {
	if a.cfg.Agents != nil {
		if ag, err := a.cfg.Agents.Get(id); err == nil && ag.Name != "" {
			return policy.Named(policy.Agent, ag.Name)
		}
	}
	return policy.Named(policy.Agent, string(id))
}

// inSession is where a route's resource sits among sessions (route.in), so
// the rule that a rule on a session holds for everything in it has one place
// per route to be read from.
type inSession uint8

const (
	// inUnset: the route says nothing; the table's check refuses it.
	inUnset inSession = iota
	// inNone: the route is decided on no session (a key, an agent, a setting,
	// a runner, a transport whose calls are routes; startTurn, which is
	// decided on the agent it starts, in a session that goes on too).
	inNone
	// inPath: its {id} is a session; the door asks Session::{id}.
	inPath
	// inTurn: its {id} is a turn; the door asks its session.
	inTurn
	// inQuery: the session query; the door asks the session it names, and
	// without one the handler leaves out each item of a session it may not
	// read (caller.keepsIn).
	inQuery
	// inBody: the body or the record names the session; the handler asks
	// (caller.decideIn).
	inBody
	// inItems: a list; the handler leaves out each item of a session it may
	// not read (caller.keepsIn, caller.keeps).
	inItems
	// inWorkspace: its {id} is a workspace; the door asks every session of it
	// (decideWorkspace).
	inWorkspace
)

// String is in as the description names it (x-agentbus-session).
func (in inSession) String() string {
	return [...]string{"", "none", "path", "turn", "query", "body", "items", "workspace"}[in]
}
