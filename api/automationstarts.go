package api

// An automation a schedule or an event starts. Its ons are made as it is added
// (queue/starts.go says when they fire and what a restart does); here is what its
// steps will ask, and how a firing starts a run.
//
// It has no key of its own: it belongs to the key that added it, and its runs act
// with that key, as it is when each step starts. So who adds it must be allowed
// what its steps ask (needsOf), or nothing is made, and a file that starts by
// itself writes out each agent, each integration and each automation it uses:
// what fills one in as it runs is the words of an agent or a service, and nobody
// looks on.
//
// Nobody gains by it. Added by a turn, its runs reach no further than that
// turn, as a run the turn starts does (runCaller). An event is heard only of a
// session that key may watch (registerOn), asked at each firing, and all it
// gives a run is the turn, its session and its agent's name.

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/toolreg"
)

// What starts a run (event.Automation.Trigger).
const (
	byCall     = "call"
	byStep     = "step"
	bySchedule = "schedule"
	byEvent    = "event"
)

const (
	chosenByInput  = "is filled in as it runs, and what an automation a schedule or an event starts will ask of your key is checked as it is added; write it out"
	automationGone = "the automation was removed"
	addCutShort    = "control stopped while it was being added, so nothing of it was made; add it again"
)

var errAutomationGone = errors.New("api: the automation was removed")

// given is the text a step gives v, a value of its call. fixed is false when an
// input of the run, a step or an event fills it.
func (c stepCall) given(s packages.AutomationStep, v any) (text string, fixed bool) {
	text, _ = v.(string)
	refs, alone, _ := toolreg.FileRefs(text)
	switch {
	case len(refs) == 0:
		return text, true
	case c.schema == nil || !alone:
		return text, false
	}
	w, there := s.With[refs[0].Name]
	if !there {
		props, _ := c.schema["properties"].(map[string]any)
		prop, _ := props[refs[0].Name].(map[string]any)
		return toolreg.InputText(prop["default"]), true
	}
	text = toolreg.InputText(w)
	refs, _, _ = toolreg.FileRefs(text)
	return text, len(refs) == 0
}

// object is what a line that allows step s's call names: the agent of a turn it
// starts, or the session, agent, integration or automation its path does. typ is
// "" for a call that names none. A turn that sends a command names the harness it
// stands for, as the call itself does (readCommand). A command that is filled in as
// the run goes may come out as none, so beside what an agent's turn is sent, or a
// session whose agent would take it, which of the two it starts is not known.
func (c stepCall) object(s packages.AutomationStep) (typ, name string, fixed bool) {
	if c.turns() {
		if line, known := c.given(s, c.run.Fields["command"]); line != "" || !known {
			return policy.Agent, harness.Shell, known || !c.names(s, "agent", "prompt", "model")
		}
		name, fixed = c.given(s, c.run.Fields["agent"])
		return policy.Agent, name, fixed
	}
	if c.rt.at == atSession {
		typ = policy.Session
	} else if c.rt.at == atNone && slices.Contains([]string{policy.Agent, policy.Integration, policy.Automation}, c.rt.res) {
		typ = c.rt.res
	}
	i := slices.Index(strings.Split(c.rt.path, "/"), "{id}")
	if typ == "" || i < 0 {
		return "", "", true
	}
	name, fixed = c.given(s, strings.Split(c.run.Path, "/")[i])
	return typ, name, fixed
}

// names says step s's call gives one of fields a value, or may.
func (c stepCall) names(s packages.AutomationStep, fields ...string) bool {
	return slices.ContainsFunc(fields, func(f string) bool {
		text, fixed := c.given(s, c.run.Fields[f])
		return text != "" || !fixed
	})
}

// opens says step s's call may open a session with no folder named.
func (c stepCall) opens(s packages.AutomationStep) bool {
	for _, f := range []string{"session", "folder", "folder_ref"} {
		if text, fixed := c.given(s, c.run.Fields[f]); fixed && text != "" {
			return false
		}
	}
	return true
}

// checkFixed refuses a step of an automation that starts by itself when what it
// will ask of the key cannot be known.
func checkFixed(s packages.AutomationStep, c stepCall) *packages.Refusal {
	if c.rt == nil {
		return nil
	}
	typ, name, fixed := c.object(s)
	switch {
	case typ == "" || typ == policy.Session:
		return nil
	case !fixed && name == harness.Shell:
		return &packages.Refusal{Field: "with", Why: "whether it starts a command or an agent " + chosenByInput}
	case !fixed:
		return &packages.Refusal{Field: "with", Why: "the " + strings.ToLower(typ) + " it names " + chosenByInput}
	case name == "":
		return &packages.Refusal{Field: "with", Why: "names no " + strings.ToLower(typ) + ", and what an automation a schedule or an event starts will ask of your key is checked as it is added; name it"}
	}
	return nil
}

