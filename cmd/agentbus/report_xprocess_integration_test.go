//go:build integration

package main

// The runner's report (protocol 9, reshaped in 10) across two processes: a real agentbus
// server and a real agentbus runner. Everything is read from control over
// the API.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// xRunner is one runner in GET /api/v0/runners, as far as these tests read.
type xRunner struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	Online        bool       `json:"online"`
	ReportedAt    *time.Time `json:"reported_at"`
	Traits        []string   `json:"traits"`
	OlderProtocol int        `json:"older_protocol"`
	Copies        *struct {
		Overlay    bool   `json:"overlay"`
		OverlayWhy string `json:"overlay_why"`
	} `json:"copies"`
	Inventory *struct {
		Turns      struct{ Total int } `json:"turns"`
		FolderJobs struct{ Total int } `json:"folder_jobs"`
	} `json:"inventory"`
	Harnesses []struct {
		Name     string     `json:"name"`
		Found    bool       `json:"found"`
		Version  string     `json:"version"`
		SignedIn *bool      `json:"signed_in"`
		Login    string     `json:"login"`
		Since    *time.Time `json:"since"`
		Reason   string     `json:"reason"`
	} `json:"harnesses"`
}

// runnerNamed reads the runner of that name from GET /api/v0/runners.
func (x *xproc) runnerNamed(name string) (xRunner, bool) {
	x.t.Helper()
	code, b := x.get("/api/v0/runners")
	if code != 200 {
		x.t.Fatalf("GET /api/v0/runners: %d %s", code, b)
	}
	var list struct {
		Runners []xRunner `json:"runners"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		x.t.Fatalf("GET /api/v0/runners: %v", err)
	}
	for _, r := range list.Runners {
		if r.Name == name {
			return r, true
		}
	}
	return xRunner{}, false
}

// login is the reading of one CLI on r: its login and reason.
func (r xRunner) login(cli string) (string, string) {
	for _, h := range r.Harnesses {
		if h.Name == cli {
			return h.Login, h.Reason
		}
	}
	return "", ""
}

// A separate runner process probes its CLIs and its report reaches control:
// GET /api/v0/runners reads each CLI's login (yes, no, unknown with its
// reason), the inventory and the traits. Once the runner stops, its report
// reads unknown (stale) after 3 probe intervals by control's clock, while
// the machine still reads online: the report's age is its own fact.
//
// The interval is longer than a probe takes here: each fake CLI is this
// test binary, which under -race takes about a second to start on a loaded
// machine, and one probe runs six commands (4.4 s measured at a load of 19,
// 2026-12-02). A report goes stale only after three intervals with no probe
// ended, so a 3 s interval holds a probe of up to 9 s, twice that.
func TestXProcRunnerReport(t *testing.T) {
	t.Parallel()
	const probe = 3 * time.Second
	x := startServerEnv(t, []string{"AGENTBUS_TEST_PROBE_MS=3000"})
	// claude's status command answers 0 (logged in); codex's answers 1;
	// agy's prints its quota as agy 1.5.25 did (harness/agy_test.go).
	x.setAgentEnv("ABTEST_FAKE_AUTH_EXIT=0", "ABTEST_FAKE_LOGIN_EXIT=1", "ABTEST_FAKE_VERSION=2.1.333",
		"ABTEST_FAKE_USAGE_EXIT=0", "ABTEST_FAKE_USAGE_STDOUT="+agyUsageJSON)
	cmd := x.startRunner(x.base, "reporter")

	// The first probe ends some seconds after the runner starts.
	const wait = 45 * time.Second
	var r xRunner
	waitFor(t, "the runner's report on control", func() bool {
		var ok bool
		r, ok = x.runnerNamed("reporter")
		return ok && r.ReportedAt != nil && len(r.Harnesses) > 0
	})
	for cli, want := range map[string][2]string{
		"claude":   {"yes", ""},
		"codex":    {"no", ""},
		"agy":      {"yes", ""},
		"opencode": {"unknown", queue.ReasonNoLogin},
		"shell":    {"unknown", queue.ReasonNoLogin},
	} {
		if login, reason := r.login(cli); login != want[0] || reason != want[1] {
			t.Errorf("%s: login %q reason %q, want %v", cli, login, reason, want)
		}
	}
	for _, h := range r.Harnesses {
		if h.Name == "claude" && (!h.Found || h.Version != "2.1.333" || h.SignedIn == nil || !*h.SignedIn || h.Since == nil) {
			t.Errorf("claude row %+v", h)
		}
	}
	for _, tr := range []string{"CLI_CLAUDE", "CLI_CLAUDE_LOGGED_IN", "CLI_CODEX", "CLI_OPENCODE"} {
		if !slices.Contains(r.Traits, tr) {
			t.Errorf("traits %v lack %s", r.Traits, tr)
		}
	}
	if slices.Contains(r.Traits, "CLI_CODEX_LOGGED_IN") {
		t.Errorf("traits %v say codex is logged in", r.Traits)
	}
	if r.Inventory == nil || r.Inventory.Turns.Total < 1 || r.Inventory.FolderJobs.Total != queue.FolderCapacity {
		t.Errorf("inventory %+v", r.Inventory)
	}
	// The quota agy usage printed is agy's plan usage, read on that runner.
	code, b := x.get("/api/v0/plan-usage")
	var usage struct {
		Subscriptions []struct {
			Harness string `json:"harness"`
			Usage   []struct {
				Window        string     `json:"window"`
				WindowMinutes int        `json:"window_minutes"`
				UsedPercent   float64    `json:"used_percent"`
				ResetsAt      *time.Time `json:"resets_at"`
				Runner        string     `json:"runner"`
			} `json:"usage"`
		} `json:"subscriptions"`
	}
	if code != 200 || json.Unmarshal(b, &usage) != nil {
		t.Fatalf("plan usage: %d %s", code, b)
	}
	found := false
	for _, s := range usage.Subscriptions {
		for _, u := range s.Usage {
			if s.Harness == "agy" && u.Window == "gemini-weekly" && u.WindowMinutes == 10080 && u.UsedPercent == 5 && u.ResetsAt != nil && u.Runner == r.ID {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("plan usage has no agy reading of the runner: %s", b)
	}
	// The beat keeps the report fresh while the runner runs: reported_at
	// moves with each probe, so it never reads stale across a whole grace
	// period and an interval more.
	first := *r.ReportedAt
	end := first.Add((queue.StaleAfter + 1) * probe)
	waitFor(t, "the report to move past a grace period and an interval", func() bool {
		r, _ = x.runnerNamed("reporter")
		if login, reason := r.login("claude"); login != "yes" {
			t.Fatalf("a running runner's report read %q (%s): reported %v, first reported %v",
				login, reason, r.ReportedAt, first)
		}
		return r.ReportedAt.After(end)
	})

	// Stop the runner. Its report goes stale after 3 intervals.
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stopped runner's report read stale", func() bool {
		r, _ = x.runnerNamed("reporter")
		login, reason := r.login("claude")
		return login == "unknown" && reason == queue.ReasonStale
	})
	if !r.Online || len(r.Traits) != 0 {
		t.Errorf("a stale report: online %v traits %v; want online (seen in the last minute) and no traits", r.Online, r.Traits)
	}
	for _, h := range r.Harnesses {
		if h.Name == "claude" && (h.SignedIn != nil || h.Since == nil || !h.Since.Equal(r.ReportedAt.Add(queue.StaleAfter*probe))) {
			t.Errorf("stale claude row %+v, reported %v", h, r.ReportedAt)
		}
	}
}

// agyUsageJSON is agy usage --json signed in, as agy 1.5.25 printed it on
// 2026-12-07, descriptions cut.
const agyUsageJSON = `{"conversation_id":"","status":"SUCCESS","response":"","command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.9496623873710632,"reset_time":"2026-12-13T22:51:26Z"}]}]}}}`

// A runner of an older protocol is refused with a plain sentence at sign-in
// and at take, while its heartbeat keeps it online; control keeps the
// refusal on its row, and its logins read unknown (older_agentbus). The test
// process plays the older runner: a build of protocol 8 cannot be had here.
func TestXProcOlderRunnerRefused(t *testing.T) {
	t.Parallel()
	x := startServer(t)
	post := func(path, tok, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("POST", x.base+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	// An agentbus login of protocol 8: refused, saying why.
	code, body := post("/api/v0/runner/login", "", `{"name":"old","capacity":1,"protocol":8}`)
	if code != 400 || !strings.Contains(body, "another runner protocol than control") {
		t.Fatalf("login of protocol 8: %d %s", code, body)
	}
	// A machine that joined under this release, then ran an older one.
	code, body = post("/api/v0/runner/login", "", `{"name":"old","capacity":1,"protocol":26,"capabilities":{"machine":"con_00000000000000ab"}}`)
	var started jobs.LoginStarted
	if code != 201 || json.Unmarshal([]byte(body), &started) != nil {
		t.Fatalf("login: %d %s", code, body)
	}
	if code, b := x.post("/api/v0/runners/pending/"+started.Login+"/approve", map[string]string{"code": started.Code}); code != 204 {
		t.Fatalf("approve: %d %s", code, b)
	}
	code, body = post("/api/v0/runner/heartbeat", started.Token,
		`{"capacity":1,"capabilities":{"harnesses":[{"name":"claude","found":true,"signed_in":true}]}}`)
	if code != 200 {
		t.Fatalf("heartbeat of protocol 8: %d %s", code, body)
	}
	code, body = post("/api/v0/runner/take", started.Token, `{"wait_ms":0,"protocol":8,"lane":"interactive"}`)
	if code != 400 || !strings.Contains(body, fmt.Sprintf("another runner protocol than control (%d): run the same agentbus release on both", jobs.ProtocolVersion)) {
		t.Fatalf("take of protocol 8: %d %s", code, body)
	}
	// Its next heartbeat names no protocol, and leaves the refusal on.
	if code, body := post("/api/v0/runner/heartbeat", started.Token, `{"capacity":1}`); code != 200 {
		t.Fatalf("heartbeat of protocol 8: %d %s", code, body)
	}
	r, ok := x.runnerNamed("old")
	if !ok || r.OlderProtocol != 8 || !r.Online || len(r.Traits) != 0 {
		t.Fatalf("the older runner on GET /api/v0/runners: %+v", r)
	}
}
