package packages

// The agent kind: a spec is agents.Fields, as POST /api/v0/agents takes
// them, each value a string or $inputs.<name>.

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
)

// agentFields are what an agent package's spec may set. key_env is left to
// the caller: it names where a key is, which is the person's to say.
var agentFields = []string{"name", "description", "harness", "access", "model", "mode"}

// agentRequired are the spec fields an agent package must set, as a string
// or an input: an agent cannot be made without them.
var agentRequired = []string{"name", "harness", "access"}

// exprShape is the one expression a spec value may be: the whole value.
var exprShape = regexp.MustCompile(`^\$inputs\.([a-z][a-z0-9_]{0,63})$`)

// inputOf is the input a spec value names, or "" for a literal. A value
// that holds $inputs but is not the whole expression is refused.
func inputOf(value, field string, in *Inputs) (string, *Refusal) {
	if !strings.Contains(value, "$inputs") && !strings.Contains(value, "${") {
		return "", nil
	}
	m := exprShape.FindStringSubmatch(value)
	if m == nil {
		return "", refuse(field, "$inputs.<name> must be the whole value, and it is the only expression read")
	}
	if in == nil {
		return "", refuse(field, "names input %s, but the package has no inputs", m[1])
	}
	if _, ok := in.Properties[m[1]]; !ok {
		return "", refuse(field, "names input %s, which is not one of inputs.properties", m[1])
	}
	return m[1], nil
}

// checkAgent checks an agent package's spec: its fields, their
// expressions, and agents' own check of the agents its inputs offer.
func checkAgent(p Package) *Refusal {
	used := map[string]bool{}
	bound := map[string]string{} // field → input
	for _, k := range sortedKeys(p.Spec) {
		field := "spec." + k
		if k == "key_env" {
			return refuse(field, "a package names no key variable; the caller sends key_env on the create")
		}
		if !contains(agentFields, k) {
			return refuse(field, "is not a field of an agent (%s)", strings.Join(agentFields, ", "))
		}
		s, ok := p.Spec[k].(string)
		if !ok {
			return refuse(field, "must be a string, or $inputs.<name>")
		}
		name, r := inputOf(s, field, p.Inputs)
		if r != nil {
			return r
		}
		if name != "" {
			used[name], bound[k] = true, name
		}
	}
	for _, k := range agentRequired {
		if _, ok := p.Spec[k]; !ok {
			return refuse("spec."+k, "is required: a string, or $inputs.<name>")
		}
	}
	if p.Inputs != nil {
		for _, name := range sortedKeysOf(p.Inputs.Properties) {
			if !used[name] {
				return refuse("inputs.properties."+name, "no field of spec uses it")
			}
		}
	}
	// An optional input with no default may leave its field out, which a
	// create refuses for these.
	for _, k := range []string{"name", "harness", "access", "mode"} {
		in, ok := bound[k]
		if ok && p.Inputs.Properties[in].Default == nil && !contains(p.Inputs.Required, in) {
			return refuse("inputs.properties."+in, "fills spec.%s, which a create needs: list it in inputs.required, or give it a default", k)
		}
	}
	return checkChoices(p, bound)
}