// asked is step s's call as the door will ask it, for its action and the object
// it is known to name: one not known yet is asked as every one of its type, so a
// line that refuses them all refuses it now, and one that refuses some, then.
func (c stepCall) asked(on string) policy.Ask {
	ask := policy.Ask{Action: c.rt.asks(), On: on}
	switch {
	case on != "" || c.rt.res == "":
	case c.rt.fresh:
		ask.On = policy.New(c.rt.res)
	default:
		ask.On = policy.Every(c.rt.res)
	}
	return ask
}

// ownStart is what an automation that starts by itself is added with: what its
// steps, and its ons, ask of the key that adds it.
type ownStart struct {
	needs  []policy.Ask
	filter *queue.OnFilter
	// lines are needs as a plan shows them to who adds it: an agent they may not
	// read by the word they sent for it, as one that is not there is. hidden are
	// those words, by the agent's own. Nothing is decided by either.
	lines  policy.Spec
	hidden map[string]string
}

// need adds ask, which a plan shows as on.
func (own *ownStart) need(ask policy.Ask, on string) {
	if slices.Contains(own.needs, ask) {
		return
	}
	own.needs = append(own.needs, ask)
	r := policy.Rule{Action: ask.Action, On: on}
	if ask.Action == policy.Use {
		r.Action = ask.Level.String()
	}
	if !slices.ContainsFunc(own.lines.Allow, func(x policy.Rule) bool { return x.String() == r.String() }) {
		own.lines.Allow = append(own.lines.Allow, r)
	}
}

// refused is the first of the needs that c's key refuses; ok is false for none.
func (own ownStart) refused(c *caller) (ask policy.Ask, d policy.Decision, ok bool) {
	for _, ask := range own.needs {
		if d := c.Decide(ask); !d.Allow {
			return ask, d, true
		}
	}
	return ask, d, false
}

// tell is text as lines says it.
func (own ownStart) tell(text string) string {
	for _, on := range sortedNames(own.hidden) {
		text = strings.ReplaceAll(text, on, own.hidden[on])
	}
	return text
}

// needsOf adds to own what the steps of p, whose every run has the inputs vals, ask
// of the key: each call of a step, and what the steps of an automation it runs
// ask, as they act with the same key. An agent is asked as the saved one it is, as
// its turn's start asks, and shown as c, who adds it, may read it. Any other thing
// c may not read is as if it were not there (eventReader).
func (a *API) needsOf(c *caller, own *ownStart, p packages.Package, vals map[string]any) *packages.Refusal {
	see := a.seenBy(c)
	own.hidden = map[string]string{}
	seen := map[string]bool{p.Package: true}
	var walk func(p packages.Package, vals map[string]any) *packages.Refusal
	walk = func(p packages.Package, vals map[string]any) *packages.Refusal {
		for i, s := range p.Steps {
			unknown := func(why string) *packages.Refusal {
				return &packages.Refusal{Field: "steps[" + strconv.Itoa(i) + "].uses", Why: why}
			}
			call, bad := stepCallOf(a.routes, a.stepTools(c), s)
			if bad == nil {
				bad = checkFixed(s, call)
			}
			if bad != nil {
				return &packages.Refusal{Field: "steps[" + strconv.Itoa(i) + "]." + bad.Field, Why: bad.Why}
			}
			if call.rt == nil {
				if call.kind == "" {
					return unknown("the integration " + call.run.Integration + " is not added here, or your key may not read it, so what its call asks is not known; add it first")
				}
				ask := useOf(call.run.Integration, call.kind)
				own.need(ask, ask.On)
				continue
			}
			if call.rt.always {
				continue
			}
			typ, name, fixed := call.object(s)
			on := ""
			if typ != "" && fixed {
				on = policy.Named(typ, name)
			}
			said := on
			ask := call.asked(on)
			if ag, command := agents.Command(ids.AgentID(name)); command && call.turns() {
				ask, said = c.turnAsk("", ag), ""
			} else if typ == policy.Agent {
				id, _ := a.namedAgentID(ids.AgentID(name))
				if on = a.agentResource(id); on != said {
					if _, seen := see.agentNamed(name); seen {
						said = on
					} else {
						own.hidden[on] = said
					}
				}
				ask = call.asked(on)
			}
			own.need(ask, said)
			if c.Turn != "" && call.turns() {
				// With the inputs filled: a session one of them names is no new one.
				filled := s
				with, _ := toolreg.FillInputs(s.With, vals)
				filled.With, _ = with.(map[string]any)
				if call, bad := stepCallOf(a.routes, a.stepTools(c), filled); bad == nil && !call.opens(filled) {
					continue
				}
				own.need(policy.Ask{Action: "createSession", On: policy.New(policy.Session)}, "") // as the ask of a turn that names no folder needs (firstTurn)
			}
			if call.rt.op != "runAutomation" || seen[name] {
				continue
			}
			seen[name] = true
			below, there, err := see.automationNamed(name)
			if err != nil || !there {
				return unknown("runs the automation " + name + ", which is not added here, so what its steps ask is not known; add it first")
			}
			if bad := walk(below.file, nil); bad != nil {
				return unknown("runs the automation " + name + ", and " + bad.Error())
			}
		}
		return nil
	}
	return walk(p, vals)
}

