package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/staysup/agentbus/docs"
)

// callAPI sends one call_api tools/call with tok and returns the JSON-RPC
// answer.
func callAPI(t *testing.T, e *env, tok, method, path, body string) map[string]any {
	t.Helper()
	args := map[string]any{"method": method, "path": path}
	if body != "" {
		var b any
		if err := json.Unmarshal([]byte(body), &b); err != nil {
			t.Fatal(err)
		}
		args["body"] = b
	}
	a, _ := json.Marshal(args)
	_, v := rpc(t, e, tok, `{"jsonrpc":"2.0","id":21,"method":"tools/call","params":{"name":"call_api","arguments":`+string(a)+`}}`)
	return v
}

// direct sends the same call over HTTP with tok, as a turn's shell could
// before 0.6.12, and returns its status.
func direct(t *testing.T, e *env, tok, method, path, body string) int {
	t.Helper()
	var r *http.Request
	if body != "" {
		r, _ = http.NewRequest(method, e.srv.URL+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r, _ = http.NewRequest(method, e.srv.URL+path, nil)
	}
	r.Header.Set("Authorization", "Bearer "+tok)
	resp, _ := do(t, r)
	return resp.StatusCode
}

// callStatus is the HTTP status a call_api result carries: 200 for a result
// that is not an error, else the status its text starts with.
func callStatus(t *testing.T, v map[string]any) int {
	t.Helper()
	text := resultText(v)
	if dig(v, "result", "isError") != true {
		return http.StatusOK
	}
	f := strings.Fields(strings.TrimPrefix(text, "HTTP ") + " x")
	n, err := strconv.Atoi(f[0])
	if err != nil {
		t.Fatalf("an error result with no status: %q", text)
	}
	return n
}

// call_api does exactly what the turn's token could do over HTTP, no more: a
// route the token may not call stays refused with the same status, one it may
// call answers as it would, and an unknown path or method answers as the
// router does.
func TestCallAPIIsTheTurnTokensRights(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/api/v0/turns", ""},                       // its own session's turns
		{"GET", "/api/v0/agents", ""},                      // the saved agents
		{"GET", "/api/v0/sessions/s1", ""},                 // its own session
		{"GET", "/api/v0/tools", ""},                       // control's own: refused
		{"POST", "/api/v0/agents", `{"name":"x"}`},         // never changes the saved agents
		{"GET", "/api/v0/sessions/other", ""},              // out of its tree
		{"POST", "/api/v0/turns/t_none/stop", ""},          // no such turn
		{"GET", "/api/v0/nothing", ""},                     // no such path
		{"DELETE", "/api/v0/turns", ""},                    // no such method
		{"GET", "/api/v0/version", ""},                     // public
		{"GET", "/api/v0/turns?limit=1", ""},               // a query
		{"GET", "/api/v0/sessions/s1/search?q=needle", ""}, // a search
	} {
		want := direct(t, e, mcpWriteTok, c.method, c.path, c.body)
		v := callAPI(t, e, mcpWriteTok, c.method, c.path, c.body)
		if got := callStatus(t, v); got != want {
			t.Errorf("%s %s: call_api %d (%q), over HTTP %d", c.method, c.path, got, resultText(v), want)
		}
	}
	// The guide for agents, the one path outside /api/v0/.
	if v := callAPI(t, e, mcpWriteTok, "GET", "/docs/llms.txt", ""); dig(v, "result", "isError") == true || !strings.Contains(resultText(v), "call_api") {
		t.Errorf("the guide: %v", v)
	}
	// The owner's token gets the route's answer.
	if v := callAPI(t, e, token, "GET", "/api/v0/tools", ""); callStatus(t, v) != http.StatusOK {
		t.Errorf("the owner's call: %v", v)
	}
}

