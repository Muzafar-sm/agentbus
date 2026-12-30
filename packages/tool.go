package packages

// The tool kind: inputs, and call, one call on the AgentBus API with
// {inputs.<name>} where an input goes. The package's name is the tool's name,
// its description what an agent reads. This checks all the file says of itself;
// whether the route is there, whether a turn may call it and which fields it
// takes is the API's to know (api.CheckTool).

import (
	_ "embed"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/toolreg"
)

// Call is a tool package's one call.
type Call struct {
	Method string         `json:"method" doc:"GET, POST, PUT, PATCH or DELETE."`
	Path   string         `json:"path" doc:"One route of this API, such as /api/v0/turns/{inputs.turn}/stop. An input fills one whole part of it, and must always have a value. No query string."`
	Body   map[string]any `json:"body,omitempty" doc:"The JSON body, by the fields the route takes. {inputs.<name>} alone is the input's value, with its type, and an absent optional input leaves its field out; inside a text it is written as text."`
}

// callMethods are the methods a call may have.
var callMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE"}

const oneCall = "a tool is one call, an object with method, path and optionally body; make a second call a tool of its own"

// callOf reads the call of m, a tool package.
func callOf(m map[string]any) (*Call, *Refusal) {
	if _, there := m["call"]; !there {
		return nil, refuse("call", "is required: %s", oneCall)
	}
	cm, ok := m["call"].(map[string]any)
	if !ok {
		return nil, refuse("call", oneCall)
	}
	for _, k := range sortedKeys(cm) {
		if !contains([]string{"method", "path", "body"}, k) {
			return nil, refuse("call."+k, "is not a field of a call; %s", oneCall)
		}
	}
	var c Call
	c.Method, _ = cm["method"].(string)
	if !contains(callMethods, c.Method) {
		return nil, refuse("call.method", "must be one of %s", strings.Join(callMethods, ", "))
	}
	c.Path, _ = cm["path"].(string)
	if !strings.HasPrefix(c.Path, "/api/v0/") {
		return nil, refuse("call.path", "must be a path of the AgentBus API, starting /api/v0/")
	}
	if strings.ContainsAny(c.Path, "?#% \t\r\n") {
		return nil, refuse("call.path", "must be a plain path: take out the query string, any %% and any space")
	}
	if v, there := cm["body"]; there {
		if c.Body, ok = v.(map[string]any); !ok {
			return nil, refuse("call.body", "must be an object of the fields the route takes; leave it out to send none")
		}
	}
	return &c, nil
}

// checkTool checks a tool package's name and the inputs its call names.
func checkTool(p Package) *Refusal {
	if !toolreg.NameOK(p.Package) {
		return refuse("package", "is the tool's name: two or more words of lowercase letters joined by _, such as list_turns")
	}
	used := map[string]bool{}
	for _, part := range strings.Split(p.Call.Path, "/") {
		names, alone, ok := toolreg.InputRefs(part)
		if !ok || (strings.ContainsAny(part, "{}") && !alone) {
			return refuse("call.path", "an input fills one whole part of the path, as {inputs.<name>}, and no other brace may stand in it")
		}
		if !alone {
			continue
		}
		name := names[0]
		i, there := p.input(name)
		switch {
		case !there:
			return refuse("call.path", "names input %s, which is not one of inputs.properties; add it there, or name one that is", name)
		case i.Type != "string" && i.Type != "integer":
			return refuse("inputs.properties."+name+".type", "must be string or integer: the input is a part of call.path")
		case !contains(p.Inputs.Required, name) && i.Default == nil:
			return refuse("inputs.properties."+name, "must be listed in inputs.required or have a default: it is a part of call.path, which is no path without it")
		}
		used[name] = true
	}
	if r := checkBody(p, p.Call.Body, "call.body", used); r != nil {
		return r
	}
	if p.Inputs != nil {
		for _, name := range sortedKeysOf(p.Inputs.Properties) {
			if !used[name] {
				return refuse("inputs.properties."+name, "no part of call uses it; use it as {inputs.%s}, or take it out", name)
			}
		}
	}
	return nil
}

// input is p's input name.
func (p Package) input(name string) (PackageInput, bool) {
	if p.Inputs == nil {
		return PackageInput{}, false
	}
	i, ok := p.Inputs.Properties[name]
	return i, ok
}

// checkBody checks each reference in v, a value of p's body, and marks each
// input it names used.
func checkBody(p Package, v any, field string, used map[string]bool) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if names, _, ok := toolreg.InputRefs(k); !ok || names != nil {
				return refuse(field, "a field's name takes no input; write the name out")
			}
			if r := checkBody(p, v[k], field+"."+k, used); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := checkBody(p, e, field+"["+strconv.Itoa(i)+"]", used); r != nil {
				return r
			}
		}
	case string:
		names, _, ok := toolreg.InputRefs(v)
		if !ok {
			return refuse(field, "holds a reference that is none; the only one is {inputs.<name>}, with a name of inputs.properties")
		}
		for _, name := range names {
			if _, there := p.input(name); !there {
				return refuse(field, "names input %s, which is not one of inputs.properties; add it there, or name one that is", name)
			}
			used[name] = true
		}
	}
	return nil
}

// defaultTools names the tool packages every install serves, one per line.
//
//go:embed default-tools.txt
var defaultTools string

// DefaultTools are the tool packages of s every install serves without anyone
// adding them (default-tools.txt), in the file's order.
func (s *Set) DefaultTools() []Package {
	var out []Package
	for _, line := range strings.Split(defaultTools, "\n") {
		if p, ok := s.Get(KindTool, strings.TrimSpace(line)); ok {
			out = append(out, p)
		}
	}
	return out
}
