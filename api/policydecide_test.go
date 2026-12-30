package api

// Policies decide, for keys and turns together, through policy.Decide alone
// (DESIGN_policy.md, sections 3 to 9), at the API.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// keyWith makes a key named name, with bearer maker and the body's policy
// fields (a JSON object's inner fields, or ""), and answers it.
func keyWith(t *testing.T, e *env, maker, name, fields string) MadeKey {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q}`, name)
	if fields != "" {
		body = fmt.Sprintf(`{"name":%q,%s}`, name, fields)
	}
	code, raw := with(t, e, maker, "POST", "/api/v0/keys", body)
	var m MadeKey
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &m) != nil || m.Key == "" {
		t.Fatalf("make key %q: %d %s", name, code, raw)
	}
	return m
}

// refusals are the action.refused events of e's record.
func refusals(t *testing.T, e *env) []event.Event {
	t.Helper()
	var out []event.Event
	for _, ev := range eventsOf(t, e) {
		if ev.Kind == event.ActionRefused {
			out = append(out, ev)
		}
	}
	return out
}

// refusedAs says e's record holds action.refused of action on resource, by
// key, whose rule holds rule.
func refusedAs(t *testing.T, e *env, action, resource, key, rule string) bool {
	t.Helper()
	for _, ev := range refusals(t, e) {
		if ev.Action == action && ev.Resource == resource && ev.By != nil && ev.By.KeyID == key && strings.Contains(ev.Rule, rule) {
			return true
		}
	}
	return false
}

// allow absent, allow [] and allow with lines are three things through the
// API: as sent, as answered, as read back and listed, and in what the key may
// do. A null allow is none of them.
func TestAllowHasThreeStatesOnTheAPI(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for name, c := range map[string]struct {
		fields, policy string
		reads, makes   int
	}{
		"none sent": {"", `{}`, 200, 201},
		"absent":    {`"policy":{}`, `{}`, 200, 201},
		"empty":     {`"policy":{"allow":[]}`, `{"allow":[]}`, 403, 403},
		"lines":     {`"policy":{"allow":[{"action":"read"}]}`, `{"allow":[{"action":"read"}]}`, 200, 403},
	} {
		k := keyWith(t, e, token, name, c.fields)
		_, one := with(t, e, token, "GET", "/api/v0/keys/"+k.ID, "")
		_, me := with(t, e, k.Key, "GET", "/api/v0/keys/me", "")
		_, all := with(t, e, token, "GET", "/api/v0/keys", "")
		if b := string(mustJSON(t, k.Policy)); b != c.policy {
			t.Errorf("%s: the reply holds %s, want %s", name, b, c.policy)
		}
		for where, raw := range map[string]string{"GET the key": one, "GET me": me} {
			var v map[string]json.RawMessage
			if json.Unmarshal([]byte(raw), &v) != nil || string(v["policy"]) != c.policy {
				t.Errorf("%s: %s says %s, want policy %s", name, where, raw, c.policy)
			}
		}
		if !strings.Contains(all, `"id":"`+k.ID+`"`) {
			t.Errorf("%s is not listed", name)
		}
		if code, raw := with(t, e, k.Key, "GET", "/api/v0/version", ""); code != c.reads {
			t.Errorf("%s reads: %d %s, want %d", name, code, raw, c.reads)
		}
		if code, raw := with(t, e, k.Key, "POST", "/api/v0/keys", `{"name":"below `+name+`"}`); code != c.makes {
			t.Errorf("%s makes a key: %d %s, want %d", name, code, raw, c.makes)
		}
	}
	for _, policy := range []string{`{"allow":null}`, `null`, `[]`, `{"allow":[{"action":"read","on":""}]}`} {
		if code, raw := with(t, e, token, "POST", "/api/v0/keys", `{"name":"bad","policy":`+policy+`}`); code != http.StatusBadRequest || !strings.Contains(raw, "policy") {
			t.Errorf("policy %s: %d %s, want 400", policy, code, raw)
		}
	}
}

// A refusal has one shape, and one event says the same: the action, the
// object, the line with its key, whose act it was, and the chain, the acting
// key first.
func TestTheRefusalsShape(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	mid := keyWith(t, e, token, "mid", `"policy":{"forbid":[{"action":"startTurn","on":"Agent::Poster"}]}`)
	low := keyWith(t, e, mid.Key, "low", "")
	saveAgentBody(t, e, `{"name":"Poster","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	drafter := saveWorker(t, e, `{"name":"Drafter","harness":"claude","access":"subscription","mode":"direct"}`).ID
	sess := e.newSession(t, t.TempDir(), false)
	root := low.Inherits[1]
	turn := startTurnAs(t, e, low.Key, sess, drafter)
	for _, c := range []struct {
		who, method, path, body string
		want                    Error
	}{
		{low.Key, "POST", "/api/v0/turns", `{"session":"` + e.newSession(t, t.TempDir(), false) + `","agent":"Poster","prompt":"x"}`,
			Error{Error: "The key low may not startTurn: " + mid.ID + " forbids it.", Action: "startTurn", On: "Agent::Poster",
				Rule: mid.ID + " forbid startTurn on Agent::Poster", Side: "asker", Chain: []string{low.ID, mid.ID, root}}},
		{"tok_" + turn, "POST", "/api/v0/keys", `{"name":"by a turn"}`,
			Error{Error: "Drafter may not createKey: " + agentKeyID(t, e, drafter) + " forbids it.", Action: "createKey", On: "Key::*",
				Rule: agentKeyID(t, e, drafter) + " forbid permissions", Side: "agent", Chain: []string{agentKeyID(t, e, drafter), root}}},
	} {
		before := len(refusals(t, e))
		code, raw := with(t, e, c.who, c.method, c.path, c.body)
		var got Error
		if code != http.StatusForbidden || json.Unmarshal([]byte(raw), &got) != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s %s: %d %s\nwant %+v", c.method, c.path, code, raw, c.want)
		}
		evs := refusals(t, e)
		if len(evs) != before+1 {
			t.Fatalf("%s %s wrote %d events, want one", c.method, c.path, len(evs)-before)
		}
		if ev := evs[len(evs)-1]; ev.Action != got.Action || ev.Resource != got.On || ev.Rule != got.Rule || ev.PolicySide != got.Side || !reflect.DeepEqual(ev.PolicyChain, got.Chain) {
			t.Errorf("the event says %+v, the answer %+v", ev, got)
		}
	}
}

