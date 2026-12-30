package api

import (
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/models"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/run"
)

// Every operation of the client API names its level, one of the five, in
// x-agentbus-level (DESIGN_policy.md, section 4); the transports say
// their calls are each decided by their own; the runner protocol names none.
func TestEveryOperationNamesItsLevel(t *testing.T) {
	t.Parallel()
	words := map[string]bool{}
	for _, l := range policy.Levels() {
		words[l.String()] = true
	}
	perCall := []string{"mcp", "startMachineAction", "integrationGet", "integrationPost", "integrationGitGet", "integrationGitPost", "addAutomation"}
	want := map[string]string{"listSecrets": "permissions", "listKeys": "permissions", "createIntegration": "permissions",
		"startTurn": "write", "discardWorkspace": "delete", "closeWorkspace": "delete", "listModels": "read", "openapi": "read"}
	n := 0
	for path, item := range loadSpec(t).Paths.Map() {
		for method, op := range item.Operations() {
			n++
			l, _ := op.Extensions["x-agentbus-level"].(string)
			if !words[l] {
				t.Errorf("%s %s (%s) names level %q, want one of read, write, delete, send, permissions", method, path, op.OperationID, l)
			}
			if w, ok := want[op.OperationID]; ok && l != w {
				t.Errorf("%s is at %s, want %s", op.OperationID, l, w)
			}
			pc, _ := op.Extensions["x-agentbus-level-per-call"].(bool)
			if pc != slices.Contains(perCall, op.OperationID) {
				t.Errorf("%s: x-agentbus-level-per-call is %v", op.OperationID, pc)
			}
			if pc && l != "read" {
				t.Errorf("%s carries calls of their own and is at %s, want read", op.OperationID, l)
			}
		}
	}
	if n == 0 {
		t.Fatal("no operations")
	}
	for path, item := range loadRunnerSpec(t).Paths.Map() {
		for method, op := range item.Operations() {
			if _, ok := op.Extensions["x-agentbus-level"]; ok {
				t.Errorf("runner protocol %s %s names a level: it takes no key", method, path)
			}
		}
	}
}

// A route with no level, or one at a level the vocabulary does not file its
// op under, fails the table's check, which New runs: the service does not
// start.
func TestTableRefusesARouteWithoutItsLevel(t *testing.T) {
	t.Parallel()
	if err := checkActions(routes, machineKinds); err != nil {
		t.Fatalf("today's table: %v", err)
	}
	read := route{method: "GET", path: "/x", op: "getVersion", level: policy.Read, in: inNone}
	for name, rt := range map[string]route{
		"no level":              {method: "GET", path: "/x", op: "getVersion"},
		"public, no level":      {method: "GET", path: "/x", op: "openapi", public: true},
		"permissions at write":  {method: "PUT", path: "/x", op: "createKey", level: policy.Write},
		"keys at read":          {method: "GET", path: "/x", op: "listKeys", level: policy.Read},
		"read at permissions":   {method: "GET", path: "/x", op: "getVersion", level: policy.Permissions},
		"an op of no rule":      {method: "GET", path: "/x", op: "x", level: policy.Read},
		"a transport at write":  {method: "POST", path: "/x", op: "startTurn", level: policy.Write, perCall: true},
		"runner, with a level":  {method: "POST", path: "/x", op: "x", self: true, level: policy.Write},
		"unknown level":         {method: "GET", path: "/x", op: "getVersion", level: policy.Permissions + 1},
		"unknown resource":      {method: "GET", path: "/x", op: "getVersion", level: policy.Read, in: inNone, res: "Secret"},
		"no in":                 {method: "GET", path: "/x", op: "getVersion", level: policy.Read},
		"a turn's, by no way":   {method: "GET", path: "/x/{id}", op: "getTurn", level: policy.Read, at: atTurn, in: inNone, res: "Session"},
		"a turn's, by the body": {method: "GET", path: "/x/{id}", op: "getTurn", level: policy.Read, at: atTurn, in: inBody, res: "Session"},
		"a session's, no place": {method: "GET", path: "/x", op: "getSession", level: policy.Read, in: inPath, res: "Session"},
		"a retired type":        {method: "GET", path: "/x", op: "getTurn", level: policy.Read, in: inNone, res: "Turn"},
		"another action's":      {method: "GET", path: "/x", op: "getVersion", action: "createKey", level: policy.Read, in: inNone},
	} {
		if checkActions([]route{read, rt}, machineKinds) == nil {
			t.Errorf("%s: the table's check passes it", name)
		}
	}
	if checkActions([]route{read}, []machineKind{{name: "folder.x", action: "checkFolder"}}) == nil {
		t.Errorf("a machine action's kind with no level passes the check")
	}
}

// The secrets' list is at permissions (0.7.3): a Copy turn gets
// 403, as for a secret's set and remove; before, its class was read and any
// turn token read it (200). A Direct turn and an API key still read it.
func TestSecretsListRefusesAWalledTurn(t *testing.T) {
	t.Parallel()
	grants := map[string]run.Grant{
		"abr_copy":   {Session: "s_asker", Turn: "t_copy", Root: "s_asker"},
		"abr_direct": {Session: "s_d", Turn: "t_direct", Root: "s_d", InFolder: true},
	}
	e, _ := rulesEnv(t, grants)
	seedReach(t, e.store)
	e.api.cfg.Secrets = &credentials.Files{Dir: filepath.Join(t.TempDir(), "secrets")}
	for _, tok := range []string{"abr_copy"} {
		if code, out := callAs(t, e, tok, "GET", "/api/v0/secrets", ""); code != http.StatusForbidden || !strings.Contains(out, "forbid permissions") || !strings.Contains(out, `"action":"listSecrets"`) {
			t.Errorf("%s GET /api/v0/secrets: %d %s, want 403 naming its mode's forbid", tok, code, out)
		}
	}
	for _, tok := range []string{"abr_direct", token} {
		if code, out := callAs(t, e, tok, "GET", "/api/v0/secrets", ""); code != http.StatusOK {
			t.Errorf("GET /api/v0/secrets with a Direct turn's token or an API key: %d %s, want 200", code, out)
		}
	}
}

// The vendor call of a models list is refreshModels, at level write: a caller
// whose grant holds no run class gets what is kept and makes no call, even
// with refresh=true.
func TestModelsListWithoutWriteMakesNoCall(t *testing.T) {
	t.Parallel()
	c := &models.Cache{}
	calls := 0
	fetch := func() ([]models.Model, error) { calls++; return []models.Model{{ID: "m1"}}, nil }
	if l := (fetchAs{refresh: true, never: true}).get(c, "k", models.FromAPI, fetch); calls != 0 || len(l.Models) != 0 || l.Error != "" {
		t.Errorf("a cold list without write: %d calls, %+v; want no call and no models", calls, l)
	}
	(fetchAs{}).get(c, "k", models.FromAPI, fetch)
	if l := (fetchAs{refresh: true, never: true}).get(c, "k", models.FromAPI, fetch); calls != 1 || len(l.Models) != 1 || l.FetchedAt == nil {
		t.Errorf("a kept list without write: %d calls, %+v; want the kept list and no second call", calls, l)
	}
	if l, _ := policy.ActionLevel(refreshModels); l != policy.Write {
		t.Errorf("refreshModels is at %s, want write", l)
	}
}
