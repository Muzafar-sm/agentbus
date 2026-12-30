// Package toolreg is the tool registry: the one place control keeps which
// tools exist and what each is. A tool is one stored record in the format of
// plans/DESIGN_0_6_tools.md (milestone B): a name, a description written for a
// model, its inputs as one JSON Schema object, what it runs and where it runs.
// A tool carries NO effect: nothing about a tool is trusted, and a call is
// decided by the tool's NAME against the one rules list (his decision,
// 2026-11-18, DESIGN_0_6_tools.md #9).
//
// The built-in tools are defaults, set from code at start-up (SetDefaults);
// the person's own tools, and any default they removed, are the overlay, kept
// on control through a Backend. List is the defaults, minus the ones removed,
// with the added ones on top: a default removed and re-added as a custom tool
// is served from the overlay and behaves as any custom tool does, which is the
// point of one format.
//
// The package imports nothing of the module, so every package may use it. It
// knows nothing of routes or of how a call is served: the api package builds
// the defaults from its route table and serves what List returns.
package toolreg

import (
	"errors"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Where a tool runs. Only control for now; a runner comes with script and
// command-MCP tools (B4, B5).
const WhereControl = "control"

// What a tool's run is.
//
//   - api: one call on the AgentBus API, run on control. A tool package's
//     (From is set) writes its path and its body out, with references to the
//     inputs (Fields, fill.go).
//
//   - app: an Arazzo workflow, several API operations in order, outputs passed
//     forward (B15). An api tool is the one-step case; an app is the many-step
//     case, and nothing else about the record differs.
//
//   - call: one call on the AgentBus API that the call itself names: its
//     method, its path and its body are inputs (CallInputs), so one tool
//     reaches every route the caller's own token may (call_api, 0.6.12).
//     The run may fix the method, as read_api fixes GET: the call then names
//     its path only. It holds no other field.
//
//   - integration: one tool of an integration's MCP server, called by
//     control with the integration's secret (package integration). The run
//     names the integration and the tool, nothing else. Such tools are made
//     from the integrations control keeps (SetIntegrations), never added.
//
// script comes later (B5).
const (
	RunAPI         = "api"
	RunApp         = "app"
	RunCall        = "call"
	RunIntegration = "integration"
)

// CallInputs are the inputs a call tool's run reads: the method, the path
// under /api/v0/ and an optional JSON body. Its inputs schema must have each
// as a property.
var CallInputs = []string{"method", "path", "body"}

// ReadInputs are the inputs of a call tool whose run fixes the method GET.
var ReadInputs = []string{"path"}

// MaxSteps bounds how many steps an app's workflow may have.
const MaxSteps = 32

// MaxTools bounds how many tools are kept.
const MaxTools = 500

// MaxName bounds a tool's name. It matches the API's path id (sessionID,
// {1,64}), so every name a tool is added under can also be removed through
// DELETE /api/v0/tools/{name}.
const MaxName = 64

// Tool is one stored tool.
type Tool struct {
	// Name is <verb>_<noun>, lower case, unique. A model and a recorded call
	// name it.
	Name string `json:"name" doc:"The tool's name: <verb>_<noun>, lower case, such as list_turns. Unique. A model calls it by this name."`
	// Description is what the tool does and its scope first, then what it does
	// not do. Written for a model.
	Description string `json:"description" doc:"What the tool does and its scope, written for a model: the scope first, then what it does not do."`
	// Inputs is the tool's arguments as one JSON Schema object.
	Inputs map[string]any `json:"inputs" doc:"The tool's arguments as one JSON Schema object: type object, with properties and required."`
	// Where is control.
	Where string `json:"where" doc:"Where the call runs: control."`
	// Run is what the call runs.
	Run Run `json:"run" doc:"What the call runs."`
	// From is the tool package it was made from. Such a tool is for turns
	// only, as an app is.
	From *ToolFrom `json:"from,omitempty" doc:"The tool package it was made from. Absent for any other tool."`
}

// ToolFrom is the package a tool was made from.
type ToolFrom struct {
	Package string `json:"package" doc:"The tool package's name, as GET /api/v0/packages?kind=tool lists it."`
	Version int    `json:"version" doc:"The version of the package it was made from."`
}

// Run is what a tool call runs. For an api tool it is one HTTP request on the
// AgentBus API, built from these fields and the call's arguments.
type Run struct {
	// Kind is api.
	Kind string `json:"kind" doc:"api: a call on the AgentBus API. app: several calls in order. call: one call whose method, path and body are the call's own inputs. integration: one tool of an integration's server (integration and tool), made from the integrations control keeps; never added through POST /api/v0/tools."`
	// Method and Path are the API request the call makes. Path may hold {id}.
	Method string `json:"method" doc:"The API method, such as GET or POST. For call: GET for a tool that only reads, else empty."`
	Path   string `json:"path" doc:"The API path, such as /api/v0/turns/{id}/tools. {id} is filled from id_input."`
	// IDInput is the input that fills {id} in Path; "" when Path has none.
	IDInput string `json:"id_input,omitempty" doc:"The input whose value fills {id} in path; absent when the path has no {id}."`
	// OwnSession makes IDInput optional: absent, {id} is the caller's own
	// session.
	OwnSession bool `json:"own_session,omitempty" doc:"When true, id_input is optional: absent, {id} is the caller's own session."`
	// Query are the inputs that go into the request's query string; the rest
	// go into its JSON body, when Body is set.
	Query []string `json:"query,omitempty" doc:"The inputs that go into the request's query string; the rest go into its JSON body."`
	// Body says the request carries a JSON body of the inputs that are not the
	// id and not in Query. False sends no body, as a GET or a bodyless POST
	// does.
	Body bool `json:"body,omitempty" doc:"Whether the request carries a JSON body of the inputs that are not the id and not in query."`
	// Fields is the body a package's call sends, whole, with {inputs.<name>}
	// where an input goes. Path may hold the same.
	Fields map[string]any `json:"fields,omitempty" doc:"For a tool made from a package (from): the JSON body its call sends, with {inputs.<name>} where an input goes, as path may hold too. A reference that stands alone keeps the input's type, and an absent optional input leaves its field out."`
	// App is the workflow an app runs; present only when Kind is app. Its
	// shape is one Arazzo workflow over AgentBus's own openapi.json.
	App *App `json:"app,omitempty" doc:"The steps of a tool of kind app: an Arazzo workflow over the AgentBus API. Present only when kind is app."`
	// Integration and Tool name an integration tool's integration and its
	// tool at the server; present only when Kind is integration.
	Integration string `json:"integration,omitempty" doc:"The integration whose server the call goes to. Present only when kind is integration."`
	Tool        string `json:"tool,omitempty" doc:"The tool's name at the integration's server. Present only when kind is integration."`
	// IntegrationKind is what the tool does, from its package: tool:read,
	// tool:write, tool:send or tool:delete. The caller's key decides at its
	// level whether the tool is listed (integration.Level).
	IntegrationKind string `json:"integration_kind,omitempty" doc:"What the tool does, from the integration's package: tool:read, tool:write, tool:send or tool:delete. Present only when kind is integration. The caller's key decides at that level, read, write, send or delete: use on Integration::<integration>."`
}

// App is one Arazzo workflow: ordered steps over AgentBus API operations, each
// step passing its outputs to the next, and the workflow's own outputs read
// from step outputs. The single source is AgentBus's own openapi.json, so a
// step names an operation by its operationId alone.
type App struct {
	// Steps run in order. A failed step stops the app.
	Steps []Step `json:"steps" doc:"The workflow's steps, run in order. A step that fails stops the tool."`
	// Outputs are the app's own result, each an expression reading a step
	// output ($steps.<id>.outputs.<name>).
	Outputs map[string]string `json:"outputs,omitempty" doc:"The tool's result: each value reads a step output, $steps.<id>.outputs.<name>."`
}

// Step is one step of a workflow: an API operation named by its operationId,
// its request built from values and runtime expressions, and the outputs it
// extracts from the reply for later steps.
type Step struct {
	// StepID is unique within the workflow; later steps and the workflow's
	// outputs reference it.
	StepID string `json:"stepId" doc:"The step's id, unique within the workflow. Later steps read its outputs as $steps.<stepId>.outputs.<name>."`
	// OperationID names an operation in AgentBus's openapi.json.
	OperationID string `json:"operationId" doc:"The AgentBus API operation this step calls, by its operationId (such as startTurn)."`
	// RequestBody holds the body fields, each a literal value or a runtime
	// expression ($inputs.<name>, $steps.<id>.outputs.<name>, $caller.session).
	RequestBody map[string]any `json:"requestBody,omitempty" doc:"The request body fields: each value a literal or a runtime expression."`
	// Parameters hold path and query parameters, same forms as RequestBody.
	Parameters map[string]any `json:"parameters,omitempty" doc:"The path and query parameters: each value a literal or a runtime expression."`
	// Outputs name values the step exposes, each a JSON Pointer into the
	// reply body ($response.body#/<pointer>).
	Outputs map[string]string `json:"outputs,omitempty" doc:"The values this step exposes: each a JSON Pointer into its reply, $response.body#/<pointer>."`
	// Unless skips the step when it resolves to a non-empty string: a value
	// of the same grammar as a request value. A skipped step's outputs are
	// empty, so a later value reads them through a conditional (ask_agent:
	// no new session when the call names one to continue).
	Unless any `json:"unless,omitempty" doc:"Optional: a value, such as $inputs.session; when it resolves to a non-empty string the step is skipped, and its outputs are empty."`
}

// Errors.
var (
	ErrNotFound = errors.New("toolreg: no such tool")
	ErrExists   = errors.New("toolreg: a tool of that name already exists")
	ErrFull     = errors.New("toolreg: too many tools")
	// ErrIntegration is a remove of an integration's tool: it goes with
	// its integration (DELETE /api/v0/integrations/{id}).
	ErrIntegration = errors.New("toolreg: an integration's tool goes with its integration")
)

// Invalid says why a tool was refused, in words fit for the person.
type Invalid struct{ Why string }

func (e *Invalid) Error() string { return e.Why }

// nameShape is a tool name: <verb>_<noun>, lower case.
var nameShape = regexp.MustCompile(`^[a-z]+(_[a-z]+)+$`)

// NameOK says name has a tool's shape: <verb>_<noun>, lower case. An
// integration's tools, <integration>_<tool>, have it too
// (integration.partShape), so a policy's resource Tool::<name> is held to
// it.
func NameOK(name string) bool { return nameShape.MatchString(name) }

var methods = map[string]bool{"GET": true, "POST": true, "PUT": true, "PATCH": true, "DELETE": true}

// Check says what is wrong with t, or "". It fills Where when absent.
//
// Check is the structural gate: it checks what toolreg can see on its own. It
// does NOT know the route table, so for an app it cannot say an operationId
// exists, is callable by a turn token, or that a step field is a real field of
// its operation — the api package checks those against the generated spec at
// save (api.checkApp). Check and that spec check together make an accepted tool
// callable.
func Check(t *Tool) string {
	t.Name = strings.TrimSpace(t.Name)
	switch {
	case !nameShape.MatchString(t.Name):
		return "name must be <verb>_<noun>, in lower case, such as list_turns"
	case len(t.Name) > MaxName:
		return "name must be at most 64 bytes, so it can also be removed by name"
	case strings.TrimSpace(t.Description) == "":
		return "a tool needs a description, written for a model"
	case t.Where != "" && t.Where != WhereControl:
		return "where must be control"
	case !objectSchema(t.Inputs):
		return "inputs must be a JSON Schema object: type object, with properties that are each a schema object, and required a list of its property names"
	}
	if t.From != nil && t.Run.Kind != RunAPI {
		return "a tool package makes one call: its run kind is api"
	}
	if t.From == nil && (t.Run.Fields != nil || strings.Contains(t.Run.Path, "{inputs.")) {
		return "run fields and {inputs.<name>} are a tool package's: add one with from"
	}
	var why string
	switch t.Run.Kind {
	case RunAPI:
		why = checkAPIRun(t)
	case RunApp:
		why = checkAppRun(t)
	case RunCall:
		why = checkCallRun(t)
	case RunIntegration:
		why = checkIntegrationRun(t)
	default:
		return "run kind must be api, app, call or integration"
	}
	if why != "" {
		return why
	}
	if t.Where == "" {
		t.Where = WhereControl
	}
	return ""
}

// checkAPIRun validates an api tool's run: one route, built from the fields and
// the call's arguments.
func checkAPIRun(t *Tool) string {
	switch {
	case t.Run.App != nil:
		return "a tool of kind api has no run.app; set it only when kind is app"
	case t.Run.Integration != "" || t.Run.Tool != "" || t.Run.IntegrationKind != "":
		return "only an integration tool names an integration"
	case !methods[t.Run.Method]:
		return "run method must be GET, POST, PUT, PATCH or DELETE"
	case !strings.HasPrefix(t.Run.Path, "/api/"):
		return "run path must be an AgentBus API path, such as /api/v0/turns"
	case strings.Contains(t.Run.Path, "{id}") != (t.Run.IDInput != ""):
		return "run id_input must be set exactly when the path has {id}"
	}
	// Every input the run references must be a property, so a call can supply
	// it and the serving path accepts it: the id and the query inputs.
	props, _ := t.Inputs["properties"].(map[string]any)
	if t.From != nil {
		if t.Run.IDInput != "" || t.Run.OwnSession || len(t.Run.Query) > 0 || t.Run.Body != (t.Run.Fields != nil) {
			return "a package's call has a method, a path and fields only"
		}
		return ""
	}
	if t.Run.IDInput != "" {
		if _, ok := props[t.Run.IDInput]; !ok {
			return "run id_input must be one of the inputs (a property of inputs)"
		}
	}
	for _, q := range t.Run.Query {
		if _, ok := props[q]; !ok {
			return "every run query input must be one of the inputs (a property of inputs)"
		}
	}
	return ""
}

// checkIntegrationRun validates an integration tool's run: the integration
// and the tool, and nothing else.
func checkIntegrationRun(t *Tool) string {
	r := t.Run
	if r.Method != "" || r.Path != "" || r.IDInput != "" || r.OwnSession || len(r.Query) > 0 || r.Body || r.App != nil {
		return "an integration tool's run names its integration and tool only"
	}
	if r.Integration == "" || r.Tool == "" {
		return "an integration tool's run names its integration and its tool"
	}
	return ""
}

// checkCallRun validates a call tool's run: it holds no other field but the
// method GET, for a tool that only reads, and its inputs are the method, the
// path and the body (CallInputs), or the path alone (ReadInputs).
func checkCallRun(t *Tool) string {
	r := t.Run
	if r.Method != "" && r.Method != "GET" || r.Path != "" || r.IDInput != "" || r.OwnSession || len(r.Query) > 0 || r.Body || r.App != nil || r.Integration != "" || r.Tool != "" || r.IntegrationKind != "" {
		return "a call tool's run is its kind only, or its kind and method GET: the call names the rest as inputs"
	}
	props, _ := t.Inputs["properties"].(map[string]any)
	if r.Method != "" {
		for _, in := range CallInputs {
			if _, ok := props[in]; ok != slices.Contains(ReadInputs, in) {
				return "the inputs of a call tool that only reads must have path, and no method or body"
			}
		}
		return ""
	}
	for _, in := range CallInputs {
		if _, ok := props[in]; !ok {
			return "a call tool's inputs must have method, path and body"
		}
	}
	return ""
}

// checkAppRun validates an app's run on what toolreg can see: the steps exist
// and are well formed, step ids are unique, and every expression refers to a
// name in scope (an input, an earlier step's declared output, or the caller).
// The operationId's existence and the fields' validity are the api package's
// to check against the spec.
func checkAppRun(t *Tool) string {
	r := t.Run
	switch {
	case r.Method != "" || r.Path != "" || r.IDInput != "" || r.OwnSession || len(r.Query) > 0 || r.Body || r.Integration != "" || r.Tool != "" || r.IntegrationKind != "":
		return "a tool of kind app uses run.app, not the api fields (method, path, id_input, own_session, query, body)"
	case r.App == nil || len(r.App.Steps) == 0:
		return "a tool of kind app needs run.app.steps: at least one step"
	case len(r.App.Steps) > MaxSteps:
		return "a tool has too many steps"
	}
	props, _ := t.Inputs["properties"].(map[string]any)
	seen := map[string]bool{}            // step ids declared so far
	outs := map[string]map[string]bool{} // step id -> its declared output names
	for i := range r.App.Steps {
		s := &r.App.Steps[i]
		switch {
		case !stepIDShape.MatchString(s.StepID):
			return "every step needs a stepId of letters, digits, _ and - (step " + strconv.Itoa(i+1) + ")"
		case seen[s.StepID]:
			return "two steps share the stepId " + quote(s.StepID)
		case !operationShape.MatchString(s.OperationID):
			return "step " + quote(s.StepID) + " needs an operationId, such as startTurn"
		}
		// A step's request values may read inputs, earlier steps or the caller.
		if s.Unless != nil {
			if why := checkValueExpr(s.Unless, props, seen, outs, s.StepID); why != "" {
				return "step " + quote(s.StepID) + " unless: " + why
			}
		}
		for field, v := range s.RequestBody {
			if why := checkValueExpr(v, props, seen, outs, s.StepID); why != "" {
				return "step " + quote(s.StepID) + " requestBody." + field + ": " + why
			}
		}
		for field, v := range s.Parameters {
			if why := checkValueExpr(v, props, seen, outs, s.StepID); why != "" {
				return "step " + quote(s.StepID) + " parameters." + field + ": " + why
			}
		}
		// A step's outputs read from its own reply.
		mine := map[string]bool{}
		for name, expr := range s.Outputs {
			if !responseExpr.MatchString(expr) {
				return "step " + quote(s.StepID) + " output " + quote(name) + " must read $response.body#/<pointer>"
			}
			mine[name] = true
		}
		seen[s.StepID] = true
		outs[s.StepID] = mine
	}
	// The app's own outputs read declared step outputs.
	for name, expr := range r.App.Outputs {
		if why := checkStepsExpr(expr, seen, outs); why != "" {
			return "tool output " + quote(name) + ": " + why
		}
	}
	return ""
}

// Expression grammar for an app's workflow (Arazzo's, with two additions):
//   - $inputs.<name>              a tool-call argument
//   - $steps.<stepId>.outputs.<name>  an earlier step's declared output
//   - $caller.session             the calling turn's session (an addition)
//   - $response.body#/<pointer>   a value in a step's own reply (step outputs only)
//
// A request value is a literal, a full expression (the whole string is one
// $... reference), or a string with {$...} references embedded in text.
//
// A value may also be a conditional (the second addition): an object
//
//	{"if_present": <value>, "then": <value>, "else": <value>}
//
// that resolves to "then" when "if_present" resolves to a non-empty string and
// to "else" otherwise. It lets one app answer a call that gives an optional
// input and one that omits it. "then" and "else" are themselves values, so each may
// embed its own {$...} references. A plain object with no "if_present" key
// holds values: each of its fields is resolved as a value (0.6.8, so an app can
// send POST /api/v0/ons a filter naming the session an earlier step made), and
// a field that resolves to nothing is left out.
var (
	stepIDShape    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	operationShape = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)
	inputsRef      = regexp.MustCompile(`^\$inputs\.([A-Za-z_][A-Za-z0-9_]*)$`)
	stepsRef       = regexp.MustCompile(`^\$steps\.([A-Za-z0-9_-]+)\.outputs\.([A-Za-z_][A-Za-z0-9_]*)$`)
	callerRef      = regexp.MustCompile(`^\$caller\.session$`)
	responseExpr   = regexp.MustCompile(`^\$response\.body#/[^\s]+$`)
	embedded       = regexp.MustCompile(`\{(\$[^{}]+)\}`)
)

