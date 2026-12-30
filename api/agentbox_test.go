package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

// box is kept by an edit that leaves it out and taken back by an empty one. The
// reply says when it will not give a turn with no box: the agent works in a copy,
// or its key has lost the line.
func TestAnAgentsBox(t *testing.T) {
	e := newJobsEnv(t)
	withAgents(t, e)
	const start = `{"name":"Lead","harness":"claude","access":"subscription"`
	send := func(method, path, rest string, code int, box, warns string) SavedAgent {
		t.Helper()
		resp, raw := do(t, e.req(t, method, path, strings.NewReader(start+rest+`}`)))
		var got SavedAgent
		if resp.StatusCode != code || json.Unmarshal([]byte(raw), &got) != nil {
			t.Fatalf("%s %s: %d %s", method, rest, resp.StatusCode, raw)
		}
		if said := strings.Join(got.Warnings, "; "); got.Box != box || (warns == "") != (said == "") || !strings.Contains(said, warns) {
			t.Errorf("%s %s: box %q, warnings %q; want %q, %q", method, rest, got.Box, said, box, warns)
		}
		return got
	}
	const agents = "/api/v0/agents"
	made := send("POST", agents, `,"mode":"direct","box":"none"`, http.StatusCreated, "none", "")
	path := agents + "/" + string(made.ID)
	send("PUT", path, ``, http.StatusOK, "none", "")
	// One saved in Copy mode, by a release before 0.7.7, is edited like any.
	e.copyAgent(t, made.ID)
	send("PUT", path, `,"mode":"copy"`, http.StatusOK, "none", "")
	send("PUT", path, `,"box":""`, http.StatusOK, "", "")
	if resp, _ := do(t, e.req(t, "DELETE", path, nil)); resp.StatusCode != http.StatusNoContent {
		t.Fatalf("remove: %d", resp.StatusCode)
	}
	send("POST", agents, `,"mode":"direct","box":"none","policy":{"forbid":[{"action":"permissions"}]}`, http.StatusCreated, "none", "forbid permissions")
}
