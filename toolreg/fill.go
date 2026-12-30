package toolreg

// References in a package's file: {inputs.<name>} in a tool's one call
// (packages, kind tool), and in an automation's steps also
// {steps.<id>.<field>}, what an earlier step ended with, and {event.<field>}, of
// the event that started the run. Here is the one
// reading of a reference, for the package check, for a tool's call and for a
// step's.

import (
	"encoding/json"
	"regexp"
	"strings"
)

// FileRef is one reference: an input by its Name; with Step, the field Name of
// what that step ended with; or, with Event, the field Name of the run's event.
type FileRef struct {
	Step, Name string
	Event      bool
}

// Input says r names an input.
func (r FileRef) Input() bool { return r.Step == "" && !r.Event }

// refShape is a reference in a package's file.
var refShape = regexp.MustCompile(`\{(?:inputs|(event)|steps\.([a-z][a-z0-9_]{0,63}))\.([a-z][a-z0-9_]{0,63})\}`)

func refOf(match string) FileRef {
	m := refShape.FindStringSubmatch(match)
	return FileRef{Event: m[1] != "", Step: m[2], Name: m[3]}
}

// FileRefs are the references s holds, in order, and whether s is one reference
// and nothing else. ok is false when s holds the start of a reference that is
// none, such as {inputs.Name}, {steps.x} or $inputs.x: sent as text, it would
// be a mistake nobody sees.
func FileRefs(s string) (refs []FileRef, alone, ok bool) {
	for _, m := range refShape.FindAllString(s, -1) {
		refs = append(refs, refOf(m))
		alone = m == s
	}
	rest := refShape.ReplaceAllString(s, "")
	for _, start := range []string{"{inputs", "{steps", "{event.", "$inputs"} {
		if strings.Contains(rest, start) {
			return nil, false, false
		}
	}
	return refs, alone, true
}

// InputRefs is FileRefs for a tool's call, which has inputs and nothing else: the
// inputs s names. A reference to a step or an event is none there.
func InputRefs(s string) (names []string, alone, ok bool) {
	refs, alone, ok := FileRefs(s)
	for _, r := range refs {
		if !r.Input() {
			return nil, false, false
		}
		names = append(names, r.Name)
	}
	return names, alone, ok
}

// Get is the value of a reference, and whether it has one. field is the name
// of the object's field the reference stands in, the nearest one, and alone
// says it is the field's whole value.
type Get func(field string, r FileRef, alone bool) (v any, has bool)

// Fill is v, a value of a package's file, with its references filled by get in
// one pass, so a value that holds a reference is never read as one. A
// reference that stands alone takes its value, whatever its type; has is false
// when it has none, and an object or a list then leaves it out. Inside a text
// a value is written as text, an absent one as nothing.
func Fill(v any, get Get) (filled any, has bool) { return fill("", v, get) }

func fill(field string, v any, get Get) (any, bool) {
	switch v := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			if f, has := fill(k, e, get); has {
				out[k] = f
			}
		}
		return out, true
	case []any:
		out := make([]any, 0, len(v))
		for _, e := range v {
			if f, has := fill(field, e, get); has {
				out = append(out, f)
			}
		}
		return out, true
	case string:
		if refs, alone, _ := FileRefs(v); alone {
			return get(field, refs[0], true)
		}
		return refShape.ReplaceAllStringFunc(v, func(m string) string {
			val, has := get(field, refOf(m), false)
			if !has {
				return ""
			}
			return InputText(val)
		}), true
	}
	return v, true
}

// FillInputs is Fill with a tool's inputs, args.
func FillInputs(v any, args map[string]any) (filled any, has bool) {
	return Fill(v, func(_ string, r FileRef, _ bool) (any, bool) {
		val, has := args[r.Name]
		return val, has && r.Input()
	})
}

// InputText is an input's value as text: a string as it is, nothing for an
// absent one, and any other value as JSON.
func InputText(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	}
	b, _ := json.Marshal(v)
	return string(b)
}