// Ref is one parsed reference expression.
type Ref struct {
	// Kind is inputs, steps, caller or response.
	Kind string
	// A is the input name, the step id or the response JSON Pointer; B is the
	// step's output name (steps only).
	A, B string
}

// Reference kinds.
const (
	RefInputs   = "inputs"
	RefSteps    = "steps"
	RefCaller   = "caller"
	RefResponse = "response"
)

// ParseRef parses one $... reference, or false if s is not a single reference.
func ParseRef(s string) (Ref, bool) {
	switch {
	case inputsRef.MatchString(s):
		return Ref{Kind: RefInputs, A: inputsRef.FindStringSubmatch(s)[1]}, true
	case stepsRef.MatchString(s):
		m := stepsRef.FindStringSubmatch(s)
		return Ref{Kind: RefSteps, A: m[1], B: m[2]}, true
	case callerRef.MatchString(s):
		return Ref{Kind: RefCaller}, true
	case responseExpr.MatchString(s):
		return Ref{Kind: RefResponse, A: strings.TrimPrefix(s, "$response.body#")}, true
	}
	return Ref{}, false
}

// IsFullExpr says s is exactly one $... reference (no surrounding text).
func IsFullExpr(s string) bool {
	return strings.HasPrefix(s, "$") && !strings.ContainsAny(s, "{}")
}

