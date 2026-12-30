package api

// read_api and call_api: the two generic tools (call_api in 0.6.12,
// plans/DESIGN_agents_use_tools.md; read_api in 0.7.5). Each makes one call on
// this control's API that the call itself names. read_api makes a GET only, so
// it carries MCP's read-only hint and a client can let it run unasked;
// call_api makes any call. They take no host, so they reach only this control.
// A key is served both, as a turn is: with the guide they are an assistant's
// whole way in.
//
// Their rights are the caller's token's, exactly: the call goes through
// ServeHTTP with the caller's own Authorization header, as any tool call does
// (callTool), so the token check, the route's own door (allow) and
// policy.Decide decide it. Nothing here grants or refuses anything.

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/staysup/agentbus/toolreg"
)

// The generic tools' names.
const (
	ReadAPITool = "read_api"
	CallAPITool = "call_api"
)

// maxCallReply bounds the text of one such reply. A longer one is cut,
// with a note that says so and where the next part starts (callReplyCut).
const maxCallReply = 64 << 10

// callFrom is the generic tools' optional input that names the byte of the reply to
// start at, so a reply over maxCallReply is read in parts: one diff of a
// single large file pages no further (review P2, 2026-12-04).
const callFrom = "from"

// callGuide is the one path outside /api/v0/ the generic tools read: the guide
// (guide.go).
const callGuide = "/docs/llms.txt"

// apiTools are read_api and call_api as stored tools: a call run, whose path,
// and for call_api method and body, are its inputs. Each description is one
// sentence that names the guide, which holds the rest.
func apiTools() []toolreg.Tool {
	path := func(get string) map[string]any {
		return map[string]any{"type": "string",
			"description": "The path, starting /api/v0/, with any query string, such as /api/v0/turns?limit=20, or " + callGuide + get + ". No host: the call goes to this service."}
	}
	from := func(only string) map[string]any {
		return map[string]any{"type": "integer", "minimum": 0,
			"description": only + "The byte of the reply to start at, when a reply was cut: its note names it. 0 by default."}
	}
	return []toolreg.Tool{{
		Name:        ReadAPITool,
		Description: "Read AgentBus with one GET on its API, with your own key's rights; read " + callGuide + ", the guide, first.",
		Inputs: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"path": path(""), callFrom: from("Optional. ")},
			"required":             []any{"path"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run:   toolreg.Run{Kind: toolreg.RunCall, Method: http.MethodGet},
	}, {
		Name:        CallAPITool,
		Description: "Act on AgentBus with one call on its API, with your own key's rights; the guide, read_api " + callGuide + ", names every call and what a refusal says.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"method": map[string]any{"type": "string", "enum": []any{"GET", "POST", "PUT", "PATCH", "DELETE"},
					"description": "The HTTP method. A GET reads. Any other acts."},
				"path": path(" with GET"),
				"body": map[string]any{"type": "object",
					"description": "Optional. The JSON body of a POST, PUT or PATCH, as an object."},
				callFrom: from("Optional, for a GET only. "),
			},
			"required":             []any{"method", "path"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run:   toolreg.Run{Kind: toolreg.RunCall},
	}}
}

// callRequest is the request a call tool's arguments name: the method, the
// path with its query, and the body, or why not, in fixed words that never
// quote a value. only is the method the tool's run fixes, "" for none: such a
// call names no method and no body.
func callRequest(only string, args map[string]any) (method, target string, body []byte, from int, why string) {
	inputs, takes := toolreg.CallInputs, "method, path, body and from"
	method, _ = args["method"].(string)
	if only != "" {
		inputs, takes, method = toolreg.ReadInputs, "path and from", only
	}
	target, _ = args["path"].(string)
	switch {
	case !slices.Contains(callMethods, method):
		return "", "", nil, 0, "method must be GET, POST, PUT, PATCH or DELETE"
	case !strings.HasPrefix(target, "/api/v0/") && target != callGuide:
		return "", "", nil, 0, "path must start /api/v0/ (or be /docs/llms.txt), with no host: the call goes to this service"
	case strings.ContainsAny(target, " \t\r\n#"):
		return "", "", nil, 0, "path must be one URL path with an optional query string"
	}
	for k := range args {
		if !slices.Contains(inputs, k) && k != callFrom {
			return "", "", nil, 0, "this tool takes " + takes + " only"
		}
	}
	if b, ok := args["body"]; ok && b != nil {
		if method == http.MethodGet || method == http.MethodDelete {
			return "", "", nil, 0, "a GET or a DELETE takes no body"
		}
		if _, ok := b.(map[string]any); !ok {
			return "", "", nil, 0, "body must be a JSON object"
		}
		body, _ = json.Marshal(b)
	}
	if f, ok := args[callFrom]; ok && f != nil {
		n, ok := f.(float64)
		if !ok || n < 0 || n != float64(int(n)) {
			return "", "", nil, 0, "from must be a whole number of bytes, 0 or more"
		}
		from = int(n)
		// Only a read is called again for its next part: a write called
		// again would act again (review, 2026-12-05).
		if from > 0 && method != http.MethodGet {
			return "", "", nil, 0, "from is for a GET only: a write is never called again to read more of its reply"
		}
	}
	return method, target, body, from, ""
}

