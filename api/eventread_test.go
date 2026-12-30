package api

import (
	"bufio"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// Every kind says who reads an event of it that has no session (eventGuards). A
// new kind that says nothing is served to nobody but a caller that holds
// everything, and fails here until it does.
func TestEveryKindSaysWhoReadsIt(t *testing.T) {
	t.Parallel()
	known := map[event.Kind]bool{}
	for _, k := range event.Kinds {
		known[k.Kind] = true
		if eventGuards[k.Kind] == nil {
			t.Errorf("%s names no read that guards what it holds (eventGuards)", k.Kind)
		}
		// One whose text says it has no session cannot be only a session's.
		if strings.Contains(k.Doc, "No session.") && eventGuards[k.Kind] != nil && slices.Contains(k.Needs, "session") {
			t.Errorf("%s has no session, and needs one", k.Kind)
		}
	}
	for k := range eventGuards {
		if !known[k] {
			t.Errorf("%s is guarded and is no kind", k)
		}
	}
}

// readsOf says which of evs a caller with lines reads, by their ids.
func readsOf(t *testing.T, e *env, spec policy.Spec, evs []event.Event) string {
	t.Helper()
	root := policy.Root()
	c := &caller{Grant: run.KeyGrant("own_x", "key_00000000000000aa", "k", []policy.Link{{Key: "root", Spec: &root}, {Key: "k", Spec: &spec}}), limits: noLimits{}}
	r := e.api.eventsFor(c, "streamEvents")
	var out []string
	for _, ev := range evs {
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := r.serves(b); ok {
			out = append(out, ev.ID)
		}
	}
	return strings.Join(out, " ")
}

// What an event of no session holds is read by whoever may read it elsewhere,
// and by nobody else: each kind by its own read, on its own object.
func TestAnEventOfNoSessionIsReadByWhatItHolds(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	withAgents(t, x.env)
	secret := saveWorker(t, x.env, `{"name":"Secret","harness":"claude","access":"subscription","mode":"direct"}`).ID
	gone := saveWorker(t, x.env, `{"name":"Gone","harness":"claude","access":"subscription","mode":"direct"}`).ID
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/agents/"+string(gone), ""); code != http.StatusNoContent {
		t.Fatalf("remove: %d %s", code, raw)
	}
	k := keyWith(t, x.env, token, "narrow one", "")
	if code, raw := with(t, x.env, token, "DELETE", "/api/v0/keys/"+k.ID, ""); code != http.StatusNoContent {
		t.Fatalf("revoke: %d %s", code, raw)
	}
	sb := true
	evs := []event.Event{
		{ID: "made", Kind: event.KeyCreated, KeyID: k.ID, KeyName: k.Name, KeyPolicy: `{"forbid":[]}`},
		{ID: "refused", Kind: event.ActionRefused, Action: "startTurn", Resource: "Agent::Secret", Rule: k.ID + " forbid startTurn", PolicyChain: []string{"mode_copy", k.ID}, By: &event.By{Kind: event.ByAgent}},
		{ID: "agent", Kind: event.SettingsChanged, Setting: "agents", Keys: []string{string(secret) + ".model"}},
		{ID: "gone", Kind: event.SettingsChanged, Setting: "agents", Keys: []string{string(gone), string(gone) + ".removed"}},
		{ID: "rules", Kind: event.SettingsChanged, Setting: "permissions", Keys: []string{"forbid"}},
		{ID: "secret", Kind: event.SecretSet, Secret: "model/openai"},
		{ID: "integ", Kind: event.IntegrationAdded, Integration: "gh"},
		{ID: "extra", Kind: event.IntegrationToolUnoffered, Integration: "gh", ToolName: "merge", ToolHints: &event.ToolHints{}},
		{ID: "asked1", Kind: event.TurnAsked, Turn: x.t1, JobSession: x.s1},
		{ID: "ended2", Kind: event.TurnEnded, Turn: x.t2, JobSession: x.s2},
		{ID: "old1", Kind: event.TurnEnded, Turn: x.t1},
		{ID: "on1", Kind: event.OnRegistered, JobSession: x.s2, On: &event.On{ID: "on_1", Watches: x.s1}},
		{ID: "cmd1", Kind: event.CommandEnded, Turn: "c_1", Origin: &event.Origin{Kind: event.OriginAsked, Session: x.s1}},
		{ID: "ws1", Kind: event.WorkspaceCreated, Workspace: x.ws1, Sandbox: &sb},
		{ID: "prev1", Kind: event.ChangesPreviewed, Workspace: x.ws1},
		{ID: "drop1", Kind: event.EventsDropped, Dropped: 1, Sessions: []string{x.s1}},
		{ID: "drop12", Kind: event.EventsDropped, Dropped: 1, Sessions: []string{x.s1, x.s2}},
		{ID: "runner", Kind: event.RunnerGone, Runner: "con_1"},
		{ID: "lost", Kind: event.ToolRequested, ToolID: "x"},
		{ID: "new", Kind: "thing.invented"},
	}
	var all []string
	for _, ev := range evs {
		all = append(all, ev.ID)
	}
	without := func(ids ...string) string {
		return strings.Join(slices.DeleteFunc(slices.Clone(all), func(id string) bool { return slices.Contains(ids, id) }), " ")
	}
	forbid := func(action, on string) policy.Spec {
		return policy.Spec{Forbid: []policy.Rule{{Action: action, On: on}}}
	}
	for _, c := range []struct {
		name string
		spec policy.Spec
		want string
	}{
		{"nothing taken away", policy.Spec{}, without()},
		{"a line that matches nothing here", forbid("removeOn", ""), without("lost", "new")},
		{"no getKey on that key", forbid("getKey", "Key::"+k.ID), without("made", "refused", "lost", "new")},
		{"no getKey on it, by its name", forbid("getKey", "Key::narrow one"), without("made", "refused", "lost", "new")},
		{"no getAgent on Secret", forbid("getAgent", "Agent::Secret"), without("agent", "refused", "lost", "new")},
		{"no getAgent on one removed", forbid("getAgent", "Agent::Gone"), without("gone", "lost", "new")},
		{"no read of the session s1", forbid("read", "Session::"+x.s1), without("asked1", "old1", "on1", "cmd1", "ws1", "prev1", "drop1", "drop12", "lost", "new")},
		{"no getSettings", forbid("getSettings", ""), without("rules", "lost", "new")},
		{"no getIntegration", forbid("getIntegration", ""), without("integ", "extra", "lost", "new")},
		// It says the service took a secret, which only one that may list them knows.
		{"no permissions, as a Copy turn", forbid("permissions", ""), without("made", "refused", "secret", "extra", "lost", "new")},
		{"reads alone", policy.Spec{Allow: []policy.Rule{{Action: "read"}}}, without("made", "refused", "secret", "extra", "lost", "new")},
		{"the stream alone", policy.Spec{Allow: []policy.Rule{{Action: "streamEvents"}}}, "drop1 drop12"},
	} {
		if got := readsOf(t, x.env, c.spec, evs); got != c.want {
			t.Errorf("%s: reads\n%s\nwant\n%s", c.name, got, c.want)
		}
	}
}