// startTurn is decided on the agent, with the asker's key, in a session that
// goes on too, and on nothing else: a line on the session does not decide it.
// The turn's own acts are its agent's key's (TestTheAgentsKeyDecides).
func TestStartTurnIsDecidedOnTheAgent(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	writer := saveWorker(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct"}`).ID
	other := saveWorker(t, e, `{"name":"Other","harness":"claude","access":"subscription","mode":"direct"}`).ID
	mine, theirs := e.newSession(t, t.TempDir(), false), e.newSession(t, t.TempDir(), false)
	k := keyWith(t, e, token, "asks the writer", `"policy":{"allow":[{"action":"startTurn","on":"Agent::Writer"}],"forbid":[{"action":"startTurn","on":"Session::`+mine+`"}]}`)
	startTurnAs(t, e, k.Key, mine, writer)
	startTurnOf(t, e, theirs, other)
	ask := func(session, agent string) (int, string) {
		return with(t, e, k.Key, "POST", "/api/v0/turns", `{"session":"`+session+`"`+agent+`,"prompt":"more"}`)
	}
	if code, raw := ask(mine, ""); code != http.StatusAccepted {
		t.Errorf("a follow-up that names no agent, on the writer's session: %d %s", code, raw)
	}
	if code, raw := ask(theirs, ""); code != http.StatusForbidden || !strings.Contains(raw, `"on":"Agent::Other"`) {
		t.Errorf("a follow-up on another agent's session: %d %s", code, raw)
	}
}

// PATCH /api/v0/keys/{id}: the version it read, 409 with the one in force, 403
// for more than there is to give, a key.updated event with the lines, and the
// change at the key's next request.
func TestPatchAKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	mid := keyWith(t, e, token, "mid", "")
	low := keyWith(t, e, mid.Key, "low", "")
	patch := func(who, id, body string) (int, string) {
		t.Helper()
		return with(t, e, who, "PATCH", "/api/v0/keys/"+id, body)
	}
	code, raw := patch(token, mid.ID, `{"version":1,"policy":{"allow":[{"action":"read"},{"action":"permissions"},{"action":"startTurn","on":"Agent::Nobody"}]}}`)
	var v KeyView
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &v) != nil || v.Version != 2 || len(v.Warnings) != 1 || !strings.HasPrefix(v.Warnings[0], "allow[2].on: ") {
		t.Fatalf("the root narrows mid: %d %s", code, raw)
	}
	if code, raw := with(t, e, low.Key, "POST", "/api/v0/sessions", `{}`); code != http.StatusForbidden || !strings.Contains(raw, mid.ID+": no allow matches") {
		t.Errorf("the key below, at its next request: %d %s", code, raw)
	}
	code, raw = patch(token, mid.ID, `{"version":1,"policy":{}}`)
	var stale KeyStale
	if code != http.StatusConflict || json.Unmarshal([]byte(raw), &stale) != nil || stale.Version != 2 || stale.Error == "" {
		t.Errorf("a stale version: %d %s", code, raw)
	}
	for name, c := range map[string]struct {
		who, id, body, rule string
	}{
		"itself, wider":               {mid.Key, mid.ID, `{"version":2,"policy":{}}`, "a key only narrows itself"},
		"above, past the key between": {token, low.ID, `{"version":1,"policy":{"allow":[{"action":"write"}]}}`, mid.ID + " does not cover write"},
		"the root, by another":        {mid.Key, low.Inherits[1], `{"version":1,"policy":{}}`, "only the root key"},
		"one above, by one below":     {low.Key, mid.ID, `{"version":2,"policy":{}}`, "or a key above it"},
	} {
		if code, raw := patch(c.who, c.id, c.body); code != http.StatusForbidden || !strings.Contains(raw, c.rule) || !strings.Contains(raw, `"action":"updateKey"`) || !strings.Contains(raw, `"chain":[`) {
			t.Errorf("%s: %d %s, want 403 saying %q", name, code, raw, c.rule)
		}
	}
	if code, raw := patch(mid.Key, mid.ID, `{"version":2,"policy":{"allow":[{"action":"read"}]}}`); code != http.StatusOK {
		t.Errorf("mid narrows itself: %d %s", code, raw)
	}
	for _, body := range []string{`{}`, `{"version":3}`, `{"policy":{}}`, `{"version":3,"policy":null}`, `{"version":3,"policy":{"allow":null}}`} {
		if code, raw := patch(token, mid.ID, body); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", body, code, raw)
		}
	}
	if code, _ := patch(token, "key_00000000000000ff", `{"version":1,"policy":{}}`); code != http.StatusNotFound {
		t.Errorf("no such key: %d", code)
	}
	var versions []int
	for _, ev := range kindEvents(t, e, event.KeyUpdated) {
		if ev.KeyID != mid.ID || ev.By == nil || len(ev.KeyPolicy) == 0 {
			t.Errorf("key.updated: %+v", ev)
		}
		versions = append(versions, ev.KeyVersion)
	}
	if !reflect.DeepEqual(versions, []int{2, 3}) {
		t.Errorf("key.updated of versions %v, want 2 and 3", versions)
	}
	for _, ev := range kindEvents(t, e, event.KeyCreated) {
		if ev.KeyID == mid.ID && (ev.KeyPolicy != `{}` || ev.KeyVersion != 1) {
			t.Errorf("key.created: %+v", ev)
		}
	}
}