// Interpolations are the inner $... expressions a string embeds as {$...}, in
// order, or nil when it embeds none.
func Interpolations(s string) []string {
	var out []string
	for _, m := range embedded.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}

// Interpolate replaces every {$...} in s with resolve(inner) in ONE pass over
// the original string, so a value that resolves to text containing {$...} is
// never itself re-scanned (found in review 2026-11-19: sequential replaces let
// one input's value capture another's placeholder).
func Interpolate(s string, resolve func(expr string) string) string {
	return embedded.ReplaceAllStringFunc(s, func(m string) string {
		return resolve(m[1 : len(m)-1]) // m is "{$...}"; drop the braces
	})
}

// checkValueExpr validates one request value's expressions against the names in
// scope: the input properties, the step ids declared so far and their outputs.
// A reference to $response, or to a later/own step, is refused. A literal
// (non-string, or a string with no expression) is always fine.
func checkValueExpr(v any, props map[string]any, seen map[string]bool, outs map[string]map[string]bool, self string) string {
	if c, ok := AsConditional(v); ok {
		for _, part := range []any{c["if_present"], c["then"], c["else"]} {
			if why := checkValueExpr(part, props, seen, outs, self); why != "" {
				return why
			}
		}
		return ""
	}
	if m, ok := v.(map[string]any); ok {
		for _, part := range m {
			if why := checkValueExpr(part, props, seen, outs, self); why != "" {
				return why
			}
		}
		return ""
	}
	s, ok := v.(string)
	if !ok {
		return "" // a literal number, bool or array
	}
	if IsFullExpr(s) {
		return checkRef(s, props, seen, outs, self)
	}
	for _, e := range Interpolations(s) {
		if why := checkRef(e, props, seen, outs, self); why != "" {
			return why
		}
	}
	return "" // a plain literal string
}