// checkChoices refuses an enum value that fits beside no choice of the other
// inputs, and defaults that do not fit together. A value that fits beside
// some choices only is taken: the create refuses the pairs that do not fit.
func checkChoices(p Package, bound map[string]string) *Refusal {
	if field, why := try(p, bound, nil); why != "" {
		return refuse("spec."+field, "%s", why)
	}
	if p.Inputs == nil {
		return nil
	}
	names := sortedKeysOf(p.Inputs.Properties)
	works := map[string]string{} // the defaults, then the last choice that made an agent
	enums := map[string][]string{}
	var together []string
	for _, name := range names {
		i := p.Inputs.Properties[name]
		if i.Default != nil {
			works[name] = i.Default.(string)
		}
		if i.Enum == nil {
			continue
		}
		enums[name] = slices.Compact(slices.Sorted(slices.Values(i.Enum)))
		if slices.ContainsFunc(judgedTogether, func(k string) bool { return bound[k] == name }) {
			together = append(together, name)
		}
	}
	unusable := func(name, v, field, why string) *Refusal {
		n := strconv.Itoa(slices.Index(p.Inputs.Properties[name].Enum, v))
		return refuse("inputs.properties."+name+".enum["+n+"]", "%.40q as spec.%s: %s", v, field, why)
	}
	// The caller can send the model an access needs, so a spec without one
	// makes no value unusable: "" is no input's name, and sample fills it.
	open, openBound := p, bound
	if _, set := p.Spec["model"]; !set {
		open.Spec, openBound = maps.Clone(p.Spec), maps.Clone(bound)
		open.Spec["model"], openBound["model"] = "", ""
	}
	// Alone first, so a bad value is refused for itself, not for its partner.
	for _, name := range names {
		for _, v := range enums[name] {
			if field, why := try(open, openBound, map[string]string{name: v}); why != "" {
				return unusable(name, v, field, why)
			}
		}
	}
	if field, why := fits(p, bound, enums, works, together); why != "" {
		if in, ok := bound[field]; ok {
			return refuse("spec."+field, "from $inputs.%s: %s", in, why)
		}
		return refuse("spec."+field, "%s", why)
	}
	for _, name := range together {
		for _, v := range enums[name] {
			// Most values fit where the last one did, which saves a search.
			next := maps.Clone(works)
			next[name] = v
			if _, why := try(open, openBound, next); why == "" {
				continue
			}
			next = map[string]string{name: v}
			if field, why := fits(open, openBound, enums, next, together); why != "" {
				return unusable(name, v, field, why)
			}
			works = next
		}
	}
	return nil
}

// judgedTogether are the fields agents.CheckField judges by each other
// (TestCheckFieldJudgesTheRestAlone).
var judgedTogether = []string{"harness", "access", "model"}

// fits adds to choice an enum value for each input of beside that it lacks,
// so that it makes an agent, or returns the first refusal it met.
func fits(p Package, bound map[string]string, enums map[string][]string, choice map[string]string, beside []string) (field, why string) {
	// Refused with the rest open is refused whatever the rest are.
	if field, why = try(p, bound, choice); why != "" || len(beside) == 0 {
		return field, why
	}
	name, rest := beside[0], beside[1:]
	if _, ok := choice[name]; ok {
		return fits(p, bound, enums, choice, rest)
	}
	for _, v := range enums[name] {
		choice[name] = v
		f, w := fits(p, bound, enums, choice, rest)
		if w == "" {
			return "", ""
		}
		if why == "" {
			field, why = f, w
		}
	}
	delete(choice, name)
	return field, why
}

// try is agents' check of p's agent with choice, as a create runs it.
func try(p Package, bound, choice map[string]string) (field, why string) {
	f := sample(p, bound, choice)
	// CheckField takes an empty mode, as an update may send one.
	if _, set := p.Spec["mode"]; set && f.Mode == "" {
		return "mode", agents.BadMode
	}
	return agents.CheckField(&f)
}

// sample is p's agent with choice's value for each input it has, and a
// fitting value for the others.
func sample(p Package, bound, choice map[string]string) agents.Fields {
	vals := map[string]string{}
	open := map[string]bool{}
	for k, v := range p.Spec {
		s, _ := v.(string)
		in, isInput := bound[k]
		if !isInput {
			vals[k] = s
			continue
		}
		if v, ok := choice[in]; ok {
			vals[k] = v
		} else {
			open[k] = true
		}
	}
	fill := func(k, v string) {
		if open[k] {
			vals[k] = v
		}
	}
	fill("name", "Example")
	fill("description", "Example.")
	// Direct, a mode a create saves: a package's mode input with no default
	// is filled by the caller, or the create is refused with the words
	// (agents.PackageNoMode).
	fill("mode", settings.ModeDirect)
	fill("model", "example-model")
	// A harness that offers the access, and an access the harness offers.
	// None offers a literal access that names no access: the first harness
	// then stands in, so agents' check refuses the access, not the harness.
	if open["harness"] {
		for _, h := range harness.All() {
			info := h.Info()
			if info.NoModel {
				continue
			}
			if open["harness"] {
				vals["harness"], open["harness"] = info.Name, false
			}
			if vals["access"] != "" && harness.Offers(info, vals["access"]) {
				vals["harness"] = info.Name
				break
			}
		}
	}
	if open["access"] {
		if h, ok := harness.Get(vals["harness"]); ok {
			for _, a := range h.Info().Access {
				if !a.Disabled {
					vals["access"] = a.Kind
					break
				}
			}
		}
	}
	// An input fills every field that names it with one value. The first
	// three take few words, and no word is right for two of them.
	given := map[string]string{}
	for _, k := range []string{"harness", "access", "mode", "model", "name", "description"} {
		in, ok := bound[k]
		if !ok {
			continue
		}
		if v, ok := given[in]; ok {
			vals[k] = v
		} else {
			given[in] = vals[k]
		}
	}
	return fieldsOf(vals)
}

