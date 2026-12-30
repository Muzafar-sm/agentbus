package api

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/settings/settingstest"
	"github.com/staysup/agentbus/store"
)

const settingsTurnsToken = "turns-THIS-MUST-NEVER-APPEAR-0123456789"

// settingsEnv is an API whose settings are the settings database at path, its
// changes recorded in the store as control records them.
func settingsEnv(t *testing.T) (e *env, db *settings.DB, path string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	path = filepath.Join(dir, settings.DBFile)
	db, err = settings.OpenDB(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	db.SetSink(RecordSettings(st), t.Logf)
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	a, err := New(Config{Store: st, Keys: keysOf(token), Port: port, BaseURL: "http://127.0.0.1:" + port,
		Settings: db})
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	srv.Start()
	t.Cleanup(func() {
		srv.Close()
		db.Close()
		st.Close()
	})
	return &env{srv: srv, api: a, store: st, port: port}, db, path
}

// send is one settings call with the main token, and If-Match when match is
// not empty.
func send(t *testing.T, e *env, method, path, match, body string) (*http.Response, string) {
	t.Helper()
	var r *http.Request
	if body != "" {
		r = e.req(t, method, path, strings.NewReader(body))
	} else {
		r = e.req(t, method, path, nil)
	}
	if match != "" {
		r.Header.Set("If-Match", match)
	}
	resp, out := do(t, r)
	noToken(t, resp, out)
	return resp, out
}

// settingsEvents are the settings.changed events in the record.
func settingsEvents(t *testing.T, st *store.Store) []event.Event {
	t.Helper()
	recs, err := st.After(0, store.Filter{}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Kind == event.SettingsChanged {
			out = append(out, ev)
		}
	}
	return out
}

// GET /api/v0/settings is the settings' state; its ETag is the settings
// version, and changed is when the last change was made. There is no
// defaults version, and no route to change one.
func TestSettingsState(t *testing.T) {
	t.Parallel()
	e, _, path := settingsEnv(t)
	resp, out := send(t, e, "GET", "/api/v0/settings", "", "")
	var in SettingsInfo
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &in) != nil || in.Version != 0 || in.Changed != nil ||
		in.ImportedFiles == nil || resp.Header.Get("ETag") != `"0"` || strings.Contains(out, "defaults") {
		t.Fatalf("GET: %d %s %s", resp.StatusCode, resp.Header.Get("ETag"), out)
	}
	settingstest.Set(t, path, `{"context.history_budget":0.5}`)
	resp, out = send(t, e, "GET", "/api/v0/settings", "", "")
	if json.Unmarshal([]byte(out), &in) != nil || resp.Header.Get("ETag") != `"1"` || in.Changed == nil {
		t.Fatalf("after a change: %s %s", resp.Header.Get("ETag"), out)
	}
	if resp, _ := send(t, e, "PUT", "/api/v0/settings/defaults", "*", `{"version":1}`); resp.StatusCode == 200 {
		t.Errorf("PUT /api/v0/settings/defaults: %d", resp.StatusCode)
	}
}

// The turns token retired in 0.6.15: one an older build made gets 401, and
// never reads or writes settings.
func TestSettingsTurnsTokenRefused(t *testing.T) {
	t.Parallel()
	e, db, _ := settingsEnv(t)
	for _, r := range [][2]string{
		{"GET", "/api/v0/settings"},
	} {
		req := e.req(t, r[0], r[1], strings.NewReader(`{"text":"x","forbid":[],"version":1}`))
		req.Header.Set("Authorization", "Bearer "+settingsTurnsToken)
		req.Header.Set("If-Match", "*")
		resp, out := do(t, req)
		if resp.StatusCode != 401 || strings.Contains(out, settingsTurnsToken) {
			t.Errorf("%s %s with the turns token: %d %s", r[0], r[1], resp.StatusCode, out)
		}
	}
	if in, _ := db.Info(); in.Version != 0 {
		t.Errorf("the settings changed: version %d", in.Version)
	}
}

// The settings hold no rules and have no route to change them (0.7.4): the
// three permissions routes and the instructions' answer an API key 404, and
// nothing is stored.
func TestRetiredSettingsRoutesAreGone(t *testing.T) {
	t.Parallel()
	e, _, _ := settingsEnv(t)
	for _, path := range []string{"/api/v0/settings/permissions", "/api/v0/settings/instructions"} {
		for _, method := range []string{"GET", "PUT", "PATCH"} {
			body := `{"forbid":[],"text":"x"}`
			if method == "GET" {
				body = ""
			}
			if resp, out := send(t, e, method, path, "*", body); resp.StatusCode != http.StatusNotFound {
				t.Errorf("%s %s: %d %s, want 404", method, path, resp.StatusCode, out)
			}
		}
	}
	if evs := settingsEvents(t, e.store); len(evs) != 0 {
		t.Errorf("%d settings changes", len(evs))
	}
}
