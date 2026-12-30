//go:build integration

package main

// 0.6.11 slices 4 and 5, across processes: control (agentbus server) runs
// every plan turn on its tool's own login, and a separate runner process runs
// them. An own-login turn's call goes from the runner's gateway
// to the vendor on the tool's own login on the runner's machine, never
// through control's relay; the runner records it and sends it to control with
// the turn, cost and plan reading included. A key turn on the same runner
// still goes through the relay, which adds control's key and records it. Each
// call is in control's record exactly once.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
)

func TestXProcOwnLoginTurnRecordedByItsRunner(t *testing.T) {
	t.Parallel()
	const (
		ownToken = "sk-ant-oat01-RUNNER-OWN-LOGIN-FAKE-0123456789"
		orKey    = "sk-or-v1-CONTROL-KEY-FAKE-0123456789"
		reqBody  = `{"model":"claude-haiku-5-5","messages":[{"role":"user","content":"fake turn"}]}`
		// Claude Code's startup quota check: a probe, no turn of its own.
		quotaBody = `{"model":"claude-haiku-5-5","max_tokens":1,"messages":[{"role":"user","content":"quota"}],"metadata":{}}`
		reply     = `{"type":"message","model":"claude-haiku-5-5","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":30,"output_tokens":10}}`
	)
	var mu sync.Mutex
	var hits []string // "path auth" per call
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Utilization", "0.42")
		w.Header().Set("Anthropic-Ratelimit-Unified-7d-Status", "allowed")
		w.Header().Set("X-Codex-Primary-Used-Percent", "99")
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(vendor.Close)
	snap := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), hits...) }

	folder := t.TempDir()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + vendor.URL,
		"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, "claude")
	x.setModelKey("openrouter", orKey)
	// The runner's machine: its own claude login (the token claude reads,
	// and a status command that says logged in and names an account), and
	// the vendor its own-login calls go to.
	x.setAgentEnv("AGENTBUS_TEST_UPSTREAM="+vendor.URL, "CLAUDE_CODE_OAUTH_TOKEN="+ownToken,
		"ABTEST_FAKE_AUTH_EXIT=0", `ABTEST_FAKE_BODIES={"*":[`+strconv.Quote(quotaBody)+`,`+strconv.Quote(reqBody)+`]}`)
	x.addRunner("r", folder)
	fs := x.folders()
	// A plan reading is keyed by the account the runner's latest probe read:
	// the first probe must be in before the turn.
	waitFor(t, "the runner's first probe", func() bool {
		r, ok := x.runnerNamed("r")
		login, _ := r.login("claude")
		return ok && login == "yes"
	})

	run := func(body map[string]any) (session, turn string) {
		body["folder_ref"], body["machine"], body["prompt"] = fs[0].Ref, fs[0].Machine, "hi"
		code, st := x.startTurnX(body)
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("start %v: %d %+v", body, code, st)
		}
		var state, why string
		waitFor(t, "the turn ends", func() bool {
			state, why = x.turnOf(st.Turn)
			return state != "working" && state != "submitted" && state != ""
		})
		if state != "completed" {
			t.Fatalf("the turn ended %s (%s)", state, why)
		}
		return st.Session, st.Turn
	}

	// A plan turn: on the runner's own login, straight to the vendor.
	ownSession, ownTurn := run(map[string]any{"agent": "claude"})
	if got := snap(); len(got) != 2 || got[0] != "/v1/messages Bearer "+ownToken || got[1] != got[0] {
		t.Fatalf("the vendor saw %v, want the probe and the call on the runner's own login", got)
	}
	// A key turn: through control's relay, which adds control's key.
	code, b := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "OR", "harness": "claude",
		"access": "openrouter", "model": "anthropic/claude-haiku-5-5", "key_env": "AB_TEST_OR_KEY"})
	var ag struct {
		ID string `json:"id"`
	}
	if code != http.StatusCreated || json.Unmarshal(b, &ag) != nil || ag.ID == "" {
		t.Fatalf("create the OpenRouter agent: %d %s", code, b)
	}
	keySession, keyTurn := run(map[string]any{"agent": ag.ID})
	if got := snap(); len(got) != 4 || got[2] != "/v1/messages Bearer "+orKey || got[3] != got[2] {
		t.Fatalf("the vendor saw %v, want the key turn's probe and call with control's key", got)
	}

	events := func(session string) ([]event.Event, string) {
		code, b := x.get("/api/v0/sessions/" + session + "/events")
		if code != 200 {
			t.Fatalf("GET events: %d", code)
		}
		var page struct {
			Events []event.Event `json:"events"`
		}
		if err := json.Unmarshal(b, &page); err != nil {
			t.Fatal(err)
		}
		return page.Events, string(b)
	}
	wantAccount := harness.AccountKey(harness.Info{Name: "claude", Plan: harness.PlanOf("claude")},
		`{"email":"someone@example.com","orgId":"org-of-someone"}`)
	for _, c := range []struct {
		session, turn string
		own           bool
	}{{ownSession, ownTurn, true}, {keySession, keyTurn, false}} {
		var evs []event.Event
		var raw string
		// The runner's forward and the turn's end race the read: wait for
		// both calls' replies in control's record.
		waitFor(t, "the calls in control's record", func() bool {
			evs, raw = events(c.session)
			n := 0
			for _, e := range evs {
				if e.Kind == event.ModelResponded {
					n++
				}
			}
			return n >= 2
		})
		var requested, responded, plans, probes int
		for _, e := range evs {
			// The probe has no turn and names its run; every other call
			// event is the turn's (review t_efa3bbead6fe2aff P1: an
			// own-login turn's probe never reached control).
			if e.Probe {
				probes++
				if e.Turn != "" || e.Run != c.turn {
					t.Errorf("own %v: probe %s turn %q run %q", c.own, e.Kind, e.Turn, e.Run)
				}
			}
			switch e.Kind {
			case event.ModelRequested:
				requested++
			case event.ModelResponded:
				responded++
				if (e.Turn != c.turn && e.Run != c.turn) || e.CostUSD == nil || *e.CostUSD <= 0 {
					t.Errorf("own %v: model.responded turn %q run %q cost %v", c.own, e.Turn, e.Run, e.CostUSD)
				}
			case event.PlanUsage:
				plans++
				p := e.Plan
				if p.Subscription != "claude" || p.Window != "7d" || p.UsedPercent != 42 || p.Account != wantAccount ||
					!strings.HasPrefix(p.Runner, "con_") || p.Connection != "" || e.Turn != c.turn {
					t.Errorf("plan.usage %+v %+v", e, p)
				}
			}
		}
		if requested != 2 || responded != 2 || probes != 2 {
			t.Errorf("own %v: %d model.requested, %d model.responded, %d probe events in control's record, want 2 each",
				c.own, requested, responded, probes)
		}
		// Plan usage is read on the own login, from the entry's names only.
		// The two replies say the same, so they are one reading (plan.go).
		if want := map[bool]int{true: 1, false: 0}[c.own]; plans != want {
			t.Errorf("own %v: %d plan.usage, want %d", c.own, plans, want)
		}
		for _, secret := range []string{ownToken, orKey, "someone@example.com", "org-of-someone"} {
			if strings.Contains(raw, secret) {
				t.Errorf("own %v: control's record holds %q", c.own, secret)
			}
		}
	}
}

