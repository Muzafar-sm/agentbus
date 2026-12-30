package api

// Automations: POST, GET and DELETE /api/v0/automations. An automation is a
// package of kind automation, a file of steps, each one call of one tool. The
// record keeps it, whole, as automation.added, and its removal as
// automation.removed: there is no table beside it. What runs one is the
// reactor (reactor.go); what a run is, is read in automationrun.go.
//
// Here is also what packages cannot know of the file: whether each step's tool
// is there, which inputs it takes and which route it calls.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/toolreg"
)

// NewAutomation is the body of POST /api/v0/automations.
type NewAutomation struct {
	File   string         `json:"file,omitempty" doc:"The automation's file, as text: a package of kind automation, in YAML or JSON, at most 64 KiB. This or from."`
	From   *PackageFrom   `json:"from,omitempty" doc:"An automation package control serves (GET /api/v0/packages?kind=automation), in place of file."`
	With   map[string]any `json:"with,omitempty" doc:"Values of its inputs, by name, for every run whose call gives none. Required for each required input when a schedule or an event starts it. Each is kept in the record: send no secret."`
	DryRun bool           `json:"dry_run,omitempty" doc:"True: check the file and answer its plan. Nothing is stored."`
}

// AutomationPlan is the answer to a dry run.
type AutomationPlan struct {
	Valid        bool              `json:"valid" doc:"The file passes the check: the same call without dry_run adds it."`
	Field        string            `json:"field,omitempty" doc:"When not valid: the field the refusal is about, such as steps[1].with.agent."`
	Error        string            `json:"error,omitempty" doc:"When not valid: why, and how to fix it."`
	Name         string            `json:"name,omitempty" doc:"The name it is added under."`
	File         *packages.Package `json:"package,omitempty" doc:"The file as control reads it, as GET /api/v0/automations/{id} shows it, valid or not. Absent when it cannot be read as an automation (error says why), and for a package named by from that your key may not read (getPackage)."`
	Steps        []string          `json:"steps,omitempty" doc:"Each step in words, as the file lists them: once which steps have ended it starts, and what it calls."`
	Agents       []PlanNeed        `json:"agents,omitempty" doc:"The agents it needs. One that is not there stops no add: the step that asks it fails."`
	Integrations []PlanNeed        `json:"integrations,omitempty" doc:"The integrations it needs. One that is not there stops no add: a step that uses its tool fails."`
	Key          string            `json:"key,omitempty" doc:"With which key its steps act."`
	Lines        *policy.Spec      `json:"lines,omitempty" doc:"When a schedule or an event starts it: what its steps and its schedule or event ask of your key, which must allow each. Shown also when not valid because your key refuses one."`
}

// PlanNeed is one thing an automation needs.
type PlanNeed struct {
	Name string `json:"name"`
	Met  *bool  `json:"met,omitempty" doc:"Whether it is there now. Absent when your key may not read it (getAgent, getIntegration)."`
}

// AutomationFacts is one automation as the list sends it.
type AutomationFacts struct {
	Name    string                     `json:"name" doc:"Its name, unique."`
	Version int                        `json:"version" doc:"Its file's version."`
	Title   string                     `json:"title"`
	Summary string                     `json:"summary" doc:"The first line of its description."`
	On      *packages.AutomationStarts `json:"on" doc:"What starts it. You run it only with call."`
	Added   time.Time                  `json:"added"`
	// The rest saves a page of them a read for each.
	LastRun    *RunFacts `json:"last_run,omitempty" doc:"The run that started last. Absent when it has not run since it was added, and when runs_hidden."`
	RunsHidden bool      `json:"runs_hidden,omitempty" doc:"True when your key may not read its runs (getRun): last_run is then absent whether it has run or not."`
	OwnStarts
}

// OwnStarts is what starts an automation by itself, as it stands now.
type OwnStarts struct {
	Due     *time.Time `json:"due,omitempty" doc:"When its schedule is next due, in UTC. Absent without a schedule, once that ended (ended_starts), and when your key may not read its ons (listOns)."`
	Skipped *OnSkip    `json:"skipped,omitempty" doc:"The last start its schedule or its event skipped, and why. Absent once that one has started a run since or has ended, and when your key may not read its ons."`
	// Ended is told to whoever may read the automation: its file says what starts it.
	Ended []EndedStart `json:"ended_starts,omitempty" doc:"What its file says starts it and no longer does: its schedule, its event, or, with its key, all of them, a call too. Nothing starts them again: remove the automation and add it again. Absent while all of them live."`
}