// ownStartOf is what p, which starts by itself with the inputs vals, is added
// with, as c may add it. It has answered on w when ok is false.
func (a *API) ownStartOf(w http.ResponseWriter, c *caller, p packages.Package, vals map[string]any) (own ownStart, ok bool) {
	if bad := a.needsOf(c, &own, p, vals); bad != nil {
		writeError(w, http.StatusBadRequest, bad.Error())
		return own, false
	}
	// Its ons are ons: who adds it may register them, as at POST /api/v0/ons.
	watch := func(on, said string) { own.need(policy.Ask{Action: "registerOn", On: on}, said) }
	if p.On.Schedule != nil {
		watch(policy.New(policy.Session), "")
	}
	if e := p.On.Event; e != nil {
		text := func(v string) string {
			filled, _ := toolreg.FillInputs(v, vals)
			return toolreg.InputText(filled)
		}
		own.filter = &queue.OnFilter{Session: text(e.Filter.Session), Agent: text(e.Filter.Agent)}
		if o := e.Filter.Origin; o != nil {
			own.filter.Automation = o.Automation
		}
		on, said := policy.Every(policy.Session), ""
		switch {
		case e.Filter.Session != "" && !sessionID.MatchString(own.filter.Session):
			writeError(w, http.StatusBadRequest, "on.event.filter.session: must be the id of a session, as GET /api/v0/sessions lists it")
			return own, false
		case e.Filter.Agent != "" && own.filter.Agent == "":
			writeError(w, http.StatusBadRequest, "on.event.filter.agent: must be the name of an agent")
			return own, false
		case own.filter.Session != "":
			on = policy.Named(policy.Session, own.filter.Session)
			said = on
		}
		watch(on, said)
	}
	return own, true
}

// withOf are the inputs of p given as it is added, checked: all of them when it
// starts by itself, as nobody gives the rest then, and else those given.
func withOf(p packages.Package, with map[string]any) (vals map[string]any, bad *packages.Refusal) {
	schema, err := packageInputs(p.Inputs)
	if err != nil {
		return nil, &packages.Refusal{Field: "inputs", Why: "cannot be read"}
	}
	if !p.On.ByItself() {
		delete(schema, "required")
	}
	vals, why := inputValues(schema, with)
	if why != "" {
		return nil, &packages.Refusal{Field: "with", Why: why}
	}
	return vals, nil
}

// runHooks is what the queue asks of the runs its ons start.
func (a *API) runHooks() queue.RunHooks {
	return queue.RunHooks{Start: a.startFired, Fired: a.firedRun, Watches: a.watches}
}

func (a *API) firedRun(key string) (run string, ended bool, err error) {
	run, _, found, err := a.cfg.Store.CreatedByKey(event.AutomationRunStarted, "$.automation.run", key)
	if err != nil || !found {
		return "", false, err
	}
	if err = a.runOpen(run)(); errors.Is(err, queue.ErrRunEnded) {
		return run, true, nil
	}
	return run, false, err
}

// agentNameOf is the name of the agent of turn job j.
func (a *API) agentNameOf(j queue.Job) string {
	if a.cfg.Agents != nil {
		if name := a.cfg.Agents.Name(j.Spec.AgentID); name != "" {
			return name
		}
	}
	return string(j.Spec.AgentID)
}