// 0.6.11 slice 5, across processes: control in this process, and a runner in
// its own process that walls its Copy turns. A walled plan turn runs on its
// tool's own login in the runner user's real home: its wall hides the
// runner's data folder whole and nothing of the tool's login, and its call
// reaches the vendor on that login. A key turn on the same runner keeps its
// clean home and a wall that hides the tool's login file. The wall here is
// the stand-in, which logs the srt settings the runner built (srt cannot
// wall inside another wall); run/wall_integration_test.go checks the same
// with the real srt.
func TestXProcOwnLoginWalledTurn(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var hits []string
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		hits = append(hits, r.URL.Path+" "+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"type":"message","model":"claude-haiku-5-5","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	t.Cleanup(vendor.Close)
	serverHome := t.TempDir()
	loginFake(t)
	realHome, err := filepath.EvalSymlinks(ownEnv(t).Getenv("HOME"))
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("HOME", realHome)
	login := filepath.Join(realHome, ".claude", ".credentials.json")
	if err := os.MkdirAll(filepath.Dir(login), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(login, []byte(`{"claudeAiOauth":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), apiKeys: map[string]*url.URL{"claude": mustURL(vendor.URL)},
		logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	tok := readToken(t, serverHome)
	x := &xproc{t: t, bin: agentbusBinary(t), serverHome: serverHome, base: "http://" + server.addr, tok: tok}
	folder := realTemp(t)
	log := filepath.Join(t.TempDir(), "walls.jsonl")
	report := filepath.Join(t.TempDir(), "report.json")
	machine, runnerData := spawnWallRunner(t, x, "walled", folder, true, log, "AGENTBUS_TEST_UPSTREAM="+vendor.URL,
		"ABTEST_FAKE_CALL=1", `ABTEST_FAKE_BODY={"model":"claude-haiku-5-5","messages":[{"role":"user","content":"hi"}]}`,
		"ABTEST_FAKE_OUT="+report, "CLAUDE_CONFIG_DIR=")
	if d, err := filepath.EvalSymlinks(runnerData); err == nil {
		runnerData = d
	}
	waitWallReport(t, x, "walled")
	waitFor(t, "the runner's report says claude is logged in", func() bool {
		r, ok := x.runnerNamed("walled")
		login, _ := r.login("claude")
		return ok && login == "yes"
	})
	if code, _ := putSecret(t, server, tok, "model/anthropic", "sk-ant-api03-FAKE-control-key-0123456789"); code != http.StatusOK {
		t.Fatalf("set the key: %d", code)
	}
	code, ag := sendAPI(t, server, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "name": "Keyed", "harness": "claude", "access": "api"})
	if code != http.StatusCreated {
		t.Fatalf("create the key agent: %d %v", code, ag)
	}
	run := func(agent string) (wallLine, map[string]string) {
		t.Helper()
		before := len(wallLines(t, log))
		os.Remove(report)
		j := queueTurn(t, server, tok, map[string]any{"folder_ref": folders.Ref(folder), "machine": machine, "agent": agent, "prompt": "hi"})
		if j = waitJob(t, server, tok, j.ID); j.State != queue.Finished {
			t.Fatalf("%s's walled turn: %s %s", agent, j.State, j.Result)
		}
		lines := wallLines(t, log)
		if len(lines) != before+1 {
			t.Fatalf("%s's walled turn built %d walls, want 1", agent, len(lines)-before)
		}
		return lines[len(lines)-1], envOf(t, report)
	}
	under := func(p, dir string) bool { return p == dir || strings.HasPrefix(p, dir+string(filepath.Separator)) }

	own, ownEnv := run(boxedAgent(t, x, map[string]any{"name": "Own", "harness": "claude", "access": "subscription"}))
	if !slices.Contains(own.Settings.Filesystem.DenyRead, stateOf(runnerData)) {
		t.Errorf("the own-login turn's wall does not hide the runner's state folder %s: %q", stateOf(runnerData), own.Settings.Filesystem.DenyRead)
	}
	for _, d := range own.Settings.Filesystem.DenyRead {
		if under(login, d) || under(d, realHome) {
			t.Errorf("the own-login turn's wall hides %s, of the real home %s", d, realHome)
		}
	}
	if ownEnv["HOME"] != realHome || ownEnv["CLAUDE_CONFIG_DIR"] != "" {
		t.Errorf("the own-login turn ran with HOME %q CLAUDE_CONFIG_DIR %q, want the real home %s", ownEnv["HOME"], ownEnv["CLAUDE_CONFIG_DIR"], realHome)
	}
	mu.Lock()
	got := append([]string(nil), hits...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "/v1/messages Bearer "+fakeSubscription {
		t.Fatalf("the vendor saw %v, want the own-login turn's call on its own login", got)
	}

	key, keyEnv := run(ag["id"].(string))
	if !slices.Contains(key.Settings.Filesystem.DenyRead, stateOf(runnerData)) || !slices.Contains(key.Settings.Filesystem.DenyRead, login) {
		t.Errorf("the key turn's wall hides %q, want the state folder %s and the login %s", key.Settings.Filesystem.DenyRead, stateOf(runnerData), login)
	}
	keyHome, _ := filepath.EvalSymlinks(keyEnv["HOME"])
	if keyHome == realHome || !under(keyHome, workOf(runnerData)) {
		t.Errorf("the key turn ran with HOME %q, want a clean home of the session's", keyEnv["HOME"])
	}
}
