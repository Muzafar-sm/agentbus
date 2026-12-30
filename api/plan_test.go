package api

import (
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// planEnv is an API on a control whose subscriptions folder is subs.
func planEnv(t *testing.T, st *store.Store, subs *credentials.Subscriptions, extra func(*Config)) *env {
	t.Helper()
	srv := httptest.NewUnstartedServer(nil)
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	cfg := Config{Store: st, Keys: keysOf(token), Port: port, BaseURL: "http://127.0.0.1:" + port, Subscriptions: subs}
	if extra != nil {
		extra(&cfg)
	}
	a, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv.Config.Handler = a
	srv.Start()
	t.Cleanup(srv.Close)
	return &env{srv: srv, api: a, store: st, port: port}
}

// GET /api/v0/subscriptions shows each tool's latest plan usage per window,
// as read from turns on the tool's own login, shortest window first: one
// reading per account and window (an account read on two runners is one
// reading, the latest), and per runner for a tool that names no account. A
// reading of a token control kept before 0.6.11 (one with a connection) is
// not shown: that token is no longer used. Before, only readings of a
// connect's token were shown, and own-login readings never were.
func TestSubscriptionsShowPlanUsage(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := planEnv(t, st, &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}, nil)

	clock := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	reset := time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC)
	accountA, accountB := strings.Repeat("aa", 32), strings.Repeat("bb", 32)
	n := 0
	plan := func(at time.Time, p event.Plan, used float64) {
		t.Helper()
		n++
		p.UsedPercent, p.ResetsAt, p.Status = used, &reset, "allowed"
		if _, _, err := st.Append(event.Event{ID: "p-" + strconv.Itoa(n), Kind: event.PlanUsage, Time: at, Vendor: "anthropic", Exchange: "x-1", Plan: &p}); err != nil {
			t.Fatal(err)
		}
	}
	usage := func() map[string][]PlanReading {
		t.Helper()
		resp, raw := do(t, e.req(t, "GET", "/api/v0/subscriptions", nil))
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, raw)
		}
		var l SubscriptionList
		if err := json.Unmarshal([]byte(raw), &l); err != nil {
			t.Fatal(err)
		}
		out := map[string][]PlanReading{}
		for _, s := range l.Subscriptions {
			out[s.Harness] = s.Usage
		}
		return out
	}

	claude7d := event.Plan{Subscription: "claude", Window: "7d", WindowMinutes: 10080}
	// A reading of a token control kept: not shown.
	old := claude7d
	old.Connection = "2026-11-20T08:00:00Z"
	plan(clock, old, 90)
	if u := usage()["claude"]; len(u) != 0 {
		t.Fatalf("a stored token's reading shows: %+v", u)
	}
	// Account A on two runners: one reading, the latest, under its runner.
	a1, a2 := claude7d, claude7d
	a1.Account, a1.Runner = accountA, "rnr_one"
	a2.Account, a2.Runner = accountA, "rnr_two"
	plan(clock.Add(time.Minute), a1, 60)
	plan(clock.Add(2*time.Minute), a2, 61)
	// Account B: a reading of its own.
	b := claude7d
	b.Account, b.Runner = accountB, "rnr_three"
	plan(clock.Add(3*time.Minute), b, 10)
	// codex names no account: one reading per runner.
	for i, r := range []string{"rnr_one", "rnr_two"} {
		plan(clock.Add(time.Duration(4+i)*time.Minute), event.Plan{Subscription: "codex", Runner: r, Window: "primary", WindowMinutes: 300}, float64(5+i))
	}

	got := usage()
	u := got["claude"]
	if len(u) != 2 {
		t.Fatalf("claude usage: %+v", u)
	}
	byRunner := map[string]PlanReading{}
	for _, r := range u {
		byRunner[r.Runner] = r
	}
	if r := byRunner["rnr_two"]; r.UsedPercent != 61 || r.Window != "7d" || r.WindowMinutes != 10080 || r.ResetsAt == nil || !r.ResetsAt.Equal(reset) ||
		r.Status != "allowed" || !r.ReadAt.Equal(clock.Add(2*time.Minute)) {
		t.Fatalf("account A: %+v", u)
	}
	if r := byRunner["rnr_three"]; r.UsedPercent != 10 {
		t.Fatalf("account B: %+v", u)
	}
	if c := got["codex"]; len(c) != 2 || c[0].Runner == c[1].Runner {
		t.Fatalf("codex usage, one per runner: %+v", c)
	}
	// A 5h reading comes first.
	h5 := event.Plan{Subscription: "claude", Account: accountB, Runner: "rnr_three", Window: "5h", WindowMinutes: 300}
	plan(clock.Add(6*time.Minute), h5, 38)
	if u := usage()["claude"]; len(u) != 3 || u[0].Window != "5h" || u[0].UsedPercent != 38 {
		t.Fatalf("claude usage: %+v", u)
	}
}

