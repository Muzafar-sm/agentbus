package policy

// A policy's lines, as a key and a policy package hold them, and the check
// of their shape (DESIGN_policy.md, section 3). Decide decides by them.
//
// Two outcomes, and no third. A shape that cannot be read (a field that does
// not exist, an empty on, an object with no type) is refused. A line that
// names something AgentBus does not know (an action, a type, an agent that
// does not exist yet) is kept, with a warning (Warnings), and matches nothing
// until it exists.

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Rule is one line: an action and, if wanted, an object. An allow line keeps
// it, a forbid line takes it away.
type Rule struct {
	// Action is a level's word (read, write, delete, send, permissions), an
	// action of the vocabulary (such as startTurn), or use.
	Action string `json:"action" doc:"A level (read, write, delete, send or permissions), which covers every action filed under it, or one action: an operation's name such as startTurn, or use, a call of an integration's tool, filed under the level of the call."`
	// On is the object, Type::name. Empty is absent, any object: an on that
	// is present and empty is refused (SpecOf), so "" never comes from one.
	On string `json:"on,omitempty" doc:"The object, Type::name, with Type one of Agent, Session, Key, Integration, Model, Folder, Box and Automation. An agent, an integration, a model and an automation are named by name, a session by its id, a key by its id or its name. In a name * matches any run of characters but /, and ** any run. Absent: any object, and the only way to name what has no type (settings, runners, tools, secrets, workspaces). A line on a session holds for everything in it. A name that does not exist yet is kept and matches nothing until it does."`
	// Except lists what the line skips: objects, or, for a line on a level,
	// action names filed under it.
	Except []string `json:"except,omitempty" doc:"What the line skips: objects (Type::name), or, when action is a level, names of actions under it, such as createAgent under permissions."`
}

// Spec is a policy: a key's own narrowing of what the key above it holds. It is
// lines and nothing else (his word, 2026-12-24).
//
// Allow has three states, kept apart in Go (nil, empty, lines), in JSON
// (absent, [], lines), in the store and on the API: absent, the key keeps
// every line of its parent; [], it allows nothing; lines, it keeps only
// these. omitzero leaves out a nil list alone, where omitempty would leave
// out [] too and make it absent.
type Spec struct {
	Allow  []Rule `json:"allow,omitzero" doc:"The lines the key keeps. Absent: every line of the key above it. Present: only these. An empty list: the key allows nothing, which is not the same as absent."`
	Forbid []Rule `json:"forbid,omitempty" doc:"The lines the key loses. A forbid wins over an allow."`
}

// UnmarshalJSON reads a policy with the check a request's gets (SpecOf), so
// what is stored, a key's own lines and those a turn started with, means what a
// sent one means or nothing at all: a null line, an unknown field or an empty
// on is no policy, never a line that takes nothing away. What a line names is
// not asked, as there.
func (s *Spec) UnmarshalJSON(b []byte) error {
	var tree map[string]any
	if err := json.Unmarshal(b, &tree); err != nil || tree == nil {
		return errNoPolicy
	}
	read, r := SpecOf(tree)
	if r != nil {
		return errNoPolicy
	}
	*s = read
	return nil
}

// errNoPolicy: text that is no policy, in fixed words.
var errNoPolicy = errors.New("policy: not a policy's JSON")

// Clone is s with lists of its own.
func (s Spec) Clone() Spec {
	lines := func(in []Rule) []Rule {
		out := slices.Clone(in)
		for i := range out {
			out[i].Except = slices.Clone(out[i].Except)
		}
		return out
	}
	s.Allow, s.Forbid = lines(s.Allow), lines(s.Forbid)
	return s
}

// Refusal is why a policy is refused: the field, such as allow[1].on, and
// what is wrong with it, in fixed words.
type Refusal struct {
	Field string
	Why   string
}

func (r *Refusal) Error() string {
	if r.Field == "" {
		return r.Why
	}
	return r.Field + ": " + r.Why
}

func refuse(field, why string, args ...any) *Refusal {
	if len(args) > 0 {
		why = fmt.Sprintf(why, args...)
	}
	return &Refusal{Field: field, Why: why}
}

// specFields are the fields of a policy.
var specFields = []string{"allow", "forbid"}