// watches is queue.RunHooks.Watches. Whether the turn's session may be watched is
// asked of the automation's key, as it is now.
func (a *API) watches(on queue.On, j queue.Job) (bool, error) {
	f := on.Filter
	if f.Session != "" && f.Session != j.Session || f.Automation != "" && (j.Links.Step == nil || j.Links.Step.Automation != f.Automation) ||
		f.Agent != "" && !strings.EqualFold(f.Agent, a.agentNameOf(j)) {
		return false, nil
	}
	k, err := a.cfg.Keys.Key(queue.DefaultTeam, on.Action.Key)
	if errors.Is(err, queue.ErrNotFound) || errors.Is(err, queue.ErrTreeRevoked) {
		return false, nil // it is going off with its key
	}
	if err != nil {
		return false, err
	}
	return policy.Decide(k.Chain, policy.Ask{Action: "registerOn", On: policy.Named(policy.Session, j.Session)}).Allow, nil
}

// startFired is queue.RunHooks.Start: the start of a run of on's automation,
// written in the queue's write of the firing. It reads what POST
// /api/v0/automations/{name}/runs does, as the key that added the automation.
func (a *API) startFired(on queue.On, f queue.Firing) (reason, why string, err error) {
	skipped := func(why string) (string, string, error) { return queue.SkipRefused, why, nil }
	m, found, err := a.liveAutomation(on.Action.Name)
	if err != nil {
		return "", "", err
	}
	if !found || m.ID != on.Action.Automation {
		return skipped(automationGone)
	}
	of := event.Automation{Name: m.Name, ID: m.ID, Version: m.Version, Digest: m.Digest, Run: queue.NewID("ar_"), Trigger: bySchedule,
		KeyID: on.Action.Key, Session: on.Maker.Session, Turn: on.Maker.Turn, On: on.ID}
	if f.Turn == "" {
		of.Due = &f.Due
	} else {
		j, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, f.Turn)
		if err != nil {
			return "", "", err
		}
		of.Trigger, of.Event = byEvent, &event.AutomationEvent{Turn: j.Turn, Session: j.Session, Agent: a.agentNameOf(j)}
	}
	vals, why, err := runInputs(m, nil)
	if err == nil {
		of.Inputs, err = json.Marshal(vals)
	}
	if err != nil {
		return "", "", err
	}
	if why != "" {
		return skipped("inputs: " + why)
	}
	e := event.Event{ID: runStartedID(of.Run), Time: a.cfg.Now().UTC(), IdempotencyKey: f.Key()}
	e.RequestHash = requestHash("automation run", m.ID, string(of.Inputs))
	a.noteKeyUse(of.KeyID, "")
	err = a.cfg.Queue.FireRun(f, of.Run, func() error {
		// Removed since it was read.
		if now, there, err := a.liveAutomation(m.Name); err != nil {
			return err
		} else if !there || now.ID != m.ID {
			return errAutomationGone
		}
		start, err := a.startsRun(timerCause(f), e, of)
		if err == nil {
			_, _, _, err = a.cfg.Store.AppendForKey(start, "$.automation.run")
		}
		return err
	})
	switch {
	case errors.Is(err, queue.ErrCircle):
		return queue.SkipCircle, "", nil
	case errors.Is(err, queue.ErrTreeRevoked):
		return skipped(stepKeyEnded)
	case errors.Is(err, errAutomationGone):
		return skipped(automationGone)
	}
	return "", "", err
}

// refusal is why w, an answer to a request nobody sent, refused it, or that a
// fault did, to be tried again.
func (w *answer) refusal() (why string, err error) {
	var e Error
	if w.status == 0 || w.status >= 500 || json.Unmarshal(w.body.Bytes(), &e) != nil || e.Error == "" {
		return "", errTimerFault
	}
	return e.Error, nil
}

// mendStarts removes what control left half added as it stopped, between the
// record's write of an automation and the queue's commit of its ons, which is the
// same write: the record holds it, and none of its ons was ever made. Nobody was
// told of it. It is asked once, as the reactor starts.
func (a *API) mendStarts() error {
	all, err := a.liveAutomations()
	if err != nil {
		return err
	}
	for _, m := range all {
		if !m.file.On.ByItself() {
			continue
		}
		half := false
		// In the hold of the queue's lock, so an add under way is over.
		err := a.cfg.Queue.WithLive(queue.DefaultTeam, nil, func() error {
			ons, err := a.cfg.Queue.AutomationOns(queue.DefaultTeam, []string{m.ID})
			half = len(ons) == 0
			return err
		})
		if err == nil && half {
			err = a.endAutomation(&m.Automation, nil, addCutShort, nil)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
