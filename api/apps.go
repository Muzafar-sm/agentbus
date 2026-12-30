package api

// B15: an app is a tool whose run is an Arazzo workflow — several AgentBus API
// operations in order, each step's outputs passed to the next (toolreg). This
// file is the app's two halves on control:
//
//   - checkApp validates a stored app against the route table at save, the part
//     toolreg cannot do on its own: the operationId exists, a turn token may
//     call it, and every step field and output names a real part of that
//     operation.
//   - runApp runs the workflow when the app is called: it gates the app by its
//     name (as any tool), then runs each step as a normal API call with the
//     caller's own token, deriving each write step's idempotency key from the
//     tool call so a retried app call is a no-op. A failed step stops the app
//     and says which. Nothing waits: these steps are quick, fire-and-return.
//
// An app reaches nothing the caller could not: each step is the HTTP request the
// caller could make by hand, authorized by its own route (allow), recorded
// like any call. Control holds no app-specific knowledge beyond this runner.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// defaultApps are the apps AgentBus ships, expressed as data like any custom
// app (his call, 2026-11-19: core holds no app-specific code). ask_agent and
// run_command are none: they are tool packages (packagetool.go). A person may remove or
// replace any, as any
// default. They are built in code, but checkApp validates them at New so an
// edit to a route they step through cannot leave a default app unservable.
func defaultApps() []toolreg.Tool {
	return []toolreg.Tool{startAgentApp()}
}

// startAgentApp is start_agent: start an agent in a new workspace of the
// asker's folder, and report its result back to the asker
// (plans/DESIGN_0_6_11_programs.md section 8). Three steps over the public
// API, as data, each the call the asker could make by hand:
//
//  1. createWorkspace with folders_of {} and the agent: a new workspace of
//     the asking turn's folder. workspaceAuthority holds it within the asker.
//  2. createSession in that workspace, with report: the asker's turn opens
//     it, so the on that reports to the asker is registered inside this
//     call (reportBackOn), before the turn, and nothing can end unheard.
//  3. startTurn with the agent and the prompt.
//
// Unlike ask_agent the agent never shares the asker's workspace, so it
// holds no place in the asker's lane: the asker's next message runs at once.
func startAgentApp() toolreg.Tool {
	return toolreg.Tool{
		Name: "start_agent",
		Description: "Start a saved AgentBus agent (from GET /api/v0/agents, any vendor) on work of its own, in a new workspace of your folder. " +
			"Its edits land in the folder at once. " +
			"It never holds up your own session: your next message runs at once. " +
			askedTimeLimit + "timeout_minutes sets another. " +
			"The reply names the new turn, session, workspace and message (the id of your ask) at once. Its result comes back to your session as a later turn, once, when its work is done: end your turn, and do not wait or poll for it. " +
			"report every sends you each of its turns instead; report none sends nothing, and you read its session through read_api. " +
			"To follow up, use ask_agent with the session the reply gave you. " +
			"In a session with no folder, use ask_agent: this tool needs a folder. ask_agent with no place gives the agent an empty scratch of its own.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":  map[string]any{"type": "string", "description": "The saved agent to start: its id (not its name or harness), from GET /api/v0/agents."},
				"prompt": map[string]any{"type": "string", "description": "What to ask it to do."},
				"report": map[string]any{"type": "string", "enum": []any{"done", "every", "none"},
					"description": "Optional. When you hear back: done (the default), once when its work is done; every, after each of its turns; none, never."},
				"timeout_minutes": turnMinutesInput("Optional. The most minutes its turn may run, 1 to 240; past it the turn is stopped. Absent: " + strconv.Itoa(queue.AgentTurnMinutes) + "."),
			},
			"required":             []any{"agent", "prompt"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run: toolreg.Run{Kind: toolreg.RunApp, App: &toolreg.App{
			Steps: []toolreg.Step{
				{StepID: "workspace", OperationID: "createWorkspace",
					RequestBody: map[string]any{"folders_of": map[string]any{}, "agent": "$inputs.agent"},
					Outputs:     map[string]string{"workspace": "$response.body#/workspace"}},
				{StepID: "session", OperationID: "createSession",
					RequestBody: map[string]any{"workspace": "$steps.workspace.outputs.workspace", "agent": "$inputs.agent", "report": "$inputs.report"},
					Outputs:     map[string]string{"session": "$response.body#/session", "workspace": "$response.body#/workspace"}},
				{StepID: "start", OperationID: "startTurn",
					RequestBody: map[string]any{"session": "$steps.session.outputs.session", "agent": "$inputs.agent", "prompt": "$inputs.prompt",
						"timeout_minutes": "$inputs.timeout_minutes"},
					Outputs: map[string]string{"turn": "$response.body#/turn", "session": "$response.body#/session", "message": "$response.body#/message",
						"state": "$response.body#/state"}},
			},
			Outputs: map[string]string{"turn": "$steps.start.outputs.turn", "session": "$steps.start.outputs.session", "workspace": "$steps.session.outputs.workspace",
				"message": "$steps.start.outputs.message", "state": "$steps.start.outputs.state"},
		}},
	}
}

