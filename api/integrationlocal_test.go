package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/integration"
)

// A local server is asked nothing at the add and by no API key: only the runner of
// a turn calls it. Its tools are read, by that runner, as a turn first lists its
// own, within a short limit, once.
func TestALocalServerNeedsATurn(t *testing.T) {
	e, _ := integrationEnv(t)
	var control atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { control.Add(1) }))
	defer srv.Close()
	bundle(t, e, map[string]string{"gh": ghPackage(srv.URL, "    auth: none\n")})
	code, raw := with(t, e, token, "POST", "/api/v0/integrations", addGHBody)
	if code != http.StatusCreated || !strings.Contains(raw, `"ready":false`) || !strings.Contains(raw, "its tools have not been read yet") {
		t.Fatalf("add: %d %s", code, raw)
	}
	var turns []string
	var calls []integration.LocalCall
	down := true
	e.api.cfg.LocalCall = func(_ context.Context, turn string, c integration.LocalCall) (integration.LocalAnswer, string, error) {
		turns, calls = append(turns, turn), append(calls, c)
		switch {
		case down:
			return integration.LocalAnswer{Failed: integration.LocalNoAnswer}, "far", nil
		case c.Tool == "":
			return integration.LocalAnswer{Status: 200, Tools: json.RawMessage(`[{"name":"get_me","description":"Who.","inputSchema":{"type":"object"}},{"name":"new_one","inputSchema":{"type":"object"}}]`)}, "far", nil
		}
		return integration.LocalAnswer{Status: 200, Text: "me " + intMarked}, "far", nil
	}
	var limits []time.Duration
	e.api.limit = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
		limits = append(limits, d)
		return ctx, func() {}
	}
	const call = `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"gh_get_me","arguments":{}}}`
	says := func(tok string) string {
		_, v := rpc(t, e, tok, call)
		b, _ := json.Marshal(v)
		return string(b)
	}
	const byKey = "takes no call from an API key"
	if got := listedUse(t, e, token); len(got) != 0 || len(calls) != 0 || !strings.Contains(says(token), byKey) {
		t.Fatalf("a key, before: %v, %d calls, %s", got, len(calls), says(token))
	}
	// A turn where the server is not running: listed without it, and on the record.
	if got := listedUse(t, e, mcpWriteTok); len(got) != 0 || len(calls) != 1 || calls[0].Tool != "" || turns[0] != "t_copy" || limits[0] != localToolsLimit {
		t.Fatalf("no server: %v, %+v by %v, limits %v", got, calls, turns, limits)
	}
	evs := intEvents(t, e, event.IntegrationRequested, event.IntegrationCompleted)
	if len(evs) != 2 || evs[1].Turn != "t_copy" || !strings.Contains(evs[1].Error, "nothing answered at "+srv.URL+"/mcp on the runner far") {
		t.Fatalf("recorded %+v", evs)
	}
	down = false
	for range 2 {
		if got := listedUse(t, e, mcpWriteTok); len(got) != 1 || len(calls) != 2 {
			t.Fatalf("read once: %v, %d calls", got, len(calls))
		}
	}
	if n := len(intEvents(t, e, event.IntegrationToolUnoffered)); n != 1 {
		t.Errorf("%d tools not offered are recorded", n)
	}
	if i := listInts(t, e, token).Integrations[0]; !i.Ready {
		t.Fatalf("read: %+v", i)
	}
	if got := listedUse(t, e, token); len(got) != 0 || !strings.Contains(says(token), byKey) || len(calls) != 2 {
		t.Fatalf("a key, after: %v, %d calls", got, len(calls))
	}
	if s := says(mcpWriteTok); !strings.Contains(s, `"me `) || strings.Contains(s, intMarked) || len(calls) != 3 {
		t.Fatalf("a turn's call: %s", strings.ReplaceAll(s, intMarked, "[marked]"))
	}
	if control.Load() != 0 {
		t.Fatalf("control called the server %d times", control.Load())
	}
}