// EndedStart is what starts an automation no more.
type EndedStart struct {
	Start  string     `json:"start" doc:"schedule, event, or call: once its key has ended nothing starts it."`
	Reason string     `json:"reason,omitempty" doc:"Why: key_ended (the key it belongs to, or one above it, was revoked), withdrawn (its on was removed) or run_stopped (a run it was added below was stopped). Absent when that is not known."`
	Ended  *time.Time `json:"ended,omitempty" doc:"When, in UTC. Absent when that is not known."`
}

// startsOf is what starts m by itself, of the ons made with it, as see's caller may
// read them.
func startsOf(see *eventReader, m automation, ons []queue.AutomationOn) (out OwnStarts) {
	if m.file.On == nil {
		return out
	}
	of := map[string]*queue.AutomationOn{}
	var at time.Time
	for i, on := range ons {
		start := byEvent
		if on.Timer != nil {
			start = bySchedule
		}
		of[start] = &ons[i]
		if !on.Off.IsZero() {
			continue
		}
		v, seen := see.onSeen(on.On)
		if !seen {
			continue
		}
		if v.Due != nil {
			out.Due = v.Due
		}
		if v.Skipped != nil && !on.Skipped.At.Before(at) {
			out.Skipped, at = v.Skipped, on.Skipped.At
		}
	}
	if m.file.On.Call != nil && see.a.keyEnded(m.KeyID) {
		out.Ended = append(out.Ended, EndedStart{Start: byCall, Reason: queue.OnKeyEnded})
	}
	for start, has := range map[string]bool{bySchedule: m.file.On.Schedule != nil, byEvent: m.file.On.Event != nil} {
		switch on := of[start]; {
		case !has:
		case on == nil:
			out.Ended = append(out.Ended, EndedStart{Start: start})
		case !on.Off.IsZero():
			out.Ended = append(out.Ended, EndedStart{Start: start, Reason: on.Why, Ended: &on.Off})
		}
	}
	slices.SortFunc(out.Ended, func(x, y EndedStart) int { return strings.Compare(y.Start, x.Start) })
	return out
}

// keyEnded says key, or one above it, has ended.
func (a *API) keyEnded(key string) bool {
	return errors.Is(a.cfg.Queue.Live(queue.DefaultTeam, key), queue.ErrTreeRevoked)
}

// automationView is m whole, as c may read it.
func (a *API) automationView(c *caller, m automation) (AutomationView, error) {
	v := AutomationView{ID: m.ID, Digest: m.Digest, Added: m.added, File: m.file, With: m.With, Key: m.KeyID}
	if a.cfg.Queue == nil {
		return v, nil
	}
	ons, err := a.cfg.Queue.AutomationOns(queue.DefaultTeam, []string{m.ID})
	if err == nil {
		v.OwnStarts = startsOf(a.seenBy(c), m, ons[m.ID])
	}
	return v, err
}

// AutomationList is the answer to GET /api/v0/automations.
type AutomationList struct {
	Automations []AutomationFacts `json:"automations"`
}

// AutomationView is one automation, whole.
type AutomationView struct {
	ID     string           `json:"id" doc:"Its id (am_ and 16 hex digits). One removed and added again has another."`
	Digest string           `json:"digest" doc:"The SHA-256 of package, in hex: each run names the file it runs by it."`
	Added  time.Time        `json:"added"`
	File   packages.Package `json:"package" doc:"Its file, as control reads it."`
	With   json.RawMessage  `json:"with,omitempty" doc:"The inputs given as it was added."`
	Key    string           `json:"key,omitempty" names:"key,leave" doc:"The id of the key it belongs to, which added it. A run its schedule or its event starts acts with that key, and the automation ends with it. Absent when it is not yours and your key may not read it (getKey)."`
	OwnStarts
}

const (
	badAutomation   = "the body must be one JSON object with file, the automation's file as text, or from, a package's name, and optionally with, an object of its inputs, and dry_run"
	noAutomation    = "no such automation; GET /api/v0/automations lists them"
	automationTaken = "an automation of that name is there already; remove it first (DELETE /api/v0/automations/{name}), or give this one another package name"
	callerKeyWords  = "Its steps act with the key of whoever starts the run: the API key, or the key of the agent whose turn does."
	ownKeyWords     = "A run its schedule or its event starts acts with your key, as that key is when each step starts. Your key must allow these lines."
)

// automation is one automation as the record holds it.
type automation struct {
	event.Automation
	added time.Time
	file  packages.Package
}

func automationIn(e event.Event) (automation, error) {
	m := automation{Automation: *e.Automation, added: e.Time}
	return m, json.Unmarshal(m.File, &m.file)
}

