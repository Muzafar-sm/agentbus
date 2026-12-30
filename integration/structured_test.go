package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/redact"
)

// answering is an MCP server with one tool, get_me, that answers result.
func answering(result map[string]any) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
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
		out := result
		switch req.Method {
		case "initialize":
			out = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		case "tools/list":
			out = map[string]any{"tools": []any{map[string]any{"name": "get_me", "description": "Who I am.", "inputSchema": map[string]any{"type": "object"}}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
	})
}

func httptestServer(t *testing.T, h http.Handler, tls bool) string {
	t.Helper()
	srv := httptest.NewUnstartedServer(h)
	if tls {
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	return srv.URL
}

// A tool's structured answer reaches the turn as JSON text, where a credential
// with a sign JSON escapes is spelled another way. It is hidden there too, from
// a service and from a local server, also in JSON the answer holds as a string,
// and what the turn gets is still JSON. Made up.
func TestAStructuredAnswerHidesASecretJSONSpellsAnotherWay(t *testing.T) {
	t.Run("local", func(t *testing.T) { structuredAnswer(t, `FAKE<local>&"0123\456789/abc`, false) })
	t.Run("remote", func(t *testing.T) { structuredAnswer(t, `FAKE<remote>&"0123\456789/abc`, true) })
}

// structuredAnswer asks a server that answers held, which only this call taught
// the process.
func structuredAnswer(t *testing.T, held string, remote bool) {
	inner, _ := json.Marshal(map[string]any{"token_was": held})
	result := map[string]any{"content": []any{}, "structuredContent": map[string]any{
		"plain": "a < b & c", "seen": "x " + held + " y", "list": []any{map[string]any{held: 1}}, "raw": string(inner)}}
	check := func(t *testing.T, text string) {
		t.Helper()
		var got struct {
			Plain, Seen, Raw string
			List             []map[string]any
		}
		if err := json.Unmarshal([]byte(text), &got); err != nil {
			t.Fatalf("the answer is no JSON any more: %v\n%s", err, text)
		}
		var raw map[string]string
		if err := json.Unmarshal([]byte(got.Raw), &raw); err != nil {
			t.Fatalf("the JSON inside the answer is no JSON any more: %v\n%s", err, text)
		}
		if got.Plain != "a < b & c" || got.Seen != "x "+redact.Marker+" y" || raw["token_was"] != redact.Marker ||
			len(got.List) != 1 || len(got.List[0]) != 1 || got.List[0][redact.Marker] == nil {
			t.Errorf("the turn gets %s", text)
		}
	}

	if strings.Contains(string(inner), held) {
		t.Fatal("the case is no case: JSON spells the value as it is")
	}
	if !remote {
		redact.Known.Remember(held)
		a := RunLocal(context.Background(), "test", LocalCall{Endpoint: httptestServer(t, answering(result), false) + "/mcp", Tool: "get_me"})
		if a.Failed != "" {
			t.Fatalf("no answer: %+v", a)
		}
		check(t, a.Text)
		return
	}
	f := &credentials.Files{Dir: t.TempDir(), Record: func(credentials.Change) error { return nil }}
	v, err := credentials.NewValue([]byte(held))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := credentials.ParseName("integration/gh")
	if _, err := f.Set(n, v, credentials.Write{Expect: credentials.Expect{None: true}}); err != nil {
		t.Fatal(err)
	}
	in := goodInput()
	in.HTTP = nil
	in.MCP.Endpoint = httptestServer(t, answering(result), true) + "/mcp"
	rec, err := Check(in)
	if err != nil {
		t.Fatal(err)
	}
	e := &Edge{Secrets: f, Version: "test"}
	l, err := e.ListTools(context.Background(), bound(t, e, rec))
	if err != nil {
		t.Fatal(err)
	}
	a, err := e.CallTool(context.Background(), l.Record, "get_me", nil)
	if err != nil {
		t.Fatal(err)
	}
	check(t, a.Text)
}

// One entry of a list with a word that says a secret follows leaves the entries after it
// (#827), from a remote server and from one on the runner's machine, whose answer passes
// both the runner and control.
func TestAnAnswersListStaysWhole(t *testing.T) {
	const list = "2 found\n" + `[{"number":1,"title":"credentials: skip two tests"},{"number":2,"title":"second"}]`
	const want = "2 found\n" + `[{"number":1,"title":"credentials: [hidden]"},{"number":2,"title":"second"}]`
	h := answering(map[string]any{"content": []map[string]any{{"type": "text", "text": "2 found"}, {"type": "text", "text": strings.TrimPrefix(list, "2 found\n")}}})
	a := RunLocal(context.Background(), "t", LocalCall{Endpoint: httptestServer(t, h, false) + "/mcp", Tool: "look"})
	if a.Text != want {
		t.Errorf("the runner sends %q (%s)", a.Text, a.Failed)
	}
	if again := redact.Text(a.Text); again != want {
		t.Errorf("control makes it %q", again)
	}
}