// A call names a path of this service and nothing else: no host, no . or ..
// part, no encoded one, not the tool server itself, not a stream, and a GET
// carries no body. Each is refused before it is sent, in fixed words.
func TestCallAPIRefusesABadCall(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	for _, c := range []struct{ method, path, body, why string }{
		{"GET", "http://evil.example/api/v0/turns", "", "must start /api/v0/"},
		{"GET", "//evil.example/api/v0/turns", "", "must start /api/v0/"},
		{"GET", "/api/v0/../v0/tools", "", "clean path"},
		{"GET", "/api/v0/%2e%2e/v0/tools", "", "clean path"},
		{"GET", "/api/v0//turns", "", "clean path"},
		{"POST", "/api/v0/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "tool server itself"},
		{"GET", "/api/v0/events", "", "stream"},
		{"GET", "/api/v0/turns", `{"a":1}`, "takes no body"},
		{"HEAD", "/api/v0/turns", "", "method must be"},
		{"GET", "/docs/other", "", "must start /api/v0/"},
	} {
		v := callAPI(t, e, mcpWriteTok, c.method, c.path, c.body)
		if dig(v, "result", "isError") != true || !strings.Contains(resultText(v), c.why) {
			t.Errorf("%s %s: %q, want refused: %s", c.method, c.path, resultText(v), c.why)
		}
	}
	_, v := rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"GET","path":"/api/v0/turns","host":"x"}}}`)
	if dig(v, "result", "isError") != true {
		t.Errorf("an input it does not take: %v", v)
	}
	// from on a write is refused before it is sent: called again, it
	// would act again.
	_, v = rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"POST","path":"/api/v0/sessions","body":{},"from":5}}}`)
	if dig(v, "result", "isError") != true || !strings.Contains(resultText(v), "GET only") {
		t.Errorf("from on a POST: %q, want refused", resultText(v))
	}
	for _, from := range []string{`-1`, `1.5`, `"9"`} {
		_, v := rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"GET","path":"/api/v0/turns","from":`+from+`}}}`)
		if dig(v, "result", "isError") != true || !strings.Contains(resultText(v), "from must be") {
			t.Errorf("from %s: %q, want refused", from, resultText(v))
		}
	}
	// A from in range reads a call that runs from that byte of its reply
	// (the guide, which no call changes, unlike a list's seq).
	first := callAPI(t, e, mcpWriteTok, "GET", "/docs/llms.txt", "")
	whole := resultText(first)
	if callStatus(t, first) != http.StatusOK || len(whole) < 10 {
		t.Fatalf("GET /docs/llms.txt: %q", whole)
	}
	_, v = rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"GET","path":"/docs/llms.txt","from":3}}}`)
	if got := resultText(v); callStatus(t, v) != http.StatusOK || !strings.HasPrefix(got, whole[3:]) || !strings.Contains(got, "[part: ") {
		t.Errorf("from 3: %q, want the reply from its byte 3 and a part note", got[:min(len(got), 80)])
	}
}

// The route a call names is the route the router picks, for every route of
// the table a token may call.
func TestCallRouteIsTheRoutersRoute(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	for i := range routes {
		rt := &routes[i]
		if rt.public || rt.self {
			continue
		}
		p := strings.NewReplacer("{id}", "x_1", "{call}", "c_1", "{n}", "1").Replace(rt.path)
		var first *route
		for j := range routes {
			r := &routes[j]
			if r.public || r.self || r.method != rt.method {
				continue
			}
			if _, _, ok := r.match(p); ok {
				first = r
				break
			}
		}
		if got := e.api.callRoute(rt.method, p); got != first {
			t.Errorf("%s %s: callRoute picks another route than the router", rt.method, rt.path)
		}
	}
}

