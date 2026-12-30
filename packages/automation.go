package packages

// The automation kind: on, what starts it, and steps, each a tool with its
// inputs. A step starts once all it needs have ended: those its needs names, or
// with no needs the step written before it. It reads the automation's inputs
// ({inputs.<name>}) and what a step it needs, directly or through others, ended
// with ({steps.<id>.<field>}), and, when an event started the run, that event
// ({event.<field>}). This checks all the file says of itself; whether
// a step's tool is there and takes its inputs is the API's to know
// (api.CheckAutomation).

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/toolreg"
)

// MaxSteps bounds an automation's steps.
const MaxSteps = 20

// AutomationStarts is what starts an automation.
type AutomationStarts struct {
	Schedule *StartsOnSchedule `json:"schedule,omitempty" doc:"Started each time it is due, by a timer on made as it is added. A due time control was away for is skipped, and so is one that comes while the run it started before has not ended (on.skipped says so)."`
	Event    *StartsOnEvent    `json:"event,omitempty" doc:"Started by an event on the record, by an on made as it is added. Skipped while the run it started before has not ended, and for work this automation is itself on the way to."`
	Call     *StartsByCall     `json:"call,omitempty" doc:"Started by POST /api/v0/automations/{name}/runs, and by a step of another automation. Always {}. Without it, neither starts it."`
}

// ByItself says something other than a call starts it: a schedule or an event.
func (s *AutomationStarts) ByItself() bool { return s != nil && (s.Schedule != nil || s.Event != nil) }

// StartsOnSchedule is on.schedule: a timer's schedule (POST /api/v0/ons).
type StartsOnSchedule struct {
	Every    string `json:"every,omitempty" doc:"An interval, counted from when the automation is added, such as 30m. This or cron."`
	Cron     string `json:"cron,omitempty" doc:"Five cron fields, read in timezone."`
	Timezone string `json:"timezone,omitempty" doc:"Required with cron: an IANA timezone, such as Europe/Belgrade."`
}

// StartsOnEvent is on.event.
type StartsOnEvent struct {
	Event  string      `json:"event" doc:"turn.completed: a turn ended, however it ended."`
	Filter EventFilter `json:"filter" doc:"Which turns: those that match every field given, and at least one is."`
}

// TurnCompleted is the one event that starts an automation.
const TurnCompleted = "turn.completed"

// EventFilter is which turns start an automation.
type EventFilter struct {
	Agent   string       `json:"agent,omitempty" doc:"Turns of this saved agent, by its name. It may be {inputs.<name>}, filled as the automation is added."`
	Session string       `json:"session,omitempty" doc:"Turns of this session, by its id. It may be {inputs.<name>}, filled as the automation is added."`
	Origin  *EventOrigin `json:"origin,omitempty" doc:"Turns started by this."`
}

// EventOrigin is on.event.filter.origin.
type EventOrigin struct {
	Automation string `json:"automation" doc:"Turns that a step of this automation started, by the automation's name."`
}

// StartsByCall is on.call. It has no field yet.
type StartsByCall struct{}

// AutomationStep is one step of an automation: one call of one tool.
type AutomationStep struct {
	ID   string         `json:"id" doc:"Its name, unique in the file. Later steps read it."`
	Uses string         `json:"uses" doc:"The tool it calls: a tool package's name, such as ask_agent; an integration's tool as <integration>/<tool>, such as github/list_pull_requests, with the integration in needs.integrations; or call_api, one call on this API."`
	With map[string]any `json:"with,omitempty" doc:"The tool's inputs. For call_api: method, path and body. {inputs.<name>} is an input's value, and {steps.<id>.result} or {steps.<id>.<field>} what a step it needs ended with, directly or through others. Alone, a reference keeps its value's type; inside a text it is written as text."`
	// Needs is nil for a step that says nothing, and empty for needs: [].
	Needs []string `json:"needs,omitzero" doc:"The steps that must have ended completed before it starts, by id. Absent: the step written before it. Empty: none, so it starts at once."`
}

// NeedsOf are the ids of the steps that step i of p needs directly.
func (p Package) NeedsOf(i int) []string {
	if n := p.Steps[i].Needs; n != nil || i == 0 {
		return n
	}
	return []string{p.Steps[i-1].ID}
}

// serviceTool is a step's uses that names an integration's tool, as an
// integration package names both.
var serviceTool = regexp.MustCompile(`^([a-z]{1,32})/([a-z]+(?:_[a-z]+)*)$`)