// Whoever makes a key hands down only what its keys cover; a line that names
// something that does not exist yet is kept with a warning, and matches once
// it does. The warning says nothing of what the maker may not read.
func TestMakingAKeyIsCovered(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	maker := keyWith(t, e, token, "maker", `"policy":{"allow":[{"action":"createKey"},{"action":"startTurn","on":"Agent::dev-*"}]}`)
	code, raw := with(t, e, maker.Key, "POST", "/api/v0/keys", `{"name":"wide","policy":{"allow":[{"action":"startTurn"}]}}`)
	if code != http.StatusForbidden || !strings.Contains(raw, "allow[0]: "+maker.ID+" does not cover startTurn") {
		t.Fatalf("more than the maker has: %d %s", code, raw)
	}
	if !refusedAs(t, e, "createKey", "Key::wide", maker.ID, "does not cover") {
		t.Errorf("no action.refused: %+v", refusals(t, e))
	}
	k := keyWith(t, e, token, "waits", `"policy":{"allow":[{"action":"startTurn","on":"Agent::dev-a"},{"action":"launchRocket"}]}`)
	if len(k.Warnings) != 2 {
		t.Fatalf("the warnings: %q, want the agent and the action", k.Warnings)
	}
	quiet := keyWith(t, e, maker.Key, "quiet", `"policy":{"allow":[{"action":"startTurn","on":"Agent::dev-a"}]}`)
	if len(quiet.Warnings) != 0 {
		t.Errorf("a maker that reads no agent is told of one: %q", quiet.Warnings)
	}
	sess := e.newSession(t, t.TempDir(), false)
	// Refused, it leaves the session no agent: the next first turn names one.
	if code, raw := with(t, e, k.Key, "POST", "/api/v0/turns", `{"session":"`+sess+`","agent":"claude","prompt":"x"}`); code != http.StatusForbidden {
		t.Errorf("before the agent exists: %d %s", code, raw)
	}
	id := saveWorker(t, e, `{"name":"dev-a","harness":"claude","access":"subscription","mode":"direct"}`).ID
	startTurnAs(t, e, k.Key, sess, id)
	// createKey is decided on the name too.
	named := keyWith(t, e, token, "names", `"policy":{"allow":[{"action":"createKey","on":"Key::ci-*"}]}`)
	keyWith(t, e, named.Key, "ci-1", "")
	if code, raw := with(t, e, named.Key, "POST", "/api/v0/keys", `{"name":"other"}`); code != http.StatusForbidden || !strings.Contains(raw, `"on":"Key::other"`) {
		t.Errorf("another name: %d %s", code, raw)
	}
}

// Lists leave out what may not be read: keys, by id and by name, and agents.
// GET /api/v0/keys/me answers whatever the policy; made shows what a revoke
// would end.
func TestReadingKeysAndAgents(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	saveWorker(t, e, `{"name":"Seen","harness":"claude","access":"subscription","mode":"direct"}`)
	saveWorker(t, e, `{"name":"Hidden","harness":"claude","access":"subscription","mode":"direct"}`)
	a := keyWith(t, e, token, "a", "")
	b := keyWith(t, e, a.Key, "b", "")
	k := keyWith(t, e, token, "k", `"policy":{"allow":[{"action":"listKeys"},{"action":"getKey","on":"Key::a"},{"action":"listAgents"}],"forbid":[{"action":"read","on":"Agent::Hidden"}]}`)
	_, keys := with(t, e, k.Key, "GET", "/api/v0/keys", "")
	if !strings.Contains(keys, `"id":"`+a.ID+`"`) || strings.Contains(keys, `"id":"`+b.ID+`"`) {
		t.Errorf("the keys listed: %s, want a alone", keys)
	}
	_, ags := with(t, e, k.Key, "GET", "/api/v0/agents", "")
	if !strings.Contains(ags, "Seen") || strings.Contains(ags, "Hidden") {
		t.Errorf("the agents listed: %s, want Seen alone", ags)
	}
	if code, raw := with(t, e, k.Key, "GET", "/api/v0/keys/"+a.ID, ""); code != http.StatusOK {
		t.Errorf("a by its name: %d %s", code, raw)
	}
	if code, raw := with(t, e, k.Key, "GET", "/api/v0/keys/"+b.ID, ""); code != http.StatusForbidden {
		t.Errorf("b: %d %s", code, raw)
	}
	none := keyWith(t, e, a.Key, "none", `"policy":{"allow":[]}`)
	code, raw := with(t, e, none.Key, "GET", "/api/v0/keys/me", "")
	var me KeyView
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &me) != nil || me.ID != none.ID || len(me.Inherits) != 2 || me.Inherits[0] != a.ID {
		t.Errorf("a key of no lines reads itself: %d %s", code, raw)
	}
	if code, _ := with(t, e, none.Key, "GET", "/api/v0/keys/"+none.ID, ""); code != http.StatusForbidden {
		t.Errorf("by its id, as any key: %d", code)
	}
	code, raw = with(t, e, token, "GET", "/api/v0/keys/"+a.ID+"/made", "")
	var made KeyMade
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &made) != nil || len(made.Ends.Keys) != 2 || made.Ends.Keys[0].ID != b.ID && made.Ends.Keys[1].ID != b.ID {
		t.Errorf("what a made: %d %s", code, raw)
	}
	for _, r := range []string{keys, raw} {
		if strings.Contains(r, "abp_") || strings.Contains(r, "hash") {
			t.Errorf("a read holds a value or a hash: %s", r)
		}
	}
}

// Every route is decided: a key that allows nothing gets a policy's 403 on
// each route of the table, by the action the route is decided as, but the one
// that is always allowed. So no route is left open by an omission. The end of
// a sign-in passes the door for the sign-in's own end, and its handler decides
// any other caller as the rest.
func TestEveryRouteIsDecided(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	none := keyWith(t, x.env, token, "none", `"policy":{"allow":[]}`)
	n := 0
	for _, rt := range routes {
		if rt.public || rt.self {
			continue
		}
		n++
		id := "x"
		switch rt.in {
		case inPath:
			id = x.s1
		case inTurn:
			id = x.t1
		case inWorkspace:
			id = x.ws1
		}
		code, raw := with(t, x.env, none.Key, rt.method, pathOf(rt, id), "")
		if rt.always && rt.op != "endSignIn" {
			if rt.op != "getOwnKey" || code != http.StatusOK {
				t.Errorf("%s %s is always allowed: %d %s", rt.method, rt.path, code, raw)
			}
			continue
		}
		var got Error
		if code != http.StatusForbidden || json.Unmarshal([]byte(raw), &got) != nil || got.Action != rt.asks() || got.Rule != none.ID+": no allow matches" {
			t.Errorf("%s %s (%s, %s): %d %s, want it refused by the policy", rt.method, rt.path, rt.op, rt.level, code, raw)
		}
	}
	if n < 60 {
		t.Fatalf("only %d routes: the table changed under this test", n)
	}
}