// A reply over the cap is cut on a rune boundary, with a note that gives its
// whole size and the from of the next part; reading on from there joins up
// to the whole reply. One within the cap is as it was.
func TestCallReplyCut(t *testing.T) {
	t.Parallel()
	small := strings.Repeat("a", maxCallReply)
	if callReplyCut(small, 0, true) != small {
		t.Error("a reply within the cap was cut")
	}
	big := strings.Repeat("é", maxCallReply+5) // two bytes each
	var whole strings.Builder
	from, parts := 0, 0
	for ; parts < 10; parts++ {
		got := callReplyCut(big, from, true)
		head, note, ok := strings.Cut(got, "\n[part: ")
		if !ok || len(head) > maxCallReply || !strings.Contains(note, strconv.Itoa(len(big))+" bytes") {
			t.Fatalf("part %d: %d bytes, note %q", parts, len(head), note)
		}
		whole.WriteString(head)
		next := from + len(head)
		if next == len(big) {
			if strings.Contains(note, "Call again") {
				t.Errorf("the last part names a next part: %q", note)
			}
			break
		}
		if !strings.Contains(note, "from "+strconv.Itoa(next)+" for the next part") {
			t.Fatalf("part %d: note %q does not name from %d", parts, note, next)
		}
		from = next
	}
	if whole.String() != big {
		t.Errorf("the parts join to %d bytes, want the reply's %d", whole.Len(), len(big))
	}
	// A from inside a rune starts at that rune; one past the end says so.
	if got := callReplyCut(big, 1, true); !strings.HasPrefix(got, "é") {
		t.Errorf("from inside a rune: %q", got[:4])
	}
	if got := callReplyCut("abc", 9, true); !strings.Contains(got, "past its end") {
		t.Errorf("from past the end: %q", got)
	}
	// A write's cut reply never says to call it again.
	if got := callReplyCut(big, 0, false); strings.Contains(got, "Call again") || !strings.Contains(got, "not called again") {
		t.Errorf("a write's note: %q", got[len(got)-200:])
	}
}

// read_api and call_api are listed to a turn and to a key, and an app to a turn
// only. read_api alone says it only reads.
func TestAPIToolsListed(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	for who, tok := range map[string]string{"a turn": mcpWriteTok, "a key": token} {
		for name, reads := range map[string]bool{ReadAPITool: true, CallAPITool: false} {
			tool := toolEntry(t, e, tok, name)
			if tool == nil {
				t.Errorf("%s is not listed %s: %v", who, name, toolNames(t, e, tok))
				continue
			}
			if hint := dig(tool, "annotations", "readOnlyHint"); hint != reads {
				t.Errorf("%s: %s has readOnlyHint %v, want %v", who, name, hint, reads)
			}
			if d, _ := tool["description"].(string); !strings.Contains(d, callGuide) {
				t.Errorf("%s's description names no guide: %s", name, d)
			}
		}
		if got := slices.Contains(toolNames(t, e, tok), "ask_agent"); got != (tok == mcpWriteTok) {
			t.Errorf("%s: ask_agent listed %v", who, got)
		}
	}
}

// read_api makes one GET with the caller's own rights, for a turn and for a key,
// and nothing else: a call that names a method or a body is refused before it
// is made.
func TestReadAPIOnlyReads(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	read := func(tok, args string) map[string]any {
		t.Helper()
		_, v := rpc(t, e, tok, `{"jsonrpc":"2.0","id":31,"method":"tools/call","params":{"name":"read_api","arguments":`+args+`}}`)
		return v
	}
	for who, tok := range map[string]string{"a turn": mcpWriteTok, "a key": token} {
		if v := read(tok, `{"path":"/docs/llms.txt"}`); dig(v, "result", "isError") == true || !strings.HasPrefix(resultText(v), "# AgentBus") {
			t.Errorf("%s reads the guide: %.200q", who, resultText(v))
		}
		// As call_api's GET answers, and as the route does over HTTP.
		for _, path := range []string{"/api/v0/keys/me", "/api/v0/secrets", "/api/v0/nothing"} {
			got, want := callStatus(t, read(tok, `{"path":"`+path+`"}`)), callStatus(t, callAPI(t, e, tok, "GET", path, ""))
			if got != want {
				t.Errorf("%s: read_api %s is %d, call_api's GET %d", who, path, got, want)
			}
		}
		for _, args := range []string{`{"path":"/api/v0/keys","method":"POST"}`, `{"path":"/api/v0/keys","method":"GET"}`, `{"path":"/api/v0/keys","body":{"name":"x"}}`} {
			if v := read(tok, args); dig(v, "result", "isError") != true || resultText(v) != "this tool takes path and from only" {
				t.Errorf("%s: read_api %s: %q, want it refused", who, args, resultText(v))
			}
		}
	}
	if v := read(mcpWriteTok, `{"path":"/docs/llms.txt","from":3}`); !strings.Contains(resultText(v), "this is bytes 3 to") {
		t.Errorf("read_api takes no from: %.200q", resultText(v))
	}
}