// ServiceTool is the integration and the tool s uses, when it uses one.
func (s AutomationStep) ServiceTool() (integration, tool string, ok bool) {
	m := serviceTool.FindStringSubmatch(s.Uses)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// automationOf fills p's own fields from m, an automation package, and checks
// them.
func automationOf(p *Package, m map[string]any) *Refusal {
	if p.Package == "runs" {
		return refuse("package", "runs is the word of a route (GET /api/v0/automations/runs); pick another name")
	}
	if r := onOf(p, m); r != nil {
		return r
	}
	if r := stepsOf(p, m); r != nil {
		return r
	}
	v, there := m["outputs"]
	if !there {
		return nil
	}
	outs, ok := v.(map[string]any)
	if !ok || len(outs) == 0 {
		return refuse("outputs", "must be an object of the result's parts by name; leave it out for the last step's result")
	}
	for _, k := range sortedKeys(outs) {
		if !NameShape.MatchString(k) {
			return refuse("outputs."+k, "a name is a lowercase letter, then up to 63 lowercase letters, digits and underscores")
		}
		if _, ok := outs[k].(string); !ok {
			return refuse("outputs."+k, "must be a text, such as \"{steps.%s.result}\"", p.Steps[len(p.Steps)-1].ID)
		}
	}
	p.Outputs = outs
	return checkRefs(*p, outs, "outputs", nil)
}

func onOf(p *Package, m map[string]any) *Refusal {
	const how = "is required: what starts it. Write one or more of call: {}, started by POST /api/v0/automations/{name}/runs, schedule and event"
	v, there := m["on"]
	if !there {
		return refuse("on", how)
	}
	on, ok := v.(map[string]any)
	if !ok || len(on) == 0 {
		return refuse("on", how)
	}
	p.On = &AutomationStarts{}
	for _, k := range sortedKeys(on) {
		var r *Refusal
		switch k {
		case "call":
			if c, ok := on[k].(map[string]any); !ok || len(c) > 0 {
				return refuse("on.call", "must be {}")
			}
			p.On.Call = &StartsByCall{}
		case "schedule":
			p.On.Schedule, r = scheduleOf(on[k])
		case "event":
			p.On.Event, r = eventOf(*p, on[k])
		default:
			return refuse("on."+k, "is nothing that starts an automation; write call, schedule or event")
		}
		if r != nil {
			return r
		}
	}
	return nil
}

// texts reads v, an object at field whose fields are texts, each into its place;
// has is false when v is no object.
func texts(v any, field string, into map[string]*string) (r *Refusal, has bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	for _, k := range sortedKeys(m) {
		to := into[k]
		if to == nil {
			return refuse(field+"."+k, "is not a field here; it takes %s", strings.Join(sortedKeys(into), ", ")), true
		}
		if *to, ok = m[k].(string); !ok || strings.TrimSpace(*to) == "" {
			return refuse(field+"."+k, "must be a text"), true
		}
	}
	return nil, true
}

// scheduleOf reads on.schedule. Whether its times can be kept is the queue's to
// say (queue.CheckSchedule).
func scheduleOf(v any) (*StartsOnSchedule, *Refusal) {
	const how = "must be {every: 30m}, or {cron: \"0 7 * * *\", timezone: Europe/Belgrade}"
	s := &StartsOnSchedule{}
	r, has := texts(v, "on.schedule", map[string]*string{"every": &s.Every, "cron": &s.Cron, "timezone": &s.Timezone})
	switch {
	case r != nil:
		return nil, r
	case !has || (s.Every == "") == (s.Cron == ""):
		return nil, refuse("on.schedule", how)
	case s.Cron != "" && s.Timezone == "":
		return nil, refuse("on.schedule.timezone", "is required with cron: an IANA name such as Europe/Belgrade, or UTC")
	}
	return s, nil
}

// eventOf reads on.event of p.
func eventOf(p Package, v any) (*StartsOnEvent, *Refusal) {
	const how = "must be {event: turn.completed, filter: {...}}, the filter with one or more of agent, session and origin"
	m, ok := v.(map[string]any)
	if !ok {
		return nil, refuse("on.event", how)
	}
	for _, k := range sortedKeys(m) {
		if k != "event" && k != "filter" {
			return nil, refuse("on.event."+k, "is not a field here; it takes event, filter")
		}
	}
	e := &StartsOnEvent{}
	if e.Event, _ = m["event"].(string); e.Event != TurnCompleted {
		return nil, refuse("on.event.event", "must be "+TurnCompleted+", the event that starts an automation")
	}
	filter, ok := m["filter"].(map[string]any)
	if !ok || len(filter) == 0 {
		return nil, refuse("on.event.filter", how)
	}
	plain := map[string]any{}
	for k, v := range filter {
		if k != "origin" {
			plain[k] = v
			continue
		}
		e.Filter.Origin = &EventOrigin{}
		const from = "on.event.filter.origin"
		if r, has := texts(v, from, map[string]*string{"automation": &e.Filter.Origin.Automation}); r != nil {
			return nil, r
		} else if !has || !NameShape.MatchString(e.Filter.Origin.Automation) {
			return nil, refuse(from, "must be {automation: <name>}, the automation whose steps' turns it follows")
		}
	}
	if r, _ := texts(plain, "on.event.filter", map[string]*string{"agent": &e.Filter.Agent, "session": &e.Filter.Session}); r != nil {
		return nil, r
	}
	named := map[string]string{"agent": e.Filter.Agent, "session": e.Filter.Session}
	for _, field := range sortedKeys(named) {
		v := named[field]
		refs, _, _ := toolreg.FileRefs(v)
		for _, ref := range refs {
			if !ref.Input() {
				return nil, refuse("on.event.filter."+field, "is known as the automation is added, so it reads no step and no event; write it out, or name an input")
			}
		}
		if r := checkRefs(p, v, "on.event.filter."+field, nil); r != nil {
			return nil, r
		}
	}
	return e, nil
}

func stepsOf(p *Package, m map[string]any) *Refusal {
	list, ok := m["steps"].([]any)
	if !ok || len(list) == 0 {
		return refuse("steps", "is required: a list of 1 to %d steps, each with id, uses and with", MaxSteps)
	}
	if len(list) > MaxSteps {
		return refuse("steps", "has %d steps, and at most %d are allowed; make two automations of it", len(list), MaxSteps)
	}
	seen := map[string]bool{}
	for i, e := range list {
		field := "steps[" + strconv.Itoa(i) + "]"
		sm, ok := e.(map[string]any)
		if !ok {
			return refuse(field, "must be an object with id, uses and with")
		}
		for _, k := range sortedKeys(sm) {
			if !contains([]string{"id", "uses", "with", "needs"}, k) {
				return refuse(field+"."+k, "is not a field of a step; a step has id, uses, with and needs")
			}
		}
		var s AutomationStep
		if s.ID, _ = sm["id"].(string); !NameShape.MatchString(s.ID) {
			return refuse(field+".id", "is required: a lowercase letter, then up to 63 lowercase letters, digits and underscores")
		}
		if seen[s.ID] {
			return refuse(field+".id", "%s is another step's id; give each step its own", s.ID)
		}
		seen[s.ID] = true
		s.Uses, _ = sm["uses"].(string)
		service, _, isService := s.ServiceTool()
		switch {
		case isService && (p.Needs == nil || !contains(p.Needs.Integrations, service)):
			return refuse(field+".uses", "uses integration %s, which is not in needs.integrations; add it there", service)
		case isService:
		case strings.Contains(s.Uses, "/"):
			return refuse(field+".uses", "must be <integration>/<tool> for an integration's tool, as its package names both, such as github/list_pull_requests")
		case !NameShape.MatchString(s.Uses):
			return refuse(field+".uses", "is required: a tool package's name, such as ask_agent, an integration's tool, such as github/list_pull_requests, or call_api")
		}
		if v, there := sm["with"]; there {
			if s.With, ok = v.(map[string]any); !ok {
				return refuse(field+".with", "must be an object of the tool's inputs")
			}
		}
		if v, there := sm["needs"]; there {
			var r *Refusal
			if s.Needs, r = stepNeeds(v, field+".needs"); r != nil {
				return r
			}
		}
		p.Steps = append(p.Steps, s)
	}
	before, r := before(*p)
	if r != nil {
		return r
	}
	for i, s := range p.Steps {
		if r := checkRefs(*p, s.With, "steps["+strconv.Itoa(i)+"].with", before[s.ID]); r != nil {
			return r
		}
	}
	return nil
}

// stepNeeds reads a step's needs: a list of ids, which may be empty.
func stepNeeds(v any, field string) ([]string, *Refusal) {
	list, ok := v.([]any)
	if !ok {
		return nil, refuse(field, "must be a list of step ids; [] starts the step at once, and with no needs it waits for the step written before it")
	}
	out := []string{}
	for i, e := range list {
		id, ok := e.(string)
		if !ok || !NameShape.MatchString(id) {
			return nil, refuse(field+"["+strconv.Itoa(i)+"]", "must be the id of one step")
		}
		if contains(out, id) {
			return nil, refuse(field+"["+strconv.Itoa(i)+"]", "%s is listed twice", id)
		}
		out = append(out, id)
	}
	return out, nil
}

// before is, for each step of p by its id, the steps it needs, directly or
// through others: those that have ended when it starts. A need that names no
// step is refused, and a circle, at a step of it that writes its needs.
func before(p Package) (map[string]map[string]bool, *Refusal) {
	at := map[string]int{}
	for i, s := range p.Steps {
		at[s.ID] = i
	}
	for i, s := range p.Steps {
		for n, id := range s.Needs {
			if _, there := at[id]; !there {
				return nil, refuse("steps["+strconv.Itoa(i)+"].needs["+strconv.Itoa(n)+"]", "%s is no step of this file; name one that is", id)
			}
		}
	}
	out := map[string]map[string]bool{}
	var visit func(i int, path []string) *Refusal
	visit = func(i int, path []string) *Refusal {
		id := p.Steps[i].ID
		for n, on := range path {
			if on != id {
				continue
			}
			for _, in := range path[n:] {
				if p.Steps[at[in]].Needs != nil {
					return refuse("steps["+strconv.Itoa(at[in])+"].needs", "goes in a circle, so none of its steps could start: %s", strings.Join(append(path[n:], id), " needs "))
				}
			}
		}
		if out[id] != nil {
			return nil
		}
		all := map[string]bool{}
		for _, need := range p.NeedsOf(i) {
			if r := visit(at[need], append(path[:len(path):len(path)], id)); r != nil {
				return r
			}
			all[need] = true
			for up := range out[need] {
				all[up] = true
			}
		}
		out[id] = all
		return nil
	}
	for i := range p.Steps {
		if r := visit(i, nil); r != nil {
			return nil, r
		}
	}
	return out, nil
}

// checkRefs checks each reference in v, at field: an input the package has, or a
// step: one of before, or any for nil.
func checkRefs(p Package, v any, field string, before map[string]bool) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if refs, _, ok := toolreg.FileRefs(k); !ok || refs != nil {
				return refuse(field, "a field's name takes no reference; write the name out")
			}
			if r := checkRefs(p, v[k], join(field, k), before); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := checkRefs(p, e, field+"["+strconv.Itoa(i)+"]", before); r != nil {
				return r
			}
		}
	case string:
		refs, _, ok := toolreg.FileRefs(v)
		if !ok {
			return refuse(field, "holds a reference that is none; write {inputs.<name>}, {steps.<id>.result}, {steps.<id>.<field>} or {event.<field>}")
		}
		for _, ref := range refs {
			if r := checkRef(p, ref, field, before); r != nil {
				return r
			}
		}
	}
	return nil
}