// cleanPath is p with every . and .. part and doubled / taken out, as a
// server would read it, so a path that differs from its clean form is
// refused rather than read two ways.
func cleanPath(p string) string {
	var out []string
	for _, s := range strings.Split(p, "/") {
		switch s {
		case "", ".":
		case "..":
			if len(out) > 0 {
				out = out[:len(out)-1]
			}
		default:
			out = append(out, s)
		}
	}
	c := "/" + strings.Join(out, "/")
	if strings.HasSuffix(p, "/") && c != "/" {
		c += "/"
	}
	return c
}

// callMethods are the methods call_api takes.
var callMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}

// mcpPath is the tool server's own path (routes.go).
const mcpPath = "/api/v0/mcp"

// callRoute is the route a call names, as the router would pick it (route):
// a token's route with this method that matches the path, or nil when none
// does, and the router answers the call itself (404 or 405). It reads the
// route index (routeIndex), not the table, which refers to this file's tool.
func (a *API) callRoute(method, path string) *route {
	for _, rt := range a.routes {
		if rt.public || rt.self || rt.method != method {
			continue
		}
		if _, _, ok := rt.match(path); ok {
			return rt
		}
	}
	return nil
}

// streams says a route answers with a stream, which a tool call cannot hold
// open: its reply would never end.
func streams(rt *route) bool {
	return slices.ContainsFunc(rt.replies, func(r reply) bool { return r.stream })
}

// runCall runs one call tool's call: built from its arguments, then sent
// through ServeHTTP with the caller's own token, where its route decides it.
// only is the method the tool's run fixes (callRequest).
func (a *API) runCall(r *http.Request, only string, args map[string]any) toolResult {
	method, target, body, from, why := callRequest(only, args)
	if why != "" {
		return toolFail(why)
	}
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = bytes.NewReader(body)
	}
	inner, err := http.NewRequestWithContext(r.Context(), method, target, rd)
	if err != nil {
		return toolFail("path must be one URL path with an optional query string")
	}
	// The path as the router reads it, decoded: it must be its own clean
	// form, so no %2e%2e or doubled / reads as another route.
	if p := inner.URL.Path; p != cleanPath(p) || inner.URL.Host != "" {
		return toolFail("path must be a clean path, with no . or .. parts and no doubled /")
	}
	if inner.URL.Path == mcpPath {
		return toolFail("path is the tool server itself: call its tools directly")
	}
	inner.Host, inner.RemoteAddr = r.Host, r.RemoteAddr
	inner.Header.Set("Authorization", r.Header.Get("Authorization"))
	// User-Agent, and what says a web page made the call: a route that refuses
	// a page (the sign-in's and the runner's login, signin.go) refuses it here
	// too, as it would directly.
	for _, h := range []string{"User-Agent", "Origin", "Sec-Fetch-Site"} {
		if v := r.Header.Get(h); v != "" {
			inner.Header.Set(h, v)
		}
	}
	if body != nil {
		inner.Header.Set("Content-Type", "application/json")
	}
	rt := a.callRoute(method, inner.URL.Path)
	if rt != nil && streams(rt) {
		return toolFail("this route is a stream, which a tool call cannot follow: read the record with GET /api/v0/sessions/{id}/events instead")
	}
	rec := &toolRecorder{header: http.Header{}}
	http.Handler(a).ServeHTTP(rec, inner)
	text := callReplyCut(strings.TrimSpace(rec.body.String()), from, method == http.MethodGet)
	if rec.code >= 400 {
		res := toolFail(toolStatus(rec.code) + ": " + text)
		res.status = rec.code
		return res
	}
	if text == "" {
		text = toolStatus(rec.code)
	}
	return toolResult{Content: []textContent{{"text", text}}, status: rec.code}
}

// callReplyCut is the part of text that starts at byte from, cut to
// maxCallReply. Both ends fall on a rune boundary. A part that is not the
// whole reply ends with a note: the reply's size, the bytes shown, and, for a
// read (again), the from that reads the next part.
func callReplyCut(text string, from int, again bool) string {
	if from == 0 && len(text) <= maxCallReply {
		return text
	}
	if from >= len(text) {
		return "[the reply is " + strconv.Itoa(len(text)) + " bytes: from " + strconv.Itoa(from) + " is past its end]"
	}
	for from > 0 && !utf8.RuneStart(text[from]) {
		from--
	}
	end := min(len(text), from+maxCallReply)
	for end < len(text) && end > from && !utf8.RuneStart(text[end]) {
		end--
	}
	note := "\n[part: the reply is " + strconv.Itoa(len(text)) + " bytes and this is bytes " + strconv.Itoa(from) + " to " + strconv.Itoa(end) + "."
	if end < len(text) && !again {
		note += " This was a write: it is not called again for the rest. Read what it changed with a GET."
	} else if end < len(text) {
		note += " Call again with from " + strconv.Itoa(end) + " for the next part, or read less: page a list with ?limit= and ?before=, or read a turn's tool calls a page at a time at GET /api/v0/turns/{id}/tools."
	}
	return text[from:end] + note + "]"
}