// AsConditional reports whether v is a conditional value: an object with an
// "if_present" key (see the grammar above). It returns the object so the caller
// reads its "if_present", "then" and "else" parts. A map without "if_present"
// is an object of values, not a conditional.
func AsConditional(v any) (map[string]any, bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, false
	}
	if _, has := m["if_present"]; !has {
		return nil, false
	}
	return m, true
}

// checkRef validates a single reference used in a request value.
func checkRef(expr string, props map[string]any, seen map[string]bool, outs map[string]map[string]bool, self string) string {
	ref, ok := ParseRef(expr)
	if !ok {
		return quote(expr) + " is not a valid expression ($inputs.x, $steps.id.outputs.x or $caller.session)"
	}
	switch ref.Kind {
	case RefInputs:
		if _, ok := props[ref.A]; !ok {
			return quote(expr) + " names an input the tool does not have"
		}
	case RefSteps:
		if why := checkStepsRef(ref, seen, outs, self); why != "" {
			return why
		}
	case RefCaller:
		// $caller.session is always in scope.
	case RefResponse:
		return "$response may be used only in a step's outputs, not in a request value"
	}
	return ""
}

// checkStepsExpr validates a full $steps... expression (an app output).
func checkStepsExpr(expr string, seen map[string]bool, outs map[string]map[string]bool) string {
	ref, ok := ParseRef(expr)
	if !ok || ref.Kind != RefSteps {
		return "must read a step output, $steps.<id>.outputs.<name>"
	}
	return checkStepsRef(ref, seen, outs, "")
}