// A turn acts with its agent's key, whoever asked. The narrow key may start Lead
// alone: Lead's turn then lists keys, which that key may not. The root may do
// everything: a turn of Reader, whose key was made with read alone, lists none.
// The refusal names Reader's key and never the asker's.
func TestTheAgentsKeyDecides(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	lead := saveAgentBody(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	reader := saveAgentBody(t, e, `{"name":"Reader","harness":"claude","access":"subscription","mode":"direct","box":"none","policy":{"allow":[{"action":"read"}]}}`)
	narrow := keyWith(t, e, token, "narrow", `"policy":{"allow":[{"action":"startTurn","on":"Agent::Lead"}]}`)
	sess := func() string { return e.newSession(t, t.TempDir(), false) }

	if code, raw := with(t, e, narrow.Key, "POST", "/api/v0/turns", `{"session":"`+sess()+`","agent":"Reader","prompt":"x"}`); code != http.StatusForbidden || !strings.Contains(raw, narrow.ID+": no allow matches") {
		t.Errorf("the narrow key starts Reader: %d %s, want 403", code, raw)
	}
	byNarrow, byRoot := startTurnAs(t, e, narrow.Key, sess(), lead), startTurnOf(t, e, sess(), reader)
	if code, raw := with(t, e, "tok_"+byNarrow, "GET", "/api/v0/keys", ""); code != http.StatusOK {
		t.Errorf("Lead's turn, asked by the narrow key, lists keys: %d %s, want 200", code, raw)
	}
	if code, _ := with(t, e, narrow.Key, "GET", "/api/v0/keys", ""); code != http.StatusForbidden {
		t.Errorf("the narrow key itself lists keys: %d, want 403", code)
	}
	own := agentKeyID(t, e, reader)
	if code, raw := with(t, e, "tok_"+byRoot, "GET", "/api/v0/keys", ""); code != http.StatusForbidden || !strings.Contains(raw, own+": no allow matches") {
		t.Errorf("Reader's turn, asked by the root, lists keys: %d %s, want 403 naming %s", code, raw, own)
	}
	if code, raw := with(t, e, "tok_"+byRoot, "GET", "/api/v0/keys/me", ""); code != http.StatusOK || !strings.Contains(raw, `"id":"`+own+`"`) {
		t.Errorf("Reader's turn reads its key: %d %s, want %s", code, raw, own)
	}
	// The record names who asked, beside the key the turn acts with.
	for turn, want := range map[string][2]string{byNarrow: {narrow.ID, agentKeyID(t, e, lead)}} {
		j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
		if err != nil || j.Links.KeyID != want[0] || j.Spec.AgentKey != want[1] {
			t.Errorf("the job of %s: asked by %s, acts with %s (%v), want %v", turn, j.Links.KeyID, j.Spec.AgentKey, err, want)
		}
	}
}

// An agent's key takes its lines in the call that makes the agent, held to the
// caller's key as POST /api/v0/keys holds a key: more than the caller has is
// refused with the same 403, a line on what does not exist is kept with a
// warning, a shape that cannot be read is refused, and so is limits or budget.
func TestAnAgentIsMadeWithItsLines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	maker := keyWith(t, e, token, "maker", `"policy":{"allow":[{"action":"createAgent"},{"action":"read"}]}`)
	post := func(who, policy string) (int, string) {
		t.Helper()
		return with(t, e, who, "POST", "/api/v0/agents", `{"name":"New","harness":"claude","access":"subscription","mode":"direct","policy":`+policy+`}`)
	}
	before := len(e.api.cfg.Agents.List())
	if code, raw := post(maker.Key, `{"allow":[{"action":"write"}]}`); code != http.StatusForbidden || !strings.Contains(raw, "allow[0]: "+maker.ID+" does not cover write") || !strings.Contains(raw, `"action":"createAgent"`) {
		t.Errorf("wider than its maker: %d %s", code, raw)
	}
	for policy, field := range map[string]string{`{"allow":null}`: "policy.allow", `null`: "policy", `{"allow":[{"action":"read","on":""}]}`: "policy.allow[0].on",
		`{"limits":{"turn_minutes":9}}`: "policy.limits", `{"budget":{"limit_usd":5,"per":"month"}}`: "policy.budget"} {
		if code, raw := post(token, policy); code != http.StatusBadRequest || !strings.Contains(raw, field) {
			t.Errorf("policy %s: %d %s, want 400 naming %s", policy, code, raw, field)
		}
		if code, raw := with(t, e, token, "POST", "/api/v0/keys", `{"name":"x","policy":`+policy+`}`); code != http.StatusBadRequest || !strings.Contains(raw, field) {
			t.Errorf("a key of policy %s: %d %s, want 400 naming %s", policy, code, raw, field)
		}
	}
	if n := len(e.api.cfg.Agents.List()); n != before {
		t.Fatalf("%d agents after the refusals, want %d", n, before)
	}
	code, raw := post(maker.Key, `{"allow":[{"action":"read","on":"Agent::Nobody"}]}`)
	var a SavedAgent
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &a) != nil || len(a.Warnings) != 1 || !strings.HasPrefix(a.Warnings[0], "allow[0].on: ") {
		t.Fatalf("a line on an agent that is not there: %d %s, want 201 and a warning", code, raw)
	}
	_, raw = with(t, e, token, "GET", "/api/v0/keys/"+a.KeyID, "")
	var k KeyView
	if json.Unmarshal([]byte(raw), &k) != nil || k.MadeBy != maker.ID || k.Agent != a.ID || string(mustJSON(t, k.Policy)) != `{"allow":[{"action":"read","on":"Agent::Nobody"}]}` {
		t.Errorf("the agent's key: %s", raw)
	}
	for _, ev := range kindEvents(t, e, event.KeyCreated) {
		if ev.KeyID == a.KeyID && (ev.KeyPolicy != string(mustJSON(t, k.Policy)) || ev.KeyVersion != 1 || ev.AgentID != a.ID) {
			t.Errorf("its key.created: %+v", ev)
		}
	}
}

