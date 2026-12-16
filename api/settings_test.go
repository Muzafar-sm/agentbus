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
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

const settingsTurnsToken = "turns-THIS-MUST-NEVER-APPEAR-0123456789"

// settingsEnv is an API whose settings are a settings database, its changes
// recorded in the store as control records them.
func settingsEnv(t *testing.T) (*env, *settings.DB) {
	t.Helper()
	return settingsEnvWith(t, nil)
}

// settingsEnvWith is settingsEnv with the API's store made by wrap from the
// database, when wrap is not nil.
func settingsEnvWith(t *testing.T, wrap func(*settings.DB) settings.Store) (*env, *settings.DB) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := settings.OpenDB(filepath.Join(dir, settings.DBFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	db.SetSink(RecordSettings(st), t.Logf)
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	var cfgSettings settings.Store = db
	if wrap != nil {
		cfgSettings = wrap(db)
	}
	a, err := New(Config{Store: st, Keys: keysOf(token), Port: port, BaseURL: "http://127.0.0.1:" + port,
		Settings: cfgSettings})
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
	return &env{srv: srv, api: a, store: st, port: port}, db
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

// A person reads the policy, changes it with the version they read, and the
// next read has the change. A write with an old version is refused, so a
// change by someone else in between is never undone. Each change is in the
// record by the keys it changed, never their values.
func TestSettingsPolicyReadWrite(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)

	// Nothing changed yet: every default.
	resp, out := send(t, e, "GET", "/api/v0/settings/permissions", "", "")
	if resp.StatusCode != 200 || !strings.Contains(out, `"tool:*"`) {
		t.Fatalf("GET with nothing changed: %d %s", resp.StatusCode, out)
	}
	v0 := resp.Header.Get("ETag")
	if v0 == "" || resp.Header.Get("Access-Control-Expose-Headers") != "ETag, Settings-Version" {
		t.Fatal("no ETag, or not exposed to a page on another origin")
	}
	// A cockpit on another origin may send If-Match.
	pre, _ := http.NewRequest("OPTIONS", e.srv.URL+"/api/v0/settings/permissions", nil)
	pre.Header.Set("Origin", "http://localhost:5173")
	pre.Header.Set("Access-Control-Request-Method", "PUT")
	if resp, _ := do(t, pre); !strings.Contains(resp.Header.Get("Access-Control-Allow-Headers"), "If-Match") {
		t.Fatalf("preflight allows %q", resp.Header.Get("Access-Control-Allow-Headers"))
	}

	// Without If-Match: 428.
	if resp, out := send(t, e, "PUT", "/api/v0/settings/permissions", "", `{"forbid":["git push"]}`); resp.StatusCode != 428 {
		t.Fatalf("PUT without If-Match: %d %s", resp.StatusCode, out)
	}
	// A value out of range names its key.
	for _, tc := range []struct{ body, want string }{
		{`{"limits":{"max_cost_usd_per_tree":-1}}`, "max_cost_usd_per_tree must be 0"},
		{`{"limits":{"max_minutes_per_asked_turn":1441}}`, "max_minutes_per_asked_turn must be from 0"},
		{`{"context":{"history_budget":0}}`, "history_budget must be above 0"},
		{`{"forbid":"git push"}`, "forbid has the wrong type"},
		{`{"allow":["go test:*"]}`, `allow entry "go test:*" has a star`},
		{`{"allowed":[]}`, `unknown key "allowed"`},
		{`[]`, "one JSON object"},
		{`null`, "one JSON object"},
		{``, "one JSON object"},
	} {
		resp, out := send(t, e, "PUT", "/api/v0/settings/permissions", v0, tc.body)
		var refused struct{ Error string }
		_ = json.Unmarshal([]byte(out), &refused)
		if resp.StatusCode != 400 || !strings.Contains(refused.Error, tc.want) {
			t.Errorf("PUT %s: %d %s, want 400 with %q", tc.body, resp.StatusCode, out, tc.want)
		}
	}
	if evs := settingsEvents(t, e.store); len(evs) != 0 {
		t.Fatalf("a refused PUT made %d events", len(evs))
	}

	// A good write: the reply is the policy as stored, with a new version.
	resp, out = send(t, e, "PUT", "/api/v0/settings/permissions", v0, `{"ask":["git pull"],"forbid":["git push"],"limits":{"max_cost_usd_per_tree":1}}`)
	if resp.StatusCode != 200 || !strings.Contains(out, `"forbid":["git push"]`) || !strings.Contains(out, `"max_cost_usd_per_tree":1`) ||
		!strings.Contains(out, `"ask":["git pull"]`) || strings.Contains(out, "max_depth") || strings.Contains(out, "max_delegated_at_once") {
		t.Fatalf("PUT: %d %s", resp.StatusCode, out)
	}
	v1 := resp.Header.Get("ETag")
	if v1 == "" || v1 == v0 {
		t.Fatalf("ETag after a write %q, before %q", v1, v0)
	}
	if resp, _ := send(t, e, "GET", "/api/v0/settings/permissions", "", ""); resp.Header.Get("ETag") != v1 {
		t.Errorf("GET after PUT: ETag %q, want %q", resp.Header.Get("ETag"), v1)
	}
	// The change is in the record when the reply comes: keys, not values.
	evs := settingsEvents(t, e.store)
	if len(evs) != 1 || evs[0].Setting != "permissions" || strings.Join(evs[0].Keys, ",") != "ask,forbid,limits.max_cost_usd_per_tree" ||
		evs[0].SettingsVersion != 1 || evs[0].Session != "" {
		t.Fatalf("events %+v", evs)
	}
	recs, _ := e.store.After(0, store.Filter{}, 100)
	for _, r := range recs {
		if strings.Contains(string(r.Data), "git push") || strings.Contains(string(r.Data), "git pull") {
			t.Fatalf("a value is in the record: %s", r.Data)
		}
	}

	// The old version is refused: 412.
	if resp, out := send(t, e, "PUT", "/api/v0/settings/permissions", v0, `{}`); resp.StatusCode != 412 {
		t.Fatalf("PUT with a stale version: %d %s", resp.StatusCode, out)
	}
	// The same policy again changes nothing: no event, no new version.
	if resp, _ := send(t, e, "PUT", "/api/v0/settings/permissions", v1, `{"ask":["git pull"],"forbid":["git push"],"limits":{"max_cost_usd_per_tree":1}}`); resp.StatusCode != 200 || resp.Header.Get("ETag") != v1 {
		t.Fatalf("the same PUT: %d %s", resp.StatusCode, resp.Header.Get("ETag"))
	}
	if evs := settingsEvents(t, e.store); len(evs) != 1 {
		t.Fatalf("%d events after a PUT that changed nothing", len(evs))
	}
	// * replaces whatever is there.
	if resp, out := send(t, e, "PUT", "/api/v0/settings/permissions", "*", `{"allow":["go test"]}`); resp.StatusCode != 200 || !strings.Contains(out, `"allow":["go test"]`) {
		t.Fatalf("PUT with *: %d %s", resp.StatusCode, out)
	}
	// A typed tool:subagent changes nothing: the agent's own subagents are
	// off in every mode (run's TestSubagentRuleChangesNothing). Accepted
	// with no word about it from 2026-12-02; refused when saved since rules
	// either apply or are refused (0.7.0, 2026-12-14). One stored before is
	// kept and listed (TestStoredRuleNotApplyingIsKeptAndListed).
	body := `{"allow":["go test","tool:subagent"],"ask":["tool:subagent"],"forbid":["tool:subagent"]}`
	resp, out = send(t, e, "PUT", "/api/v0/settings/permissions", "*", body)
	if resp.StatusCode != 400 || !strings.Contains(out, `allow entry \"tool:subagent\" cannot apply`) ||
		!strings.Contains(out, `forbid entry \"tool:subagent\" cannot apply`) {
		t.Fatalf("PUT with tool:subagent: %d %s", resp.StatusCode, out)
	}
	if resp, out := send(t, e, "GET", "/api/v0/settings/permissions", "", ""); strings.Contains(out, "tool:subagent") {
		t.Fatalf("GET after a refused tool:subagent: %d %s", resp.StatusCode, out)
	}
}

// The instructions: the default text until changed; a write takes the
// version; text a turn cannot carry is refused; the record names the change,
// never the text.
func TestSettingsInstructionsReadWrite(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)
	resp, out := send(t, e, "GET", "/api/v0/settings/instructions", "", "")
	var got InstructionsBody
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &got) != nil || got.Text != settings.DefaultInstructions {
		t.Fatalf("GET with nothing changed: %d %s", resp.StatusCode, out)
	}
	v0 := resp.Header.Get("ETag")
	if resp, out := send(t, e, "PUT", "/api/v0/settings/instructions", v0, `{"text":"a\u0000b"}`); resp.StatusCode != 400 || !strings.Contains(out, "NUL") {
		t.Errorf("PUT with a NUL: %d %s", resp.StatusCode, out)
	}
	if resp, out := send(t, e, "PUT", "/api/v0/settings/instructions", v0, `{"text":"`+strings.Repeat("a", settings.MaxInstructions+1)+`"}`); resp.StatusCode != 400 || !strings.Contains(out, "64 KiB") {
		t.Errorf("PUT over 64 KiB: %d %.80s", resp.StatusCode, out)
	}
	resp, out = send(t, e, "PUT", "/api/v0/settings/instructions", v0, `{"text":"Be brief. Session {session}.\n"}`)
	if resp.StatusCode != 200 || !strings.Contains(out, "Be brief") {
		t.Fatalf("PUT: %d %s", resp.StatusCode, out)
	}
	if resp, out := send(t, e, "GET", "/api/v0/settings/instructions", "", ""); !strings.Contains(out, "Be brief") || resp.Header.Get("ETag") == v0 {
		t.Errorf("GET after PUT: %s", out)
	}
	if resp, _ := send(t, e, "PUT", "/api/v0/settings/instructions", v0, `{"text":"x"}`); resp.StatusCode != 412 {
		t.Errorf("PUT with a stale version: %d", resp.StatusCode)
	}
	recs, _ := e.store.After(0, store.Filter{}, 10)
	if len(recs) != 1 || !strings.Contains(string(recs[0].Data), `"kind":"settings.changed"`) ||
		!strings.Contains(string(recs[0].Data), `"setting":"instructions"`) || strings.Contains(string(recs[0].Data), "Be brief") {
		t.Fatalf("%d events: %v", len(recs), recs)
	}
}