// The keys a session belongs to are left out, each, for who may not read them, and
// nothing else of its event is.
func TestASessionsOwnersAreToldAsKeysAre(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	one, two := keyWith(t, x.env, token, "one", ""), keyWith(t, x.env, token, "two", "")
	data, err := json.Marshal(event.Event{ID: "sc_x", Kind: event.SessionCreated, Session: x.s1, Workspace: x.ws1, Title: "a <b>",
		Origin: &event.Origin{Kind: event.OriginAsked, MadeIn: x.s2, Turn: x.t2}, Owners: []string{one.ID, two.ID}})
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		forbid policy.Rule
		want   []string
		unread bool
	}{
		"any key":           {forbid: policy.Rule{Action: "removeOn"}, want: []string{one.ID, two.ID}},
		"one of them":       {forbid: policy.Rule{Action: "getKey", On: "Key::two"}, want: []string{one.ID}},
		"none":              {forbid: policy.Rule{Action: "getKey"}},
		"not the session":   {forbid: policy.Rule{Action: "read", On: "Session::" + x.s1}, unread: true},
		"not who opened it": {forbid: policy.Rule{Action: "read", On: "Session::" + x.s2}, want: []string{one.ID, two.ID}},
	} {
		root := policy.Root()
		reader := &caller{Grant: run.KeyGrant("own_x", "key_00000000000000aa", "k", []policy.Link{{Key: "root", Spec: &root}, {Key: "k", Spec: &policy.Spec{Forbid: []policy.Rule{c.forbid}}}}), limits: noLimits{}}
		out, ok := x.api.eventsFor(reader, "sessionEvents").serves(data)
		var e event.Event
		if ok == c.unread || ok && json.Unmarshal(out, &e) != nil {
			t.Errorf("%s: read %v, %s", name, ok, out)
			continue
		}
		if ok && (!slices.Equal(e.Owners, c.want) || e.Title != "a <b>" || e.Origin.MadeIn != x.s2) {
			t.Errorf("%s: %s, want owners %v and the rest as it is", name, out, c.want)
		}
	}
}