// Each tool whose own login a plan turn uses is listed, with usage_known
// false until a reading comes and true after, so an agent choosing by quota
// can tell "unknown" from "none". A tool that offers no own login is not
// listed. A token file a Connect left before 0.6.11 is not listed, and
// listing never removes it.
func TestSubscriptionsUsageKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	subs := &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}
	e := planEnv(t, st, subs, nil)
	list := func() map[string]map[string]any {
		t.Helper()
		resp, raw := do(t, e.req(t, "GET", "/api/v0/subscriptions", nil))
		if resp.StatusCode != 200 {
			t.Fatalf("%d %s", resp.StatusCode, raw)
		}
		var m struct {
			Subscriptions []map[string]any `json:"subscriptions"`
		}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, s := range m.Subscriptions {
			out[s["harness"].(string)] = s
		}
		return out
	}
	got := list()
	for _, h := range []string{"claude", "codex", "agy"} {
		if s, ok := got[h]; !ok || s["usage_known"] != false || s["left_at"] != nil {
			t.Fatalf("%s: %v", h, s)
		}
	}
	if _, ok := got["opencode"]; ok {
		t.Fatal("opencode, which offers no own login, is listed")
	}

	// A file left by a Connect, unreadable, and agy's home beside it: the
	// list says nothing of either.
	at := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	file := filepath.Join(subs.Dir, "claude.json")
	if err := os.MkdirAll(filepath.Join(subs.Dir, "agy-home"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"token":"FAKE-left-token-0123456789"}`), 0o000); err != nil {
		t.Fatal(err)
	}
	resp, raw := do(t, e.req(t, "GET", "/api/v0/subscriptions", nil))
	if resp.StatusCode != 200 || strings.Contains(raw, "FAKE-left-token") || strings.Contains(raw, "left_at") {
		t.Fatalf("left file: %d %s", resp.StatusCode, raw)
	}

	if _, _, err := st.Append(event.Event{ID: "p-1", Kind: event.PlanUsage, Time: at, Vendor: "anthropic", Exchange: "x-1",
		Plan: &event.Plan{Subscription: "claude", Runner: "rnr_one", Window: "5h", WindowMinutes: 300, UsedPercent: 42}}); err != nil {
		t.Fatal(err)
	}
	if s := list()["claude"]; s["usage_known"] != true {
		t.Fatalf("claude after a reading: %v", s)
	}

	if _, err := os.Lstat(file); err != nil {
		t.Fatal("the token file was removed: AgentBus leaves it for the person")
	}
}

// Connect is removed, with no 410 period (his call, 2026-12-03): no route of
// it is served or in the spec. A token file it left stays through every one
// of those calls.
func TestConnectRoutesRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	subs := &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}
	if err := os.MkdirAll(subs.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	left := filepath.Join(subs.Dir, "claude.json")
	if err := os.WriteFile(left, []byte(`{"token":"FAKE-left-token"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	e := planEnv(t, st, subs, nil)
	for _, c := range [][2]string{{"POST", "/connect"}, {"GET", "/connect"}, {"POST", "/connect/input"}, {"DELETE", "/connect"}} {
		if code, out := callAs(t, e, token, c[0], "/api/v0/subscriptions/claude"+c[1], ""); code != 404 && code != 405 {
			t.Errorf("%s /api/v0/subscriptions/claude%s: %d %s", c[0], c[1], code, out)
		}
	}
	for _, rt := range routes {
		if strings.Contains(rt.path, "/connect") {
			t.Errorf("%s %s is still a route", rt.method, rt.path)
		}
	}
	if _, err := os.Stat(left); err != nil {
		t.Fatalf("the left token file: %v", err)
	}
}

// A turn token reads plan usage on GET /api/v0/plan-usage, and the reply
// holds the usage and nothing else: no key, account or token file. Every
// other route of keys and plans still refuses it.
func TestTurnTokenReadsPlanUsageOnly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := settings.OpenDB(filepath.Join(dir, settings.DBFile), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close(); db.Close() })
	subs := &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}
	const key = "sk-ant-fake-key-77c1-0123456789"
	secrets := &credentials.Files{Dir: filepath.Join(dir, "secrets"), Record: RecordSecrets(st, nil)}
	keyName, _ := credentials.ModelKey(credentials.KeyNames[0])
	v, err := credentials.NewValue([]byte(key))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := secrets.Set(keyName, v, credentials.Write{Expect: credentials.Expect{None: true}}); err != nil {
		t.Fatal(err)
	}
	grants := map[string]run.Grant{"abr_turn": {Session: "s1", Turn: "t_copy", Root: "s1"}}
	e := planEnv(t, st, subs, func(c *Config) {
		c.Settings = db
		c.RunnerTokens = fakeTurns(st, grants)
		c.Secrets = secrets
	})

	account := strings.Repeat("cd", 32)
	reset := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	if _, _, err := st.Append(event.Event{ID: "p-1", Kind: event.PlanUsage, Time: time.Now(), Vendor: "anthropic", Exchange: "x-1",
		Plan: &event.Plan{Subscription: "claude", Account: account, Runner: "rnr_one", Window: "5h", WindowMinutes: 300, UsedPercent: 42, ResetsAt: &reset, Status: "allowed"}}); err != nil {
		t.Fatal(err)
	}

	code, out := callAs(t, e, "abr_turn", "GET", "/api/v0/plan-usage", "")
	if code != 200 {
		t.Fatalf("turn token on usage: %d %s", code, out)
	}
	for _, secret := range []string{key, account, "left_at", "api_keys", "env_keys", "renews", "error"} {
		if strings.Contains(out, secret) {
			t.Errorf("usage reply holds %q: %s", secret, out)
		}
	}
	var l PlanUsageList
	if err := json.Unmarshal([]byte(out), &l); err != nil {
		t.Fatal(err)
	}
	var claude *SubscriptionUsage
	for i := range l.Subscriptions {
		if l.Subscriptions[i].Harness == "claude" {
			claude = &l.Subscriptions[i]
		}
	}
	if claude == nil || !claude.UsageKnown || len(claude.Usage) != 1 || claude.Usage[0].UsedPercent != 42 ||
		claude.Usage[0].Status != "allowed" || claude.Usage[0].ResetsAt == nil || !claude.Usage[0].ResetsAt.Equal(reset) || claude.Usage[0].Runner != "rnr_one" {
		t.Fatalf("usage: %s", out)
	}

	// Every other route refuses the turn token.
	n := 0
	for _, rt := range append(slices.Clone(subscriptionRoutes), keyRoutes()...) {
		if rt.op == "listPlanUsage" {
			continue
		}
		body := ""
		if rt.method == "PUT" || rt.method == "POST" {
			body = "{}"
		}
		p := strings.ReplaceAll(rt.path, "{id}", "claude")
		if code, out := callAs(t, e, "abr_turn", rt.method, p, body); code != 403 {
			t.Errorf("turn token on %s %s: %d %s", rt.method, p, code, out)
		}
		n++
	}
	if n < 7 {
		t.Fatalf("only %d other routes", n)
	}
	if ks, _ := secrets.Status(keyName); !ks.Set {
		t.Error("a refused write removed the key")
	}
}