// checkStepsRef validates that a $steps reference names an earlier step and an
// output that step declares. self is the current step ("" for an app output),
// so a step cannot read its own or a later step's output.
func checkStepsRef(ref Ref, seen map[string]bool, outs map[string]map[string]bool, self string) string {
	if ref.A == self {
		return quote("$steps."+ref.A+".outputs."+ref.B) + " reads the step's own output; read an earlier step"
	}
	if !seen[ref.A] {
		return quote("$steps."+ref.A+".outputs."+ref.B) + " names a step that does not run before this one"
	}
	if !outs[ref.A][ref.B] {
		return quote("$steps."+ref.A+".outputs."+ref.B) + " names an output step " + quote(ref.A) + " does not declare"
	}
	return ""
}

func quote(s string) string { return strconv.Quote(s) }

// objectSchema says s is a structurally consistent object schema: one this
// service can serve and call. The whole rule, so a schema that is accepted is
// always callable:
//   - type is object;
//   - properties is a map, and every property's value is itself a schema
//     object;
//   - required, when present, is a list of names, and every name is a
//     property (so a required input a call can actually supply).
//
// It is deliberately bounded, not a full JSON Schema validator (his call,
// 2026-11-18): it checks the structure the serving path depends on, and does
// not validate the keywords inside each property's schema.
func objectSchema(s map[string]any) bool {
	if s == nil {
		return false
	}
	if ty, _ := s["type"].(string); ty != "object" {
		return false
	}
	props, ok := s["properties"].(map[string]any)
	if !ok {
		return false
	}
	for _, v := range props {
		if _, ok := v.(map[string]any); !ok {
			return false
		}
	}
	required, ok := nameList(s["required"])
	if !ok {
		return false
	}
	for _, name := range required {
		if _, ok := props[name]; !ok {
			return false // a required input that is not a property
		}
	}
	return true
}