// A call the route refuses reads as the guide says
// (CodeRabbit, 12-07): a tool error that starts with the status, HTTP 403
// Forbidden, then the route's JSON error.
func TestCallAPIRefusalIsAsDocumented(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	v := callAPI(t, e, mcpWriteTok, "GET", "/api/v0/secrets", "") // its key forbids permissions
	want := toolStatus(http.StatusForbidden) + `: {"error":`
	if dig(v, "result", "isError") != true || !strings.HasPrefix(resultText(v), want) {
		t.Errorf("refused call: %q, want an error starting %q", resultText(v), want)
	}
	if !strings.Contains(string(docs.LLMsIntro), "`"+toolStatus(http.StatusForbidden)+"`") {
		t.Errorf("the guide does not name %q", toolStatus(http.StatusForbidden))
	}
	for _, tool := range apiTools() {
		path, _ := tool.Inputs["properties"].(map[string]any)["path"].(map[string]any)["description"].(string)
		if !strings.Contains(path, callGuide) {
			t.Errorf("%s's path does not name the one path outside /api/v0/: %q", tool.Name, path)
		}
	}
	if !strings.Contains(string(docs.LLMsIntro), callGuide) {
		t.Errorf("the guide does not name %s", callGuide)
	}
}

// A web page's call through the tools is the page's: the routes that take no
// token and refuse a page, or one of another origin, refuse it here as they do
// directly (signin.go).
func TestAPIToolsCarryThePage(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	call := func(tool, args string, set map[string]string) int {
		t.Helper()
		r, _ := http.NewRequest("POST", e.srv.URL+mcpPath, strings.NewReader(
			`{"jsonrpc":"2.0","id":41,"method":"tools/call","params":{"name":"`+tool+`","arguments":`+args+`}}`))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Accept", "application/json, text/event-stream")
		for k, v := range set {
			r.Header.Set(k, v)
		}
		_, out := do(t, r)
		var v map[string]any
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, out)
		}
		return callStatus(t, v)
	}
	signIn := `{"method":"POST","path":"` + SignInPath + `","body":{"code":"wrong"}}`
	join := `{"method":"POST","path":"` + RunnerLoginPath + `","body":{}}`
	for _, page := range []map[string]string{{"Origin": "https://example.com"}, {"Sec-Fetch-Site": "cross-site"}} {
		for what, got := range map[string]int{
			"sign in":             call(CallAPITool, signIn, page),
			"ask to join":         call(CallAPITool, join, page),
			"read a join request": call(ReadAPITool, `{"path":"`+RunnerLoginPath+`"}`, page),
		} {
			if got != http.StatusForbidden {
				t.Errorf("%v: %s is %d, want 403", page, what, got)
			}
		}
	}
	// A program's own call reaches the route, which finds the code wrong.
	if got := call(CallAPITool, signIn, nil); got != http.StatusUnauthorized {
		t.Errorf("a program's sign-in with a wrong code is %d, want 401", got)
	}
}

// A key's lines hold through both tools as they do over HTTP.
func TestAPIToolsKeepAKeysLines(t *testing.T) {
	t.Parallel()
	e := mcpEnv(t)
	narrow := keyWith(t, e, token, "narrow", `"policy":{"forbid":[{"action":"permissions"}]}`)
	if code, raw := with(t, e, narrow.Key, "GET", "/api/v0/secrets", ""); code != http.StatusForbidden {
		t.Fatalf("over HTTP: %d %s, want 403", code, raw)
	}
	_, read := rpc(t, e, narrow.Key, `{"jsonrpc":"2.0","id":42,"method":"tools/call","params":{"name":"read_api","arguments":{"path":"/api/v0/secrets"}}}`)
	if got := callStatus(t, read); got != http.StatusForbidden {
		t.Errorf("read_api: %d, want 403", got)
	}
	if got := callStatus(t, callAPI(t, e, narrow.Key, "POST", "/api/v0/keys", `{"name":"more"}`)); got != http.StatusForbidden {
		t.Errorf("call_api: %d, want 403", got)
	}
}