// SpecOf reads a policy from a plain tree (objects as map[string]any, lists
// as []any, and strings, as YAML or JSON decodes them). Every refusal names its field and what is wrong. What the lines
// name is not asked here: Warnings says what is unknown.
func SpecOf(tree map[string]any) (Spec, *Refusal) {
	if r := onlyFields(tree, "", specFields, "a policy"); r != nil {
		return Spec{}, r
	}
	if r := noNulls(tree, "", specFields); r != nil {
		return Spec{}, r
	}
	var s Spec
	var r *Refusal
	if s.Allow, r = rulesOf(tree["allow"], "allow"); r != nil {
		return Spec{}, r
	}
	if s.Forbid, r = rulesOf(tree["forbid"], "forbid"); r != nil {
		return Spec{}, r
	}
	return s, nil
}

// Check is SpecOf's check for a policy already made in code. An empty On
// there is absent.
func (s Spec) Check() *Refusal {
	for _, list := range s.lists() {
		for i, rule := range list.rules {
			if r := rule.check(list.name + "[" + strconv.Itoa(i) + "]"); r != nil {
				return r
			}
		}
	}
	return nil
}

type namedRules struct {
	name  string
	rules []Rule
}

func (s Spec) lists() []namedRules { return []namedRules{{"allow", s.Allow}, {"forbid", s.Forbid}} }

// rulesOf reads a list of lines: nil when v is absent, an empty list when it
// is one.
func rulesOf(v any, field string) ([]Rule, *Refusal) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, refuse(field, "must be a list of lines, each with action and optionally on and except")
	}
	out := make([]Rule, 0, len(list))
	for i, e := range list {
		f := field + "[" + strconv.Itoa(i) + "]"
		m, ok := e.(map[string]any)
		if !ok {
			return nil, refuse(f, "must be a line: an object with action and optionally on and except")
		}
		if r := onlyFields(m, f+".", []string{"action", "on", "except"}, "a line"); r != nil {
			return nil, r
		}
		if r := noNulls(m, f+".", []string{"on", "except"}); r != nil {
			return nil, r
		}
		var rule Rule
		if rule.Action, ok = m["action"].(string); !ok {
			return nil, refuse(f+".action", "is required: a level, an operation's name or use, as a string")
		}
		if on, present := m["on"]; present {
			if rule.On, ok = on.(string); !ok {
				return nil, refuse(f+".on", "must be an object, Type::name, as a string")
			}
			if rule.On == "" {
				// Read as absent it would match any object: an allow, or an
				// input left empty, would widen to everything.
				return nil, refuse(f+".on", "is empty: leave on out for any object, or name one, Type::name")
			}
		}
		if ex, present := m["except"]; present {
			l, ok := ex.([]any)
			if !ok {
				return nil, refuse(f+".except", "must be a list of objects or action names")
			}
			for j, x := range l {
				s, ok := x.(string)
				if !ok {
					return nil, refuse(f+".except["+strconv.Itoa(j)+"]", "must be an object or an action name, as a string")
				}
				rule.Except = append(rule.Except, s)
			}
		}
		if r := rule.check(f); r != nil {
			return nil, r
		}
		out = append(out, rule)
	}
	return out, nil
}

// check refuses a line whose text has no readable shape.
func (rule Rule) check(field string) *Refusal {
	if why := badText(rule.Action); why != "" {
		return refuse(field+".action", "%s", why)
	}
	if rule.On != "" {
		if r := checkObject(rule.On, field+".on"); r != nil {
			return r
		}
	}
	for j, x := range rule.Except {
		f := field + ".except[" + strconv.Itoa(j) + "]"
		if why := badText(x); why != "" {
			return refuse(f, "%s", why)
		}
		if isObject(x) {
			if r := checkObject(x, f); r != nil {
				return r
			}
		}
	}
	return nil
}

func badText(s string) string {
	switch {
	case s == "":
		return "is empty"
	case !utf8.ValidString(s) || strings.ContainsFunc(s, unicode.IsControl):
		return "holds a character that cannot be read"
	}
	return ""
}

// checkObject refuses s unless it is written Type::name.
func checkObject(s, field string) *Refusal {
	if why := badText(s); why != "" {
		return refuse(field, "%s", why)
	}
	if !isObject(s) {
		return refuse(field, "%s names no type: an object is Type::name, such as Agent::Reviewer", strconv.Quote(s))
	}
	if typ, name := split(s); typ == "" || name == "" {
		return refuse(field, "%s needs a type and a name, Type::name", strconv.Quote(s))
	}
	return nil
}