// opIndex is the route table by operationId, built at New so an app's step
// resolves the operation it names without the route table referring to itself.
func opIndex() map[string]*route {
	out := make(map[string]*route, len(routes))
	for i := range routes {
		if routes[i].op != "" {
			out[routes[i].op] = &routes[i]
		}
	}
	return out
}

// structFields are the JSON field names of v's struct type (a pointer is
// followed), or nil when v is nil or not a struct. It reuses the spec's own
// field walk, so it sees exactly the fields the API describes.
func structFields(v any) map[string]bool {
	if v == nil {
		return nil
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	out := map[string]bool{}
	for _, f := range fieldsOf(t) {
		if n := jsonName(f); n != "" && n != "-" {
			out[n] = true
		}
	}
	return out
}

// successFields are the JSON fields of an operation's success reply (the first
// 2xx reply with a body), or nil when it has none to check against (a stream, a
// raw body, or an empty reply).
func successFields(rt *route) map[string]bool {
	for _, r := range rt.replies {
		if r.status >= 200 && r.status < 300 && r.body != nil {
			return structFields(r.body)
		}
	}
	return nil
}

// checkApp validates an app against the route table at save: the spec-aware
// half of validation (toolreg.Check does the structural half). It returns "" or
// why the app is refused, in words for the person.
func (a *API) checkApp(def toolreg.Tool) string {
	if def.Run.App == nil {
		return "a tool of kind app needs run.app"
	}
	for _, s := range def.Run.App.Steps {
		rt := a.byOp[s.OperationID]
		if rt == nil {
			return "step " + strconv.Quote(s.StepID) + ": no API operation named " + s.OperationID
		}
		if rt.public || rt.self || !forEveryTurn(rt) {
			return "step " + strconv.Quote(s.StepID) + ": operation " + s.OperationID + " cannot be called with a turn's own token"
		}
		// App steps capture a complete response and cannot consume a stream.
		if streams(rt) {
			return "step " + strconv.Quote(s.StepID) + ": streaming operation " + s.OperationID + " cannot run as a tool's step"
		}
		// The app runtime fills only {id} in a path. An operation with another
		// path parameter ({call}, {n}) would 404 at run time, so it is refused
		// at save rather than accepted and always broken (found in review
		// 2026-11-19). checkTools refuses the same for a single-operation tool.
		if strings.Contains(rt.path, "{call}") || strings.Contains(rt.path, "{n}") {
			return "step " + strconv.Quote(s.StepID) + ": operation " + s.OperationID + " has a path a tool cannot fill (only {id} is supported)"
		}
		bodyFields := structFields(rt.body)
		for f := range s.RequestBody {
			if !bodyFields[f] {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " has no body field " + strconv.Quote(f)
			}
		}
		hasID := strings.Contains(rt.path, "{id}")
		params := map[string]bool{}
		if hasID {
			params["id"] = true
		}
		for _, p := range rt.query {
			params[p.name] = true
		}
		for p := range s.Parameters {
			if !params[p] {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " has no parameter " + strconv.Quote(p)
			}
		}
		if hasID {
			if _, ok := s.Parameters["id"]; !ok {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " needs an id parameter"
			}
		}
		resp := successFields(rt)
		for name, ptr := range s.Outputs {
			ref, _ := toolreg.ParseRef(ptr)
			top := firstSegment(ref.A)
			if resp != nil && top != "" && !resp[top] {
				return "step " + strconv.Quote(s.StepID) + " output " + strconv.Quote(name) + ": the reply of " + s.OperationID + " has no field " + strconv.Quote(top)
			}
		}
	}
	return ""
}

// runApp runs an app's workflow: each step with the caller's
// own token, outputs passed forward. It returns the app's outputs as the tool
// result, or a failure naming the step that stopped it.
func (a *API) runApp(r *http.Request, st servedTool, args map[string]any, callID string) toolResult {
	// Validate the call against the app's input schema before anything runs, as
	// the single-operation tool path does (tools_registry.go): an unknown input
	// or a missing required one is refused here, not carried into a step.
	if why := validateArgs(st.def.Inputs, args); why != "" {
		return toolFail(why)
	}
	c := callerOf(r)
	g := &c.Grant
	// Apps are for agents only (his call, 2026-11-19): an app's steps need a
	// turn's folder and session, which only a turn token carries. A call that
	// names no turn (an API key) is refused here as well as hidden from
	// the list, so it cannot run one.
	if g.Turn == "" {
		return toolFail("this tool runs only for an agent's turn; use the AgentBus API directly instead")
	}
	caller := g.Session
	stepOut := map[string]map[string]any{}
	for _, s := range st.def.Run.App.Steps {
		rt := a.byOp[s.OperationID]
		if rt == nil {
			return toolFail("tool " + st.def.Name + ": step " + strconv.Quote(s.StepID) + " names no operation")
		}
		if s.Unless != nil {
			skip, why := resolveValue(s.Unless, args, caller, stepOut)
			if why != "" {
				return toolFail("tool " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": unless: " + why)
			}
			if v, ok := skip.(string); ok && v != "" {
				stepOut[s.StepID] = map[string]any{}
				continue
			}
		}
		body, params, why := a.resolveStep(s, args, caller, stepOut)
		if why != "" {
			return toolFail("tool " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		// Derive this write step's idempotency key from the tool call, so a
		// retried app call returns the same turn and the same on (his call,
		// 2026-11-19). Only when the operation takes one and the author set none.
		if structFields(rt.body)["idempotency_key"] {
			if _, set := body["idempotency_key"]; !set {
				body["idempotency_key"] = deriveKey(g, st.def.Name, callID, args, s.StepID)
			}
		}
		code, text, why := a.runStep(r, rt, body, params)
		if why != "" {
			return toolFail("tool " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		if code >= 400 {
			return toolFail("tool " + st.def.Name + " failed at step " + strconv.Quote(s.StepID) +
				" (" + s.OperationID + "): " + toolStatus(code) + ": " + strings.TrimSpace(text))
		}
		outs, why := stepOutputs(s, text)
		if why != "" {
			return toolFail("tool " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		stepOut[s.StepID] = outs
	}
	result := map[string]any{}
	for name, expr := range st.def.Run.App.Outputs {
		if ref, ok := toolreg.ParseRef(expr); ok && ref.Kind == toolreg.RefSteps {
			result[name] = stepOut[ref.A][ref.B]
		}
	}
	out, err := json.Marshal(result)
	if err != nil {
		return toolFail("the tool's result could not be built")
	}
	return toolResult{Content: []textContent{{"text", string(out)}}}
}

// validateArgs checks a call of an app or a package's tool against its input schema: every
// argument must be a declared input, and every required input must be present.
// It is the structural check the serving path does for a route tool
// (toolRequestFrom), applied to an app before its steps run.
func validateArgs(inputs, args map[string]any) string {
	props, _ := inputs["properties"].(map[string]any)
	for name, v := range args {
		prop, ok := props[name]
		if !ok {
			return "this tool takes no input of that name; tools/list gives its inputs"
		}
		// A value of another type than its input declares is refused before
		// any step runs: a step reads a wrong-typed value as absent, and
		// would start new work where the caller meant to continue.
		if want, _ := prop.(map[string]any)["type"].(string); v != nil && !jsonTypeIs(v, want) {
			return name + " must be a " + want
		}
		// 0 passes: the API's bodies read it as absent, and so does the step
		// it goes to. A package's tool refuses it (inputValues).
		if why := outOfRange(name, prop, v); why != "" && v != 0.0 {
			return why
		}
	}
	for _, r := range schemaRequired(inputs) {
		if v, ok := args[r]; !ok || v == nil {
			return r + " is required"
		}
	}
	return ""
}

// turnMinutesInput is an app's timeout_minutes: the bounds its route holds the
// field to (commandBadTimeout), so a bad one is refused before the first step
// has made a workspace or a session.
func turnMinutesInput(description string) map[string]any {
	return map[string]any{"type": "integer", "description": description, "minimum": 1, "maximum": MaxCommandMinutes}
}

// outOfRange refuses a number outside the minimum and maximum its input
// declares.
func outOfRange(name string, prop, v any) string {
	p, _ := prop.(map[string]any)
	n, isNum := v.(float64)
	low, hasLow := number(p["minimum"])
	high, hasHigh := number(p["maximum"])
	if !isNum || ((!hasLow || n >= low) && (!hasHigh || n <= high)) {
		return ""
	}
	text := func(n float64) string { return strconv.FormatFloat(n, 'f', -1, 64) }
	switch {
	case !hasHigh:
		return name + " must be at least " + text(low)
	case !hasLow:
		return name + " must be at most " + text(high)
	}
	return name + " must be from " + text(low) + " to " + text(high)
}

// number reads a schema's number: an int in an app written in code, a float64
// in one read from JSON.
func number(v any) (float64, bool) {
	switch v := v.(type) {
	case int:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

// jsonTypeIs says whether v, as encoding/json decodes it, is of the JSON
// schema type want. An input that declares no type takes any value.
func jsonTypeIs(v any, want string) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == float64(int64(f))
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	}
	return true
}

// resolveStep resolves a step's request body and parameters: each value is a
// literal, a full $... expression, or a string with {$...} embedded. It reads
// $inputs from args, $steps from earlier step outputs and $caller.session.
func (a *API) resolveStep(s toolreg.Step, args map[string]any, caller string, stepOut map[string]map[string]any) (body, params map[string]any, why string) {
	body = map[string]any{}
	for f, v := range s.RequestBody {
		rv, why := resolveValue(v, args, caller, stepOut)
		if why != "" {
			return nil, nil, "requestBody." + f + ": " + why
		}
		// An expression that resolves to nothing (an absent optional input)
		// omits the field, rather than sending JSON null, which a typed field
		// would refuse.
		if rv == nil {
			continue
		}
		body[f] = rv
	}
	params = map[string]any{}
	for p, v := range s.Parameters {
		rv, why := resolveValue(v, args, caller, stepOut)
		if why != "" {
			return nil, nil, "parameters." + p + ": " + why
		}
		if rv == nil {
			continue
		}
		params[p] = rv
	}
	return body, params, ""
}

// resolveValue resolves one request value. A non-string is a literal. A string
// that is one whole expression resolves to that expression's value (any type);
// a string with {$...} parts has each substituted as text.
func resolveValue(v any, args map[string]any, caller string, stepOut map[string]map[string]any) (any, string) {
	// A conditional value chooses "then" or "else" by whether "if_present"
	// resolves to a non-empty string (toolreg's grammar), so an optional input
	// can pick between two values.
	if c, ok := toolreg.AsConditional(v); ok {
		cond, why := resolveValue(c["if_present"], args, caller, stepOut)
		if why != "" {
			return nil, why
		}
		if s, ok := cond.(string); ok && s != "" {
			return resolveValue(c["then"], args, caller, stepOut)
		}
		return resolveValue(c["else"], args, caller, stepOut)
	}
	// An object holds values: each field is resolved, and one that resolves
	// to nothing is left out, as a body field is (resolveStep).
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for k, part := range m {
			rv, why := resolveValue(part, args, caller, stepOut)
			if why != "" {
				return nil, k + ": " + why
			}
			if rv != nil {
				out[k] = rv
			}
		}
		return out, ""
	}
	s, ok := v.(string)
	if !ok {
		return v, ""
	}
	if toolreg.IsFullExpr(s) {
		return resolveRef(s, args, caller, stepOut)
	}
	// One pass over the original string, so a value holding a {$...} is not
	// re-scanned as another input's placeholder (found in review 2026-11-19).
	why := ""
	out := toolreg.Interpolate(s, func(expr string) string {
		if why != "" {
			return ""
		}
		rv, w := resolveRef(expr, args, caller, stepOut)
		if w != "" {
			why = w
			return ""
		}
		return asText(rv)
	})
	if why != "" {
		return nil, why
	}
	return out, ""
}

// resolveRef resolves one $... reference to its value.
func resolveRef(expr string, args map[string]any, caller string, stepOut map[string]map[string]any) (any, string) {
	ref, ok := toolreg.ParseRef(expr)
	if !ok {
		return nil, expr + " is not a valid expression"
	}
	switch ref.Kind {
	case toolreg.RefInputs:
		return args[ref.A], ""
	case toolreg.RefSteps:
		return stepOut[ref.A][ref.B], ""
	case toolreg.RefCaller:
		return caller, ""
	}
	return nil, expr + " cannot be used in a request value"
}

// runStep makes one step's HTTP call with the caller's own token. It builds the
// request through toolRequestFrom — the ONE hardened path the single-operation
// tool uses (tools_registry.go) — rather than a copy of the path, query and body
// shaping. His call, 2026-11-19: two review rounds found request-building gaps in
// this file (an unvalidated id turning a stop into an apply, among them), so the
// mechanism is unified, not patched again. The id-shape check is toolRequestFrom's
// own; checkApp has already validated the step's fields and operation at save.
func (a *API) runStep(r *http.Request, rt *route, body, params map[string]any) (code int, text, why string) {
	args := make(map[string]any, len(body)+len(params))
	for k, v := range body {
		args[k] = v
	}
	for k, v := range params {
		args[k] = v
	}
	method, target, raw, why := toolRequestFrom(stepTool(rt), args, "")
	if why != "" {
		return 0, "", why
	}
	code, text = a.serveStep(r, method, target, raw)
	return code, text, ""
}

// stepTool expresses a step's operation as a synthetic api tool, so a step runs
// through the same request-builder as a single-operation tool. Its inputs name
// the fields the operation accepts — the id (when the path has one), the query
// parameters and the body fields — so toolRequestFrom shapes the request, checks
// the id shape and refuses an unknown field, all in one place.
func stepTool(rt *route) toolreg.Tool {
	run := toolreg.Run{Kind: toolreg.RunAPI, Method: rt.method, Path: rt.path, Query: queryNames(rt), Body: rt.body != nil}
	props := map[string]any{}
	if strings.Contains(rt.path, "{id}") {
		run.IDInput = "id"
		props["id"] = map[string]any{"type": "string"}
	}
	for _, p := range rt.query {
		props[p.name] = map[string]any{"type": "string"}
	}
	for f := range structFields(rt.body) {
		props[f] = map[string]any{"type": "string"}
	}
	return toolreg.Tool{Inputs: map[string]any{"type": "object", "properties": props}, Run: run}
}

// serveStep sends one request back through the handler, as callTool does for a
// single-operation tool: the caller's Authorization, Host and address, so the
// token check, the route's door and the handler decide it as any HTTP call.
func (a *API) serveStep(r *http.Request, method, target string, body []byte) (int, string) {
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = strings.NewReader(string(body))
	}
	inner, err := http.NewRequestWithContext(r.Context(), method, target, rd)
	if err != nil {
		return 0, ""
	}
	inner.Host, inner.RemoteAddr = r.Host, r.RemoteAddr
	inner.Header.Set("Authorization", r.Header.Get("Authorization"))
	if ua := r.Header.Get("User-Agent"); ua != "" {
		inner.Header.Set("User-Agent", ua)
	}
	if body != nil {
		inner.Header.Set("Content-Type", "application/json")
	}
	rec := &toolRecorder{header: http.Header{}}
	http.Handler(a).ServeHTTP(rec, inner)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.body.String()
}

// stepOutputs extracts a step's declared outputs from its reply body by their
// JSON Pointers. A pointer that finds nothing yields a null, as Arazzo does.
func stepOutputs(s toolreg.Step, text string) (map[string]any, string) {
	if len(s.Outputs) == 0 {
		return map[string]any{}, ""
	}
	var doc any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return nil, "the reply is not JSON, so its outputs cannot be read"
	}
	out := map[string]any{}
	for name, ptr := range s.Outputs {
		ref, _ := toolreg.ParseRef(ptr)
		v, _ := jsonPointer(doc, ref.A)
		out[name] = v
	}
	return out, ""
}

// deriveKey is a write step's idempotency key, from the tool call: the caller's
// turn, the tool name, the MCP request id (callID), the call arguments and the
// step id. The callID is what tells a retry from a fresh call: a client resends
// a failed request with the SAME JSON-RPC id, so a retry reproduces the key and
// the write returns what it made the first time, while two separate calls (two
// different ids) get two keys and two turns — even when their arguments match
// (found in review 2026-11-19).
func deriveKey(g *run.Grant, tool, callID string, args map[string]any, stepID string) string {
	h := sha256.New()
	if g != nil {
		io.WriteString(h, g.Turn)
	}
	h.Write([]byte{0})
	io.WriteString(h, tool)
	h.Write([]byte{0})
	io.WriteString(h, callID)
	h.Write([]byte{0})
	// json.Marshal sorts a map's keys, so the same arguments hash the same.
	canon, _ := json.Marshal(args)
	h.Write(canon)
	h.Write([]byte{0})
	io.WriteString(h, stepID)
	return "app-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// jsonPointer reads an RFC 6901 pointer (such as /turn, /changes/count or
// /agents/0/id) from a decoded JSON value: an object field by name, or an array
// element by its index.
func jsonPointer(v any, ptr string) (any, bool) {
	if ptr == "" || ptr == "/" {
		return v, true
	}
	for _, seg := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		switch c := v.(type) {
		case map[string]any:
			e, ok := c[seg]
			if !ok {
				return nil, false
			}
			v = e
		case []any:
			// An unsigned decimal index with no leading zeros (RFC 6901).
			if seg == "" || (len(seg) > 1 && seg[0] == '0') {
				return nil, false
			}
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(c) {
				return nil, false
			}
			v = c[i]
		default:
			return nil, false
		}
	}
	return v, true
}

// firstSegment is a pointer's first field name (/turn -> turn), for validation.
func firstSegment(ptr string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(ptr, "/"), "/")
	seg = strings.ReplaceAll(seg, "~1", "/")
	return strings.ReplaceAll(seg, "~0", "~")
}

// asText renders a resolved value for substitution into a string.
func asText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return strings.Trim(string(b), `"`)
	}
}

// askedTimeLimit is what the apps that start a turn for an agent say of its
// time limit (queue/timelimit.go).
var askedTimeLimit = "Its turn has a time limit, " + strconv.Itoa(queue.AgentTurnMinutes) + " minutes: past it the turn is stopped, and you hear that it ran past its time limit. "
