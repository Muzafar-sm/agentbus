package api

// Who reads an event (DESIGN_policy.md, section 4). An event of a session is the
// session's, as everything in it is: a caller reads it when its policy lets it
// read that session's events. An event of no session is read by whoever may
// read what it holds: each kind names here the read that guards its contents,
// and the object. A kind that names none is served only to a caller that holds
// everything, so a new kind shows nothing until someone says who may read it
// (TestEveryKindSaysWhoReadsIt).
//
// Both routes that serve events as the record holds them ask here: the stream
// (GET /api/v0/events) and a session's page (GET /api/v0/sessions/{id}/events).
// Every other read of the record serves a view of its own, decided as that
// route's action.

import (
	"encoding/json"
	"strings"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// eventReader is one caller's reads of one request's events.
type eventReader struct {
	a *API
	c *caller
	// action is the route's own, asked of each event's session.
	action string
	// all: the caller holds everything, on every machine, so nothing is asked
	// per event.
	all bool
	// sessions are the answers for each session, and keys the names of keys
	// that lines may name: both are asked once per request. A change of the
	// caller's policy applies to its next request.
	sessions map[string]bool
	keys     map[string]string
	// turns are the sessions of turns, and runs the automations of runs, found once
	// and never changed.
	turns, runs map[string]string
	// sent are the fields shows changed, by their JSON names: a text or a list as it
	// is told, nil for one left out.
	sent map[string]any
}

// eventsFor is c's reads of the events a route serves; action is the route's.
func (a *API) eventsFor(c *caller, action string) *eventReader {
	return &eventReader{a: a, c: c, action: action, all: policy.Everything(c.Chain) && c.InFolder, sessions: map[string]bool{}, keys: map[string]string{}, turns: map[string]string{}, runs: map[string]string{}, sent: map[string]any{}}
}

// serves is the event data holds as the caller is sent it, ok false when it may
// not read it: as the record holds it, less a field its guard left out (by), and
// its error as they may read it (reason). One that cannot be read is served to a
// caller that holds everything alone.
func (r *eventReader) serves(data []byte) (out []byte, ok bool) {
	if r.all {
		return data, true
	}
	var of struct {
		Session string     `json:"session"`
		Kind    event.Kind `json:"kind"`
	}
	if json.Unmarshal(data, &of) != nil {
		return nil, false
	}
	if of.Session != "" && of.Kind != event.SessionCreated {
		return data, r.session(of.Session)
	}
	var e event.Event
	if json.Unmarshal(data, &e) != nil {
		return nil, false
	}
	clear(r.sent)
	if e.Session != "" { // one that names the keys it belongs to
		if !r.session(e.Session) || !r.shows(&e, r.action) {
			return nil, false
		}
	} else if guard := eventGuards[e.Kind]; guard == nil || !guard(r, &e) {
		return nil, false
	}
	if e.Error != "" && (e.On != nil || e.Automation != nil) {
		if text := r.reason(e.Error, r.a.keptOf(&e)); text != e.Error {
			r.sent["error"] = text
		}
	}
	for path, told := range r.sent {
		var err error
		if data, err = resent(data, path, told); err != nil {
			return nil, false
		}
	}
	return data, true
}

// resent is the JSON object data with text in place of the field at path, its names
// joined with dots, or without that field for nil.
func resent(data []byte, path string, told any) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, err
	}
	name, below, deep := strings.Cut(path, ".")
	var err error
	if deep {
		fields[name], err = resent(fields[name], below, told)
	} else if delete(fields, name); told != nil {
		fields[name], err = json.Marshal(told)
	}
	if err != nil {
		return nil, err
	}
	return json.Marshal(fields)
}

// keptOf is what decides who reads the error of e, an event of an on or an
// automation. A key that cannot be read now is none.
func (a *API) keptOf(e *event.Event) kept {
	if e.On != nil {
		key, _ := a.cfg.Queue.OnKey(queue.DefaultTeam, e.On.ID)
		return kept{of: e.ErrorOf, key: key, automation: e.On.Automation}
	}
	of, id := e.Automation, runStartedID(e.Automation.Run)
	if of.Run == "" {
		id = automationAddedID(of.ID)
	}
	k := kept{of: e.ErrorOf, automation: of.Name}
	if evs, err := a.cfg.Store.EventsByID(id); err == nil && len(evs) > 0 {
		k.key = evs[0].Automation.KeyID
	}
	return k
}

// eventGuard says whether r's caller may read what e, an event of no session,
// holds, and takes out of e what is left out for it (shows).
type eventGuard func(r *eventReader, e *event.Event) bool

