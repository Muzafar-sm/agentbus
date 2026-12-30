package packages

// The policy kind: a spec is a policy, policy.Spec: allow and forbid
// (DESIGN_policy.md, section 3). An input fills a line's on, the whole
// value, such as "on": "$inputs.agent"; never an entry of except, so a caller
// never chooses what a forbid skips. Nothing reads one when a key is made.

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/staysup/agentbus/policy"
)

// inputAt is where a policy's spec may hold $inputs.<name>: a line's on.
var inputAt = regexp.MustCompile(`^(allow|forbid)\[\d+\]\.on$`)

// sampleResource stands in for a required input with no default or enum
// when the spec is checked: an object of a known type.
const sampleResource = "Integration::sample"

// checkPolicy checks a policy package's spec: where its expressions are,
// that each input it uses always has a value, and policy's own check with
// each value an input can take in its place: its default, each value of its
// enum, or a sample when any resource may be given.
func checkPolicy(p Package) *Refusal {
	used := map[string]bool{}
	if r := walkInputs(p.Spec, "spec", p.Inputs, used); r != nil {
		return r
	}
	if r := inputsOnlyAt(p.Spec, "spec"); r != nil {
		return r
	}
	vals := map[string]string{}
	var props []string
	if p.Inputs != nil {
		props = sortedKeysOf(p.Inputs.Properties)
	}
	for _, name := range props {
		i := p.Inputs.Properties[name]
		field := "inputs.properties." + name
		if !used[name] {
			return refuse(field, "no field of spec uses it")
		}
		// An input left out leaves its on out of the rule, which then
		// matches any object: an allow would widen. So each has a value.
		switch {
		case i.Default != nil:
			vals[name] = i.Default.(string)
		case !contains(p.Inputs.Required, name):
			return refuse(field, "a policy's input must be required or have a default: left out, its line would match any object")
		case len(i.Enum) > 0:
			vals[name] = i.Enum[0]
		default:
			vals[name] = sampleResource
		}
	}
	try := func(vals map[string]string, input, field string) *Refusal {
		filled := map[string]string{}
		_, r := policySpec(fillTree(p.Spec, vals, filled).(map[string]any), filled)
		if r != nil && input != "" && r.Field == "with."+input {
			return refuse(field, "%s", r.Why)
		}
		return r
	}
	for _, name := range props {
		i := p.Inputs.Properties[name]
		if i.Default != nil {
			if r := try(vals, name, "inputs.properties."+name+".default"); r != nil {
				return r
			}
		}
		for _, e := range i.Enum {
			v := map[string]string{}
			for k, x := range vals {
				v[k] = x
			}
			v[name] = e
			if r := try(v, name, "inputs.properties."+name+".enum"); r != nil {
				return r
			}
		}
	}
	return try(vals, "", "")
}

// inputsOnlyAt refuses $inputs anywhere in a policy's spec but a line's on.
func inputsOnlyAt(v any, field string) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if r := inputsOnlyAt(v[k], field+"."+k); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := inputsOnlyAt(e, fmt.Sprintf("%s[%d]", field, i)); r != nil {
				return r
			}
		}
	case string:
		if exprShape.MatchString(v) && !inputAt.MatchString(strings.TrimPrefix(field, "spec.")) {
			return refuse(field, "an input fills a line's on only: what a line skips (except) is the package's, never the caller's")
		}
	}
	return nil
}

// policySpec is policy's check of a filled spec, its refusal named as a
// field of the package: spec.<field>, or with.<name> where an input (filled,
// field → input) gave the value.
func policySpec(tree map[string]any, filled map[string]string) (policy.Spec, *Refusal) {
	s, r := policy.SpecOf(tree)
	if r != nil {
		if name, ok := filled[r.Field]; ok {
			return policy.Spec{}, refuse("with."+name, "%s", r.Why)
		}
		return policy.Spec{}, refuse(join("spec", r.Field), "%s", r.Why)
	}
	return s, nil
}

// FillPolicy is policy package p with the caller's inputs in place: the
// policy it holds, checked by policy's own check.
// An input p does not have, one that is not a string, one not in its enum,
// a required one missing, and a value that is no object (an empty one
// too) are refused with with.<name> named.
func FillPolicy(p Package, with map[string]json.RawMessage) (policy.Spec, *Refusal) {
	if p.Kind != KindPolicy {
		return policy.Spec{}, refuse("from", "package %s is a %s package, not a policy", p.Package, p.Kind)
	}
	vals, r := inputValues(p, with)
	if r != nil {
		return policy.Spec{}, r
	}
	filled := map[string]string{}
	tree := fillTree(p.Spec, vals, filled).(map[string]any)
	return policySpec(tree, filled)
}

// noDecimals refuses a decimal anywhere in v: no field of a package takes one.
func noDecimals(v any, field string) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if r := noDecimals(v[k], join(field, k)); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := noDecimals(e, fmt.Sprintf("%s[%d]", field, i)); r != nil {
				return r
			}
		}
	case float64:
		return refuse(field, "must be a whole number, a string or a list: no field takes a decimal")

	}
	return nil
}

// PolicyWarnings says what of policy package p's lines matches nothing now
// (policy.Spec.Warnings), with each input at its default, first enum value or
// a sample. It looks up no object: a package names things that may not exist
// where it is checked. None for another kind.
func PolicyWarnings(p Package) []string {
	if p.Kind != KindPolicy || p.Inputs == nil && p.Spec == nil {
		return nil
	}
	vals := map[string]string{}
	if p.Inputs != nil {
		for name, i := range p.Inputs.Properties {
			switch {
			case i.Default != nil:
				vals[name] = i.Default.(string)
			case len(i.Enum) > 0:
				vals[name] = i.Enum[0]
			default:
				vals[name] = sampleResource
			}
		}
	}
	filled := map[string]string{}
	tree, _ := fillTree(p.Spec, vals, filled).(map[string]any)
	spec, r := policySpec(tree, filled)
	if r != nil {
		return nil
	}
	var out []string
	for _, w := range spec.Warnings(nil) {
		out = append(out, "spec."+w)
	}
	return out
}
