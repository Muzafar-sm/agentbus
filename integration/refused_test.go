package integration

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// refusing is an MCP server that answers the request named at with status
// and with the token and words of its own in its header and body. Any
// other request is answered as a server that keeps sessions does, so the
// client ends a session it could not start with a DELETE, answered 405. A
// status of 0 drops the connection with no answer.
func refusing(t *testing.T, at string, status int) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &req)
		if at == "" || at == req.Method {
			if status == 0 {
				panic(http.ErrAbortHandler)
			}
			echo := "SERVICEWORDS " + r.Header.Get("Authorization")
			w.Header().Set("Www-Authenticate", echo)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(status)
			io.WriteString(w, echo)
			return
		}
		var result any
		switch {
		case req.ID == nil:
			w.WriteHeader(http.StatusAccepted)
			return
		case req.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		default:
			w.WriteHeader(http.StatusBadRequest) // server/discover: an older server
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	return srv
}

// Each way a service does not take a call has a sentence of its own, at the
// add's tools list and at a tool's call, whichever request of the call it
// answers so; none holds the service's words. Before 2026-12-23 all of them
// said the service could not be reached, or answered in a way AgentBus does
// not read.
func TestMCPSaysHowTheServiceRefused(t *testing.T) {
	const list, call = "tools/list", "tools/call"
	for _, c := range []struct {
		name   string
		at     string // the request answered so; "" is every one
		status int
		want   string
	}{
		{"token refused", "", 401, refusedToken},
		{"token refused once the session began", "notifications/initialized", 401, refusedToken},
		{"token refused at the request itself", "last", 401, refusedToken},
		{"request refused", "", 403, refusedRequest},
		{"request refused at the request itself", "last", 403, refusedRequest},
		{"no answer", "", 0, unreachable},
		{"no answer at the request itself", "last", 0, unreachable},
		{"another status", "", 500, unreadable},
		{"not MCP", "", 200, unreadable},
	} {
		for _, op := range []string{list, call} {
			t.Run(c.name+"/"+op, func(t *testing.T) {
				at := c.at
				if at == "last" {
					at = op
				}
				in := goodInput()
				in.HTTP, in.Git = nil, nil
				in.MCP.Endpoint = refusing(t, at, c.status).URL + "/mcp"
				rec, err := Check(in)
				if err != nil {
					t.Fatal(err)
				}
				e := &Edge{Secrets: secrets(t), Version: "test"}
				rec = bound(t, e, rec)
				if op == list {
					_, err = e.ListTools(context.Background(), rec)
				} else {
					for i := range rec.MCP.Tools { // as a read of them leaves it
						rec.MCP.Tools[i].Inputs = map[string]any{"type": "object"}
					}
					_, err = e.CallTool(context.Background(), rec, "get_me", nil)
				}
				var ref *Refused
				if !errors.As(err, &ref) || ref.NotSent {
					t.Fatalf("got %v", err)
				}
				if strings.Contains(ref.Why, marked) || strings.Contains(ref.Why, "SERVICEWORDS") {
					t.Fatal("the service's words are in the refusal")
				}
				if ref.Why != c.want {
					t.Fatalf("got %q, want %q", ref.Why, c.want)
				}
			})
		}
	}
}

// The HTTP form words a 401 and a 403 the same way, with the service's
// status kept, and no answer as unreachable; another status keeps its
// number.
func TestPassSaysHowTheServiceRefused(t *testing.T) {
	for _, c := range []struct {
		status int
		want   string
	}{{401, refusedToken}, {403, refusedRequest}, {0, unreachable}, {404, "the integration's service answered 404 Not Found"}} {
		in := goodInput()
		in.MCP, in.Git = nil, nil
		in.HTTP.Endpoint = refusing(t, "", c.status).URL
		rec, err := Check(in)
		if err != nil {
			t.Fatal(err)
		}
		e := &Edge{Secrets: secrets(t)}
		rec = bound(t, e, rec)
		w := httptest.NewRecorder()
		sent, err := e.Pass(context.Background(), rec, "repos/o/r/labels", "", httptest.NewRequest("POST", "/x", nil), []byte("{}"), w)
		var ref *Refused
		if !errors.As(err, &ref) || ref.Why != c.want || ref.Status != c.status || sent.Status != c.status || w.Body.Len() != 0 {
			t.Errorf("%d: %v %+v %q", c.status, err, sent, w.Body.String())
		}
	}
}
