package api

// A tool package served: a package of kind tool is one call on this API
// (packages.Call). It becomes one stored tool of run kind api, whose path and
// body hold {inputs.<name>}, listed and called as every tool is (mcp.go): the
// call goes back through ServeHTTP with the caller's own token, so it can do
// nothing the caller could not do by hand.
//
// Here is what packages cannot know: the route table. A package is checked
// against it by the package check, when a person adds it, and at start for the
// tools every install serves (packages.Set.DefaultTools).

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// CheckTool is checkToolPackage for a caller with no service, agentbus
// packages check.
func CheckTool(p packages.Package) *packages.Refusal { return checkToolPackage(routeIndex(), p) }

// checkToolPackage checks the call of p against the routes: that there is
// such a route, that a turn may call it, and that it takes the body's fields.
// It is nil for a package of another kind.
func checkToolPackage(routes map[string]*route, p packages.Package) *packages.Refusal {
	if p.Kind != packages.KindTool {
		return nil
	}
	_, bad := packageRoute(routes, runOf(p))
	return bad
}

// runOf is the run of p's call.
func runOf(p packages.Package) toolreg.Run {
	return toolreg.Run{Kind: toolreg.RunAPI, Method: p.Call.Method, Path: p.Call.Path, Body: p.Call.Body != nil, Fields: p.Call.Body}
}

// packageRoute is the route a package's call makes, or why it may make none.
func packageRoute(routes map[string]*route, call toolreg.Run) (*route, *packages.Refusal) {
	refuse := func(field, why string) (*route, *packages.Refusal) {
		return nil, &packages.Refusal{Field: field, Why: why}
	}
	named := call.Method + " " + call.Path
	rt := routeOf(routes, call)
	switch {
	case rt == nil:
		return refuse("call.path", "the API has no route "+named+"; GET /api/v0/openapi.json lists the routes, each with its method")
	case rt.public || rt.self || !forEveryTurn(rt):
		return refuse("call.path", "a turn may not call "+named+", and a tool is for turns; use a route whose level is not permissions")
	case streams(rt) || rt.path == mcpPath || strings.Contains(rt.path, "{path}"):
		return refuse("call.path", named+" is a stream, the tool server itself or a pass-through, which a tool cannot call; use another route")
	}
	takes := structFields(rt.body)
	if rt.method == http.MethodPost && !repeats(rt) {
		return refuse("call.path", named+" takes no idempotency_key, so a call sent again could do its work twice; use a route that takes one")
	}
	for _, f := range sortedNames(call.Fields) {
		if len(takes) == 0 {
			return refuse("call.body", named+" takes no body; leave body out")
		}
		if !takes[f] {
			return refuse("call.body."+f, "is not a field "+named+" takes; it takes "+strings.Join(sortedNames(takes), ", "))
		}
	}
	return rt, nil
}