// The person's Remove of a token file a Connect left is removed (decided
// 2026-12-14): DELETE /api/v0/subscriptions/{id} is no route, and the token
// files and agy's home beside them stay through the call.
func TestStoredTokenRemoveRouteRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	subs := &credentials.Subscriptions{Dir: filepath.Join(dir, "subscriptions")}
	if err := os.MkdirAll(filepath.Join(subs.Dir, "agy-home", ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"claude.json", "agy.json"} {
		if err := os.WriteFile(filepath.Join(subs.Dir, f), []byte(`{"token":"FAKE-left-token"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	e := planEnv(t, st, subs, nil)
	for _, id := range []string{"claude", "agy", "codex"} {
		if code, out := callAs(t, e, token, "DELETE", "/api/v0/subscriptions/"+id, ""); code != 404 && code != 405 {
			t.Errorf("DELETE /api/v0/subscriptions/%s: %d %s", id, code, out)
		}
	}
	for _, rt := range routes {
		if rt.method == "DELETE" && rt.path == "/api/v0/subscriptions/{id}" {
			t.Errorf("%s %s is still a route", rt.method, rt.path)
		}
	}
	for _, p := range []string{"claude.json", "agy.json", filepath.Join("agy-home", ".gemini")} {
		if _, err := os.Stat(filepath.Join(subs.Dir, p)); err != nil {
			t.Errorf("%s went: %v", p, err)
		}
	}
}