// A running turn keeps the lines it started with, at the door: a narrowing of
// its agent's key and the end of it change nothing for it, and the agent's next
// turn has the new lines, or none. What it would make is refused in one wording
// that names the ended key, for a key, an agent and a turn alike.
func TestARunningTurnKeepsItsLines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	lead := saveAgentBody(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	own := agentKeyID(t, e, lead)
	sess := e.newSession(t, t.TempDir(), false)
	turn := startTurnOf(t, e, sess, lead)
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.q.Machine(queue.DefaultTeam, j.Spec.Machine)
	if err != nil {
		t.Fatal(err)
	}
	pinTurn(t, e, r, turn)
	lists := func(turn string) int {
		code, _ := with(t, e, "tok_"+turn, "GET", "/api/v0/keys", "")
		return code
	}
	if code, raw := with(t, e, token, "PATCH", "/api/v0/keys/"+own, `{"version":1,"policy":{"allow":[{"action":"read"}]}}`); code != http.StatusOK {
		t.Fatalf("narrow: %d %s", code, raw)
	}
	next := startTurnOf(t, e, e.newSession(t, t.TempDir(), false), lead)
	if a, b := lists(turn), lists(next); a != http.StatusOK || b != http.StatusForbidden {
		t.Errorf("after the narrowing the running turn gets %d and the next %d, want 200 and 403", a, b)
	}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/keys/"+own, ""); code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", code, raw)
	}
	if a, b := lists(turn), lists(next); a != http.StatusOK || b != http.StatusUnauthorized {
		t.Errorf("after the revoke the running turn gets %d and the next %d, want 200 and 401", a, b)
	}
	said := map[string]bool{}
	for path, body := range map[string]string{
		"/api/v0/keys":   `{"name":"late"}`,
		"/api/v0/agents": `{"name":"Late","harness":"claude","access":"subscription","mode":"direct"}`,
		"/api/v0/turns":  `{"session":"` + sess + `","prompt":"more"}`,
	} {
		who := "tok_" + turn
		if path == "/api/v0/turns" {
			who = token // a turn asks through its tool; the wording is the same
		}
		code, raw := with(t, e, who, "POST", path, body)
		if code != http.StatusForbidden || !strings.Contains(raw, "the key "+own+" (agent "+string(lead)+") has ended") {
			t.Errorf("POST %s under the ended key: %d %s, want 403 naming %s", path, code, raw, own)
		}
		said[raw] = true
	}
	if len(said) != 1 {
		t.Errorf("the ended key is told in %d ways: %v", len(said), said)
	}
}