// eventGuards is every kind's. The action named is the one that reads the same
// facts on the API.
var eventGuards = map[event.Kind]eventGuard{
	// A key's own policy, its name and its version.
	event.KeyCreated:    byKey,
	event.KeyUpdated:    byKey,
	event.KeyRevoked:    byKey,
	event.SignInCreated: byKey,
	event.SignInEnded:   byKey,
	// It quotes a line of a key's policy and names the keys above the one that
	// asked, so it is read as those keys are; and it names an object, so that
	// one's own read is asked too. No route lists refusals: GET /keys/{id} is
	// where the line it quotes is read.
	event.ActionRefused: func(r *eventReader, e *event.Event) bool {
		if e.By != nil && e.By.KeyID != "" && !r.key(e.By.KeyID, e.By.KeyName) {
			return false
		}
		if len(e.PolicyChain) == 0 && !r.may("listKeys", policy.Every(policy.KeyType)) {
			return false
		}
		for _, id := range e.PolicyChain {
			if strings.HasPrefix(id, "key_") && !r.key(id, "") {
				return false // any other link is no key: a mode's, in a record from 0.7.3
			}
		}
		return r.object(e.Resource)
	},
	// The code makes a key.
	event.SignInCodeMade: asks("listKeys", policy.Every(policy.KeyType)),

	event.SettingsChanged: func(r *eventReader, e *event.Event) bool {
		switch e.Setting {
		case settings.SettingPermissions:
			return r.may("getSettings", "")
		case settings.SettingAgents:
			for _, k := range e.Keys {
				id, _, _ := strings.Cut(k, ".")
				if !r.agent(ids.AgentID(id)) {
					return false
				}
			}
			return len(e.Keys) > 0
		}
		return r.may("getSettings", "")
	},
	event.SecretSet:     asks("listSecrets", ""),
	event.SecretRemoved: asks("listSecrets", ""),
	// Through an integration with no turn: the read of its tools, a key's call.
	event.IntegrationAdded:     byIntegration,
	event.IntegrationRemoved:   byIntegration,
	event.IntegrationRequested: byIntegration,
	event.IntegrationCompleted: byIntegration,
	// Its tools were read, so its secret was set then.
	event.IntegrationToolUnoffered: func(r *eventReader, _ *event.Event) bool {
		return r.may("getIntegration", "") && r.may("listSecrets", "")
	},

	event.RunnerEnrolled: asks("listRunners", ""),
	event.RunnerGone:     asks("listRunners", ""),
	event.RunnerBack:     asks("listRunners", ""),
	event.RunnerAsked:    asks("listRunners", ""),
	event.RunnerDeclined: asks("listRunners", ""),
	event.RunnerReported: asks("listRunners", ""),
	event.RunnerRemoved:  asks("listRunners", ""),
	event.FolderRegistered: func(r *eventReader, e *event.Event) bool {
		reach, err := r.c.limits.machines(r.a)
		return err == nil && r.may("listFolders", "") && reach.folder(e.Machine, e.FolderRef)
	},
	event.PlanUsage:             asks("listPlanUsage", ""),
	event.SubscriptionConnected: asks("listSubscriptions", ""),
	event.SubscriptionFailed:    asks("listSubscriptions", ""),

	// Facts of a turn, an on or a command, which carry no session so that what
	// waits on them reads them: job_session, or who asked, names theirs.
	event.TurnAsked:    byTurn,
	event.TurnTaken:    byTurn,
	event.TurnEnded:    byTurn,
	event.OnRegistered: byOn,
	event.OnRemoved:    byOn,
	event.OnSkipped:    byOn,
	// A run's events hold its steps' results, as GET of the run does: whoever
	// may read the run reads them.
	event.AutomationAdded:        byAutomation("getAutomation"),
	event.AutomationRemoved:      byAutomation("getAutomation"),
	event.AutomationRunStarted:   byAutomation("getRun"),
	event.AutomationStepStarted:  byAutomation("getRun"),
	event.AutomationStepEnded:    byAutomation("getRun"),
	event.AutomationRunEnded:     byAutomation("getRun"),
	event.AutomationRunDelivered: byAutomation("getRun"),
	event.CommandEnded: func(r *eventReader, e *event.Event) bool {
		return e.Origin != nil && e.Origin.Session != "" && r.c.keepsIn("getCommand", e.Origin.Session)
	},
	// A drop holds one count and the sessions it may have been of, so it is
	// read by a caller that may read every one of them.
	event.EventsDropped: func(r *eventReader, e *event.Event) bool {
		if e.AllSessions || len(e.Sessions) == 0 {
			return r.session("")
		}
		for _, s := range e.Sessions {
			if !r.session(s) {
				return false
			}
		}
		return true
	},

	// Facts of a workspace: every session's work in it.
	event.WorkspaceCreated:   byWorkspace("getWorkspace"),
	event.WorkspaceClosed:    byWorkspace("getWorkspace"),
	event.WorkspaceFailed:    byWorkspace("getWorkspace"),
	event.WorkspaceKept:      byWorkspace("getWorkspace"),
	event.WorkspaceApplied:   byWorkspace("workspaceChanges"),
	event.WorkspaceDiscarded: byWorkspace("workspaceChanges"),
	event.WorkspaceUpdated:   byWorkspace("workspaceChanges"),
	event.WorkspaceSnapshot:  byWorkspace("workspaceChanges"),
	event.ChangesPreviewed:   byWorkspace("workspaceChanges"),
	event.FilesRemoved: func(r *eventReader, e *event.Event) bool {
		if e.Removed != nil && e.Removed.Agent != "" {
			return r.agent(e.Removed.Agent)
		}
		return e.Workspace != "" && r.workspace("getWorkspace", e.Workspace)
	},

	// These are always of a session. One that names none is of no session
	// anyone can be asked about.
	event.TurnStarted:          ofASession,
	event.ModelRequested:       ofASession,
	event.ModelResponded:       ofASession,
	event.ToolRequested:        ofASession,
	event.ToolCompleted:        ofASession,
	event.TurnCompleted:        ofASession,
	event.SessionRegistered:    ofASession,
	event.RunStarted:           ofASession,
	event.RunEnded:             ofASession,
	event.SchemaUnexpected:     ofASession,
	event.ReplayFailed:         ofASession,
	event.HistoryShortened:     ofASession,
	event.HistoryCompacted:     ofASession,
	event.HistoryMissing:       ofASession,
	event.NoteHeld:             ofASession,
	event.ToolRefused:          ofASession,
	event.ApprovalRequested:    ofASession,
	event.ApprovalDecided:      ofASession,
	event.ToolsListed:          ofASession,
	event.ToolServed:           ofASession,
	event.ContextAdded:         ofASession,
	event.NetworkRefused:       ofASession,
	event.CallRefused:          ofASession,
	event.VendorCalled:         ofASession,
	event.CommandQueued:        ofASession,
	event.CommandStarted:       ofASession,
	event.CommandRan:           ofASession,
	event.CommandFailed:        ofASession,
	event.TurnChanged:          ofASession,
	event.TurnApplied:          ofASession,
	event.RecordLeftOut:        ofASession,
	event.WallRefused:          ofASession,
	event.DeliveryRefused:      ofASession,
	event.SessionCreated:       ofASession,
	event.SessionRenamed:       ofASession,
	event.SessionStatusChanged: ofASession,
	event.SessionAgent:         ofASession,
	event.SessionArchived:      ofASession,
}

