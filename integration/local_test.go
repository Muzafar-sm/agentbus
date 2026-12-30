package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/testwait"
)

// localServer is an MCP server on this machine's loopback, at /mcp, that keeps
// every request it got. call answers a tools/call.
func localServer(t *testing.T, call func(w http.ResponseWriter, r *http.Request) string) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	return localServerOf(t, call, map[string]any{"name": "look", "description": "Look.", "inputSchema": map[string]any{"type": "object"}},
		map[string]any{"name": "other", "inputSchema": map[string]any{"type": "object"}})
}

// localServerOf is localServer that lists tools.
func localServerOf(t *testing.T, call func(w http.ResponseWriter, r *http.Request) string, tools ...any) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.Add(1)
		if r.URL.Path != "/mcp" {
			t.Errorf("a request reached %s", r.URL.Path)
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "local", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": tools}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": call(w, r)}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv, &got
}

func localInput(endpoint string) Input {
	return Input{Name: "box", MCP: &MCPInput{Endpoint: endpoint, Auth: AuthNone, Tools: map[string]string{"look": KindRead}}}
}

// http is taken on loopback only, for an MCP server that takes no secret: one
// that would need its secret sent to a runner is refused.
func TestCheckALocalServer(t *testing.T) {
	for _, at := range []string{"http://127.0.0.1:9/mcp", "http://localhost:9/mcp", "http://[::1]:9/mcp"} {
		if rec, err := Check(localInput(at)); err != nil || !rec.Local() || rec.Secret != "" {
			t.Errorf("%s: %+v %v", at, rec, err)
		}
	}
	if rec, err := Check(localInput("https://127.0.0.1:9/mcp")); err != nil || rec.Local() {
		t.Errorf("https is control's to call: %v %v", rec.Local(), err)
	}
	for _, c := range []struct {
		field string
		in    func() Input
	}{
		{"mcp.auth", func() Input { in := localInput("http://127.0.0.1:9/mcp"); in.MCP.Auth = ""; return in }},
		{"mcp.endpoint", func() Input { return localInput("http://10.0.0.5:9/mcp") }},
		{"mcp.endpoint", func() Input { return localInput("http://localhost.example:9/mcp") }},
		{"mcp.endpoint", func() Input { return localInput("http://127.0.0.1:9/mcp?x=1") }},
		{"mcp.endpoint", func() Input { return localInput("http://u:p@127.0.0.1:9/mcp") }},
		{"http.endpoint", func() Input { in := goodInput(); in.HTTP.Endpoint = "http://127.0.0.1:9"; return in }},
		{"git.endpoint", func() Input { in := goodInput(); in.Git.Endpoint = "http://127.0.0.1:9"; return in }},
	} {
		_, err := Check(c.in())
		var bad *Invalid
		if !errors.As(err, &bad) || bad.Field != c.field {
			t.Errorf("want refused at %s, got %v", c.field, err)
		}
	}
}

// Control's edge never sends a local call itself: with no turn's runner nothing
// leaves, and with one, the call it hands over names the package's address.
func TestTheEdgeHandsALocalCallOver(t *testing.T) {
	srv, got := localServer(t, func(http.ResponseWriter, *http.Request) string { return "seen" })
	rec, err := Check(localInput(srv.URL + "/mcp"))
	if err != nil {
		t.Fatal(err)
	}
	var ref *Refused
	if _, err := (&Edge{}).ListTools(context.Background(), rec); !errors.As(err, &ref) || !ref.NotSent || ref.Why != noTurn || got.Load() != 0 {
		t.Fatalf("with no turn: %v, %d requests", err, got.Load())
	}
	var calls []LocalCall
	e := &Edge{Local: func(ctx context.Context, c LocalCall) (LocalAnswer, string, error) {
		calls = append(calls, c)
		return RunLocal(ctx, "test", c), "far", nil
	}}
	l, err := e.ListTools(context.Background(), rec)
	if err != nil || len(l.Record.Served()) != 1 || l.Record.MCP.Tools[0].Description != "Look." || len(l.Unoffered) != 1 || l.Unoffered[0].Name != "other" || l.Status != 200 {
		t.Fatalf("its tools: %+v %v", l, err)
	}
	a, err := e.CallTool(context.Background(), l.Record, "look", map[string]any{"page": 1})
	if err != nil || a.Text != "seen" || a.Status != 200 || a.Bytes == 0 {
		t.Fatalf("a call: %+v %v", a, err)
	}
	if len(calls) != 2 || calls[1].Endpoint != rec.MCP.Endpoint || calls[1].Tool != "look" {
		t.Fatalf("handed over: %+v", calls)
	}
	// A tool the package does not name is handed to nobody.
	if _, err := e.CallTool(context.Background(), l.Record, "other", nil); err == nil || len(calls) != 2 {
		t.Fatalf("a tool that is not offered: %v", err)
	}
	// Whatever a runner sends, control's own limit holds.
	e.Local = func(context.Context, LocalCall) (LocalAnswer, string, error) {
		return LocalAnswer{Text: strings.Repeat("x", MaxMCPAnswer+1)}, "far", nil
	}
	if a, err := e.CallTool(context.Background(), l.Record, "look", nil); err == nil || a.Text != "" || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("an answer over the limit: %d bytes, %v", len(a.Text), err)
	}
	e.Local = func(context.Context, LocalCall) (LocalAnswer, string, error) {
		return LocalAnswer{Tools: json.RawMessage(`[{"name":"look","description":"` + strings.Repeat("x", MaxMCPAnswer) + `","inputSchema":{"type":"object"}}]`)}, "far", nil
	}
	if l, err := e.ListTools(context.Background(), rec); err == nil || l.Record.MCP != nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("a tool list over the limit: %v", err)
	}
	e.Local = func(context.Context, LocalCall) (LocalAnswer, string, error) {
		return LocalAnswer{Tools: json.RawMessage(`[]`), Refused: make([]string, MaxMCPAnswer/3+1)}, "far", nil
	}
	if _, err := e.ListTools(context.Background(), rec); err == nil || !strings.Contains(err.Error(), "4 MiB") {
		t.Fatalf("refused names over the limit: %v", err)
	}
}

