package integration

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// pastLimit is a context whose time is up once passed is closed.
type pastLimit struct {
	context.Context
	passed chan struct{}
}

func (p pastLimit) Done() <-chan struct{} { return p.passed }
func (p pastLimit) Err() error {
	select {
	case <-p.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// The limit of a read of a service's tools covers its session's end, which
// the MCP client sends with a limit of its own: past it nothing more is sent,
// and an end under way is cut off there, not by the client's own limit.
func TestTheReadsLimitCoversTheSessionsEnd(t *testing.T) {
	for _, holds := range []string{"tools/list", http.MethodDelete} {
		t.Run(holds, func(t *testing.T) {
			var mu sync.Mutex
			var sent []string
			var cut error
			arrived := make(chan struct{}, 8)
			was := openVia
			t.Cleanup(func() { openVia = was })
			openVia = roundTrip(func(r *http.Request) (*http.Response, error) {
				var req struct {
					ID     json.RawMessage `json:"id"`
					Method string          `json:"method"`
				}
				what := r.Method
				if r.Body != nil {
					b, _ := io.ReadAll(r.Body)
					if json.Unmarshal(b, &req) == nil {
						what = req.Method
					}
				}
				mu.Lock()
				sent = append(sent, what)
				mu.Unlock()
				if what == holds {
					arrived <- struct{}{}
					<-r.Context().Done()
					mu.Lock()
					cut = r.Context().Err()
					mu.Unlock()
					return nil, r.Context().Err()
				}
				resp := &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Mcp-Session-Id": {"s1"}}, Body: http.NoBody, Request: r}
				if req.ID == nil {
					return resp, nil
				}
				var result any
				switch what {
				case "initialize":
					result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
				case "tools/list":
					result = map[string]any{"tools": []any{map[string]any{"name": "get_me", "inputSchema": map[string]any{"type": "object"}}}}
				}
				b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
				resp.StatusCode = http.StatusOK
				resp.Header.Set("Content-Type", "application/json")
				resp.Body = io.NopCloser(bytes.NewReader(b))
				return resp, nil
			})
			ctx := pastLimit{context.Background(), make(chan struct{})}
			type read struct {
				l   Listed
				err error
			}
			done := make(chan read, 1)
			go func() {
				l, err := (&Edge{Version: "t"}).ListTools(ctx, Record{Name: "gh", MCP: &MCP{Endpoint: "https://127.0.0.1/mcp",
					Tools: []ServerTool{{Name: "get_me", Kind: KindRead}}}})
				done <- read{l, err}
			}()
			testwait.Recv(t, "the request the service holds", arrived)
			close(ctx.passed)
			got := testwait.Recv(t, "the read's end", done)
			mu.Lock()
			defer mu.Unlock()
			if holds == http.MethodDelete {
				// The client's own limit would say DeadlineExceeded.
				if !errors.Is(cut, context.Canceled) {
					t.Errorf("the session's end was ended by %v, not by the read's limit", cut)
				}
				if got.err != nil || got.l.Record.MCP.Tools[0].Inputs == nil {
					t.Errorf("tools read before the limit: %+v, %v", got.l, got.err)
				}
				return
			}
			if got.err == nil || got.err.Error() != tooSlow {
				t.Errorf("the read: %v", got.err)
			}
			if slices.Contains(sent, http.MethodDelete) || sent[len(sent)-1] != holds {
				t.Errorf("sent past the limit: %v", sent)
			}
		})
	}
}
