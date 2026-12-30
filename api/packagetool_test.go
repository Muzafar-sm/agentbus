package api

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// useTool calls a tool with tok and answers its error flag and text; id is the
// JSON-RPC id, which a client sends again with a repeat.
func useTool(t *testing.T, e *env, tok string, id int, name, args string) (bool, string) {
	t.Helper()
	_, v := rpc(t, e, tok, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, id, name, args))
	c, ok := dig(v, "result", "content").([]any)
	if !ok || len(c) != 1 {
		t.Fatalf("%s: %v", name, v)
	}
	return dig(v, "result", "isError") == true, c[0].(map[string]any)["text"].(string)
}

// toolPackages is a set with one tool package, made of a call and its inputs.
func toolPackages(t *testing.T, name, inputs, call string) *packages.Set {
	t.Helper()
	s, err := packages.Load(fstest.MapFS{"tools/" + name + ".yaml": {Data: []byte(`{"package":"` + name +
		`","kind":"tool","version":4,"title":"T","description":"D.","inputs":` + inputs + `,"call":` + call + `}`)}}, packages.SourceBuiltin)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ask_agent, from its package, answers at once with what it answered before it
// was one, and the same call sent twice opens one session.
func TestAskAgentFromItsPackage(t *testing.T) {
	t.Parallel()
	e, grants := askOneEnv(t)
	for _, tok := range []string{"tok_direct", "tok_scratch"} {
		before := leftNow(t, e)
		// session and report empty, as a model that fills every field sends them.
		const args = `{"agent":"Writer","prompt":"help","session":"","report":""}`
		var answers [2]Started
		for i := range answers {
			isErr, text := useTool(t, e, tok, 5, "ask_agent", args)
			if isErr || json.Unmarshal([]byte(text), &answers[i]) != nil {
				t.Fatalf("%s: %s", tok, text)
			}
		}
		st, again := answers[0], answers[1]
		if st.Turn == "" || st.Session == "" || st.Message == "" || st.State != queue.TurnSubmitted || st.Workspace != "" {
			t.Errorf("%s: answered %+v, want a turn, a session, a message, submitted, in no workspace", tok, st)
		}
		if again.Turn != st.Turn || again.Session != st.Session || again.Workspace != st.Workspace || !again.Existing {
			t.Errorf("%s: sent again it answered %+v, first %+v", tok, again, st)
		}
		if now, want := leftNow(t, e), (left{before.sessions + 1, before.workspaces, before.ons + 1}); now != want {
			t.Errorf("%s: two sends left %+v, want %+v", tok, now, want)
		}
		// Another call with the same arguments is another ask.
		if _, text := useTool(t, e, tok, 6, "ask_agent", args); strings.Contains(text, st.Turn) {
			t.Errorf("%s: a new call got the first one's turn: %s", tok, text)
		}
		// A follow-up goes to that session, by the agent's id too.
		_, text := useTool(t, e, tok, 7, "ask_agent", fmt.Sprintf(`{"agent":%q,"prompt":"more","session":%q,"timeout_minutes":7}`, agentIDOf(t, e, "Writer"), st.Session))
		var next Started
		if json.Unmarshal([]byte(text), &next) != nil || next.Session != st.Session || next.Turn == st.Turn {
			t.Fatalf("%s: the follow-up: %s", tok, text)
		}
		if j := turnJob(t, e, next.Turn); j.Spec.TimeLimit != 7*60 {
			t.Errorf("%s: the follow-up's limit is %d s, want 420", tok, j.Spec.TimeLimit)
		}
	}
	// The record says of each call what it said before: the tool, no error,
	// and no status, a refused one too.
	useTool(t, e, "tok_direct", 8, "ask_agent", `{"agent":"Nobody","prompt":"x"}`)
	served := kindEvents(t, e, event.ToolServed)
	last := served[len(served)-1]
	if last.ToolName != "ask_agent" || last.ToolError == nil || !*last.ToolError || last.Status != 0 {
		t.Errorf("a refused call is recorded as %+v", last)
	}
	// A repeat that straddles the upgrade: ask_agent keyed its turn by the
	// step named start, and still does.
	g := grants["tok_direct"]
	args := map[string]any{"agent": "Writer", "prompt": "x"}
	st, _ := e.api.servedByName("ask_agent")
	_, _, body, why := packageRequest(&g, st, args, "9")
	var sent TurnRequest
	if why != "" || json.Unmarshal(body, &sent) != nil || sent.IdempotencyKey != deriveKey(&g, "ask_agent", "9", args, "start") {
		t.Errorf("the ask's key: %s %s", body, why)
	}
}

// A call that ask_agent began as an app, in two steps, and that its client
// sends again once ask_agent is a package, never starts the work twice: after
// both steps its key refuses it, and after the first its turn starts once.
func TestAnAskSentAgainAcrossTheUpgradeIsNeverTwoTurns(t *testing.T) {
	t.Parallel()
	e, grants := askOneEnv(t)
	g, writer := grants["tok_direct"], agentIDOf(t, e, "Writer")
	for id, both := range map[int]bool{21: true, 22: false} {
		prompt := fmt.Sprintf("ask %d", id)
		args := map[string]any{"agent": string(writer), "prompt": prompt}
		key := func(step string) string { return deriveKey(&g, "ask_agent", strconv.Itoa(id), args, step) }
		// The two calls the app made, as it made them.
		code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/sessions", fmt.Sprintf(`{"agent":%q,"idempotency_key":%q}`, writer, key("session")))
		var s CreateSessionResponse
		if code != http.StatusCreated || json.Unmarshal([]byte(raw), &s) != nil {
			t.Fatalf("the app's session: %d %s", code, raw)
		}
		if both {
			if code, raw := callAs(t, e, "tok_direct", "POST", "/api/v0/turns", fmt.Sprintf(`{"session":%q,"agent":%q,"prompt":%q,"idempotency_key":%q}`,
				s.Session, writer, prompt, key("start"))); code != http.StatusAccepted {
				t.Fatalf("the app's turn: %d %s", code, raw)
			}
		}
		sent, _ := json.Marshal(args)
		isErr, text := useTool(t, e, "tok_direct", id, "ask_agent", string(sent))
		if isErr != both || both && !strings.HasPrefix(text, "HTTP 409") {
			t.Errorf("after both steps %v: %v %s", both, isErr, text)
		}
		waiting, err := e.q.Waiting(queue.DefaultTeam)
		if err != nil {
			t.Fatal(err)
		}
		turns := 0
		for _, j := range waiting {
			if j.Spec.Prompt == prompt {
				turns++
			}
		}
		if turns != 1 {
			t.Errorf("after both steps %v: %d turns do the work, want 1", both, turns)
		}
	}
}

// What the package's text says of the time limit is the limit.
func TestAskAgentsTextIsTheRoutes(t *testing.T) {
	t.Parallel()
	p, _ := builtIns(t).Get(packages.KindTool, "ask_agent")
	in := p.Inputs.Properties["timeout_minutes"]
	limit := strconv.Itoa(queue.AgentTurnMinutes)
	if *in.Maximum != MaxCommandMinutes || *in.Minimum != 1 || !strings.Contains(in.Description, "Absent: "+limit+".") ||
		!strings.Contains(p.Description, "a time limit, "+limit+" minutes") {
		t.Errorf("ask_agent says another limit than %s, at most %d: %+v", limit, MaxCommandMinutes, in)
	}
}

// A key that may not start the agent gets the API's own 403 from ask_agent.
func TestAskAgentGivesItsCallerNothing(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	saveWorker(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct"}`)
	saveWorker(t, e, `{"name":"Other","harness":"claude","access":"subscription","mode":"direct"}`)
	lead := saveWorker(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","policy":{"forbid":[{"action":"startTurn","on":"Agent::Writer"}]}}`).ID
	ref, m := e.folderRef(t, namedDir(t, "held"))
	tok := "tok_" + startTurnOf(t, e, e.makeSession(t, e.makeWorkspace(t, ref, m, false)), lead)
	takenBy(t, e, folderRunner(t, e), strings.TrimPrefix(tok, "tok_")) // its machine is known
	before := leftNow(t, e)
	code, byHand := callAs(t, e, tok, "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"x"}`)
	isErr, text := useTool(t, e, tok, 1, "ask_agent", `{"agent":"Writer","prompt":"x"}`)
	if code != http.StatusForbidden || !isErr || text != "HTTP 403 Forbidden: "+strings.TrimSpace(byHand) {
		t.Errorf("by hand: %d %s\nby ask_agent: %s", code, byHand, text)
	}
	if now := leftNow(t, e); now != before {
		t.Errorf("the refused ask left %+v, was %+v", now, before)
	}
	if isErr, text := useTool(t, e, tok, 2, "ask_agent", `{"agent":"Other","prompt":"x"}`); isErr {
		t.Errorf("an agent the key allows: %s", text)
	}
}

// Every call of a package's tool on a route that takes a key carries one, made
// from the tool call, a call with no body of its own too: sent again it is the
// same key, and another call has another.
func TestEveryPackageCallCarriesItsKey(t *testing.T) {
	t.Parallel()
	rs, g := routeIndex(), run.Grant{Session: "s_1", Turn: "t_1"}
	param := regexp.MustCompile(`\{[^}]*\}`)
	for path, rt := range rs {
		if _, bad := packageRoute(rs, toolreg.Run{Method: rt.method, Path: rt.path}); bad != nil || !structFields(rt.body)["idempotency_key"] {
			continue
		}
		for _, fields := range []map[string]any{nil, {"title": "x"}} {
			st := servedTool{rt: rt, def: toolreg.Tool{Name: "one_tool", Inputs: map[string]any{"properties": map[string]any{}},
				Run: toolreg.Run{Kind: toolreg.RunAPI, Method: rt.method, Path: param.ReplaceAllString(rt.path, "an_id"), Fields: fields}}}
			key := func(callID string) string {
				_, _, body, why := packageRequest(&g, st, map[string]any{}, callID)
				var sent struct {
					Key string `json:"idempotency_key"`
				}
				if why != "" || json.Unmarshal(body, &sent) != nil || sent.Key == "" {
					t.Fatalf("%s with %v sends no key: %s %s", path, fields, body, why)
				}
				return sent.Key
			}
			if key("7") != key("7") || key("7") == key("8") {
				t.Errorf("%s with %v: a repeat's key is not the call's own", path, fields)
			}
		}
	}
}

// overlay is a tool registry's file as an install left it.
type overlay struct {
	added   []toolreg.Tool
	removed []string
}

func (o *overlay) Load() ([]toolreg.Tool, []string, error) { return o.added, o.removed, nil }
func (o *overlay) Save(added []toolreg.Tool, removed []string) error {
	o.added, o.removed = added, removed
	return nil
}

// An install that removed ask_agent before it was a package goes on without
// it, and one that put its own app in its place goes on with that.
func TestAChangedAskAgentOutlivesTheUpgrade(t *testing.T) {
	t.Parallel()
	served := func(o *overlay) (toolreg.Tool, bool) {
		reg, err := toolreg.New(o)
		if err != nil {
			t.Fatal(err)
		}
		e := newEnv(t)
		a, err := New(Config{Store: e.store, Keys: keysOf(token), Port: "1", BaseURL: "http://127.0.0.1:1", Tools: reg, Packages: builtIns(t)})
		if err != nil {
			t.Fatal(err)
		}
		st, ok := a.servedByName("ask_agent")
		return st.def, ok
	}
	if def, ok := served(&overlay{}); !ok || def.From == nil {
		t.Fatalf("an untouched install: %+v %v", def, ok)
	}
	if def, ok := served(&overlay{removed: []string{"ask_agent"}}); ok {
		t.Errorf("a removed ask_agent came back: %+v", def)
	}
	if def, ok := served(&overlay{added: []toolreg.Tool{askApp()}}); !ok || def.Run.Kind != toolreg.RunApp || def.From != nil {
		t.Errorf("a replaced ask_agent is now %+v %v", def, ok)
	}
}

// A tool package is served once it is added, to turns only, and gone when it is
// removed. Only a person's key adds one.
func TestAToolIsAddedFromItsPackage(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	e.api.cfg.Packages = toolPackages(t, "one_session", `{"type":"object","properties":{"session":{"type":"string"}},"required":["session"]}`,
		`{"method":"GET","path":"/api/v0/tools/{inputs.session}"}`)
	add := func(tok, body string) (int, string) { return callAs(t, e, tok, "POST", "/api/v0/tools", body) }
	if slices.Contains(toolNames(t, e, mcpWriteTok), "one_session") {
		t.Fatal("a package nobody added is served")
	}
	if code, raw := add(mcpWriteTok, `{"from":{"package":"one_session"}}`); code != http.StatusForbidden {
		t.Errorf("a turn adds a tool: %d %s", code, raw)
	}
	for _, body := range []string{`{"from":{"package":"gone"}}`, `{"from":{"package":"one_session"},"name":"other_name"}`,
		`{"name":"my_tool","description":"x","inputs":{"type":"object","properties":{}},"run":{"kind":"api","method":"POST","path":"/api/v0/turns","body":true,"fields":{"prompt":"x"}}}`} {
		if code, raw := add(token, body); code != http.StatusBadRequest || !strings.Contains(raw, "from") {
			t.Errorf("%s: %d %s", body, code, raw)
		}
	}
	if code, raw := add(token, `{"from":{"package":"one_session"}}`); code != http.StatusCreated || !strings.Contains(raw, `"from":{"package":"one_session","version":4}`) {
		t.Fatalf("add: %d %s", code, raw)
	}
	if !slices.Contains(toolNames(t, e, mcpWriteTok), "one_session") || slices.Contains(toolNames(t, e, token), "one_session") {
		t.Error("an added tool is listed to a turn and to no API key")
	}
	if isErr, text := useTool(t, e, token, 1, "one_session", `{"session":"call_api"}`); !isErr || !strings.Contains(text, "only for an agent's turn") {
		t.Errorf("an API key calls it: %s", text)
	}
	_, byHand := callAs(t, e, mcpWriteTok, "GET", "/api/v0/tools/call_api", "")
	if isErr, text := useTool(t, e, mcpWriteTok, 2, "one_session", `{"session":"call_api"}`); isErr || text != strings.TrimSpace(byHand) {
		t.Errorf("it answered %s, the call by hand %s", text, byHand)
	}
	if code, raw := callAs(t, e, token, "DELETE", "/api/v0/tools/one_session", ""); code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", code, raw)
	}
	if slices.Contains(toolNames(t, e, mcpWriteTok), "one_session") {
		t.Error("a removed tool is listed")
	}
	if _, v := rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"one_session","arguments":{"session":"x"}}}`); dig(v, "error", "code") != float64(rpcInvalidParams) {
		t.Errorf("a removed tool is called: %v", v)
	}
}

// A value in the path stays one part of it: it never makes the call another
// route's, whatever it holds.
func TestAPathInputStaysOnePart(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	in := `{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`
	for path, values := range map[string][]string{
		"/api/v0/turns/{inputs.x}": {"t_1/diff", "t_1/../../agents", "..", ".", "t_1?session=s", "t_1#x", "%2e%2e", "t_1%2Fdiff", "", " "},
	} {
		e.api.cfg.Packages = toolPackages(t, "read_part", in, `{"method":"GET","path":"`+path+`"}`)
		if code, raw := callAs(t, e, token, "POST", "/api/v0/tools", `{"from":{"package":"read_part"}}`); code != http.StatusCreated {
			t.Fatalf("add: %d %s", code, raw)
		}
		for _, v := range values {
			args, _ := json.Marshal(map[string]string{"x": v})
			if isErr, text := useTool(t, e, mcpWriteTok, 1, "read_part", string(args)); !isErr || !strings.Contains(text, "one id or name") {
				t.Errorf("%s with %q: %v %s", path, v, isErr, text)
			}
		}
		if isErr, text := useTool(t, e, mcpWriteTok, 2, "read_part", `{"x":"t_none"}`); !isErr || !strings.HasPrefix(text, "HTTP 4") {
			t.Errorf("%s with an id reaches no route: %s", path, text)
		}
		callAs(t, e, token, "DELETE", "/api/v0/tools/read_part", "")
	}
}

// The check of a tool's call against the routes names the field, by the API
// and by the function agentbus packages check runs.
func TestAToolsCallIsCheckedAgainstTheRoutes(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	one := `{"type":"object","properties":{"x":{"type":"string"}},"required":["x"]}`
	for _, c := range []struct{ call, field, why string }{
		{`{"method":"POST","path":"/api/v0/turns/{inputs.x}/stop"}`, "", ""},
		{`{"method":"GET","path":"/api/v0/packages/agent/{inputs.x}"}`, "", ""},
		{`{"method":"POST","path":"/api/v0/turns","body":{"prompt":"a {inputs.x}"}}`, "", ""},
		{`{"method":"GET","path":"/api/v0/nope/{inputs.x}"}`, "call.path", "no route GET /api/v0/nope"},
		{`{"method":"DELETE","path":"/api/v0/turns/{inputs.x}"}`, "call.path", "no route DELETE"},
		{`{"method":"GET","path":"/api/v0/{inputs.x}/t_1"}`, "call.path", "no route"},
		{`{"method":"DELETE","path":"/api/v0/agents/{inputs.x}"}`, "call.path", "a turn may not call"},
		{`{"method":"POST","path":"/api/v0/runner/attempts/{inputs.x}/start"}`, "call.path", "a turn may not call"},
		{`{"method":"POST","path":"/api/v0/mcp","body":{"x":"{inputs.x}"}}`, "call.path", "the tool server itself"},
		{`{"method":"GET","path":"/api/v0/integrations/github/http/{inputs.x}"}`, "call.path", "pass-through"},
		{`{"method":"POST","path":"/api/v0/turns","body":{"prompt":"{inputs.x}","agnet":"a"}}`, "call.body.agnet", "it takes agent, "},
		{`{"method":"GET","path":"/api/v0/turns/{inputs.x}","body":{"a":"b"}}`, "call.body", "takes no body"},
		{`{"method":"POST","path":"/api/v0/events","body":{"kind":"{inputs.x}"}}`, "call.path", "takes no idempotency_key"},
	} {
		doc := `{"package":"one_tool","kind":"tool","version":1,"title":"T","description":"D.","inputs":` + one + `,"call":` + c.call + `}`
		code, raw := callAs(t, e, token, "POST", "/api/v0/packages/check", doc)
		var got PackageChecked
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &got) != nil {
			t.Fatalf("%s: %d %s", c.call, code, raw)
		}
		if got.Valid != (c.field == "") || got.Field != c.field || !strings.Contains(got.Error, c.why) {
			t.Errorf("%s: %+v, want %q %q", c.call, got, c.field, c.why)
		}
		p, err := packages.Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if bad := CheckTool(p); (bad == nil) != got.Valid || bad != nil && bad.Error() != got.Error {
			t.Errorf("%s: CheckTool says %v, the API %q", c.call, bad, got.Error)
		}
	}
	// Each path input's route is the same one every time.
	for _, rt := range e.api.routes {
		if strings.Contains(rt.path, "{") && !strings.Contains(rt.path, "{path}") {
			call := toolreg.Run{Method: rt.method, Path: strings.NewReplacer("{id}", "{inputs.a}", "{call}", "{inputs.b}", "{n}", "{inputs.c}",
				"{message}", "{inputs.d}", "{kind}", "{inputs.e}", "{name}", "{inputs.f}").Replace(rt.path)}
			if got := routeOf(maps.Clone(e.api.routes), call); got != rt {
				t.Errorf("%s %s reads as %v", rt.method, call.Path, got)
			}
		}
	}
}

// Inputs are held to the tool's schema: a default fills an absent one, and a
// wrong type, a value out of bounds and one not in the enum are refused.
func TestAToolsInputsAreItsSchemas(t *testing.T) {
	t.Parallel()
	s := map[string]any{"required": []any{"r"}, "properties": map[string]any{
		"r": map[string]any{"type": "string"}, "n": map[string]any{"type": "integer", "minimum": 2.0, "default": 5.0},
		"e": map[string]any{"type": "string", "enum": []any{"a", "b"}}, "o": map[string]any{"type": "object"}}}
	for _, c := range []struct{ args, want, why string }{
		{`{"r":""}`, `{"n":5,"r":""}`, ""},
		{`{"r":"x","n":null,"e":"","o":{"k":1}}`, `{"n":5,"o":{"k":1},"r":"x"}`, ""},
		{`{"r":null}`, "", "r is required"},
		{`{"r":"x","n":"3"}`, "", "n must be a integer"},
		{`{"r":"x","n":1}`, "", "n must be at least 2"},
		{`{"r":"x","n":0}`, "", "n must be at least 2"},
		{`{"r":"x","e":"c"}`, "", "e must be one of a, b"},
		{`{"r":"x","z":1}`, "", "no input of that name"},
	} {
		var args map[string]any
		if err := json.Unmarshal([]byte(c.args), &args); err != nil {
			t.Fatal(err)
		}
		vals, why := inputValues(s, args)
		got, _ := json.Marshal(vals)
		if c.why == "" && (why != "" || string(got) != c.want) || c.why != "" && !strings.Contains(why, c.why) {
			t.Errorf("%s: %s %q, want %s %q", c.args, got, why, c.want, c.why)
		}
	}
}