// liveAutomations are the automations added and not removed, by name.
func (a *API) liveAutomations() ([]automation, error) {
	const all = 1 << 30
	added, err := a.cfg.Store.WholeEvents(event.AutomationAdded, 0, all)
	if err != nil || len(added) == 0 {
		return nil, err
	}
	removed, err := a.cfg.Store.WholeEvents(event.AutomationRemoved, 0, all)
	if err != nil {
		return nil, err
	}
	gone := map[string]bool{}
	for _, e := range removed {
		gone[e.Automation.ID] = true
	}
	var out []automation
	for _, e := range added {
		if gone[e.Automation.ID] {
			continue
		}
		m, err := automationIn(e)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	slices.SortFunc(out, func(x, y automation) int { return strings.Compare(x.Name, y.Name) })
	return out, nil
}

func (a *API) liveAutomation(name string) (automation, bool, error) {
	all, err := a.liveAutomations()
	if err != nil {
		return automation{}, false, err
	}
	i := slices.IndexFunc(all, func(m automation) bool { return m.Name == name })
	if i < 0 {
		return automation{}, false, nil
	}
	return all[i], true, nil
}

// POST /api/v0/automations. The door asks checkAutomation, what a dry run
// needs; an add is decided here.
func (a *API) addAutomation(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Queue == nil {
		writeError(w, http.StatusNotFound, noTurns)
		return
	}
	var body NewAutomation
	if !decodeObject(r, &body) || (body.File == "") == (body.From == nil) {
		writeError(w, http.StatusBadRequest, badAutomation)
		return
	}
	c := callerOf(r)
	if !body.DryRun && !c.decide(a, w, "addAutomation", policy.Every(policy.Automation)) {
		return
	}
	p, bad := a.automationAsked(c, body)
	var vals map[string]any
	if bad == nil {
		vals, bad = withOf(p, body.With)
	}
	if body.DryRun {
		plan := a.automationPlan(c, p, vals, bad)
		if p.Kind == packages.KindAutomation && (body.From == nil || c.Decide(policy.Ask{Action: "getPackage"}).Allow) {
			plan.File = &p
		}
		writeJSON(w, http.StatusOK, plan)
		return
	}
	if bad != nil {
		writeError(w, http.StatusBadRequest, bad.Error())
		return
	}
	if !c.decide(a, w, "addAutomation", policy.Named(policy.Automation, p.Package)) {
		return
	}
	var own ownStart
	if p.On.ByItself() {
		var ok bool
		if own, ok = a.ownStartOf(w, c, p, vals); !ok {
			return
		}
		if ask, d, no := own.refused(c); no {
			a.refuse(w, c, ask, d)
			return
		}
	}
	file, err := json.Marshal(p)
	if err != nil {
		a.internal(w)
		return
	}
	sum := sha256.Sum256(file)
	id := queue.NewID("am_")
	e := event.Event{ID: automationAddedID(id), Kind: event.AutomationAdded, Time: a.cfg.Now().UTC(), By: jobs.EventBy(c.actor()),
		Automation: &event.Automation{ID: id, Name: p.Package, KeyID: ownKey(c), Version: p.Version, Digest: hex.EncodeToString(sum[:]), File: file}}
	if len(body.With) > 0 {
		if e.Automation.With, err = json.Marshal(body.With); err != nil {
			a.internal(w)
			return
		}
		if len(e.Automation.With) > maxRunInputs {
			writeError(w, http.StatusBadRequest, "with: "+runTooBig)
			return
		}
	}
	// The queue's one writer is the lock: two adds of one name, an add and a
	// removal, or a removal and a run's start are never side by side.
	record := func() error {
		if _, there, err := a.liveAutomation(p.Package); err != nil {
			return err
		} else if there {
			return errAutomationTaken
		}
		_, err := a.cfg.Store.AppendOnce(e)
		return err
	}
	n := queue.NewAutomation{ID: id, Name: p.Package, Maker: c.maker(), Key: e.Automation.KeyID, Event: own.filter, From: a.cfg.Store.Last()}
	if s := p.On.Schedule; s != nil {
		n.Timer = &queue.Timer{Every: s.Every, Cron: s.Cron, Timezone: s.Timezone}
	}
	switch err = a.cfg.Queue.AddAutomation(queue.DefaultTeam, n, record); {
	case errors.Is(err, errAutomationTaken):
		writeError(w, http.StatusConflict, automationTaken)
	case a.writeKeyEnded(w, r, err):
	case err != nil:
		a.internal(w)
	default:
		m := automation{Automation: *e.Automation, file: p, added: e.Time}
		v, _ := a.automationView(c, m) // it is added, whatever a read says now
		a.writeShown(w, c, http.StatusCreated, &v, "listOns")
	}
}

var errAutomationTaken = errors.New("api: an automation of that name is there")

// automationAsked is the checked package body names, as far as c may know what
// it is checked against.
func (a *API) automationAsked(c *caller, body NewAutomation) (packages.Package, *packages.Refusal) {
	var p packages.Package
	if body.From != nil {
		var ok bool
		if p, ok = a.cfg.Packages.Get(packages.KindAutomation, body.From.Package); !ok {
			return p, &packages.Refusal{Field: "from.package", Why: "names no automation package; GET /api/v0/packages?kind=automation lists them"}
		}
	} else {
		var err error
		if p, err = packages.Parse([]byte(body.File)); err != nil {
			var bad *packages.Refusal
			if !errors.As(err, &bad) {
				bad = &packages.Refusal{Why: "the file cannot be read"}
			}
			return p, bad
		}
		if p.Kind != packages.KindAutomation {
			return p, &packages.Refusal{Field: "kind", Why: "must be automation; a package of another kind is added at that kind's own route"}
		}
	}
	return p, checkAutomation(a.routes, a.stepTools(c), p)
}

// GET /api/v0/automations
func (a *API) listAutomations(w http.ResponseWriter, r *http.Request) {
	all, err := a.liveAutomations()
	if err != nil {
		a.internal(w)
		return
	}
	c, q := callerOf(r), strings.ToLower(r.URL.Query().Get("q"))
	see := a.seenBy(c)
	out := AutomationList{Automations: []AutomationFacts{}}
	var runsOf, idOf []string
	var kept []automation
	for _, m := range all {
		// What starts it is of its file, which getAutomation reads.
		on := policy.Named(policy.Automation, m.Name)
		if !c.keeps("listAutomations", on) || !c.keeps("runAutomation", on) || !c.keeps("getAutomation", on) ||
			!strings.Contains(strings.ToLower(m.Name+"\n"+m.file.Title+"\n"+m.file.Description), q) {
			continue
		}
		f := AutomationFacts{Name: m.Name, Version: m.Version, Title: m.file.Title, Summary: m.file.FirstLine(), On: m.file.On, Added: m.added, RunsHidden: !c.keeps("getRun", on)}
		if !f.RunsHidden {
			runsOf = append(runsOf, m.Name)
		}
		idOf, kept = append(idOf, m.ID), append(kept, m)
		out.Automations = append(out.Automations, f)
	}
	ons := map[string][]queue.AutomationOn{}
	if a.cfg.Queue != nil {
		if ons, err = a.cfg.Queue.AutomationOns(queue.DefaultTeam, idOf); err != nil {
			a.internal(w)
			return
		}
	}
	last, err := a.cfg.Store.LastRuns(runsOf)
	if err != nil {
		a.internal(w)
		return
	}
	for i := range out.Automations {
		f := &out.Automations[i]
		f.OwnStarts = startsOf(see, kept[i], ons[idOf[i]])
		// One removed and added again has run by its name, and not since.
		if run, ran := last[f.Name]; ran && run.Start.Automation.ID == idOf[i] {
			facts := runFacts(run.Start, run.End)
			f.LastRun = &facts
		}
	}
	a.writeShown(w, c, http.StatusOK, &out, "listOns")
}

// GET /api/v0/automations/{id}, by its name.
func (a *API) getAutomation(w http.ResponseWriter, r *http.Request, name string) {
	m, found, err := a.liveAutomation(name)
	switch {
	case err != nil:
		a.internal(w)
	case !found:
		writeError(w, http.StatusNotFound, noAutomation)
	default:
		v, err := a.automationView(callerOf(r), m)
		if err != nil {
			a.internal(w)
			return
		}
		a.writeShown(w, callerOf(r), http.StatusOK, &v, "listOns")
	}
}

// endAutomation is the whole removal of the automation of, as its add recorded
// it, asked by asker, nil for control: its ons end, the record holds
// that it is removed, and its open runs are stopped, in one write (stopRuns). No run of
// it starts once the record holds its removal.
//
// It is safe to repeat, and does nothing the second time. So it is the one
// way an automation is removed: the reactor does it again from the record for each
// removal (reactor.removed), and one that control stopped in is finished so.
func (a *API) endAutomation(of *event.Automation, asker *queue.By, why string, by *event.By) error {
	return a.stopRuns(asker, of.ID, automationGone, func() (first, runs []event.Event, _ *event.By, err error) {
		was, err := a.cfg.Store.EventsByID(automationRemovedID(of.ID))
		if err != nil {
			return nil, nil, nil, err
		}
		if len(was) > 0 {
			by = was[0].By
			// The runs the first one ended are open no more, and their work may be: the
			// queue's commit is the last of the two (queue.Stop).
			ends, err := a.cfg.Store.WholeEvents(event.AutomationRunEnded, was[0].Seq, -1)
			if err != nil {
				return nil, nil, nil, err
			}
			for _, end := range ends {
				if end.Automation.ID == of.ID && end.State == queue.TurnCanceled {
					runs = append(runs, end)
				}
			}
		}
		open, err := a.cfg.Store.OpenRunsBelow(of.ID)
		runs = append(runs, open...)
		return []event.Event{{ID: automationRemovedID(of.ID), Kind: event.AutomationRemoved, Time: a.cfg.Now().UTC(), By: by, Error: why, ErrorOf: because(event.WhyStopped, why).author(),
			Automation: &event.Automation{ID: of.ID, Name: of.Name}}}, runs, by, err
	})
}

// DELETE /api/v0/automations/{id}
func (a *API) removeAutomation(w http.ResponseWriter, r *http.Request, name string) {
	m, there, err := a.liveAutomation(name)
	if err != nil {
		a.internal(w)
		return
	}
	if !there {
		writeError(w, http.StatusNotFound, noAutomation)
		return
	}
	if m.KeyID != "" && a.cfg.Queue != nil {
		err := a.cfg.Queue.Rules(queue.DefaultTeam, askedBy(r), []string{m.KeyID})
		if a.notAbove(w, r, policy.Ask{Action: "removeAutomation", On: policy.Named(policy.Automation, m.Name)}, err) || a.writeKeyEnded(w, r, err) {
			return
		}
		if err != nil {
			a.internal(w)
			return
		}
	}
	// One removed since, or another added under its name: this is of m alone.
	switch err := a.endAutomation(&m.Automation, askedBy(r), "", jobs.EventBy(askedBy(r))); {
	case a.writeKeyEnded(w, r, err):
	case err != nil:
		a.internal(w)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// stepTools are the tools of this service, as a check that answers c reads them.
func (a *API) stepTools(c *caller) stepTools {
	return stepTools{named: a.packageToolNamed, service: func(name string) (integration.Record, bool) {
		if a.cfg.Integrations == nil || !mayReadIntegrations(c) {
			return integration.Record{}, false
		}
		return a.cfg.Integrations.Get(name)
	}}
}

// mayReadIntegrations says c may read an integration, as its route asks. A dry
// run is no way to ask what is there.
func mayReadIntegrations(c *caller) bool {
	return c.Decide(policy.Ask{Action: "getIntegration"}).Allow
}

// packageToolNamed is the tool package served as name.
func (a *API) packageToolNamed(name string) (t toolreg.Tool, there bool) {
	st, there := a.servedByName(name)
	return st.def, there
}

// CheckAutomation is the API's check of an automation package for a caller with
// no service, agentbus packages check: its steps use the tool packages this
// build carries.
func CheckAutomation(p packages.Package, carried *packages.Set) *packages.Refusal {
	routes := routeIndex()
	return checkAutomation(routes, stepTools{named: func(name string) (toolreg.Tool, bool) {
		tp, ok := carried.Get(packages.KindTool, name)
		if !ok {
			return toolreg.Tool{}, false
		}
		t, bad := packageTool(routes, tp)
		return t, bad == nil
	}}, p)
}

// stepCall is what a step calls, before its references are filled: a tool
// package's one call, whose values are the step's inputs; call_api's, whose
// path and body are the step's own; or an integration's tool, which is no route's
// (run names it, and rt is nil).
type stepCall struct {
	run toolreg.Run
	rt  *route
	// schema is a tool's inputs; nil for call_api, and for an integration's tool
	// whose inputs are not known.
	schema map[string]any
	// query is call_api's query string, with its references.
	query string
	// kind is an integration's tool's (tool:read), "" when it is not known.
	kind string
}

// turns says the call starts a turn, so the step ends when that turn does.
func (c stepCall) turns() bool { return c.rt != nil && c.rt.op == "startTurn" }

// words are the call, as a plan names it.
func (c stepCall) words() string {
	if c.rt == nil {
		return "a tool of the integration " + c.run.Integration
	}
	return c.run.Method + " " + c.run.Path
}

// stepTools is what a step's uses is looked up in: a tool served, by its name,
// and an integration, when it is there and the reader may know. service may be
// nil: none is known.
type stepTools struct {
	named   func(name string) (toolreg.Tool, bool)
	service func(name string) (integration.Record, bool)
}

// serviceCall is the call of tool of the integration name. One that is not there
// stops no add, as an agent that is not: what is known of it is checked, and the
// rest when the step starts.
func (t stepTools) serviceCall(name, tool string) (stepCall, *packages.Refusal) {
	c := stepCall{run: toolreg.Run{Kind: toolreg.RunIntegration, Integration: name, Tool: tool}}
	if t.service == nil {
		return c, nil
	}
	rec, there := t.service(name)
	if !there || rec.Gone() {
		return c, nil
	}
	var tools []string
	if rec.MCP != nil {
		for _, x := range rec.MCP.Tools {
			if tools = append(tools, x.Name); x.Name != tool {
				continue
			}
			if c.kind = x.Kind; x.Inputs != nil {
				c.schema = serviceInputs(x.Inputs)
			}
			return c, nil
		}
	}
	return c, &packages.Refusal{Field: "uses", Why: "integration " + name + " has no tool " + tool + "; it has " + strings.Join(tools, ", ")}
}

// serviceInputs is what a step's inputs are checked against of schema, which an
// outside service wrote: its inputs' names, those required, and of each a plain
// type, bounds and a list of texts. The service decides the rest. nil: it takes
// inputs that it does not name, so nothing is known.
func serviceInputs(schema map[string]any) map[string]any {
	for _, k := range []string{"$ref", "allOf", "anyOf", "oneOf", "patternProperties"} {
		if schema[k] != nil {
			return nil
		}
	}
	if more := schema["additionalProperties"]; more != nil && more != false {
		return nil
	}
	named, _ := schema["properties"].(map[string]any)
	props := map[string]any{}
	for name, v := range named {
		if !plainWord.MatchString(name) {
			return nil
		}
		from, _ := v.(map[string]any)
		prop := map[string]any{}
		if t, ok := from["type"].(string); ok {
			prop["type"] = t
			for _, k := range []string{"minimum", "maximum"} {
				if n, ok := from[k].(float64); ok {
					prop[k] = n
				}
			}
			of, _ := from["enum"].([]any)
			if t == "string" && !slices.ContainsFunc(of, func(v any) bool { s, _ := v.(string); return !plainWord.MatchString(s) }) && of != nil {
				prop["enum"] = of
			}
		}
		props[name] = prop
	}
	required := slices.DeleteFunc(schemaRequired(schema), func(name string) bool { return props[name] == nil })
	return map[string]any{"type": "object", "properties": props, "required": required}
}

// plainWord is a word of a service's schema that a refusal may quote: a refusal
// can reach an agent's prompt, and an outsider's sentence must not with it.
var plainWord = regexp.MustCompile(`^[A-Za-z0-9_.:/-]{1,64}$`)

// stepCallOf is the call of s, or why it has none, by the step's own field.
func stepCallOf(routes map[string]*route, tools stepTools, s packages.AutomationStep) (stepCall, *packages.Refusal) {
	refuse := func(field, why string) (stepCall, *packages.Refusal) {
		return stepCall{}, &packages.Refusal{Field: field, Why: why}
	}
	if name, tool, ok := s.ServiceTool(); ok {
		return tools.serviceCall(name, tool)
	}
	if s.Uses != CallAPITool {
		t, there := tools.named(s.Uses)
		switch {
		case !there:
			return refuse("uses", "names no tool here; GET /api/v0/tools lists them, and POST /api/v0/tools adds a tool package")
		case t.Run.Kind == toolreg.RunIntegration:
			return refuse("uses", s.Uses+" is the integration "+t.Run.Integration+"'s tool; write it "+t.Run.Integration+"/"+t.Run.Tool)
		case t.From == nil:
			return refuse("uses", s.Uses+" is no tool package, one call with its inputs; use one, such as ask_agent, or call_api")
		}
		rt, bad := packageRoute(routes, t.Run)
		if bad != nil {
			return refuse("uses", bad.Why)
		}
		return stepCall{run: t.Run, rt: rt, schema: t.Inputs}, nil
	}
	for _, k := range sortedNames(s.With) {
		if k != "method" && k != "path" && k != "body" {
			return refuse("with."+k, "is no input of call_api in a step, which takes method, path and body")
		}
	}
	c := stepCall{run: toolreg.Run{Kind: toolreg.RunAPI}}
	c.run.Method, _ = s.With["method"].(string)
	if !slices.Contains(callMethods, c.run.Method) {
		return refuse("with.method", "must be "+strings.Join(callMethods, ", ")+", written out")
	}
	path, _ := s.With["path"].(string)
	c.run.Path, c.query, _ = strings.Cut(path, "?")
	if !strings.HasPrefix(path, "/api/v0/") || strings.ContainsAny(path, "#% \t\r\n") {
		return refuse("with.path", "must be a path of this API, starting /api/v0/, with no #, % or space")
	}
	for _, part := range strings.Split(c.run.Path, "/") {
		if _, alone, _ := toolreg.FileRefs(part); strings.ContainsAny(part, "{}") && !alone {
			return refuse("with.path", "a reference fills one whole part of the path, and no other brace may stand in it")
		}
	}
	if v, there := s.With["body"]; there {
		var ok bool
		if c.run.Fields, ok = v.(map[string]any); !ok {
			return refuse("with.body", "must be an object of the fields the route takes")
		}
		if c.run.Method == http.MethodGet || c.run.Method == http.MethodDelete {
			return refuse("with.body", "a GET or a DELETE takes none; leave it out")
		}
		c.run.Body = true
	}
	rt, bad := packageRoute(routes, c.run)
	if bad != nil {
		return refuse(strings.Replace(bad.Field, "call.", "with.", 1), bad.Why)
	}
	c.rt = rt
	return c, nil
}

// checkAutomation checks the steps of p against the tools and the routes. It is
// nil for a package of another kind.
func checkAutomation(routes map[string]*route, tools stepTools, p packages.Package) *packages.Refusal {
	if p.Kind != packages.KindAutomation {
		return nil
	}
	if s := p.On.Schedule; s != nil {
		if err := queue.CheckSchedule(s.Every, s.Cron, s.Timezone, clock.Now()); err != nil {
			return &packages.Refusal{Field: "on.schedule", Why: err.Error()}
		}
	}
	turns := map[string]bool{} // each step checked, and whether it starts a turn
	for i, s := range p.Steps {
		at := "steps[" + strconv.Itoa(i) + "]."
		in := func(bad *packages.Refusal) *packages.Refusal {
			return &packages.Refusal{Field: at + bad.Field, Why: bad.Why}
		}
		// As JSON holds it, which is what the schema check reads.
		with := map[string]any{}
		if b, err := json.Marshal(s.With); err != nil || json.Unmarshal(b, &with) != nil {
			return in(&packages.Refusal{Field: "with", Why: "cannot be read"})
		}
		s.With = with
		c, bad := stepCallOf(routes, tools, s)
		if bad == nil && c.schema != nil {
			bad = checkWith(p, s, c.schema)
		}
		if bad == nil {
			bad = checkStepAgent(p, s, c)
		}
		if bad == nil && p.On.ByItself() {
			bad = checkFixed(s, c)
		}
		if bad != nil {
			return in(bad)
		}
		turns[s.ID] = c.turns()
	}
	// Once every step is read: one may need a step written after it.
	for i, s := range p.Steps {
		if bad := checkTurnRefs(s.With, "steps["+strconv.Itoa(i)+"].with", turns); bad != nil {
			return bad
		}
	}
	return checkTurnRefs(p.Outputs, "outputs", turns)
}

// checkWith checks the inputs s gives its tool against the tool's schema. A
// value a reference fills is checked by its input's type here, and again when
// the step starts.
func checkWith(p packages.Package, s packages.AutomationStep, schema map[string]any) *packages.Refusal {
	props, _ := schema["properties"].(map[string]any)
	for _, name := range sortedNames(s.With) {
		bad := func(why string) *packages.Refusal {
			return &packages.Refusal{Field: "with." + name, Why: why}
		}
		prop, takes := props[name].(map[string]any)
		if !takes {
			return bad("is no input of " + s.Uses + ", which takes " + strings.Join(sortedNames(props), ", "))
		}
		want, _ := prop["type"].(string)
		if text, ok := s.With[name].(string); ok {
			refs, alone, _ := toolreg.FileRefs(text)
			if alone && refs[0].Step == "" {
				got := "string" // an event's fields are
				if refs[0].Input() {
					got = p.Inputs.Properties[refs[0].Name].Type
				}
				if want != "" && got != want && (got != "integer" || want != "number") {
					return bad("is a " + want + ", and input " + refs[0].Name + " is a " + got + "; give the input that type")
				}
			}
			if alone {
				continue
			}
			if len(refs) > 0 && want != "" && want != "string" {
				return bad("is a " + want + ", and a reference inside a text makes a text; let it stand alone")
			}
			if len(refs) > 0 {
				continue
			}
		}
		if _, why := inputValues(map[string]any{"properties": map[string]any{name: prop}}, map[string]any{name: s.With[name]}); why != "" {
			return bad(why)
		}
	}
	for _, name := range schemaRequired(schema) {
		if prop, _ := props[name].(map[string]any); s.With[name] == nil && prop["default"] == nil {
			return &packages.Refusal{Field: "with." + name, Why: "is required by " + s.Uses}
		}
	}
	return nil
}

// checkStepAgent holds an agent the step names to needs.agents. One an input
// names is the caller's to choose.
func checkStepAgent(p packages.Package, s packages.AutomationStep, c stepCall) *packages.Refusal {
	name, _ := c.run.Fields["agent"].(string)
	field := "with.body.agent"
	if c.schema != nil {
		field = "uses"
		if refs, alone, _ := toolreg.FileRefs(name); alone {
			field = "with." + refs[0].Name
			name, _ = s.With[refs[0].Name].(string)
		}
	}
	if refs, _, _ := toolreg.FileRefs(name); name == "" || len(refs) > 0 {
		return nil
	}
	if p.Needs != nil && slices.ContainsFunc(p.Needs.Agents, func(n string) bool { return strings.EqualFold(n, name) }) {
		return nil
	}
	return &packages.Refusal{Field: field, Why: "asks agent " + strconv.Quote(name) + ", which is not in needs.agents; add it there"}
}

// stepFields are what a step that started a turn has.
var stepFields = []string{"result", "turn", "session"}

// checkTurnRefs refuses a reference in v to a field a step that starts a turn
// never has: a mistake in its name would otherwise show only in a run.
func checkTurnRefs(v any, field string, turns map[string]bool) (bad *packages.Refusal) {
	eachRef(v, field, func(field string, r toolreg.FileRef) {
		if bad == nil && r.Step != "" && turns[r.Step] && !slices.Contains(stepFields, r.Name) {
			bad = &packages.Refusal{Field: field, Why: "step " + r.Step + " starts a turn, which has " + strings.Join(stepFields, ", ") + ", and no " + r.Name}
		}
	})
	return bad
}

// eachRef calls do with each reference in v, and the field it stands in.
func eachRef(v any, field string, do func(field string, r toolreg.FileRef)) {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range slices.Sorted(maps.Keys(v)) {
			eachRef(v[k], field+"."+k, do)
		}
	case []any:
		for i, e := range v {
			eachRef(e, field+"["+strconv.Itoa(i)+"]", do)
		}
	case string:
		refs, _, _ := toolreg.FileRefs(v)
		for _, r := range refs {
			do(field, r)
		}
	}
}

// automationPlan is p, or why it is refused, in words. Whether what it needs is
// there it says only as who may read that: a dry run is no way to ask.
func (a *API) automationPlan(who *caller, p packages.Package, vals map[string]any, bad *packages.Refusal) AutomationPlan {
	if bad != nil {
		return AutomationPlan{Field: bad.Field, Error: bad.Error()}
	}
	out := AutomationPlan{Valid: true, Name: p.Package, Key: callerKeyWords}
	if p.On.ByItself() {
		if out.Key = ownKeyWords; p.On.Call != nil {
			out.Key += " " + callerKeyWords
		}
		// As the add would decide it, but for what only the add writes.
		w := &answer{header: http.Header{}}
		own, ok := a.ownStartOf(w, who, p, vals)
		out.Lines = &own.lines
		if !ok {
			why, err := w.refusal()
			if err != nil {
				why = "it could not be checked now; ask again"
			}
			field, _, named := strings.Cut(why, ": ")
			if !named || strings.Contains(field, " ") {
				field = ""
			}
			return AutomationPlan{Field: field, Error: why}
		}
		if ask, d, no := own.refused(who); no {
			why := a.refusalOf(who, ask, d)
			out.Valid, out.Field, out.Error = false, "lines", own.tell(why.Error+" It must allow "+policy.Rule{Action: ask.Action, On: ask.On}.String()+". The line: "+why.Rule)
		}
	}
	see := a.seenBy(who)
	for i, s := range p.Steps {
		c, _ := stepCallOf(a.routes, a.stepTools(who), s)
		var with []string
		for _, k := range sortedNames(s.With) {
			with = append(with, k+" "+strconv.Quote(cutRunes(toolreg.InputText(s.With[k]), 80)))
		}
		ends := "It ends with the call's answer."
		if c.turns() {
			ends = "It ends when the turn it starts ends."
		} else if c.rt != nil && c.rt.op == "runAutomation" {
			ends = "It ends when the run it starts ends."
		}
		after := "At once"
		switch needs := p.NeedsOf(i); {
		case len(needs) == 1:
			after = "Once " + needs[0] + " has ended"
		case len(needs) > 1:
			after = "Once " + strings.Join(needs[:len(needs)-1], ", ") + " and " + needs[len(needs)-1] + " have ended"
		case i == 0:
			after = "First"
		}
		call := after + ", " + s.ID + " calls " + s.Uses + " (" + c.words() + ")"
		if len(with) > 0 {
			call += " with " + strings.Join(with, ", ")
		}
		out.Steps = append(out.Steps, call+". "+ends)
	}
	if p.Needs != nil {
		for _, n := range p.Needs.Agents {
			need := PlanNeed{Name: n}
			if who.Decide(policy.Ask{Action: "getAgent", On: policy.Named(policy.Agent, n)}).Allow {
				_, met := see.agentNamed(n)
				need.Met = &met
			}
			out.Agents = append(out.Agents, need)
		}
		for _, n := range p.Needs.Integrations {
			need := PlanNeed{Name: n}
			if mayReadIntegrations(who) {
				met := false
				if a.cfg.Integrations != nil {
					_, met = a.cfg.Integrations.Get(n)
				}
				need.Met = &met
			}
			out.Integrations = append(out.Integrations, need)
		}
	}
	return out
}

// cutRunes is the first n characters of s, with … when more were there.
func cutRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n]) + "…"
	}
	return s
}
