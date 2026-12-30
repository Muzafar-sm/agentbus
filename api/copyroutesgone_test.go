package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// The routes of a copy's changes are gone: nobody is let in, the root key
// included, and nothing is queued or recorded for one.
func TestTheRoutesOfACopysChangesAreGone(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ref, m := e.folderRef(t, t.TempDir())
	ws := e.copyWorkspace(t, ref, m)
	before, seq := leftNow(t, e), e.store.Last()
	for _, c := range [][2]string{
		{"GET", "/api/v0/turns/t_1/diff"}, {"GET", "/api/v0/turns/t_1/changes"},
		{"GET", "/api/v0/workspaces/" + ws + "/outcome?event=evt_1"}, {"GET", "/api/v0/workspaces/" + ws + "/changes"},
		{"POST", "/api/v0/workspaces/" + ws + "/discard"}, {"POST", "/api/v0/workspaces/" + ws + "/close"},
		{"POST", "/api/v0/workspaces/" + ws + "/update"}, {"POST", "/api/v0/workspaces/" + ws + "/apply"}, {"POST", "/api/v0/updates"},
	} {
		if code, raw := with(t, e, token, c[0], c[1], ""); code != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", c[0], c[1], code, raw)
		}
	}
	if now := leftNow(t, e); now != before || e.store.Last() != seq {
		t.Errorf("the calls left %+v, was %+v", now, before)
	}
}

// A saved key reads what it read before those routes went, and no more: one that
// forbids workspaceChanges still gets no old event that names only the workspace
// and says what its copy changed, and one
// that allows only an action that is gone may do nothing.
func TestAKeyThatNamesACopysActionGainsNothing(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ref, m := e.folderRef(t, t.TempDir())
	ws := e.copyWorkspace(t, ref, m)
	s := e.makeSession(t, ws)
	reader := func(name, policy string) *eventReader {
		t.Helper()
		k := keyWith(t, e, token, name, `"policy":`+policy)
		r := httptest.NewRequest("GET", "/api/v0/events", nil)
		r.Header.Set("Authorization", "Bearer "+k.Key)
		g, ok := e.api.authorized(r)
		if !ok {
			t.Fatalf("%s: no grant", policy)
		}
		return e.api.eventsFor(e.api.callerFor(g), "streamEvents")
	}
	plain, blind := reader("plain", `{"forbid":[{"action":"createKey"}]}`), reader("blind", `{"forbid":[{"action":"workspaceChanges"}]}`)
	for _, kind := range []event.Kind{event.WorkspaceApplied, event.WorkspaceDiscarded, event.WorkspaceUpdated, event.WorkspaceSnapshot, event.ChangesPreviewed} {
		data, err := json.Marshal(event.Event{ID: "evt_1", Kind: kind, Time: time.Now().UTC(), Workspace: ws})
		if err != nil {
			t.Fatal(err)
		}
		if _, got := plain.serves(data); !got {
			t.Errorf("%s: a key that forbids nothing of it does not get it", kind)
		}
		if _, got := blind.serves(data); got {
			t.Errorf("%s: a key that forbids workspaceChanges gets it", kind)
		}
	}
	only := keyWith(t, e, token, "only", `"policy":{"allow":[{"action":"applyWorkspace"},{"action":"closeWorkspace"}]}`)
	for _, c := range [][3]string{{"GET", "/api/v0/sessions/" + s, ""}, {"GET", "/api/v0/workspaces/" + ws, ""}, {"POST", "/api/v0/workspaces", `{"folder_ref":"` + ref + `","mode":"direct"}`}} {
		if code, raw := with(t, e, only.Key, c[0], c[1], c[2]); code != http.StatusForbidden {
			t.Errorf("%s %s: %d %s, want 403", c[0], c[1], code, raw)
		}
	}
}