func ofASession(*eventReader, *event.Event) bool { return false }

// asks is a kind whose contents one read guards, on the object on.
func asks(action, on string) eventGuard {
	return func(r *eventReader, _ *event.Event) bool { return r.may(action, on) }
}

func byKey(r *eventReader, e *event.Event) bool { return r.key(e.KeyID, e.KeyName) }

// byIntegration asks for the version of a secret too, which the integration
// itself shows only to a caller that may list secrets (viewOf).
func byIntegration(r *eventReader, e *event.Event) bool {
	return r.may("getIntegration", "") && (e.SecretVersion == "" || r.may("listSecrets", ""))
}

func byTurn(r *eventReader, e *event.Event) bool {
	session := e.JobSession
	if session == "" { // an older record's
		var err error
		if session, err = r.a.sessionOfTurn(e.Turn, ""); err != nil {
			return false
		}
	}
	return session != "" && r.c.keepsIn("getTurn", session)
}

// byOn asks as GET /api/v0/ons does.
func byOn(r *eventReader, e *event.Event) bool {
	return e.On != nil && r.c.keepsIn("listOns", e.JobSession) && r.shows(e, "listOns")
}

func byAutomation(action string) eventGuard {
	return func(r *eventReader, e *event.Event) bool {
		return e.Automation != nil && r.may(action, policy.Named(policy.Automation, e.Automation.Name)) && r.shows(e, "getTurn")
	}
}

// found is of(id), kept in at once it is known; "" for a thing that is not there.
func found(at map[string]string, id string, of func(string) (string, error)) string {
	v, ok := at[id]
	if !ok {
		var err error
		if v, err = of(id); err == nil && v != "" {
			at[id] = v
		}
	}
	return v
}