// nameList reads a JSON Schema "required" value as a list of names: absent is
// an empty list; an array of strings is that list; anything else is not a list
// of names, and false says so.
func nameList(v any) ([]string, bool) {
	switch r := v.(type) {
	case nil:
		return nil, true
	case []string:
		return r, true
	case []any:
		out := make([]string, 0, len(r))
		for _, x := range r {
			s, ok := x.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	}
	return nil, false
}

// Registry keeps the tools. Its methods are safe to call at once from many
// goroutines of one process.
type Registry struct {
	b  Backend
	mu sync.Mutex
	// defaults are the built-in tools, in order, set from code.
	defaults []Tool
	// integrations are the integrations' tools, in order, made from the
	// integrations control keeps (SetIntegrations). Never in the overlay.
	integrations []Tool
	// owned are the names the integrations have, served or not, each with its
	// integration's name (SetIntegrations). No custom tool takes one.
	owned map[string]string
	// added are the person's tools and re-added defaults, by name.
	added map[string]Tool
	// removed are the names of defaults the person removed.
	removed map[string]bool
}

// Backend keeps the overlay on control: the added tools and the removed
// defaults. Nil keeps the overlay in memory for this process only.
type Backend interface {
	// Load reads the overlay.
	Load() (added []Tool, removed []string, err error)
	// Save writes the whole overlay.
	Save(added []Tool, removed []string) error
}

// New returns a registry with the overlay read from b (nil: in memory). The
// defaults are set after, with SetDefaults.
func New(b Backend) (*Registry, error) {
	r := &Registry{b: b, added: map[string]Tool{}, removed: map[string]bool{}}
	if b == nil {
		return r, nil
	}
	added, removed, err := b.Load()
	if err != nil {
		return nil, err
	}
	for _, t := range added {
		r.added[t.Name] = t
	}
	for _, n := range removed {
		r.removed[n] = true
	}
	return r, nil
}

// SetDefaults sets the built-in tools. They are kept in code, not in the
// overlay; the overlay holds only what the person changed.
func (r *Registry) SetDefaults(defaults []Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defaults = append([]Tool(nil), defaults...)
}

// SetIntegrations sets the integrations' tools, in place of those set
// before. They are made from the integrations control keeps, as the defaults
// are made from code; the overlay never holds them. A name a default
// already serves is left out (an integration's add refuses it). owned are all
// the names the integrations have, with those of tools their servers do not
// list now, each with its integration's name.
func (r *Registry) SetIntegrations(tools []Tool, owned map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.integrations = append([]Tool(nil), tools...)
	r.owned = maps.Clone(owned)
}

// Owned is a name an integration has, which no custom tool takes.
type Owned struct{ Integration string }

func (e *Owned) Error() string {
	return "the integration " + e.Integration + " has this name, and keeps it until it is removed, whether or not its service lists the tool now; use another name"
}

// Taken reports whether a tool is served by name, or an integration has it.
func (r *Registry) Taken(name string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.taken(name) != nil
}

// taken is why no tool may be added by name: *Owned, ErrExists, or nil when
// it is free. The one rule of it, for a custom tool and for an integration.
func (r *Registry) taken(name string) error {
	if owner := r.owned[name]; owner != "" {
		return &Owned{owner}
	}
	for _, s := range r.list() {
		if s.Name == name {
			return ErrExists
		}
	}
	return nil
}

// List is the tools served, in a stable order: the defaults in their order,
// minus the ones removed, then the integrations' tools, then the added tools
// by name. A default re-added as
// a custom tool is served from the overlay.
func (r *Registry) List() []Tool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.list()
}