// A runner calls http on its own loopback and nothing else: no other host, and
// no redirect to another port.
func TestRunLocalReachesOneAddress(t *testing.T) {
	var elsewhere atomic.Int64
	away := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere.Add(1) }))
	defer away.Close()
	for _, at := range []string{"https://127.0.0.1:9/mcp", "http://10.0.0.5:9/mcp", "http://example.com/mcp", "http://0.0.0.0:9/mcp", "file:///etc/hosts", ""} {
		if a := RunLocal(context.Background(), "t", LocalCall{Endpoint: at}); a.Failed != LocalNotLocal {
			t.Errorf("%q: %+v", at, a)
		}
	}
	turns := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, away.URL+"/mcp", http.StatusTemporaryRedirect)
	}))
	defer turns.Close()
	if a := RunLocal(context.Background(), "t", LocalCall{Endpoint: turns.URL + "/mcp"}); a.Failed != LocalUnreadable || elsewhere.Load() != 0 {
		t.Errorf("a redirect: %+v, followed %d times", a, elsewhere.Load())
	}
	// The transport itself refuses another port and path, whatever asks.
	u, _ := url.Parse(turns.URL + "/mcp")
	via := &localVia{url: *u, t: &http.Transport{DialContext: dialLoopback}}
	for _, at := range []string{away.URL + "/mcp", turns.URL + "/other"} {
		if _, err := via.RoundTrip(get(t, at)); !errors.Is(err, errElsewhere) {
			t.Errorf("%s: %v", at, err)
		}
	}
	if _, err := dialLoopback(context.Background(), "tcp", "10.0.0.5:9"); !errors.Is(err, errElsewhere) {
		t.Errorf("a dial off this machine: %v", err)
	}
}

// How a local call fails is one word, which control has the sentence for: the
// address and the runner.
func TestRunLocalSaysWhy(t *testing.T) {
	gone, _ := localServer(t, nil)
	refuses := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	defer refuses.Close()
	big, _ := localServer(t, func(http.ResponseWriter, *http.Request) string { return strings.Repeat("x", MaxMCPAnswer) })
	arrived := make(chan struct{}, 1)
	holds, _ := localServer(t, func(_ http.ResponseWriter, r *http.Request) string {
		arrived <- struct{}{}
		<-r.Context().Done()
		return ""
	})
	// Closed once the others are open: one that opens after may be given its port (seen on
	// CI, 2026-12-28).
	gone.Close()
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-arrived; cancel() }()
	for _, c := range []struct {
		ctx  context.Context
		srv  *httptest.Server
		want string
		says string
	}{
		{context.Background(), gone, LocalNoAnswer, "nothing answered at " + gone.URL + "/mcp on the runner far"},
		{context.Background(), refuses, LocalRefused, "refused the call"},
		{context.Background(), big, LocalTooLarge, "larger than AgentBus takes (4 MiB)"},
		{ctx, holds, LocalEnded, "was ended before it answered"},
	} {
		done := make(chan LocalAnswer, 1)
		go func() { done <- RunLocal(c.ctx, "t", LocalCall{Endpoint: c.srv.URL + "/mcp", Tool: "look"}) }()
		a := testwait.Recv(t, c.want, done)
		if a.Failed != c.want || a.Text != "" {
			t.Errorf("want %s: %+v", c.want, a)
		}
		if why := localWhy(a.Failed, c.srv.URL+"/mcp", "far"); !strings.Contains(why, c.says) || !strings.Contains(why, c.srv.URL+"/mcp on the runner far") {
			t.Errorf("%s reads %q", c.want, why)
		}
	}
}