// Over the wire: a key that may read sessions and no key gets no key's policy on
// the stream, while the person's own key gets every event. A session's page holds
// the drops its reader may know of.
func TestTheStreamHidesAKeysPolicy(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	reader := keyWith(t, x.env, token, "reader", `"policy":{"allow":[{"action":"read"}]}`)
	keyWith(t, x.env, token, "made later", `"policy":{"forbid":[{"action":"startTurn","on":"Agent::Hidden one"}]}`)
	if code, _ := with(t, x.env, reader.Key, "POST", "/api/v0/keys", `{"name":"no"}`); code != http.StatusForbidden {
		t.Fatal("the reader made a key")
	}
	if _, _, err := x.store.Append(event.Event{ID: "end", Kind: "x.test.end", Session: x.s1, Time: time.Now()}); err != nil {
		t.Fatal(err)
	}
	recs, err := x.store.After(0, store.Filter{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	for who, sees := range map[string]bool{token: true, reader.Key: false} {
		got := streamUntil(t, x.env, who, "x.test.end")
		if strings.Contains(got, "Hidden one") != sees || strings.Contains(got, "event: action.refused") != sees || !strings.Contains(got, "event: turn.asked") {
			t.Errorf("a caller that may read keys %v is sent the policy %v, the refusal %v, the turns %v", sees,
				strings.Contains(got, "Hidden one"), strings.Contains(got, "event: action.refused"), strings.Contains(got, "event: turn.asked"))
		}
		if n := strings.Count(got, "\nevent: "); sees && n < len(recs) {
			t.Errorf("the person's key is sent %d events of %d", n, len(recs))
		}
	}
}

// streamUntil is what the stream, read from its start, sends who up to the first
// event of kind last.
func streamUntil(t *testing.T, e *env, who, last string) string {
	t.Helper()
	return streamUntilN(t, e, who, last, 1)
}

// streamUntilN is streamUntil up to the nth.
func streamUntilN(t *testing.T, e *env, who, last string, n int) string {
	t.Helper()
	req := e.req(t, "GET", "/api/v0/events?after=0&store="+e.store.ID(), nil)
	req.Header.Set("Authorization", "Bearer "+who)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("the stream: %v %v", resp, err)
	}
	defer resp.Body.Close()
	out := "\n"
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		out += sc.Text() + "\n"
		if sc.Text() == "event: "+last {
			if n--; n == 0 {
				return out
			}
		}
	}
	t.Fatalf("the stream ended before %s", last)
	return ""
}

// A session's page holds each drop that names the session, to a caller that may
// read that session's events by the page's own action.
func TestASessionsPageAsksOfEachEvent(t *testing.T) {
	t.Parallel()
	x := newSessionRuleEnv(t)
	for _, ev := range []event.Event{
		{ID: "d1", Kind: event.EventsDropped, Time: time.Now(), Dropped: 1, Sessions: []string{x.s1}},
		{ID: "dall", Kind: event.EventsDropped, Time: time.Now(), Dropped: 1, AllSessions: true},
	} {
		if _, _, err := x.store.Append(ev); err != nil {
			t.Fatal(err)
		}
	}
	page := keyWith(t, x.env, token, "one page", `"policy":{"allow":[{"action":"sessionEvents","on":"Session::`+x.s1+`"}]}`)
	for who, all := range map[string]bool{token: true, page.Key: false} {
		code, raw := with(t, x.env, who, "GET", "/api/v0/sessions/"+x.s1+"/events", "")
		if code != http.StatusOK || !strings.Contains(raw, `"d1"`) || !strings.Contains(raw, `"session.created"`) || strings.Contains(raw, `"dall"`) != all {
			t.Errorf("the page (all %v): %d %s", all, code, raw)
		}
	}
}
