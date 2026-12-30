package runner

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// The turn's tool list is asked for with the turn's key, not the runner's, and
// any answer of control's that is no list is one fixed error, which quotes
// nothing.
func TestToolNames(t *testing.T) {
	const key = "abr_r.a.1.sig"
	const list = `{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"call_api","inputSchema":{}},{"name":"ask_agent"}]}}`
	for name, tc := range map[string]struct {
		status  int
		body    string
		proxy   bool // the answer is not control's: it has no mark, and the turn is stopped
		want    []string
		fails   bool
		answers int
	}{
		"a list":                       {200, list, false, []string{"call_api", "ask_agent"}, false, 1},
		"an empty list":                {200, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`, false, []string{}, false, 1},
		"a result with no list":        {200, `{"jsonrpc":"2.0","id":1,"result":{}}`, false, nil, true, 1},
		"a null list":                  {200, `{"jsonrpc":"2.0","id":1,"result":{"tools":null}}`, false, nil, true, 1},
		"an rpc error":                 {200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32603,"message":"` + key + `"}}`, false, nil, true, 1},
		"an rpc error beside a list":   {200, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]},"error":{"code":-32603}}`, false, nil, true, 1},
		"control refuses the key":      {401, `{"error":"` + key + `"}`, false, nil, true, 1},
		"control refuses the host":     {403, `{"error":"no"}`, false, nil, true, 1},
		"control's own failure":        {500, `{"error":"no"}`, false, nil, true, recordTries},
		"a proxy, then a stopped turn": {502, `<html>`, true, nil, true, 1},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			var path, auth, sent string
			asked := 0
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				path, auth, sent = r.URL.Path, r.Header.Get("Authorization"), string(b)
				asked++
				if tc.proxy {
					stop()
				} else {
					markControl(w)
				}
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer s.Close()
			r := &Runner{cfg: Config{Queue: s.URL, Logf: t.Logf, HTTP: s.Client()}, token: "the-runners", clock: noWait}
			at := &attempt{r: r, job: queue.Job{Kind: queue.KindTurn, Turn: "t_1"}, token: key}
			got, err := r.request(ctx, at).ToolNames()
			if (err != nil) != tc.fails || !slices.Equal(got, tc.want) {
				t.Errorf("got %q, %v", got, err)
			}
			if err != nil && err != errToolNames {
				t.Errorf("not the fixed error: %v", err)
			}
			if asked != tc.answers {
				t.Errorf("asked %d times, want %d", asked, tc.answers)
			}
			if path != run.ToolPath || auth != "Bearer "+key || !strings.Contains(sent, `"method":"tools/list"`) {
				t.Errorf("asked %s with %q, by the turn's key: %v", path, sent, auth == "Bearer "+key)
			}
		})
	}
}