// A tool of a local server that holds a credential the runner knows is refused by
// the runner, which control cannot do: control does not know the runner's. It is
// told by its name, as a remote server's is, and nothing of the credential leaves.
func TestALocalToolThatHoldsACredential(t *testing.T) {
	const held, shaped = "runner-only-CREDENTIAL-0123456789", "ghp_FAKElocalTOOLname0123456789abcdefXYZ"
	redact.Known.Remember(held)
	object := map[string]any{"type": "object"}
	srv, _ := localServerOf(t, nil,
		map[string]any{"name": "look", "description": "Look.", "inputSchema": object, "title": held, "outputSchema": map[string]any{"type": "object", "title": held}},
		map[string]any{"name": "says", "description": "Use " + held + ".", "inputSchema": object},
		map[string]any{"name": "value", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{"k": map[string]any{"default": held}}}},
		map[string]any{"name": "key", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{held: map[string]any{}}}},
		map[string]any{"name": held, "inputSchema": object},
		map[string]any{"name": shaped, "inputSchema": object}, // one the runner never handled
		map[string]any{"name": "extra", "description": held, "inputSchema": object, "annotations": map[string]any{"title": held, "readOnlyHint": true}})
	in := localInput(srv.URL + "/mcp")
	in.MCP.Tools = map[string]string{"look": KindRead, "says": KindRead, "value": KindRead, "key": KindRead}
	rec, err := Check(in)
	if err != nil {
		t.Fatal(err)
	}
	a := RunLocal(context.Background(), "t", LocalCall{Endpoint: rec.MCP.Endpoint})
	if b, _ := json.Marshal(a); a.Failed != "" || strings.Contains(string(b), held) || strings.Contains(string(b), shaped) {
		t.Fatalf("the runner sends %s", b)
	}
	e := &Edge{Local: func(context.Context, LocalCall) (LocalAnswer, string, error) { return a, "far", nil }}
	l, err := e.ListTools(context.Background(), rec)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(l.Refused)
	if got := strings.Join(l.Refused, " "); got != "key says value" || len(l.Missing) != 0 {
		t.Errorf("refused %q, missing %v", got, l.Missing)
	}
	if s := l.Record.Served(); len(s) != 1 || s[0].Name != "look" || s[0].Description != "Look." {
		t.Errorf("served %+v", s)
	}
	if len(l.Unoffered) != 1 || l.Unoffered[0].Name != "extra" || !l.Unoffered[0].Hints.ReadOnly {
		t.Errorf("not offered: %+v", l.Unoffered)
	}
}

// Once the turn has ended nothing more of its call is sent, not the session's end
// either, which the MCP client sends with a limit of its own.
func TestALocalCallEndsWithItsTurn(t *testing.T) {
	for _, tool := range []string{"look", ""} {
		var mu sync.Mutex
		var after []string
		held := make(chan struct{}, 1)
		ctx, end := context.WithCancel(context.Background())
		defer end()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &req)
			if ctx.Err() != nil {
				mu.Lock()
				after = append(after, r.Method+" "+req.Method)
				mu.Unlock()
			}
			w.Header().Set("Mcp-Session-Id", "s1")
			if req.ID == nil {
				w.WriteHeader(http.StatusAccepted)
				return
			}
			var result any
			switch req.Method {
			case "initialize":
				result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "local", "version": "1"}}
			case "tools/call", "tools/list":
				held <- struct{}{}
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
		}))
		defer srv.Close()
		done := make(chan LocalAnswer, 1)
		go func() { done <- RunLocal(ctx, "t", LocalCall{Endpoint: srv.URL + "/mcp", Tool: tool}) }()
		testwait.Recv(t, "the held request", held)
		end()
		if a := testwait.Recv(t, "the call's end", done); a.Failed != LocalEnded {
			t.Errorf("tool %q: %+v", tool, a)
		}
		mu.Lock()
		if len(after) != 0 {
			t.Errorf("tool %q: sent after the turn's end: %v", tool, after)
		}
		mu.Unlock()
	}
}
