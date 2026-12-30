package api

import (
	"net/http"
	"strings"
	"testing"

	"github.com/staysup/agentbus/run"
)

// The three command routes are retired: each answers 410, to the main token
// and to an agent's turn alike, whatever is sent, with one line that names
// run_command and the call it makes. Nothing is read or queued.
func TestCommandRoutesAreGone(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{"abr_turn": {Session: "s_d", Turn: "t_0000000000000001", Root: "s_d"}}
	e, _ := rulesEnv(t, grants)
	seedReach(t, e.store)
	for _, tok := range []string{token, "abr_turn"} {
		for _, c := range []struct{ method, path, body string }{
			{"POST", "/api/v0/commands", `{"command":"make gate"}`},
			{"POST", "/api/v0/commands", `not json`},
			{"GET", "/api/v0/commands/c_0000000000000001", ""},
			{"POST", "/api/v0/commands/c_0000000000000001/stop", ""},
		} {
			code, out := callAs(t, e, tok, c.method, c.path, c.body)
			if code != http.StatusGone || !strings.Contains(out, "run_command") || !strings.Contains(out, "/api/v0/turns with command") ||
				!strings.Contains(out, "/api/v0/turns/{id}/stop") {
				t.Errorf("%s %s as %s: %d %s, want 410 naming run_command and the call", c.method, c.path, tok, code, out)
			}
		}
	}
}