// pinTurn takes and starts turn's job on r, as a runner does.
func pinTurn(t *testing.T, e *env, r queue.Runner, turn string) {
	t.Helper()
	j, a, ok, err := e.q.Take(r.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || j.Turn != turn {
		t.Fatalf("take: %v %v, job of %s, want %s", ok, err, j.Turn, turn)
	}
	if _, _, err := e.q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
}

// A key made with allow read reads (200 on GET /api/v0/turns) and starts no
// turn (403 on POST /api/v0/turns, naming the rule). Under a maker without
// write, a key that allows write is refused there too: the chain caps it.
// Each refusal leaves action.refused with the rule, a refused read too: GET
// /api/v0/keys with the read key.
func TestReadKeyReadsAndStartsNoTurn(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, t.TempDir(), false)
	read := keyWith(t, e, token, "reader", `"policy":{"allow":[{"action":"read"}]}`)
	if code, raw := with(t, e, read.Key, "GET", "/api/v0/turns", ""); code != http.StatusOK {
		t.Fatalf("the read key lists turns: %d %s", code, raw)
	}
	turn := `{"session":"` + sess + `","agent":"claude","prompt":"hi"}`
	code, raw := with(t, e, read.Key, "POST", "/api/v0/turns", turn)
	if code != http.StatusForbidden || !strings.Contains(raw, read.ID+": no allow matches") {
		t.Fatalf("the read key starts a turn: %d %s", code, raw)
	}
	if !refusedAs(t, e, "startTurn", policy.Every(policy.Agent), read.ID, read.ID+": no allow matches") {
		t.Errorf("no action.refused for the turn: %+v", refusals(t, e))
	}
	if code, raw := with(t, e, read.Key, "GET", "/api/v0/keys", ""); code != http.StatusForbidden || !strings.Contains(raw, "listKeys") {
		t.Fatalf("the read key lists keys: %d %s", code, raw)
	}
	if !refusedAs(t, e, "listKeys", policy.Every(policy.KeyType), read.ID, read.ID+": no allow matches") {
		t.Errorf("no action.refused for the refused read: %+v", refusals(t, e))
	}
	// A key made below one without write keeps its maker's lines, and no
	// more: the chain caps it.
	maker := keyWith(t, e, token, "read maker", `"policy":{"allow":[{"action":"read"},{"action":"createKey"}]}`)
	writer := keyWith(t, e, maker.Key, "writer", "")
	code, raw = with(t, e, writer.Key, "POST", "/api/v0/turns", turn)
	if code != http.StatusForbidden || !strings.Contains(raw, maker.ID+": no allow matches") {
		t.Fatalf("a key under a maker without write starts a turn: %d %s", code, raw)
	}
	for _, ev := range refusals(t, e) {
		if strings.Contains(string(mustJSON(t, ev)), "abp_") {
			t.Errorf("a refusal holds a key's value: %+v", ev)
		}
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A key with forbid read on Session::s1 does not list s1, and lists the
// rest; reading s1 is refused and recorded.
func TestForbiddenSessionIsNotListed(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	dir := t.TempDir()
	s1 := e.newSession(t, dir, false)
	s2 := e.newSession(t, dir, false)
	k := keyWith(t, e, token, "not s1", `"policy":{"allow":[{"action":"read"}],"forbid":[{"action":"read","on":"Session::`+s1+`"}]}`)
	code, raw := with(t, e, k.Key, "GET", "/api/v0/sessions", "")
	if code != http.StatusOK || strings.Contains(raw, s1) || !strings.Contains(raw, s2) {
		t.Fatalf("the sessions with s1 forbidden: %d %s", code, raw)
	}
	if code, raw := with(t, e, token, "GET", "/api/v0/sessions", ""); code != http.StatusOK || !strings.Contains(raw, s1) {
		t.Fatalf("the root key's sessions: %d %s", code, raw)
	}
	if code, raw := with(t, e, k.Key, "GET", "/api/v0/sessions/"+s1, ""); code != http.StatusForbidden {
		t.Fatalf("reading s1: %d %s", code, raw)
	}
	if !refusedAs(t, e, "getSession", policy.Named("Session", s1), k.ID, "forbid read on Session::"+s1) {
		t.Errorf("no action.refused for reading s1: %+v", refusals(t, e))
	}
}

// agentKeyID is the id of agent's own key.
func agentKeyID(t *testing.T, e *env, agent ids.AgentID) string {
	t.Helper()
	a, err := e.api.cfg.Agents.Get(agent)
	if err != nil || a.KeyID == "" {
		t.Fatalf("agent %s: %+v %v", agent, a, err)
	}
	return a.KeyID
}

// saveAgentBody saves body as an agent with the root key and answers its id.
func saveAgentBody(t *testing.T, e *env, body string) ids.AgentID {
	t.Helper()
	code, raw := with(t, e, token, "POST", "/api/v0/agents", body)
	var a SavedAgent
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &a) != nil {
		t.Fatalf("save agent: %d %s", code, raw)
	}
	return a.ID
}

// jobTurnTokens has e's turn tokens give the grant each turn's job gives
// (jobs.TurnGrant), as control's do: tok_<turn> is that turn's token.
func jobTurnTokens(e *env) {
	e.api.cfg.RunnerTokens = func(tok string) (run.Grant, bool) {
		turn, ok := strings.CutPrefix(tok, "tok_")
		if !ok {
			return run.Grant{}, false
		}
		j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
		if err != nil {
			return run.Grant{}, false
		}
		return jobs.TurnGrant(j), true
	}
}

// startTurnOf starts a turn of agent in session with the root key and
// answers its id.
func startTurnOf(t *testing.T, e *env, session string, agent ids.AgentID) string {
	t.Helper()
	return startTurnAs(t, e, token, session, agent)
}

// startTurnAs is startTurnOf with bearer who.
func startTurnAs(t *testing.T, e *env, who, session string, agent ids.AgentID) string {
	t.Helper()
	code, raw := with(t, e, who, "POST", "/api/v0/turns", `{"session":"`+session+`","agent":"`+string(agent)+`","prompt":"hi"}`)
	var st Started
	if code != http.StatusAccepted || json.Unmarshal([]byte(raw), &st) != nil || st.Turn == "" {
		t.Fatalf("start a turn: %d %s", code, raw)
	}
	return st.Turn
}

// What a turn may do is its acting key's lines: one that forbids permissions makes
// no key, and one that forbids nothing makes one, as before 0.7.3 (principle 28).
func TestATurnMakesAKeyAsItsOwnMay(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	for name, want := range map[string]int{"held": http.StatusForbidden, "free": http.StatusCreated} {
		policy := ""
		if name == "held" {
			policy = `,"policy":{"forbid":[{"action":"permissions"}]}`
		}
		agent := saveAgentBody(t, e, `{"name":"`+name+`","harness":"claude","access":"subscription","mode":"direct"`+policy+`}`)
		turn := startTurnOf(t, e, e.newSession(t, t.TempDir(), false), agent)
		code, raw := with(t, e, "tok_"+turn, "POST", "/api/v0/keys", `{"name":"by `+name+`"}`)
		if code != want || want == http.StatusForbidden && !strings.Contains(raw, agentKeyID(t, e, agent)+" forbid permissions") {
			t.Errorf("a turn of %s makes a key: %d %s, want %d", name, code, raw, want)
		}
	}
}

// An organiser key creates an agent, and gets 403 on POST /api/v0/keys: it
// sets work up without handing out power.
func TestOrganiserCreatesAnAgentAndMakesNoKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	org := keyWith(t, e, token, "organiser", `"policy":{"forbid":[{"action":"permissions","except":["createAgent","updateAgent","removeAgent"]}]}`)
	if code, raw := with(t, e, org.Key, "POST", "/api/v0/agents", `{"name":"Drafter","harness":"claude","access":"subscription","mode":"direct"}`); code != http.StatusCreated {
		t.Fatalf("the organiser creates an agent: %d %s", code, raw)
	}
	code, raw := with(t, e, org.Key, "POST", "/api/v0/keys", `{"name":"more"}`)
	if code != http.StatusForbidden || !strings.Contains(raw, org.ID+" forbid permissions except createAgent, updateAgent, removeAgent") {
		t.Fatalf("the organiser makes a key: %d %s", code, raw)
	}
}

// A key kept from before 0.7.3 holds no lines that can be read: every request
// with it is refused, and the record says why. The upgrade program gives it
// its lines; the code guesses none.
func TestKeyFromBeforeIsRefused(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	// As the queue reads such a key (queue.SpecOfColumn): no rules.
	m := e.api.cfg.Keys.(*memKeys)
	m.mu.Lock()
	m.keys["key_00000000000000ab"] = &memKey{k: queue.Key{ID: "key_00000000000000ab", Name: "old"}, hash: HashOf("abp_old")}
	m.mu.Unlock()
	code, raw := with(t, e, "abp_old", "GET", "/api/v0/turns", "")
	if code != http.StatusForbidden || !strings.Contains(raw, "key_00000000000000ab holds no policy") {
		t.Fatalf("a key from before reads: %d %s", code, raw)
	}
	if !refusedAs(t, e, "listTurns", policy.Every(policy.Session), "key_00000000000000ab", "holds no policy that can be read") {
		t.Errorf("no action.refused for the old key: %+v", refusals(t, e))
	}
}

// Agent names may not hold *: a line reads it as a pattern, so such a name
// could not be named alone. A policy in a key's request is read as a
// tree: an empty on is refused, never read as any resource.
func TestPatternsStayPatterns(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	if code, raw := with(t, e, token, "POST", "/api/v0/agents", `{"name":"Rev*","harness":"claude","access":"subscription","mode":"direct"}`); code != http.StatusBadRequest || !strings.Contains(raw, "*") {
		t.Errorf("an agent named with *: %d %s", code, raw)
	}
	if code, raw := with(t, e, token, "POST", "/api/v0/keys", `{"name":"wide","policy":{"allow":[{"action":"read","on":""}]}}`); code != http.StatusBadRequest || !strings.Contains(raw, "allow[0].on") {
		t.Errorf("a key whose allow has an empty on: %d %s", code, raw)
	}
	id := saveWorker(t, e, `{"name":"Plain","harness":"claude","access":"subscription","mode":"direct"}`).ID
	if code, raw := with(t, e, token, "PUT", "/api/v0/agents/"+string(id), `{"name":"Pl*","harness":"claude","access":"subscription"}`); code != http.StatusBadRequest {
		t.Errorf("an agent renamed with *: %d %s", code, raw)
	}
}