func (r *Registry) list() []Tool {
	out := make([]Tool, 0, len(r.defaults)+len(r.added))
	seen := map[string]bool{}
	for _, d := range r.defaults {
		if r.removed[d.Name] {
			continue
		}
		if t, ok := r.added[d.Name]; ok { // changed in place
			out = append(out, t)
		} else {
			out = append(out, d)
		}
		seen[d.Name] = true
	}
	for _, t := range r.integrations {
		// A tool a person added has its name before a later release's package
		// may give it to an integration.
		if _, theirs := r.added[t.Name]; !theirs && !seen[t.Name] {
			out = append(out, t)
			seen[t.Name] = true
		}
	}
	extra := make([]string, 0, len(r.added))
	for n := range r.added {
		if !seen[n] {
			extra = append(extra, n)
		}
	}
	sort.Strings(extra)
	for _, n := range extra {
		out = append(out, r.added[n])
	}
	return out
}

// Get is the tool named name, or ErrNotFound.
func (r *Registry) Get(name string) (Tool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range r.list() {
		if t.Name == name {
			return t, nil
		}
	}
	return Tool{}, ErrNotFound
}

// Add saves t as a new tool. It refuses a name an integration has (*Owned),
// by the name it saves (Check trims it), and a name already served, unless that
// name is a default the person removed, which this re-adds as a custom tool.
// It validates t and persists the overlay.
func (r *Registry) Add(t Tool) (Tool, error) {
	if why := Check(&t); why != "" {
		return Tool{}, &Invalid{why}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.taken(t.Name); err != nil {
		return Tool{}, err
	}
	if len(r.added) >= MaxTools {
		return Tool{}, ErrFull
	}
	prevAdded := r.added[t.Name]
	hadAdded := false
	if _, ok := r.added[t.Name]; ok {
		hadAdded = true
	}
	wasRemoved := r.removed[t.Name]
	r.added[t.Name] = t
	// Re-adding a removed default: the overlay no longer marks it removed, so
	// List serves the added one.
	delete(r.removed, t.Name)
	if err := r.save(); err != nil {
		if hadAdded {
			r.added[t.Name] = prevAdded
		} else {
			delete(r.added, t.Name)
		}
		r.removed[t.Name] = wasRemoved
		return Tool{}, err
	}
	return t, nil
}

// Remove removes the tool named name: a custom tool is dropped from the
// overlay; a default is marked removed. ErrNotFound when no tool is served by
// that name. It persists the overlay.
func (r *Registry) Remove(name string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	served := false
	isDefault := false
	for _, d := range r.defaults {
		if d.Name == name {
			isDefault = true
		}
	}
	for _, s := range r.list() {
		if s.Name == name {
			served = true
		}
	}
	if !served {
		return ErrNotFound
	}
	// The one served by that name is an integration's when no custom tool has
	// it and no built-in is served by it: a built-in removed before left the
	// name free.
	if _, custom := r.added[name]; !custom && (!isDefault || r.removed[name]) {
		for _, t := range r.integrations {
			if t.Name == name {
				return ErrIntegration
			}
		}
	}
	prevAdded, hadAdded := r.added[name]
	wasRemoved := r.removed[name]
	delete(r.added, name)
	if isDefault {
		r.removed[name] = true
	}
	if err := r.save(); err != nil {
		if hadAdded {
			r.added[name] = prevAdded
		}
		if wasRemoved {
			r.removed[name] = true
		} else {
			delete(r.removed, name)
		}
		return err
	}
	return nil
}

// save writes the overlay through the backend. The caller holds the lock.
func (r *Registry) save() error {
	if r.b == nil {
		return nil
	}
	added := make([]Tool, 0, len(r.added))
	for _, t := range r.added {
		added = append(added, t)
	}
	sort.Slice(added, func(i, j int) bool { return added[i].Name < added[j].Name })
	removed := make([]string, 0, len(r.removed))
	for n := range r.removed {
		removed = append(removed, n)
	}
	sort.Strings(removed)
	return r.b.Save(added, removed)
}