// repeats says a call of rt may be sent again when it is not known whether it
// was done, after a restart of this service say, and the work is done once. It
// is the one rule of it, for a tool package's call and an automation's step's:
// a read, or a route that takes idempotency_key, which AgentBus sets
// (packageRequest, callOf). An id in the path is no such promise.
//
// The exceptions are the two stops. A stop makes nothing and names the one
// thing it stops, so there is nothing newer for a second one to reach: stopTurn
// answers 409 once the turn has ended, and marks one still ending again, which
// changes nothing; stopRun answers a stopped run as the first did, and 409 for
// one that ended by itself.
func repeats(rt *route) bool {
	return rt.method == http.MethodGet || structFields(rt.body)["idempotency_key"] || rt.op == "stopTurn" || rt.op == "stopRun"
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// routeOf is the route call's path names, an input standing for a parameter
// of the route's own path and for nothing else, or nil. A route whose words
// are the path's own is taken before one with a parameter in a word's place.
func routeOf(routes map[string]*route, call toolreg.Run) *route {
	if rt := routes[call.Method+" "+call.Path]; rt != nil && !strings.Contains(call.Path, "{") {
		return rt
	}
	got := strings.Split(call.Path, "/")
	var found *route
	best := -1
	for _, rt := range routes {
		want := strings.Split(rt.path, "/")
		if rt.method != call.Method || len(want) != len(got) {
			continue
		}
		same, fits := 0, true
		for i, w := range want {
			_, input, _ := toolreg.FileRefs(got[i])
			param := strings.HasPrefix(w, "{")
			switch {
			case w == got[i]:
				same++
			case !param || !input && got[i] == "":
				fits = false
			}
		}
		if fits && (same > best || same == best && rt.path < found.path) {
			found, best = rt, same
		}
	}
	return found
}

// packageInputs is a package's inputs as a JSON Schema object, as JSON holds it.
func packageInputs(in *packages.Inputs) (map[string]any, error) {
	if in == nil {
		in = &packages.Inputs{Type: "object"}
	}
	inputs := map[string]any{}
	b, err := json.Marshal(in)
	if err == nil {
		err = json.Unmarshal(b, &inputs)
	}
	if inputs["properties"] == nil {
		inputs["properties"] = map[string]any{}
	}
	inputs["additionalProperties"] = false
	return inputs, err
}

// packageTool is the tool package p makes, checked.
func packageTool(routes map[string]*route, p packages.Package) (toolreg.Tool, *packages.Refusal) {
	if bad := checkToolPackage(routes, p); bad != nil {
		return toolreg.Tool{}, bad
	}
	inputs, err := packageInputs(p.Inputs)
	if err != nil {
		return toolreg.Tool{}, &packages.Refusal{Field: "inputs", Why: "cannot be read as a JSON Schema object"}
	}
	t := toolreg.Tool{Name: p.Package, Description: strings.TrimSpace(p.Description), Inputs: inputs, Where: toolreg.WhereControl,
		Run: runOf(p), From: &toolreg.ToolFrom{Package: p.Package, Version: p.Version}}
	if why := toolreg.Check(&t); why != "" {
		return toolreg.Tool{}, &packages.Refusal{Why: why}
	}
	return t, nil
}

// packageRequest is the request a call of st, a package's tool, makes: its
// inputs checked and put in place. why says why not, in fixed words that name
// the input, never its value.
func packageRequest(g *run.Grant, st servedTool, args map[string]any, callID string) (method, target string, body []byte, why string) {
	if g.Turn == "" {
		return "", "", nil, "this tool runs only for an agent's turn; use the AgentBus API directly instead"
	}
	vals, why := inputValues(st.def.Inputs, args)
	if why != "" {
		return "", "", nil, why
	}
	if target, why = callTarget(st.def.Run, st.rt, func(_ string, r toolreg.FileRef, _ bool) (any, bool) {
		v, has := vals[r.Name]
		return v, has
	}); why != "" {
		return "", "", nil, why
	}
	keyed := structFields(st.rt.body)["idempotency_key"]
	if st.def.Run.Fields != nil || keyed {
		filled, _ := toolreg.FillInputs(st.def.Run.Fields, vals)
		fields := filled.(map[string]any)
		// The key of a repeat, made as an app's step makes it. The step is
		// named start, as ask_agent's was while it was an app: a call sent
		// again across that upgrade is refused by its key or starts its turn
		// once, and is never a second turn.
		if keyed {
			fields["idempotency_key"] = deriveKey(g, st.def.Name, callID, args, "start")
		}
		body, _ = json.Marshal(fields)
	}
	return st.def.Run.Method, target, body, ""
}

// callTarget is the path of call, on rt, with its references filled by get.
// Each is one part of it. The router reads the path decoded, so escaping alone
// does not keep a / or a .. in its part: the filled path must still be the path
// of the call's own route.
func callTarget(call toolreg.Run, rt *route, get toolreg.Get) (target, why string) {
	parts, plain := strings.Split(call.Path, "/"), []string{}
	for i, part := range parts {
		if refs, alone, _ := toolreg.FileRefs(part); alone {
			v, _ := get("", refs[0], true)
			part = toolreg.InputText(v)
			parts[i] = url.PathEscape(part)
		}
		plain = append(plain, part)
	}
	if _, _, ok := rt.match(strings.Join(plain, "/")); !ok {
		return "", "an input that goes in the path must be one id or name, as the API gives it: letters, digits, _ and -"
	}
	return strings.Join(parts, "/"), ""
}

// inputValues are the values of a call's inputs: args, checked against the
// tool's schema, with the defaults of those left out. An optional input sent
// as null or as an empty string is one left out, as models send it.
func inputValues(schema, args map[string]any) (vals map[string]any, why string) {
	props, _ := schema["properties"].(map[string]any)
	required := schemaRequired(schema)
	sent := map[string]any{}
	for name, v := range args {
		if _, known := props[name]; known && (v == nil || v == "" && !slices.Contains(required, name)) {
			continue
		}
		sent[name] = v
	}
	for name, prop := range props {
		if _, there := sent[name]; !there {
			if d := prop.(map[string]any)["default"]; d != nil {
				sent[name] = d
			}
		}
	}
	if why := validateArgs(schema, sent); why != "" {
		return nil, why
	}
	for name, v := range sent {
		// 0 too: a bound the file sets holds for every number.
		if why := outOfRange(name, props[name], v); why != "" {
			return nil, why
		}
		if enum, _ := props[name].(map[string]any)["enum"].([]any); enum != nil && !slices.Contains(enum, v) {
			var words []string
			for _, e := range enum {
				words = append(words, toolreg.InputText(e))
			}
			return nil, name + " must be one of " + strings.Join(words, ", ")
		}
	}
	return sent, ""
}

// NewTool is the body of POST /api/v0/tools: a tool in the stored format, or
// the tool package to add.
type NewTool struct {
	Name        string         `json:"name,omitempty" doc:"The tool's name: <verb>_<noun>, lower case, such as list_turns. Unique. Required without from."`
	Description string         `json:"description,omitempty" doc:"What the tool does and its scope, written for a model. Required without from."`
	Inputs      map[string]any `json:"inputs,omitempty" doc:"The tool's arguments as one JSON Schema object. Required without from."`
	Where       string         `json:"where,omitempty" doc:"Where the call runs: control, also when absent."`
	Run         *toolreg.Run   `json:"run,omitempty" doc:"What the call runs. Required without from."`
	From        *PackageFrom   `json:"from,omitempty" doc:"Add this tool package (GET /api/v0/packages?kind=tool), alone: the package gives every other field. The tool keeps the package's name and the version it had."`
}

// newTool is the tool body asks for, or why it asks for none.
func (a *API) newTool(body NewTool) (toolreg.Tool, string) {
	if body.From == nil {
		t := toolreg.Tool{Name: body.Name, Description: body.Description, Inputs: body.Inputs, Where: body.Where}
		if body.Run != nil {
			t.Run = *body.Run
		}
		return t, ""
	}
	if body.Name != "" || body.Description != "" || body.Inputs != nil || body.Where != "" || body.Run != nil {
		return toolreg.Tool{}, "from adds a tool package as it is: send it alone, or send a tool of your own without from"
	}
	p, ok := a.cfg.Packages.Get(packages.KindTool, body.From.Package)
	if !ok {
		return toolreg.Tool{}, "from.package names no tool package; GET /api/v0/packages?kind=tool lists them"
	}
	t, bad := packageTool(a.routes, p)
	if bad != nil {
		return toolreg.Tool{}, "package " + strconv.Quote(p.Package) + ": " + bad.Error()
	}
	return t, ""
}