// A rename is decided on the new name too, since lines name agents by name,
// and its reply lists the lines that named the old one.
func TestARenameIsDecidedOnTheNewName(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	asks := keyWith(t, e, token, "asks", `"policy":{"allow":[{"action":"startTurn","on":"Agent::Helper"}]}`)
	k := keyWith(t, e, token, "renames", `"policy":{"allow":[{"action":"createAgent"},{"action":"updateAgent","on":"Agent::Helper*"}]}`)
	code, raw := with(t, e, k.Key, "POST", "/api/v0/agents", `{"name":"Helper","harness":"claude","access":"subscription","mode":"direct"}`)
	var made struct{ ID string }
	if err := json.Unmarshal([]byte(raw), &made); err != nil || code != http.StatusCreated {
		t.Fatalf("make the agent: %d %s", code, raw)
	}
	id := made.ID
	put := func(who, name string) (int, string) {
		return with(t, e, who, "PUT", "/api/v0/agents/"+string(id), `{"name":"`+name+`","harness":"claude","access":"subscription"}`)
	}
	if code, raw := put(k.Key, "Reviewer"); code != http.StatusForbidden || !strings.Contains(raw, `"on":"Agent::Reviewer"`) {
		t.Errorf("to a name its lines do not name: %d %s", code, raw)
	}
	if code, raw := put(k.Key, "Helper two"); code != http.StatusOK || strings.Contains(raw, asks.ID) {
		t.Errorf("to one they do: %d %s, want it made, and no line of a key it may not read", code, raw)
	}
	put(token, "Helper")
	if code, raw := put(token, "Helper three"); code != http.StatusOK || !strings.Contains(raw, asks.ID+" allow startTurn on Agent::Helper names the agent by its old name") {
		t.Errorf("the root's rename: %d %s, want the line named", code, raw)
	}
}

// GET /api/v0/keys/{id}/made keeps apart what a revoke ends and the work that
// goes on: the key's turns that run. An on one of them made ends, a timer too. A turn
// that waits does not start, so it does not go on. It
// leaves out what the caller may not read, stops nothing, and answers for a
// revoked key, when a person looks for what to stop.
func TestWhatAKeyMadeInTwoGroups(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	lead := saveAgentBody(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	s1, s2, s3 := e.newSession(t, t.TempDir(), false), e.newSession(t, t.TempDir(), false), e.newSession(t, t.TempDir(), false)
	k := keyWith(t, e, token, "leaked", "")
	t1, t2 := startTurnAs(t, e, k.Key, s1, lead), startTurnAs(t, e, k.Key, s2, lead)
	j, err := e.q.JobByTurn(queue.DefaultTeam, t1)
	if err != nil {
		t.Fatal(err)
	}
	r, err := e.q.Machine(queue.DefaultTeam, j.Spec.Machine)
	if err != nil {
		t.Fatal(err)
	}
	two := 2
	if _, err := e.q.SetTurnsAtOnce(queue.DefaultTeam, j.Spec.Machine, &two); err != nil {
		t.Fatal(err)
	}
	pinTurn(t, e, r, t1)
	pinTurn(t, e, r, t2)
	other, waits := startTurnOf(t, e, s3, lead), startTurnAs(t, e, k.Key, s3, lead)
	// An agent the key made ends with it.
	code, raw := with(t, e, k.Key, "POST", "/api/v0/agents", `{"name":"Below","harness":"claude","access":"subscription","mode":"direct"}`)
	var below SavedAgent
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &below) != nil {
		t.Fatalf("an agent of the key's: %d %s", code, raw)
	}
	for who, from := range map[string]string{k.Key: s2, "tok_" + t1: s3} {
		if code, raw := with(t, e, who, "POST", "/api/v0/ons", `{"event":"turn.completed","filter":{"session":"`+from+`"},"session":"`+s1+`"}`); code != http.StatusCreated {
			t.Fatalf("an on: %d %s", code, raw)
		}
	}
	var timer OnView
	if code, raw := with(t, e, "tok_"+t1, "POST", "/api/v0/ons", `{"every":"1h","key":"`+j.Spec.AgentKey+`","turn":{"agent":"Lead","prompt":"look","session":"`+s1+`"}}`); code != http.StatusCreated || json.Unmarshal([]byte(raw), &timer) != nil {
		t.Fatalf("a timer: %d %s", code, raw)
	}
	read := func(who string) (KeyMade, string) {
		t.Helper()
		code, raw := with(t, e, who, "GET", "/api/v0/keys/"+k.ID+"/made", "")
		var m KeyMade
		if code != http.StatusOK || json.Unmarshal([]byte(raw), &m) != nil {
			t.Fatalf("made: %d %s", code, raw)
		}
		return m, raw
	}
	m, raw := read(token)
	if len(m.GoesOn.Turns) != 2 || m.GoesOn.Turns[0].ID != t1 || m.GoesOn.Turns[1].ID != t2 || m.GoesOn.Turns[0].State != queue.TurnWorking || strings.Contains(raw, other) || strings.Contains(raw, waits) {
		t.Errorf("the turns that go on: %s", raw)
	}
	if len(m.Ends.Keys) != 0 || len(m.Ends.Agents) != 1 || m.Ends.Agents[0] != (KeyAgent{ID: below.ID, Name: "Below", KeyID: below.KeyID}) {
		t.Errorf("the keys and agents a revoke ends: %s, want Below alone", raw)
	}
	// Its own on ends with it, and so does all its turn made, though the timer asks
	// with Lead's key.
	if len(m.Ends.Ons) != 3 || len(m.GoesOn.Ons) != 0 || !strings.Contains(raw, timer.ID) {
		t.Errorf("the ons: %s, want all three to end", raw)
	}
	narrow := keyWith(t, e, token, "not s1", `"policy":{"forbid":[{"action":"read","on":"Session::`+s1+`"}]}`)
	if m, raw := read(narrow.Key); len(m.GoesOn.Turns) != 1 || m.GoesOn.Turns[0].ID != t2 || len(m.Ends.Ons)+len(m.GoesOn.Ons) != 0 {
		t.Errorf("a caller that may not read s1: %s", raw)
	}
	if _, err := e.q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	if m, raw := read(token); len(m.GoesOn.Turns) != 2 || len(m.Ends.Agents)+len(m.Ends.Keys) != 0 {
		t.Errorf("once revoked: %s", raw)
	}
	if code, _ := with(t, e, token, "GET", "/api/v0/keys/key_00000000000000ff/made", ""); code != http.StatusNotFound {
		t.Errorf("no such key: %d", code)
	}
}

