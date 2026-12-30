package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/policy"
)

// useTools are the tools of the package these tests add, each with its kind: one
// at every level, and one the package gives none.
var useTools = map[string]string{"get_me": "tool:read", "open_change": "tool:write", "post_note": "tool:send", "drop_note": "tool:delete", "odd_one": `""`}

// useService is an MCP server that lists tools, as the service names and labels
// them, answers any call, and answers every other request with JSON.
type useService struct {
	*httptest.Server
	tools atomic.Value // []any
	calls atomic.Int64
}

func newUseService(t *testing.T, tools ...any) *useService {
	t.Helper()
	s := &useService{}
	s.tools.Store(tools)
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/mcp" {
			s.calls.Add(1)
			io.WriteString(w, `{}`)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		switch req.Method {
		case "tools/list":
			result = map[string]any{"tools": s.tools.Load()}
		case "tools/call":
			s.calls.Add(1)
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "done"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(s.Close)
	return s
}

// servedAs is one tool as a server lists it.
func servedAs(name string, hints map[string]any) map[string]any {
	out := map[string]any{"name": name, "description": name, "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}
	if hints != nil {
		out["annotations"] = hints
	}
	return out
}

// addUse adds gh with useTools and one HTTP path at each of two kinds, its
// service at s, and sets its secret.
func addUse(t *testing.T, e *env, s *useService) {
	t.Helper()
	var tools []string
	for name, kind := range useTools {
		tools = append(tools, name+": "+kind)
	}
	doc := strings.Replace(ghPackage(s.URL, `  http:
    endpoint: `+s.URL+`/api
    auth: bearer
    paths:
      - {name: get_repo, method: GET, match: "repos/*/*", kind: tool:read}
      - {name: set_label, method: POST, match: "repos/*/*/labels", kind: tool:write}
      - {name: add_comment, method: POST, match: "repos/*/*/comments", kind: tool:send}
`), "{get_me: tool:read}", "{"+strings.Join(tools, ", ")+"}", 1)
	bundle(t, e, map[string]string{"gh": doc})
	if code, raw := with(t, e, token, "POST", "/api/v0/integrations", addGHBody); code != http.StatusCreated {
		t.Fatalf("add: %d %s", code, raw)
	}
	if i := saveSecret(t, e, token, intMarked).Integration; i == nil || !i.Ready {
		t.Fatalf("set its secret: %+v", i)
	}
}

func listedUse(t *testing.T, e *env, tok string) []string {
	t.Helper()
	_, v := rpc(t, e, tok, `{"jsonrpc":"2.0","id":4,"method":"tools/list"}`)
	list, _ := dig(v, "result", "tools").([]any)
	var out []string
	for _, x := range list {
		if name, ok := strings.CutPrefix(dig(x, "name").(string), "gh_"); ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// A key lists the tools it may call and no other, whatever shape its lines have,
// and a path of the same kind follows the same line. The server calls its sending
// tool read-only: the package's word decides.
// A refusal is one event with its line.
func TestAKeysLinesDecideTheListAndTheCall(t *testing.T) {
	e, _ := integrationEnv(t)
	var served []any
	for name := range useTools {
		served = append(served, servedAs(name, map[string]any{"readOnlyHint": true, "destructiveHint": false}))
	}
	s := newUseService(t, served...)
	addUse(t, e, s)
	all := []string{"drop_note", "get_me", "odd_one", "open_change", "post_note"}
	paths := []struct{ method, path, level string }{{"GET", "repos/o/r", "read"}, {"POST", "repos/o/r/labels", "write"}, {"POST", "repos/o/r/comments", "send"}}
	for _, c := range []struct {
		policy string
		tools  []string
		paths  string // the levels of the paths that pass
	}{
		{``, all, "read write send"},
		{`"forbid":[{"action":"send"}]`, []string{"drop_note", "get_me", "odd_one", "open_change"}, "read write"},
		// The lines of the agent packages this release comes with.
		{`"forbid":[{"action":"delete"},{"action":"send"},{"action":"permissions"},{"action":"applyWorkspace"}]`, []string{"get_me", "open_change"}, "read write"},
		{`"allow":[{"action":"read"}]`, []string{"get_me"}, "read"},
		{`"allow":[{"action":"read"},{"action":"use","on":"Integration::gh"}]`, all, "read write send"},
		{`"allow":[{"action":"read"},{"action":"use","on":"Integration::gh"}],"forbid":[{"action":"write","on":"Integration::*"}]`, []string{"drop_note", "get_me", "odd_one", "post_note"}, "read send"},
		{`"allow":[{"action":"read"},{"action":"use","on":"Integration::other"}]`, []string{"get_me"}, "read"},
		{`"forbid":[{"action":"use","on":"Integration::gh"}]`, nil, ""},
		{`"forbid":[{"action":"use","except":["Integration::gh"]}]`, all, "read write send"},
		{`"forbid":[{"action":"use","on":"Integration::*","except":["Integration::other"]}]`, nil, ""},
		{`"forbid":[{"action":"send","except":["Integration::gh"]},{"action":"delete"}]`, []string{"get_me", "open_change", "post_note"}, "read write send"},
		{`"forbid":[{"action":"send","except":["use"]}]`, all, "read write send"},
		{`"allow":[{"action":"read"},{"action":"write","except":["Integration::gh"]}]`, []string{"get_me"}, "read"},
	} {
		k := keyWith(t, e, token, "narrow", `"policy":{`+c.policy+`}`)
		if got := listedUse(t, e, k.Key); !slices.Equal(got, c.tools) {
			t.Errorf("%s lists %v, want %v", c.policy, got, c.tools)
		}
		once := func(what string, allowed bool, call func() bool) {
			t.Helper()
			was, sent := len(refusals(t, e)), s.calls.Load()
			if ok := call(); ok != allowed || (s.calls.Load() != sent) != allowed {
				t.Errorf("%s: %s passed %v, want %v; %d reached the service", c.policy, what, ok, allowed, s.calls.Load()-sent)
			}
			got := refusals(t, e)[was:]
			if allowed && len(got) != 0 || !allowed && (len(got) != 1 || got[0].Action != policy.Use || got[0].Resource != "Integration::gh" ||
				got[0].ToolName == "" || got[0].IntegrationKind == "" || !strings.HasPrefix(got[0].Rule, k.ID) || got[0].By.KeyID != k.ID) {
				t.Errorf("%s: %s recorded %+v", c.policy, what, got)
			}
		}
		for _, name := range all {
			once(name, slices.Contains(c.tools, name), func() bool {
				_, v := rpc(t, e, k.Key, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_`+name+`","arguments":{}}}`)
				if bad := dig(v, "result", "isError") == true; bad {
					if !strings.Contains(fmt.Sprint(v), "HTTP 403 Forbidden") || !strings.Contains(fmt.Sprint(v), `"rule":"`+k.ID) {
						t.Errorf("%s: %s is refused as %v", c.policy, name, v)
					}
					return false
				}
				return true
			})
		}
		for _, p := range paths {
			once(p.path, strings.Contains(c.paths, p.level), func() bool {
				code, raw := with(t, e, k.Key, p.method, "/api/v0/integrations/gh/http/"+p.path, "")
				if code != http.StatusOK && (code != http.StatusForbidden || !strings.Contains(raw, `"rule":"`+k.ID)) {
					t.Errorf("%s: %s is refused as %d %s", c.policy, p.path, code, raw)
				}
				return code == http.StatusOK
			})
		}
	}
	// A turn is held to no rule of Settings either, nor through call_api.
	if got := listedUse(t, e, mcpWriteTok); !slices.Equal(got, all) {
		t.Errorf("a turn of a key that narrows nothing lists %v", got)
	}
	sent := s.calls.Load()
	_, v := rpc(t, e, mcpWriteTok, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"call_api","arguments":{"method":"POST","path":"/api/v0/integrations/gh/http/repos/o/r/labels"}}}`)
	if dig(v, "result", "isError") == true || s.calls.Load() != sent+1 {
		t.Errorf("a path through call_api: %v", v)
	}
	if n := len(intEvents(t, e, event.ApprovalRequested, event.ToolRefused)); n != 0 {
		t.Errorf("%d events of a rule", n)
	}
}

// A tool the service lists and the package does not name is offered to nobody,
// and is in the record once with its name and hints, however often the tools are
// read; again when what it says of itself changed. One whose name is no name, or
// holds the secret, is left out. What was offered stays as it is.
func TestAToolThePackageDoesNotNameIsRecordedOnce(t *testing.T) {
	e, _ := integrationEnv(t)
	merge := func(readOnly bool) map[string]any {
		return servedAs("merge_change", map[string]any{"readOnlyHint": readOnly, "destructiveHint": true})
	}
	rest := []any{servedAs("get_me", nil), servedAs("bare_one", nil), servedAs(intMarked, nil), servedAs("not a name", nil)}
	s := newUseService(t, append(rest, merge(false))...)
	addUse(t, e, s)
	recorded := func() (out []string) {
		for _, ev := range intEvents(t, e, event.IntegrationToolUnoffered) {
			b, _ := json.Marshal(ev.ToolHints)
			if ev.Integration != "gh" {
				t.Errorf("recorded %+v", ev)
			}
			out = append(out, ev.ToolName+" "+string(b))
		}
		return out
	}
	want := []string{`bare_one {"read_only":false,"idempotent":false}`, `merge_change {"read_only":false,"destructive":true,"idempotent":false}`}
	if got := recorded(); !slices.Equal(got, want) {
		t.Fatalf("recorded %q, want %q", got, want)
	}
	saveSecret(t, e, token, intMarked)
	if got := recorded(); !slices.Equal(got, want) {
		t.Fatalf("read again, recorded %q", got)
	}
	s.tools.Store(append(rest, merge(true)))
	saveSecret(t, e, token, intMarked)
	if got := recorded(); !slices.Equal(got, append(want, `merge_change {"read_only":true,"destructive":true,"idempotent":false}`)) {
		t.Fatalf("its hints changed, recorded %q", got)
	}
	if got := listedUse(t, e, token); !slices.Equal(got, []string{"get_me"}) {
		t.Errorf("listed %v", got)
	}
	if _, v := rpc(t, e, token, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_merge_change","arguments":{}}}`); dig(v, "error", "code") != float64(rpcInvalidParams) || s.calls.Load() != 0 {
		t.Errorf("a call of it: %v", v)
	}
}
