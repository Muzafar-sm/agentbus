//go:build integration

package releasecheck

import (
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/proctag"
)

// launchCheckFake is the fake claude that launch-check.sh writes: the text
// of its FAKE heredoc.
func launchCheckFake(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(script(t, "launch-check.sh"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	start := strings.Index(s, "<<'FAKE'\n")
	if start < 0 {
		t.Fatal("launch-check.sh has no FAKE heredoc")
	}
	s = s[start+len("<<'FAKE'\n"):]
	end := strings.Index(s, "\nFAKE\n")
	if end < 0 {
		t.Fatal("launch-check.sh's FAKE heredoc has no end")
	}
	return s[:end+1]
}

// The launch check's review reads a turn's diff through call_api. A reply
// that is not a JSON-RPC result with content fails it: an HTTP error, with
// or without a JSON body, a body that is not JSON-RPC, a JSON-RPC error and
// a tool error (CodeRabbit, 12-07: an HTTP error with a JSON body passed).
func TestLaunchCheckReviewFailsOnBadReplies(t *testing.T) {
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl is not installed")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "claude")
	write(t, fake, launchCheckFake(t))
	const good = `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"diff"}]}}`
	for _, c := range []struct {
		name string
		code int
		body string
		ok   bool
	}{
		{"result", 200, good + "\n", true},
		{"http error with a json body", 500, `{"error":"x"}`, false},
		{"http error with the result's body", 403, good, false},
		{"not json-rpc", 200, "<html>proxy</html>", false},
		{"empty", 200, "", false},
		{"json-rpc error", 200, `{"jsonrpc":"2.0","id":1,"error":{"code":-32600,"message":"x"}}`, false},
		{"spaced result", 200, `{"jsonrpc": "2.0", "id": 1, "result": {"content": [{"type": "text", "text": "a diff"}]}}`, true},
		{"spaced tool error", 200, `{"jsonrpc":"2.0","id":1,"result":{"content":[], "isError": true}}`, false},
		{"cut after its start", 200, `{"jsonrpc":"2.0","id":1,"result":{"content":[`, false},
		{"tool error", 200, `{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"HTTP 403 Forbidden"}],"isError":true}}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(c.code)
				_, _ = w.Write([]byte(c.body))
			}))
			defer srv.Close()
			mcp := `{"mcpServers":{"agentbus":{"type":"http","url":"` + srv.URL + `/api/v0/mcp","headers":{"Authorization":"Bearer k"}}}}`
			// As a turn starts claude (harness/claude.go, 0.7.1): the config in
			// a file, the prompt on stdin.
			config := filepath.Join(t.TempDir(), "mcp.json")
			write(t, config, mcp)
			cmd := exec.Command("sh", fake, "-p", "--mcp-config", config)
			cmd.Stdin = strings.NewReader("Review the changes of turn t_0123456789abcdef")
			cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, proctag.From(os.Environ())...)
			out, err := cmd.CombinedOutput()
			if got := err == nil && strings.Contains(string(out), "safe to keep"); got != c.ok {
				t.Errorf("review passed = %v, want %v: %v\n%s", got, c.ok, err, out)
			}
		})
	}
}
