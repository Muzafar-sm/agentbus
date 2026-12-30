package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
)

// forbidsOf are the forbid lines of key id, as text.
func forbidsOf(t *testing.T, e *env, id string) []string {
	t.Helper()
	code, raw := with(t, e, token, "GET", "/api/v0/keys/"+id, "")
	var k struct {
		Policy policy.Spec `json:"policy"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &k) != nil {
		t.Fatalf("key %s: %d %s", id, code, raw)
	}
	out := []string{}
	for _, r := range k.Policy.Forbid {
		out = append(out, r.String())
	}
	return out
}

// An agent gets no line it did not send, and one of another mode than direct is
// not made.
func TestACreateWritesNoLineOfItsOwn(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	for _, body := range []string{
		`{"name":"C","harness":"claude","access":"subscription","mode":"copy"}`,
		`{"name":"F","harness":"claude","access":"subscription","mode":"copy","policy":{"forbid":[{"action":"send"}]}}`,
	} {
		before := len(e.api.cfg.Agents.List())
		if code, raw := with(t, e, token, "POST", "/api/v0/agents", body); code != http.StatusBadRequest || !strings.Contains(raw, agents.BadMode) {
			t.Errorf("%s: %d %s, want 400 with agents.BadMode", body, code, raw)
		}
		if n := len(e.api.cfg.Agents.List()); n != before {
			t.Errorf("%s: a refused agent was saved", body)
		}
	}
	code, raw := with(t, e, token, "POST", "/api/v0/agents", `{"name":"D","harness":"claude","access":"subscription","mode":"direct"}`)
	var a SavedAgent
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &a) != nil || a.Policy == nil {
		t.Fatalf("direct: %d %s, want 201 with the key's policy", code, raw)
	}
	if got := forbidsOf(t, e, a.KeyID); len(got) != 0 || len(a.Policy.Forbid) != 0 {
		t.Errorf("direct: its key forbids %q and the reply shows %v, want none", got, a.Policy.Forbid)
	}
}

// No edit of an agent changes what its key may do. An agent a release before
// 0.7.7 saved in Copy mode has a key that forbids permissions and applyWorkspace,
// and it keeps both: through a rename, an edit of its other fields, a refused
// change of its mode, and a start of control. Nor does it get back a line its
// owner took off.
func TestNoSavedKeyGainsARight(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	for name, c := range map[string]struct {
		policy string
		lines  []string
	}{
		"the two lines":      {"", []string{"permissions", "applyWorkspace"}},
		"none, by its owner": {`,"policy":{}`, []string{}},
		"an allow list":      {`,"policy":{"allow":[{"action":"applyWorkspace"}]}`, []string{}},
	} {
		id := saveCopyAgent(t, e, `{"name":"C `+name+`","harness":"claude","access":"subscription","mode":"copy"`+c.policy+`}`).ID
		key := agentKeyID(t, e, id)
		was, err := e.q.Key(queue.DefaultTeam, key)
		if err != nil {
			t.Fatal(err)
		}
		put := func(want int, says, fields string) {
			t.Helper()
			code, raw := with(t, e, token, "PUT", "/api/v0/agents/"+string(id), `{"harness":"claude","access":"subscription"`+fields+`}`)
			var a SavedAgent
			if code != want || !strings.Contains(raw, says) || code == http.StatusOK && (json.Unmarshal([]byte(raw), &a) != nil || a.Mode != policy.Copy) {
				t.Fatalf("%s: %s: %d %s, want %d, its mode kept", name, fields, code, raw, want)
			}
		}
		put(http.StatusOK, "", `,"name":"R `+name+`"`)
		put(http.StatusOK, "", `,"name":"R `+name+`","mode":"copy","model":"haiku","description":"Mine."`)
		put(http.StatusBadRequest, agents.ModeFixed, `,"name":"R `+name+`","mode":"direct"`)
		again, err := agents.Open(e.q, event.Owner{Kind: event.OwnerPerson, ID: "own_0123456789abcdef"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if a, err := again.Get(id); err != nil || a.Mode != policy.Copy || a.KeyID != key {
			t.Errorf("%s: read again: %+v %v, want its mode and its key", name, a, err)
		}
		now, err := e.q.Key(queue.DefaultTeam, key)
		if err != nil || now.Version != was.Version || !reflect.DeepEqual(now.Policy, was.Policy) {
			t.Errorf("%s: its key is %+v (%v), was %+v", name, now, err, was)
		}
		if got := forbidsOf(t, e, key); !slices.Equal(got, c.lines) {
			t.Errorf("%s: its key forbids %q, want %q", name, got, c.lines)
		}
		chain, err := e.q.Chain(queue.DefaultTeam, key)
		if err != nil {
			t.Fatal(err)
		}
		if may := policy.Decide(chain, policy.Ask{Action: "createKey", On: policy.Every(policy.KeyType)}).Allow; may != (name == "none, by its owner") {
			t.Errorf("%s: it may make a key: %v", name, may)
		}
	}
}

// A turn with no folder reads the stream of no session as any caller does, each
// event by the read that guards it: no key, no secret, and no folder.
func TestAScratchTurnsEventsAreGuarded(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	folder := t.TempDir()
	readers := map[string]*eventReader{}
	for name, policy := range map[string]string{"C": "", "O": `,"policy":{}`} {
		ag := saveWorker(t, e, `{"name":"`+name+`","harness":"claude","access":"subscription","mode":"direct"`+policy+`}`).ID
		code, _, raw := postTurnBody(t, e, `{"agent":"`+string(ag)+`","prompt":"hi"}`)
		tok := "tok_" + startedOf(t, code, raw).Turn
		r := httptest.NewRequest("GET", "/api/v0/events", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		g, ok := e.api.authorized(r)
		if !ok {
			t.Fatalf("%s: no grant", name)
		}
		readers[name] = e.api.eventsFor(e.api.callerFor(g), "streamEvents")
	}
	ws, found, err := e.store.Workspace(ids.WorkspaceID(e.workspaceOf(t, e.newSession(t, folder, false))))
	if err != nil || !found {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		ev   event.Event
		c, o bool
	}{
		{"a secret", event.Event{Kind: event.SecretSet}, false, true},
		{"a key", event.Event{Kind: event.KeyCreated, KeyID: "key_1", KeyName: "k"}, false, true},
		{"another folder", event.Event{Kind: event.FolderRegistered, FolderRef: "fld_0000000000000000", Machine: ws.Machine}, false, false},
		{"a folder a session has", event.Event{Kind: event.FolderRegistered, FolderRef: ws.FolderRef, Machine: ws.Machine}, false, false},
		{"another session's", event.Event{Kind: event.TurnCompleted, Session: "s_other"}, true, true},
	} {
		data, err := json.Marshal(c.ev)
		if err != nil {
			t.Fatal(err)
		}
		if _, got := readers["C"].serves(data); got != c.c {
			t.Errorf("%s: one whose key forbids permissions reads it: %v, want %v", c.name, got, c.c)
		}
		if _, got := readers["O"].serves(data); got != c.o {
			t.Errorf("%s: one whose key forbids nothing reads it: %v, want %v", c.name, got, c.o)
		}
	}
}

// workspaceOf is the workspace of session s.
func (e *env) workspaceOf(t *testing.T, s string) string {
	t.Helper()
	ws, found, err := e.store.WorkspaceOf(ids.SessionID(s))
	if err != nil || !found {
		t.Fatalf("the workspace of %s: %v %v", s, found, err)
	}
	return string(ws)
}

// An on a release before 0.7.7 made for itself is no caller's to remove.
func TestControlsOwnOnStays(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	on := oldPutAwayOn(t, e.jobsDB)
	if code, raw := with(t, e, token, "DELETE", "/api/v0/ons/"+on, ""); code != http.StatusNotFound {
		t.Errorf("remove it: %d %s, want 404", code, raw)
	}
	if ons, err := e.q.ListOns(queue.DefaultTeam); err != nil || !slices.ContainsFunc(ons, func(o queue.On) bool { return o.ID == on }) {
		t.Errorf("it is gone (%v): %+v", err, ons)
	}
}

// A workspace made of another's folders reads them off it, so the caller's key
// decides that read, on the sessions in it.
func TestFoldersOfIsARead(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	sess := e.newSession(t, t.TempDir(), false)
	ws := e.workspaceOf(t, sess)
	blind := keyWith(t, e, token, "blind", `"policy":{"forbid":[{"action":"read","on":"Session::`+sess+`"}]}`)
	body := `{"folders_of":{"workspace":"` + ws + `"},"mode":"direct"}`
	if code, raw := with(t, e, blind.Key, "POST", "/api/v0/workspaces", body); code != http.StatusForbidden || !strings.Contains(raw, "forbid read on Session::"+sess) {
		t.Errorf("a key that may not read it: %d %s, want 403 by its line", code, raw)
	}
	if code, raw := with(t, e, token, "POST", "/api/v0/workspaces", body); code != http.StatusCreated {
		t.Errorf("one that may: %d %s", code, raw)
	}
}