// GET /api/v0/settings is the settings' state; its ETag is the settings
// version, and changed is when the last change was made. There is no
// defaults version, and no route to change one.
func TestSettingsState(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)
	resp, out := send(t, e, "GET", "/api/v0/settings", "", "")
	var in SettingsInfo
	if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &in) != nil || in.Version != 0 || in.Changed != nil ||
		in.ImportedFiles == nil || resp.Header.Get("ETag") != `"0"` || strings.Contains(out, "defaults") {
		t.Fatalf("GET: %d %s %s", resp.StatusCode, resp.Header.Get("ETag"), out)
	}
	if resp, _ := send(t, e, "PUT", "/api/v0/settings/instructions", "*", `{"text":"x"}`); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	resp, out = send(t, e, "GET", "/api/v0/settings", "", "")
	if json.Unmarshal([]byte(out), &in) != nil || resp.Header.Get("ETag") != `"1"` || in.Changed == nil {
		t.Fatalf("after a change: %s %s", resp.Header.Get("ETag"), out)
	}
	if resp, _ := send(t, e, "PUT", "/api/v0/settings/defaults", "*", `{"version":1}`); resp.StatusCode == 200 {
		t.Errorf("PUT /api/v0/settings/defaults: %d", resp.StatusCode)
	}
}

