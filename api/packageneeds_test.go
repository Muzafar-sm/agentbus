package api

// An agent package's needs: the lines its role needs, on the key of an agent
// made from it, and shown before one is made.

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/staysup/agentbus/packages"
)

// servePackage has e serve one agent package, test_role, at version, with
// needs (a JSON value, or "" for none).
func servePackage(t *testing.T, e *env, version, needs string) {
	t.Helper()
	if needs != "" {
		needs = `"needs":` + needs + `,`
	}
	set, err := packages.Load(fstest.MapFS{"agents/test_role.yaml": {Data: []byte(`{"package":"test_role","kind":"agent","version":` + version +
		`,"title":"Role","description":"Role.",` + needs + `"spec":{"name":"Role","harness":"claude","access":"subscription","mode":"direct"}}`)}}, packages.SourceBuiltin)
	if err != nil {
		t.Fatal(err)
	}
	e.api.cfg.Packages = set
}

// linesOf is the policy ag's own key holds, as the API answers it, with the
// key's version.
func linesOf(t *testing.T, e *env, ag SavedAgent) string {
	t.Helper()
	code, raw := with(t, e, token, "GET", "/api/v0/keys/"+ag.KeyID, "")
	var k struct {
		Policy  json.RawMessage `json:"policy"`
		Version json.Number     `json:"version"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &k) != nil {
		t.Fatalf("the agent's key: %d %s", code, raw)
	}
	return string(k.Policy) + " v" + k.Version.String()
}

const roleNeeds = `{"policy":{"allow":[{"action":"read"},{"action":"startTurn","on":"Agent::Nobody"}]}}`

// An agent made from a package gets the package's lines on its key, and its
// turns are held to them; a body's policy takes their place whole; a package
// that lists none leaves a copy agent what a create with no package does.
func TestAgentFromPackageGetsItsLines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	servePackage(t, e, "1", roleNeeds)
	from := func(name, more string) SavedAgent {
		t.Helper()
		return saveAgent(t, e, "POST", "/api/v0/agents", `{"from":{"package":"test_role"},"name":"`+name+`"`+more+`}`)
	}
	role := from("Role", "")
	if got := linesOf(t, e, role); got != `{"allow":[{"action":"read"},{"action":"startTurn","on":"Agent::Nobody"}]} v1` {
		t.Errorf("the package's lines: %s", got)
	}
	if len(role.Warnings) != 1 || !strings.Contains(role.Warnings[0], `no agent is named "Nobody" yet`) {
		t.Errorf("warnings %q", role.Warnings)
	}
	turn := startTurnOf(t, e, e.newSession(t, t.TempDir(), false), role.ID)
	if code, raw := with(t, e, "tok_"+turn, "GET", "/api/v0/agents", ""); code != http.StatusOK {
		t.Errorf("its turn reads: %d %s", code, raw)
	}
	if code, raw := with(t, e, "tok_"+turn, "POST", "/api/v0/sessions", `{}`); code != http.StatusForbidden || !strings.Contains(raw, role.KeyID+": no allow matches") {
		t.Errorf("its turn makes a session: %d %s, want 403 by its own key", code, raw)
	}

	for more, want := range map[string]string{
		`,"policy":{"forbid":[{"action":"send"}]}`: `{"forbid":[{"action":"send"}]} v1`, // never joined
		`,"policy":{}`: `{} v1`,
	} {
		ag := from("Own", more)
		if got := linesOf(t, e, ag); got != want {
			t.Errorf("made with %s: %s, want %s", more, got, want)
		}
		with(t, e, token, "DELETE", "/api/v0/agents/"+string(ag.ID), "")
	}
	if code, raw := with(t, e, token, "POST", "/api/v0/agents", `{"from":{"package":"test_role"},"name":"Null","policy":null}`); code != http.StatusBadRequest || !strings.Contains(raw, "policy: must be an object") {
		t.Errorf("policy null: %d %s, want 400", code, raw)
	}

	servePackage(t, e, "2", "")
	// A package that lists none makes a direct agent's key, with no line of
	// its own (Copy, which added two, is retired).
	if got := linesOf(t, e, from("None", "")); got != `{} v1` {
		t.Errorf("a package that lists none: %s", got)
	}
}

// A maker whose key does not hold a line the package needs is refused, the
// line and the key named, and nothing is made. With lines it holds it may.
func TestAPackagesLinesAreHeldToTheMaker(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	servePackage(t, e, "1", `{"policy":{"allow":[{"action":"read"},{"action":"send"}]}}`)
	maker := keyWith(t, e, token, "maker", `"policy":{"allow":[{"action":"createAgent"},{"action":"read"}]}`)
	before := len(e.api.cfg.Agents.List())
	code, raw := with(t, e, maker.Key, "POST", "/api/v0/agents", `{"from":{"package":"test_role"}}`)
	if code != http.StatusForbidden || !strings.Contains(raw, "allow[1]: "+maker.ID+" does not cover send") {
		t.Fatalf("a line its maker lacks: %d %s, want 403 naming it", code, raw)
	}
	if list := e.api.cfg.Agents.List(); len(list) != before {
		t.Fatalf("an agent was made: %+v", list)
	}
	if code, raw := with(t, e, maker.Key, "POST", "/api/v0/agents", `{"from":{"package":"test_role"},"policy":{"allow":[{"action":"read"}]}}`); code != http.StatusCreated {
		t.Fatalf("with lines it holds: %d %s", code, raw)
	}
}

// A new version of a package changes no key: agents made from an older one, or
// from it when it listed no lines, keep theirs (P28). A new agent gets the new.
func TestANewPackageVersionChangesNoKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	from := func(name string) SavedAgent {
		t.Helper()
		return saveAgent(t, e, "POST", "/api/v0/agents", `{"from":{"package":"test_role"},"name":"`+name+`"}`)
	}
	servePackage(t, e, "1", "")
	first := from("First")
	servePackage(t, e, "2", roleNeeds)
	second := from("Second")
	servePackage(t, e, "3", `{"policy":{"allow":[]}}`)
	third := from("Third")
	// An edit of an agent's fields leaves its key as it is too.
	saveAgent(t, e, "PUT", "/api/v0/agents/"+string(first.ID), `{"name":"First","harness":"claude","access":"subscription","model":"opus"}`)
	for _, c := range []struct {
		ag   SavedAgent
		want string
	}{{first, `{} v1`}, {second, `{"allow":[{"action":"read"},{"action":"startTurn","on":"Agent::Nobody"}]} v1`}, {third, `{"allow":[]} v1`}} {
		if got := linesOf(t, e, c.ag); got != c.want {
			t.Errorf("%s: %s, want %s", c.ag.Name, got, c.want)
		}
	}
}

// The list and the read show a package's lines before anything is made, and
// the check warns of a name it does not know and refuses a dependency.
func TestPackagesShowTheirLines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	servePackage(t, e, "1", roleNeeds)
	for _, path := range []string{"/api/v0/packages", "/api/v0/packages?kind=agent", "/api/v0/packages/agent/test_role"} {
		if code, raw := with(t, e, token, "GET", path, ""); code != http.StatusOK || !strings.Contains(raw, `"needs":`+roleNeeds) {
			t.Errorf("%s: %d %s, want its lines", path, code, raw)
		}
	}
	servePackage(t, e, "2", "")
	if _, raw := with(t, e, token, "GET", "/api/v0/packages", ""); strings.Contains(raw, "needs") {
		t.Errorf("a package with none: %s", raw)
	}
	check := func(needs string) (c PackageChecked) {
		t.Helper()
		code, raw := with(t, e, token, "POST", "/api/v0/packages/check", `{"package":"x","kind":"agent","version":1,"title":"X","description":"X.","needs":`+needs+
			`,"spec":{"name":"X","harness":"claude","access":"subscription","mode":"direct"}}`)
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &c) != nil {
			t.Fatalf("check: %d %s", code, raw)
		}
		return c
	}
	if c := check(`{"policy":{"allow":[{"action":"launchRocket"}]}}`); !c.Valid || len(c.Warnings) != 1 || !strings.HasPrefix(c.Warnings[0], "needs.policy.allow[0].action: ") {
		t.Errorf("an unknown action: %+v, want it kept, with a warning", c)
	}
	if c := check(`{"harness":"claude"}`); c.Valid || c.Field != "needs.harness" {
		t.Errorf("a dependency: %+v, want it refused", c)
	}
}