// fieldsOf is the agent fields in vals, by their JSON names.
func fieldsOf(vals map[string]string) agents.Fields {
	f := agents.Fields{Name: vals["name"], Harness: vals["harness"], Access: vals["access"], Model: vals["model"], Mode: vals["mode"]}
	if d, ok := vals["description"]; ok {
		f.Description = &d
	}
	return f
}

// Filled is an agent package filled with a caller's inputs.
type Filled struct {
	Fields agents.Fields
	// Inputs names, for each field an input gave, that input.
	Inputs map[string]string
}

// FillAgent is the agent p makes with with, the caller's inputs: each
// $inputs.<name> takes its input's value, else its default; an optional
// input with neither leaves its field out. An input p does not have, one
// that is not a string, one not in its enum, and a required one missing
// are refused with with.<name> named.
func FillAgent(p Package, with map[string]json.RawMessage) (Filled, *Refusal) {
	vals := map[string]string{}
	// By name, so the same create is refused for the same input every time.
	names := make([]string, 0, len(with))
	for name := range with {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		raw := with[name]
		field := "with." + name
		if p.Inputs == nil {
			return Filled{}, refuse(field, "package %s takes no inputs", p.Package)
		}
		i, ok := p.Inputs.Properties[name]
		if !ok {
			return Filled{}, refuse(field, "is not an input of package %s (%s)", p.Package, inputNames(p.Inputs))
		}
		var sp *string
		if json.Unmarshal(raw, &sp) != nil || sp == nil {
			return Filled{}, refuse(field, "must be a string")
		}
		s := *sp
		if i.Enum != nil && !contains(i.Enum, s) {
			return Filled{}, refuse(field, "must be one of %s", strings.Join(i.Enum, ", "))
		}
		vals[name] = s
	}
	if p.Inputs != nil {
		for _, name := range p.Inputs.Required {
			if _, given := vals[name]; !given && p.Inputs.Properties[name].Default == nil {
				return Filled{}, refuse("with."+name, "is required by package %s", p.Package)
			}
		}
		for name, i := range p.Inputs.Properties {
			if _, given := vals[name]; !given && i.Default != nil {
				vals[name] = i.Default.(string)
			}
		}
	}
	out := Filled{Inputs: map[string]string{}}
	spec := map[string]string{}
	for k, v := range p.Spec {
		s, _ := v.(string)
		m := exprShape.FindStringSubmatch(s)
		if m == nil {
			spec[k] = s
			continue
		}
		if val, ok := vals[m[1]]; ok {
			spec[k] = val
			out.Inputs[k] = m[1]
		}
	}
	out.Fields = fieldsOf(spec)
	return out, nil
}

func inputNames(in *Inputs) string {
	names := sortedKeysOf(in.Properties)
	if len(names) == 0 {
		return "it has none"
	}
	return "it has " + strings.Join(names, ", ")
}

func sortedKeysOf(m map[string]PackageInput) []string {
	tmp := make(map[string]any, len(m))
	for k := range m {
		tmp[k] = nil
	}
	return sortedKeys(tmp)
}

// Ref is what a thing made from p keeps as its from.
func (p Package) Ref() *event.PackageRef {
	return &event.PackageRef{Package: p.Package, Version: p.Version}
}