// Exists says whether the object of type typ named name exists. sure is
// false when it cannot tell; then nothing is said of it.
type Exists func(typ, name string) (exists, sure bool)

// Warnings says, in fixed words and by field, what of s matches nothing now:
// an action, a type or an object AgentBus does not know, and what this
// release keeps but does not apply yet. exists may be nil: then no object is
// looked up.
func (s Spec) Warnings(exists Exists) []string {
	var out []string
	warn := func(field, why string) { out = append(out, field+": "+why) }
	object := func(action, field, x string) {
		typ, name := split(x)
		switch {
		case !slices.Contains(ResourceTypes, typ):
			warn(field, strconv.Quote(typ)+" is no type AgentBus knows ("+strings.Join(ResourceTypes, ", ")+"); it matches nothing")
		case typ == Integration && !onIntegration(action):
			warn(field, action+" is decided on no Integration: use, a level, createIntegration, refreshIntegration and removeIntegration are; the line is kept and not applied")
		case typ == Integration && (action == "createIntegration" || action == Permissions.String()): // for one not added yet too
		case typ == Box:
			if !matches(x, Named(Box, BoxNone)) {
				warn(field, "the only box a line names is "+Named(Box, BoxNone)+"; it matches nothing")
			}
		case typ == Model || typ == Folder:
			warn(field, "this release decides nothing on "+typ+" yet; it is kept and not applied")
		case hasStar(parts(name, true)) || exists == nil:
		default:
			if is, sure := exists(typ, name); sure && !is {
				warn(field, "no "+strings.ToLower(typ)+" is named "+strconv.Quote(name)+" yet; it matches nothing until there is one")
			}
		}
	}
	for _, list := range s.lists() {
		for i, r := range list.rules {
			f := list.name + "[" + strconv.Itoa(i) + "]"
			if !knownAction(r.Action) {
				warn(f+".action", strconv.Quote(r.Action)+" is no action AgentBus knows; the line matches nothing")
			}
			if r.On != "" {
				object(r.Action, f+".on", r.On)
			}
			level, isLevel := LevelOf(r.Action)
			for j, x := range r.Except {
				fx := f + ".except[" + strconv.Itoa(j) + "]"
				if isObject(x) {
					object(r.Action, fx, x)
					continue
				}
				l, known := actions[x]
				switch {
				case x == Use && isLevel && level != Permissions:
				case !known:
					warn(fx, strconv.Quote(x)+" is no action AgentBus knows; it skips nothing")
				case !isLevel || l != level:
					warn(fx, x+" is not an action under "+r.Action+"; it skips nothing")
				}
			}
		}
	}
	return out
}

// onIntegration says some call asks action, or an action filed under it, on an
// integration.
func onIntegration(action string) bool {
	_, level := LevelOf(action)
	return level || action == Use || action == "createIntegration" || action == "refreshIntegration" || action == "removeIntegration"
}

// Naming are the lines of s, as text (forbid startTurn on Agent::X), that
// name the object of type typ named name itself, not by a pattern.
func (s Spec) Naming(typ, name string) []string {
	is := func(x string) bool {
		t, n := split(x)
		return isObject(x) && t == typ && n == name
	}
	var out []string
	for _, list := range s.lists() {
		for _, r := range list.rules {
			if is(r.On) || slices.ContainsFunc(r.Except, is) {
				out = append(out, list.name+" "+r.String())
			}
		}
	}
	return out
}

// onlyFields refuses a key of m that is none of fields.
func onlyFields(m map[string]any, prefix string, fields []string, of string) *Refusal {
	for _, k := range sortedKeys(m) {
		if !slices.Contains(fields, k) {
			return refuse(prefix+k, "is not a field of "+of+" ("+strings.Join(fields, ", ")+")")
		}
	}
	return nil
}

// noNulls refuses each of keys that m holds as null (YAML's "on:" with
// nothing after it): a key that is present must hold a value. Read as
// absent, a null on would match any object, and a null allow would keep
// every line. prefix starts each field.
func noNulls(m map[string]any, prefix string, keys []string) *Refusal {
	for _, k := range keys {
		if v, present := m[k]; present && v == nil {
			return refuse(prefix+k, "is present with no value: leave the field out, or give it one")
		}
	}
	return nil
}

func sortedKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