// EventFields are the fields of {event.<field>}.
var EventFields = []string{"turn", "session", "agent"}

func checkRef(p Package, ref toolreg.FileRef, field string, before map[string]bool) *Refusal {
	if ref.Event {
		switch {
		case p.On.Event == nil:
			return refuse(field, "reads the event that started the run, and no event starts this automation; add on.event, or take it out")
		case !contains(EventFields, ref.Name):
			return refuse(field, "an event has %s, and no %s", strings.Join(EventFields, ", "), ref.Name)
		}
		return nil
	}
	if ref.Step == "" {
		if _, there := p.input(ref.Name); !there {
			return refuse(field, "names input %s, which is not one of inputs.properties; add it there, or name one that is", ref.Name)
		}
		return nil
	}
	for _, s := range p.Steps {
		if s.ID != ref.Step {
			continue
		}
		if before == nil || before[ref.Step] {
			return nil
		}
		return refuse(field, "reads step %s, which this step does not need, so it may not have ended; add it to this step's needs", ref.Step)
	}
	return refuse(field, "reads step %s, which is no step of this file; name one that is", ref.Step)
}

// namesNeed reads an automation's needs.agents or needs.integrations: names.
func namesNeed(v any, field, of string) ([]string, *Refusal) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, refuse(field, "must be a list of %s names; leave it out for none", of)
	}
	var out []string
	for i, e := range list {
		s, ok := e.(string)
		if !ok || strings.TrimSpace(s) == "" || strings.ContainsAny(s, "\r\n") {
			return nil, refuse(field+"["+strconv.Itoa(i)+"]", "must be the name of one %s", of)
		}
		if contains(out, s) {
			return nil, refuse(field+"["+strconv.Itoa(i)+"]", "%s is listed twice", s)
		}
		out = append(out, s)
	}
	return out, nil
}