// A turn token does not apply until the person turns apply on.
func TestSettingsDefaultsApplyOff(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)
	apply := func() (bool, string) {
		t.Helper()
		resp, out := send(t, e, "GET", "/api/v0/settings/permissions", "", "")
		var p settings.Policy
		if resp.StatusCode != 200 || json.Unmarshal([]byte(out), &p) != nil {
			t.Fatalf("GET permissions: %d %s", resp.StatusCode, out)
		}
		return p.AgentAPI.Apply != nil && *p.AgentAPI.Apply, strings.Trim(resp.Header.Get("ETag"), `"`)
	}
	on, etag := apply()
	if on {
		t.Fatal("a new control: apply is on")
	}
	// The person turns it on.
	_, out := send(t, e, "GET", "/api/v0/settings/permissions", "", "")
	var p settings.Policy
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	onBool := true
	p.AgentAPI.Apply = &onBool
	b, _ := json.Marshal(p)
	if resp, out := send(t, e, "PUT", "/api/v0/settings/permissions", `"`+etag+`"`, string(b)); resp.StatusCode != 200 {
		t.Fatalf("PUT apply on: %d %s", resp.StatusCode, out)
	}
	if on, _ := apply(); !on {
		t.Fatal("apply turned on, still off")
	}
}

// The turns token retired in 0.6.15: one an older build made gets 401, and
// never reads or writes settings. (A turn's own token: TestAskPolicyFromPermissions.)
func TestSettingsTurnsTokenRefused(t *testing.T) {
	t.Parallel()
	e, db := settingsEnv(t)
	for _, r := range [][2]string{
		{"GET", "/api/v0/settings"},
		{"GET", "/api/v0/settings/permissions"}, {"PUT", "/api/v0/settings/permissions"}, {"PATCH", "/api/v0/settings/permissions"},
		{"GET", "/api/v0/settings/instructions"}, {"PUT", "/api/v0/settings/instructions"},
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

// PATCH changes only the keys it is sent: a key the person set before keeps
// its value, and the reply is the whole policy, filled.
func TestSettingsPolicyPatch(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)
	if resp, out := send(t, e, "PATCH", "/api/v0/settings/permissions", "", `{"unlisted":"refuse"}`); resp.StatusCode != 428 {
		t.Fatalf("PATCH without If-Match: %d %s", resp.StatusCode, out)
	}
	resp, _ := send(t, e, "PUT", "/api/v0/settings/permissions", "*", `{"forbid":["git push"]}`)
	v1 := resp.Header.Get("ETag")
	if resp, out := send(t, e, "PATCH", "/api/v0/settings/permissions", v1, `{"context":{"history_budget":2}}`); resp.StatusCode != 400 || !strings.Contains(out, "history_budget") {
		t.Fatalf("PATCH out of range: %d %s", resp.StatusCode, out)
	}
	resp, out := send(t, e, "PATCH", "/api/v0/settings/permissions", v1, `{"home_files":["~/.aws/config"]}`)
	if resp.StatusCode != 200 || !strings.Contains(out, `"forbid":["git push"]`) ||
		!strings.Contains(out, `"home_files":["~/.aws/config"]`) || !strings.Contains(out, `"history_budget":0.4`) {
		t.Fatalf("PATCH: %d %s", resp.StatusCode, out)
	}
	if resp, _ := send(t, e, "PATCH", "/api/v0/settings/permissions", v1, `{"unlisted":"ask"}`); resp.StatusCode != 412 {
		t.Fatalf("PATCH with a stale version: %d", resp.StatusCode)
	}
}

// A settings change and an approval's answer name who made them (his
// ruling, 2026-12-10, 0.6.16 recording): the person, through the API key
// control named. Before, 0 of 33 settings.changed and 0 of 33
// approval.decided named anyone. The always answer's own settings change
// names the same actor.
func TestSettingsChangeAndApprovalNameTheirActor(t *testing.T) {
	t.Parallel()
	e, _ := settingsEnv(t)
	if resp, out := send(t, e, "PATCH", "/api/v0/settings/permissions", "*", `{"forbid":["rm -rf /"]}`); resp.StatusCode != 200 {
		t.Fatalf("PATCH: %d %s", resp.StatusCode, out)
	}
	if resp, out := send(t, e, "PUT", "/api/v0/settings/instructions", "*", `{"text":"be brief"}`); resp.StatusCode != 200 {
		t.Fatalf("PUT instructions: %d %s", resp.StatusCode, out)
	}
	seedApproval(t, e, "ap1", "s1", "t_gone", []string{"git push"}, []string{"git push"})
	if resp, out := send(t, e, "POST", "/api/v0/approvals/ap1", "", `{"decision":"always"}`); resp.StatusCode != 204 {
		t.Fatalf("always: %d %s", resp.StatusCode, out)
	}
	named := func(what string, by *event.By) {
		t.Helper()
		if by == nil || by.Kind != event.ByPerson || by.KeyName != "test" || !strings.HasPrefix(by.KeyID, "key_") {
			t.Errorf("%s: by %+v, want the person through the key test", what, by)
		}
	}
	var evs []event.Event
	testwait.Until(t, "three settings changes in the record", func() bool {
		evs = settingsEvents(t, e.store)
		return len(evs) == 3
	})
	for _, ev := range evs {
		named("settings.changed "+ev.Setting, ev.By)
	}
	found := false
	for _, ev := range kindEvents(t, e, event.ApprovalDecided) {
		named("approval.decided", ev.By)
		found = true
	}
	if !found {
		t.Fatal("no approval.decided")
	}
}