type failingKeyName struct {
	KeyStore
	err error
}

func (f *failingKeyName) KeyName(string, string) (string, error) { return "", f.err }

// A policy line that names a key by its name still decides GET /keys/{id}/made
// once that key, or a key above it, is revoked, and a store error looking up
// the name returns 500 instead of dropping it.
func TestKeyPolicyByNameHoldsAfterRevoke(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	lead := saveAgentBody(t, e, `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct"}`)
	s := e.newSession(t, t.TempDir(), false)

	parent := keyWith(t, e, token, "parent", "")
	leaked := keyWith(t, e, token, "leaked", "")
	child := keyWith(t, e, parent.Key, "child", "")
	startTurnAs(t, e, leaked.Key, s, lead)
	startTurnAs(t, e, child.Key, s, lead)

	forbidLeaked := keyWith(t, e, token, "no leaked", `"policy":{"forbid":[{"action":"getKey","on":"Key::leaked"}]}`)
	allowLeaked := keyWith(t, e, token, "only leaked", `"policy":{"allow":[{"action":"read"},{"action":"getKey","on":"Key::leaked"}]}`)
	forbidChild := keyWith(t, e, token, "no child", `"policy":{"forbid":[{"action":"getKey","on":"Key::child"}]}`)
	allowChild := keyWith(t, e, token, "only child", `"policy":{"allow":[{"action":"read"},{"action":"getKey","on":"Key::child"}]}`)
	forbidLeakedAll := keyWith(t, e, token, "no leaked any", `"policy":{"forbid":[{"action":"permissions","on":"Key::leaked"}]}`)
	allowLeakedAll := keyWith(t, e, token, "only leaked any", `"policy":{"allow":[{"action":"permissions","on":"Key::leaked"}]}`)

	check := func(phase, key, targetID string, want int) {
		t.Helper()
		code, raw := with(t, e, key, "GET", "/api/v0/keys/"+targetID+"/made", "")
		if code != want {
			t.Errorf("%s GET /keys/%s/made: %d %s, want %d", phase, targetID, code, raw, want)
		}
	}

	// Baseline while both keys are live.
	check("live forbid leaked", forbidLeaked.Key, leaked.ID, http.StatusForbidden)
	check("live allow leaked", allowLeaked.Key, leaked.ID, http.StatusOK)
	check("live forbid child", forbidChild.Key, child.ID, http.StatusForbidden)
	check("live allow child", allowChild.Key, child.ID, http.StatusOK)

	// Direct revoke of leaked, and ancestor revoke ending child.
	if _, err := e.q.RevokeKey(queue.DefaultTeam, leaked.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.RevokeKey(queue.DefaultTeam, parent.ID); err != nil {
		t.Fatal(err)
	}

	check("revoked forbid leaked", forbidLeaked.Key, leaked.ID, http.StatusForbidden)
	check("revoked allow leaked", allowLeaked.Key, leaked.ID, http.StatusOK)
	check("ancestor-revoked forbid child", forbidChild.Key, child.ID, http.StatusForbidden)
	check("ancestor-revoked allow child", allowChild.Key, child.ID, http.StatusOK)

	// A revoked key's GET, PATCH and DELETE routes keep name-based policies too.
	patchBody := `{"version":1,"policy":{}}`
	for _, tc := range []struct {
		name, key, method, body string
		want                    int
	}{
		{"revoked forbid GET", forbidLeaked.Key, "GET", "", http.StatusForbidden},
		{"revoked forbid PATCH", forbidLeakedAll.Key, "PATCH", patchBody, http.StatusForbidden},
		{"revoked forbid DELETE", forbidLeakedAll.Key, "DELETE", "", http.StatusForbidden},
		{"revoked allow PATCH", allowLeakedAll.Key, "PATCH", patchBody, http.StatusNotFound},
		{"revoked allow DELETE", allowLeakedAll.Key, "DELETE", "", http.StatusNotFound},
	} {
		if code, raw := with(t, e, tc.key, tc.method, "/api/v0/keys/"+leaked.ID, tc.body); code != tc.want {
			t.Errorf("%s /keys/%s: %d %s, want %d", tc.name, leaked.ID, code, raw, tc.want)
		}
	}

	// A store error reading the key's name must fail closed (500) for a
	// constrained caller across GET, PATCH, DELETE and /made, while a root key
	// holding policy.Everything can still revoke a live leaked key (204).
	liveLeaked := keyWith(t, e, token, "live leaked", "")
	e.api.cfg.Keys = &failingKeyName{KeyStore: e.api.cfg.Keys, err: errors.New("queue unavailable")}
	check("store error forbid leaked", forbidLeaked.Key, leaked.ID, http.StatusInternalServerError)
	for _, tc := range []struct {
		name, method, body string
	}{
		{"store error forbid PATCH", "PATCH", patchBody},
		{"store error forbid DELETE", "DELETE", ""},
	} {
		if code, raw := with(t, e, forbidLeakedAll.Key, tc.method, "/api/v0/keys/"+leaked.ID, tc.body); code != http.StatusInternalServerError {
			t.Errorf("%s /keys/%s: %d %s, want 500", tc.name, leaked.ID, code, raw)
		}
	}
	if code, raw := with(t, e, token, "DELETE", "/api/v0/keys/"+liveLeaked.ID, ""); code != http.StatusNoContent {
		t.Errorf("store error root DELETE /keys/%s: %d %s, want 204", liveLeaked.ID, code, raw)
	}
}