// run says the caller reads run id.
func (r *eventReader) run(id string) bool {
	name := found(r.runs, id, func(id string) (string, error) {
		name, _, err := r.a.automationOfRun(id)
		return name, err
	})
	return name != "" && r.may("getRun", policy.Named(policy.Automation, name))
}

// turn says the caller may do action in the session of turn id.
func (r *eventReader) turn(action, id string) bool {
	session := found(r.turns, id, func(id string) (string, error) { return r.a.sessionOfTurn(id, "") })
	return session != "" && r.c.keepsIn(action, session)
}

// automation says the caller reads the automation of this name, there or not.
func (r *eventReader) automation(name string) bool {
	return r.may("getAutomation", policy.Named(policy.Automation, name))
}

// agentCalled says the caller reads the agent a text names, by its name in any
// letters or by its id.
func (r *eventReader) agentCalled(name string) bool {
	id, why := r.a.namedAgentID(ids.AgentID(name))
	if why != "" {
		return r.may("getAgent", policy.Named(policy.Agent, name))
	}
	return r.agent(id)
}

// seenBy is c's reads for an answer that names things c did not: agents, sessions,
// automations. The rule of each: what c may not read is answered as what is not
// there, in the same words.
func (a *API) seenBy(c *caller) *eventReader { return a.eventsFor(c, "getSession") }

// agentNamed is the saved agent name names, by its name or its id; seen is false
// when there is none, and alike when the caller may not read it.
func (r *eventReader) agentNamed(name string) (id ids.AgentID, seen bool) {
	id, why := r.a.namedAgentID(ids.AgentID(name))
	if why != "" {
		return "", false
	}
	if _, err := r.a.resolveAgent(id); err != nil {
		return "", false
	}
	return id, r.agentCalled(name)
}

// automationNamed is the automation of that name, alike.
func (r *eventReader) automationNamed(name string) (automation, bool, error) {
	if !r.automation(name) {
		return automation{}, false, nil
	}
	return r.a.liveAutomation(name)
}

func byWorkspace(action string) eventGuard {
	return func(r *eventReader, e *event.Event) bool {
		return e.Workspace != "" && r.workspace(action, e.Workspace)
	}
}

func (r *eventReader) may(action, on string) bool {
	return r.c.Decide(policy.Ask{Action: action, On: on}).Allow
}

// session says the caller reads the events of session, or of none in particular
// for "".
func (r *eventReader) session(session string) bool {
	keep, ok := r.sessions[session]
	if !ok {
		keep = r.c.keepsIn(r.action, session)
		r.sessions[session] = keep
	}
	return keep
}

// key says the caller reads key id. A line may name a key by its name, so one
// whose name is not known is not read.
func (r *eventReader) key(id, name string) bool {
	if name == "" {
		var ok bool
		if name, ok = r.keys[id]; !ok {
			if r.a.cfg.Keys == nil {
				return false
			}
			var err error
			if name, err = r.a.cfg.Keys.KeyName(queue.DefaultTeam, id); err != nil {
				return false
			}
			r.keys[id] = name
		}
	}
	return r.c.readsKey(queue.Key{ID: id, Name: name})
}

// agent says the caller reads agent id, a removed one by the name it had. One
// that has none, such as a command, is named by its id.
func (r *eventReader) agent(id ids.AgentID) bool {
	if r.a.cfg.Agents == nil {
		return false
	}
	name := r.a.cfg.Agents.Name(id)
	if name == "" {
		name = string(id)
	}
	return r.may("getAgent", policy.Named(policy.Agent, name))
}

// workspace says the caller may do action in every session of ws
// (decideWorkspace).
func (r *eventReader) workspace(action, ws string) bool {
	in, err := r.a.cfg.Store.SessionsIn(ids.WorkspaceID(ws))
	if err != nil {
		return false
	}
	for _, s := range in {
		if !r.c.keepsIn(action, s) {
			return false
		}
	}
	return len(in) > 0 || r.c.keepsIn(action, "")
}

// object says the caller reads the object a refusal names, by its type; one that
// stands for a whole type, or is of none, names nothing.
func (r *eventReader) object(on string) bool {
	typ, name, _ := strings.Cut(on, "::")
	if name == "" || name == "*" {
		return true
	}
	switch typ {
	case policy.Session:
		return r.session(name)
	case policy.Agent:
		return r.may("getAgent", on)
	case policy.Automation:
		return r.may("getAutomation", on)
	case policy.Integration:
		return r.may("getIntegration", "") // as its route asks
	case policy.KeyType:
		if strings.HasPrefix(name, "key_") {
			return r.key(name, "")
		}
		return r.may("getKey", on)
	}
	return true
}
