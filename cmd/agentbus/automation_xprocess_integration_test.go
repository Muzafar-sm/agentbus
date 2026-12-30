//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

const scanAndFile = `package: gap_scan
kind: automation
version: 1
title: Gap scan
description: The Scout reads, the Steward files.
inputs:
  type: object
  properties:
    repo: {type: string, default: a/b}
needs: {agents: [Scout, Steward]}
on: {call: {}}
steps:
  - id: scan
    uses: ask_agent
    with: {agent: Scout, prompt: "scan the record"}
  - id: file
    uses: ask_agent
    with: {agent: Steward, prompt: "for {inputs.repo}: {steps.scan.result}"}
`

// xRun is a run as GET /api/v0/automations/runs/{id} answers it.
type xRun struct {
	State   string
	Error   string
	Outputs map[string]string
	Steps   []struct{ ID, State, Turn, Session, Result, Error string }
}

func (x *xproc) automationRun(id string) xRun {
	x.t.Helper()
	code, raw := x.get("/api/v0/automations/runs/" + id)
	var r xRun
	if code != 200 || json.Unmarshal(raw, &r) != nil {
		x.t.Fatalf("GET the run: %d %s", code, raw)
	}
	return r
}

// An automation, across control and a runner process of its own. Its run starts
// with no runner there, and control is stopped and started while the first
// step's turn waits: each step starts one turn, the second is told the first
// one's reply and whose it is, and the run ends with the last reply.
func TestXProcAnAutomationRuns(t *testing.T) {
	t.Parallel()
	v := newAwayVendor(t, "")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + v.url()}, "claude")
	boxAgent(t, x, "Scout", "")
	boxAgent(t, x, "Steward", "")
	x.setAgentEnv("ABTEST_FAKE_BODY="+retryBody, "ABTEST_FAKE_CALL=1",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	if code, raw := x.post("/api/v0/automations", map[string]any{"file": scanAndFile}); code != 201 {
		t.Fatalf("add: %d %s", code, raw)
	}
	code, raw := x.post("/api/v0/automations/gap_scan/runs", map[string]any{})
	var st struct{ Run string }
	if code != 202 || json.Unmarshal(raw, &st) != nil || st.Run == "" {
		t.Fatalf("run: %d %s", code, raw)
	}
	waitFor(t, "the first step's turn", func() bool { return x.automationRun(st.Run).Steps[0].Turn != "" })
	first := x.automationRun(st.Run).Steps[0].Turn
	x.whileStopped(func() {})
	x.addRunner("far")
	var r xRun
	waitFor(t, "the run ends", func() bool { r = x.automationRun(st.Run); return r.State != "working" })
	if r.State != queue.TurnCompleted || len(r.Steps) != 2 || r.Steps[0].Turn != first || r.Steps[0].Result == "" ||
		r.Steps[1].Result == "" || r.Outputs["result"] != r.Steps[1].Result {
		t.Fatalf("the run: %+v", r)
	}
	started := map[string]event.Event{}
	for _, e := range x.onControl(event.TurnStarted) {
		if o := e.Origin; o != nil && o.Kind == event.OriginAutomation && o.Run == st.Run {
			if _, twice := started[o.Step]; twice {
				t.Errorf("step %s started two turns", o.Step)
			}
			started[o.Step] = e
		}
	}
	if len(started) != 2 {
		t.Fatalf("%d turns name the run", len(started))
	}
	file := started["file"]
	if !strings.Contains(file.Text, "for a/b: ") || !strings.Contains(file.Text, r.Steps[0].Result) || !strings.Contains(file.Text, "the reply of another agent, turn "+first) {
		t.Errorf("the second turn was told:\n%s", file.Text)
	}
	told := false
	for _, e := range x.onControl(event.ContextAdded) {
		for _, a := range e.Added {
			told = told || e.Turn == file.Turn && strings.Contains(a.Text, "This turn is step file of a run of the automation gap_scan (run "+st.Run+")")
		}
	}
	if !told {
		t.Error("the second turn was not told that it is a step")
	}
}

// A stop reaches a turn two levels below a step, at work on a runner that is a
// process of its own, and the step's own turn beside it: both agents end.
func TestXProcAStoppedRunEndsTurnsOnARunner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	deep, held := filepath.Join(dir, "deep"), filepath.Join(dir, "held")
	x := startServerEnv(t, nil, "claude")
	for _, name := range []string{"Scout", "Steward", "Helper"} {
		boxAgent(t, x, name, "")
	}
	never := filepath.Join(dir, "never")
	ask := func(prompt string) string { return `/api/v0/turns {"agent":"Helper","prompt":"` + prompt + `"}` }
	steps, err := json.Marshal(map[string][]map[string]string{
		"scan the record": {{"post": ask("level one"), "out": filepath.Join(dir, "one")}},
		"level one":       {{"post": ask("level two"), "out": filepath.Join(dir, "two")}},
		// In the asker's scratch, so it waits behind the asker and never starts.
		"level two": {{"post": strings.Replace(ask("too late"), "{", `{"scratch":"asker",`, 1), "out": deep}, {"wait": never}},
		"hold on":   {{"post": ask("beside"), "out": held}, {"wait": never}},
	})
	if err != nil {
		t.Fatal(err)
	}
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps),
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	x.addRunner("far")
	file := strings.Replace(scanAndFile, `"for {inputs.repo}: {steps.scan.result}"`, `"hold on"`, 1)
	if code, raw := x.post("/api/v0/automations", map[string]any{"file": file}); code != 201 {
		t.Fatalf("add: %d %s", code, raw)
	}
	code, raw := x.post("/api/v0/automations/gap_scan/runs", map[string]any{})
	var st struct{ Run string }
	if code != 202 || json.Unmarshal(raw, &st) != nil || st.Run == "" {
		t.Fatalf("run: %d %s", code, raw)
	}
	there := func(p string) func() bool { return func() bool { _, err := os.Stat(p); return err == nil } }
	waitFor(t, "the turn two levels down at work", there(deep))
	waitFor(t, "the second step's turn at work", there(held))
	_, two := askedSession(t, filepath.Join(dir, "two"))
	_, late := askedSession(t, deep)
	step := x.automationRun(st.Run).Steps[1].Turn
	for _, turn := range []string{two, step} {
		if s := x.turnState(turn); s != "working" {
			t.Fatalf("turn %s is %s before the stop", turn, s)
		}
	}
	if code, raw := x.post("/api/v0/automations/runs/"+st.Run+"/stop", nil); code != 200 {
		t.Fatalf("stop: %d %s", code, raw)
	}
	for _, turn := range []string{two, step, late} {
		x.waitTurnEnd(turn, "canceled")
	}
	ran := map[string]bool{}
	for _, e := range x.onControl(event.RunEnded) {
		ran[e.Turn] = true
	}
	if !ran[two] || !ran[step] || ran[late] {
		t.Errorf("runs that ended on the runner: %v, want %s and %s, and not %s", ran, two, step, late)
	}
}

// The key an automation belongs to ends as control goes down: the queue holds the end,
// and neither the record nor the reactor has heard of it. Once control is back the
// run is stopped by who ended the key. The turn at work on a runner of its own is not
// told to stop, and completes. The one it asked for, which waits behind it, never starts.
func TestXProcAKeyEndsBeforeControlHearsOfIt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	asked, never := filepath.Join(dir, "asked"), filepath.Join(dir, "never")
	x := startServerEnv(t, nil, "claude")
	boxAgent(t, x, "Scout", "")
	boxAgent(t, x, "Steward", "")
	steps, err := json.Marshal(map[string][]map[string]string{
		// In the step's scratch (scratch asker), so it waits behind the step's turn.
		"scan the record": {{"post": `/api/v0/turns {"agent":"Scout","prompt":"below","scratch":"asker"}`, "out": asked}, {"wait": never}},
		"below":           {{"wait": never}},
	})
	if err != nil {
		t.Fatal(err)
	}
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps),
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	x.addRunner("far")
	var owner struct{ ID, Key string }
	if code, raw := x.post("/api/v0/keys", map[string]any{"name": "owner"}); code != 201 || json.Unmarshal(raw, &owner) != nil {
		t.Fatalf("make a key: %d %s", code, raw)
	}
	if code, raw := doAs(t, x, owner.Key, "POST", "/api/v0/automations", map[string]any{"file": scanAndFile}); code != 201 {
		t.Fatalf("add: %d %s", code, raw)
	}
	code, raw := x.post("/api/v0/automations/gap_scan/runs", map[string]any{})
	var st struct{ Run string }
	if code != 202 || json.Unmarshal(raw, &st) != nil || st.Run == "" {
		t.Fatalf("run: %d %s", code, raw)
	}
	waitFor(t, "the step's turn at work", func() bool { _, err := os.Stat(asked); return err == nil })
	_, below := askedSession(t, asked)
	step := x.automationRun(st.Run).Steps[0].Turn
	x.whileStopped(func() {
		q, err := queue.Open(filepath.Join(x.serverHome, "jobs.db"), nil, "own_0123456789abcdef")
		if err != nil {
			t.Fatal(err)
		}
		defer q.Close()
		if _, err := q.RevokeKeyBy(queue.DefaultTeam, owner.ID, nil, json.RawMessage(`{"kind":"person","key_id":"key_who"}`)); err != nil {
			t.Fatal(err)
		}
	})
	var r xRun
	waitFor(t, "the run ends", func() bool { r = x.automationRun(st.Run); return r.State != "working" })
	if err := os.WriteFile(never, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(step, "completed")
	x.waitTurnEnd(below, "canceled")
	if r.State != queue.TurnCanceled || r.Error != "a key the run belongs to has ended" || r.Steps[1].State != "waiting" {
		t.Errorf("the run: %+v", r)
	}
	ended := x.onControl(event.AutomationRunEnded)
	if len(ended) != 1 || ended[0].By == nil || ended[0].By.KeyID != "key_who" {
		t.Errorf("the run was stopped by %+v", ended)
	}
}

// Steps side by side, across control and a runner process of its own. One calls
// a service that does not answer, and the other's turn waits for a runner, as
// control is stopped and started: the call is not made again and its step ends
// failed, unknown; the turn is the same one, runs and is recorded; then the run
// ends failed, told once to the session its file names.
func TestXProcStepsSideBySide(t *testing.T) {
	t.Parallel()
	came := make(chan struct{}, 10)
	var calls atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		b, _ := io.ReadAll(r.Body)
		if _ = json.Unmarshal(b, &req); req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]any{"name": "fake", "version": "1"}}
		switch req.Method {
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "get_me", "description": "Me.", "inputSchema": map[string]any{"type": "object", "properties": map[string]any{}}}}}
		case "tools/call":
			calls.Add(1)
			came <- struct{}{}
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	t.Cleanup(srv.Close)
	x := startServerEnv(t, []string{"AGENTBUS_TEST_PACKAGES=" + registryAt(t, srv.URL), "AGENTBUS_TEST_INTEGRATION_ROOTS=" + certFile(t, srv)}, "claude")
	boxAgent(t, x, "Scout", "")
	x.setAgentEnv(`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	if code, raw := x.post("/api/v0/integrations", map[string]any{"from": map[string]any{"package": "github"}}); code != 201 {
		t.Fatalf("add the integration: %d %s", code, raw)
	}
	if i := x.saveSecret(t, "integration/github", ghMarked).Integration; i == nil || !i.Ready {
		t.Fatalf("the integration: %+v", i)
	}
	const file = `package: beside
kind: automation
version: 1
title: Beside
description: A tool and a turn, side by side.
needs: {agents: [Scout], integrations: [github]}
on: {call: {}}
steps:
  - id: me
    uses: github/get_me
  - id: scan
    needs: []
    uses: call_api # this registry has no tool package
    with: {method: POST, path: /api/v0/turns, body: {agent: Scout, prompt: "scan"}}
`
	if code, raw := x.post("/api/v0/automations", map[string]any{"file": file}); code != 201 {
		t.Fatalf("add: %d %s", code, raw)
	}
	code, raw := x.post("/api/v0/automations/beside/runs", map[string]any{})
	var st struct{ Run string }
	if code != 202 || json.Unmarshal(raw, &st) != nil {
		t.Fatalf("run: %d %s", code, raw)
	}
	testwait.Recv(t, "the service's call", came)
	waitFor(t, "the other step's turn", func() bool { return x.automationRun(st.Run).Steps[1].Turn != "" })
	turn := x.automationRun(st.Run).Steps[1].Turn
	x.whileStopped(func() {})
	waitFor(t, "the call's step ends", func() bool { return x.automationRun(st.Run).Steps[0].State == "failed" })
	if r := x.automationRun(st.Run); r.State != "working" || !strings.HasPrefix(r.Steps[0].Error, "unknown") || r.Steps[1].State != "working" {
		t.Fatalf("after the restart: %+v", r)
	}
	x.addRunner("far")
	var r xRun
	waitFor(t, "the run ends", func() bool { r = x.automationRun(st.Run); return r.State != "working" })
	if r.State != queue.TurnFailed || r.Steps[1].State != "completed" || r.Steps[1].Turn != turn || calls.Load() != 1 {
		t.Fatalf("%d calls: %+v", calls.Load(), r)
	}
}

// Automations that start by themselves, across control and a runner process of
// its own. One is due with no runner there, and control is stopped before one
// takes its turn: one run starts, and ends after. The end of its step's turn
// starts the one that follows it, once. Control is stopped across the next due
// time, which is missed; the one after starts a run. Each step names its session
// by an input: two runs are two turns in the one session, opened before.
func TestXProcAnAutomationStartsByItself(t *testing.T) {
	t.Parallel()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	boxAgent(t, x, "Scout", "")
	boxAgent(t, x, "Steward", "")
	x.setAgentEnv(`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	file := func(name, agent, on string) string {
		return "package: " + name + "\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\ninputs: {type: object, properties: {in: {type: string}}, required: [in]}\nneeds: {agents: [" + agent + "]}\non:\n  " + on +
			"\nsteps:\n  - id: ask\n    uses: ask_agent\n    with: {agent: " + agent + ", session: \"{inputs.in}\", prompt: look}\n"
	}
	sessions := map[string]string{}
	for _, a := range [][3]string{{"timed", "Scout", "schedule: {every: 2h}"}, {"after", "Steward", "event: {event: turn.completed, filter: {origin: {automation: timed}}}"}} {
		code, raw := x.post("/api/v0/sessions", map[string]any{"agent": a[1]})
		var s struct{ Session string }
		if code != 201 || json.Unmarshal(raw, &s) != nil || s.Session == "" {
			t.Fatalf("open a session: %d %s", code, raw)
		}
		sessions[a[0]] = s.Session
		if code, raw := x.post("/api/v0/automations", map[string]any{"file": file(a[0], a[1], a[2]), "with": map[string]any{"in": s.Session}}); code != 201 {
			t.Fatalf("add: %d %s", code, raw)
		}
	}
	timer := func() (on xTimer) {
		code, raw := x.get("/api/v0/ons")
		var l struct{ Ons []xTimer }
		if code != 200 || json.Unmarshal(raw, &l) != nil {
			t.Fatalf("GET /api/v0/ons: %d %s", code, raw)
		}
		for _, o := range l.Ons {
			if o.Event == queue.OnTimer {
				on = o
			}
		}
		return on
	}
	runs := func(name string) (ids []string) {
		for _, e := range x.onControl(event.AutomationRunStarted) {
			if e.Automation.Name == name {
				ids = append(ids, e.Automation.Run)
			}
		}
		return ids
	}
	ends := func(name string, n int) xRun {
		var r xRun
		waitFor(t, name+" ends", func() bool {
			ids := runs(name)
			if len(ids) < n {
				return false
			}
			r = x.automationRun(ids[n-1])
			return r.State != "working"
		})
		if r.State != queue.TurnCompleted || len(runs(name)) != n {
			t.Fatalf("%s, run %d of %d: %+v", name, n, len(runs(name)), r)
		}
		return r
	}
	to := func(at time.Time) { moveClockOn(t, clock, at.Sub(time.Now())) }
	to(timer().Due)
	waitFor(t, "the due time starts a run", func() bool { return len(runs("timed")) == 1 })
	x.whileStopped(func() {})
	x.addRunner("far")
	ends("timed", 1)
	ends("after", 1)

	second := timer().Due
	x.whileStopped(func() { to(second.Add(5 * time.Minute)) })
	waitFor(t, "the missed due time is skipped", func() bool { return len(x.onControl(event.OnSkipped)) == 1 })
	if e := x.onControl(event.OnSkipped)[0]; e.On.Reason != queue.SkipMissed || e.On.Automation != "timed" {
		t.Errorf("on.skipped: %+v", e.On)
	}
	to(timer().Due)
	ends("timed", 2)
	ends("after", 2)
	for name, in := range sessions {
		turns := map[string]bool{}
		for _, run := range runs(name) {
			if s := x.automationRun(run).Steps[0]; s.Session != in {
				t.Errorf("%s ran in %s, want %s", name, s.Session, in)
			} else {
				turns[s.Turn] = true
			}
		}
		started := 0
		for _, e := range x.onControl(event.TurnStarted) {
			if e.Session == in {
				if started++; !turns[e.Turn] {
					t.Errorf("turn %s in the session of %s is of no run", e.Turn, name)
				}
			}
		}
		if len(turns) != 2 || started != 2 {
			t.Errorf("%s: %d turns of its runs, %d in its session, want 2", name, len(turns), started)
		}
	}
}

// Why a model call of a step was refused, across control and a runner process of its
// own. The vendor's refusal is content: whoever reads the run reads it. Control's,
// whose relay finds no key set any more, is AgentBus's own, though the turn's agent
// failed of it and said a line of its own: one who may not read the run's key is told
// a fixed sentence.
func TestXProcWhoRefusedAStepsModelCall(t *testing.T) {
	t.Parallel()
	const said = "request t_0123456789abcdef was refused"
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"`+said+`"}}`)
	}))
	t.Cleanup(vendor.Close)
	dir := t.TempDir()
	report, release := filepath.Join(dir, "report"), filepath.Join(dir, "release")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, "claude")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_CALL_AFTER="+freshClaudeBody("scan"),
		"ABTEST_FAKE_STDERR=Error: the agent's own line", "ABTEST_FAKE_EXIT=1")
	x.setModelKey("openrouter", testORKey)
	if code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "name": "Scout", "harness": "claude", "access": "openrouter", "model": "anthropic/claude-haiku-5-5"}); code != 201 {
		t.Fatalf("save the agent: %d %s", code, raw)
	}
	x.addRunner("far")
	file := scanAndFile[:strings.Index(scanAndFile, "  - id: file")]
	if code, raw := x.post("/api/v0/automations", map[string]any{"file": strings.Replace(file, "[Scout, Steward]", "[Scout]", 1)}); code != 201 {
		t.Fatalf("add: %d %s", code, raw)
	}
	code, raw := x.post("/api/v0/keys", map[string]any{"name": "blind", "policy": map[string]any{"forbid": []any{map[string]any{"action": "getKey"}}}})
	var blind struct{ Key string }
	if code != 201 || json.Unmarshal(raw, &blind) != nil || blind.Key == "" {
		t.Fatalf("a key: %d", code)
	}
	for _, c := range []struct {
		by, whole, told string
		before          func()
	}{
		{event.ErrorService, said, said, func() {}},
		{event.ErrorAgentBus, "no OpenRouter key is set on control", "it could not go on; your key may not read the details", func() {
			req, _ := http.NewRequest("DELETE", x.base+"/api/v0/secrets/model/openrouter", nil)
			req.Header.Set("Authorization", "Bearer "+x.tok)
			req.Header.Set("If-Match", "*")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if resp.Body.Close(); resp.StatusCode/100 != 2 {
				t.Fatalf("remove the key: %d", resp.StatusCode)
			}
		}},
	} {
		code, raw := x.post("/api/v0/automations/gap_scan/runs", map[string]any{})
		var st struct{ Run string }
		if code != 202 || json.Unmarshal(raw, &st) != nil {
			t.Fatalf("run: %d %s", code, raw)
		}
		waitFor(t, "the step's agent at work", func() bool { _, err := os.Stat(report); return err == nil })
		c.before()
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the run ends", func() bool { return x.automationRun(st.Run).State != "working" })
		whole := x.automationRun(st.Run)
		first := x.tok
		x.tok = blind.Key
		told := x.automationRun(st.Run)
		x.tok = first
		if !strings.Contains(whole.Steps[0].Error, c.whole) || !strings.Contains(whole.Error, c.whole) {
			t.Errorf("by %s, whole: %q, %q", c.by, whole.Steps[0].Error, whole.Error)
		}
		if !strings.Contains(told.Steps[0].Error, c.told) || !strings.Contains(told.Error, c.told) || c.told != c.whole && strings.Contains(told.Steps[0].Error+told.Error, "OpenRouter") {
			t.Errorf("by %s, to who may not read the key: %q, %q", c.by, told.Steps[0].Error, told.Error)
		}
		for _, e := range x.onControl(event.AutomationStepEnded) {
			if e.Automation.Run == st.Run && (e.ErrorOf == nil || e.ErrorOf.Author != c.by) {
				t.Errorf("the step's end is by %+v, want %s", e.ErrorOf, c.by)
			}
		}
		for _, p := range []string{report, release} {
			if err := os.Remove(p); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// An automation an agent's turn adds, across control and a runner process of its own.
// It belongs to the agent's key: its run acts with that key and is heard once in the
// turn's session. The agent is removed while the next run's turn is at work, and
// control is stopped before it can act on that: the run is stopped, its turn completes,
// and the next due time starts nothing.
func TestXProcAnAutomationEndsWithItsAddersKey(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clock, release := filepath.Join(dir, "clock"), filepath.Join(dir, "release")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	adder := boxAgent(t, x, "Adder", "")
	boxAgent(t, x, "Scout", "")
	const file = "package: timed\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\nneeds: {agents: [Scout]}\non: {schedule: {every: 2h}}\nsteps:\n  - id: ask\n    uses: ask_agent\n    with: {agent: Scout, prompt: look}\n"
	body, _ := json.Marshal(map[string]any{"file": file})
	steps, _ := json.Marshal(map[string]any{"add it": []any{map[string]any{"Post": "/api/v0/automations " + string(body), "Out": filepath.Join(dir, "added")}}, "look": []any{map[string]any{"Wait": release}}})
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps), `ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	x.addRunner("far")
	code, raw := x.post("/api/v0/turns", map[string]any{"agent": "Adder", "prompt": "add it"})
	var by struct{ Session, Turn string }
	if code != 202 || json.Unmarshal(raw, &by) != nil {
		t.Fatalf("the adding turn: %d %s", code, raw)
	}
	x.waitTurnEnd(by.Turn, "completed")
	type view struct {
		Key   string
		Due   *time.Time
		Ended []struct{ Start, Reason string } `json:"ended_starts"`
	}
	get := func() (v view) {
		if code, raw := x.get("/api/v0/automations/timed"); code != 200 || json.Unmarshal(raw, &v) != nil {
			t.Fatalf("the automation: %d %s", code, raw)
		}
		return v
	}
	v := get()
	if v.Key != keyOfAgent(t, x, adder) || v.Due == nil {
		t.Fatalf("%+v", v)
	}
	runs := func() (ids []string) {
		for _, e := range x.onControl(event.AutomationRunStarted) {
			ids = append(ids, e.Automation.Run)
		}
		return ids
	}
	due := func(n int) string {
		moveClockOn(t, clock, get().Due.Sub(time.Now()))
		waitFor(t, "a run starts", func() bool { return len(runs()) == n })
		waitFor(t, "its turn is at work", func() bool {
			s := x.automationRun(runs()[n-1]).Steps[0]
			return s.Turn != "" && x.turnState(s.Turn) == queue.TurnWorking
		})
		return runs()[n-1]
	}
	first := due(1)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the run ends", func() bool { return x.automationRun(first).State == queue.TurnCompleted })
	heard := func() (n int) {
		for _, e := range x.onControl(event.TurnStarted) {
			if o := e.Origin; o != nil && o.Kind == event.OriginResult && o.Run == first {
				if n++; e.Session != by.Session {
					t.Errorf("told session %s, want %s", e.Session, by.Session)
				}
			}
		}
		return n
	}
	waitFor(t, "the result is heard", func() bool { return heard() > 0 })

	if err := os.Remove(release); err != nil {
		t.Fatal(err)
	}
	second := due(2)
	turn := x.automationRun(second).Steps[0].Turn
	if code, raw := x.do("DELETE", "/api/v0/agents/"+adder, nil); code != 204 {
		t.Fatalf("remove the agent: %d %s", code, raw)
	}
	x.whileStopped(func() {})
	waitFor(t, "the run is stopped", func() bool { return x.automationRun(second).State == queue.TurnCanceled })
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(turn, "completed")
	if v := get(); v.Due != nil || len(v.Ended) != 1 || v.Ended[0].Start != "schedule" || v.Ended[0].Reason != queue.OnKeyEnded {
		t.Errorf("after the end: %+v", v)
	}
	moveClockOn(t, clock, 7*time.Hour)
	x.whileStopped(func() {})
	waitFor(t, "the end is dealt with", func() bool { return len(x.onControl(event.AutomationRunDelivered)) == 2 })
	if n := len(runs()); n != 2 || heard() != 1 {
		t.Errorf("%d runs, heard %d times", n, heard())
	}
}

// A step that runs a command, across control and a runner process of its own, started
// by its schedule and by a call. An API key's runs in a scratch of its own each time.
// A turn's, whether the turn adds the automation or calls it, runs where that turn
// works, on its files, and the run's end comes back to the turn's session. A command
// that fails fails its step. By either start it is the same.
func TestXProcACommandStep(t *testing.T) {
	t.Parallel()
	folder, clock := realTemp(t), filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	file := func(name, line string) string {
		return "package: " + name + "\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\non:\n  schedule: {every: 2h}\n  call: {}\nsteps:\n  - id: gate\n    uses: run_command\n    with: {command: '" + line + "'}\n"
	}
	added, _ := json.Marshal(map[string]any{"file": file("by_turn", "echo ran >> ran.txt")})
	dir := t.TempDir()
	steps, _ := json.Marshal(map[string]any{
		"add it":  []any{map[string]any{"Post": "/api/v0/automations " + string(added), "Out": filepath.Join(dir, "added")}},
		"call it": []any{map[string]any{"Post": "/api/v0/automations/by_turn/runs {}", "Out": filepath.Join(dir, "called")}}})
	x.setAgentEnv("ABTEST_FAKE_STEPS="+string(steps), `ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	x.addRunner("far", folder)
	for name, line := range map[string]string{"by_key": "test ! -e here && echo x > here && echo said", "fails": "exit 3"} {
		if code, raw := x.post("/api/v0/automations", map[string]any{"file": file(name, line)}); code != 201 {
			t.Fatalf("add %s: %d %s", name, code, raw)
		}
	}
	session, _ := sessionIn(t, x, x.folders()[0])
	lead := boxAgent(t, x, "Lead", "")
	x.waitTurnEnd(startAs(t, x, x.tok, session, lead, "add it").Turn, queue.TurnCompleted)
	if b, err := os.ReadFile(filepath.Join(dir, "added")); err != nil || !strings.HasPrefix(string(b), "201 ") {
		t.Fatalf("the turn's add: %s %v", b, err)
	}
	runsBy := func(name, trigger string) (ids []string) {
		for _, e := range x.onControl(event.AutomationRunStarted) {
			if e.Automation.Name == name && e.Automation.Trigger == trigger {
				ids = append(ids, e.Automation.Run)
			}
		}
		return ids
	}
	for _, name := range []string{"by_key", "fails"} {
		if code, raw := x.post("/api/v0/automations/"+name+"/runs", map[string]any{}); code != 202 {
			t.Fatalf("run %s: %d %s", name, code, raw)
		}
	}
	x.waitTurnEnd(startAs(t, x, x.tok, session, lead, "call it").Turn, queue.TurnCompleted)
	var last time.Time
	for _, name := range []string{"by_key", "fails", "by_turn"} {
		waitFor(t, name+"'s called run ends", func() bool {
			ids := runsBy(name, "call")
			return len(ids) == 1 && x.automationRun(ids[0]).State != "working"
		})
		code, raw := x.get("/api/v0/automations/" + name)
		var v struct{ Due *time.Time }
		if code != 200 || json.Unmarshal(raw, &v) != nil || v.Due == nil {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
		if v.Due.After(last) {
			last = *v.Due
		}
	}
	moveClockOn(t, clock, last.Sub(time.Now()))
	places := map[string]bool{}
	for _, trigger := range []string{"call", "schedule"} {
		for name, want := range map[string]string{"by_key": queue.TurnCompleted, "fails": queue.TurnFailed, "by_turn": queue.TurnCompleted} {
			var r xRun
			waitFor(t, name+" by "+trigger, func() bool {
				ids := runsBy(name, trigger)
				if len(ids) == 0 {
					return false
				}
				r = x.automationRun(ids[0])
				return r.State != "working"
			})
			if r.State != want || r.Steps[0].Turn == "" {
				t.Errorf("%s by %s: %+v", name, trigger, r)
			}
			code, raw := x.get("/api/v0/turns/" + r.Steps[0].Turn)
			if code != 200 {
				t.Fatalf("the command's turn: %d %s", code, raw)
			}
			if name == "by_key" {
				places[r.Steps[0].Session] = true
				if !strings.Contains(string(raw), "said") {
					t.Errorf("by %s, its output: %s", trigger, raw)
				}
			}
		}
	}
	if len(places) != 2 {
		t.Errorf("a key's commands ran in %d sessions, want one each", len(places))
	}
	if b, err := os.ReadFile(filepath.Join(folder, "ran.txt")); err != nil || string(b) != "ran\nran\n" {
		t.Errorf("the turn's commands wrote %q in its folder: %v", b, err)
	}
	for _, trigger := range []string{"call", "schedule"} {
		run := runsBy("by_turn", trigger)[0]
		waitFor(t, "the result of the run by "+trigger, func() bool {
			for _, e := range x.onControl(event.TurnStarted) {
				if o := e.Origin; o != nil && o.Kind == event.OriginResult && o.Run == run {
					return e.Session == session
				}
			}
			return false
		})
	}
}

// What a command wrote goes on to the next step, across control and a runner process
// of its own, in runs a schedule started: whole, or its end with a line that says so;
// through a run_automation above it too. Of a command that fails the run tells no
// output, only that it failed; the output is its turn's.
func TestXProcACommandsOutputGoesOn(t *testing.T) {
	t.Parallel()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	x.setAgentEnv(`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	boxAgent(t, x, "Scout", "")
	x.addRunner("far")
	head := func(name, on string) string {
		return "package: " + name + "\nkind: automation\nversion: 1\ntitle: T\ndescription: D.\non:\n  " + on + "\n"
	}
	const hours, ask = "schedule: {every: 2h}", "  - id: tell\n    uses: ask_agent\n    with: {agent: Scout, prompt: \"The gate said: {steps.gate.result}\"}\n"
	command := func(line string) string {
		return "steps:\n  - id: gate\n    uses: run_command\n    with: {command: '" + line + "'}\n"
	}
	const scout = "needs: {agents: [Scout]}\n"
	for _, file := range []string{
		head("short", hours) + scout + command("echo from the command") + ask,
		head("long", hours) + scout + command("echo first-line; seq 1 20000") + ask,
		head("fails", hours) + scout + command("echo PRIVATE-WORDS; exit 3") + ask,
		head("inner", "call: {}") + command("echo from below"),
		head("upper", hours) + scout + "steps:\n  - id: gate\n    uses: run_automation\n    with: {name: inner}\n" + ask,
	} {
		if code, raw := x.post("/api/v0/automations", map[string]any{"file": file}); code != 201 {
			t.Fatalf("add: %d %s", code, raw)
		}
	}
	code, raw := x.get("/api/v0/automations/upper") // the one added last
	var v struct{ Due time.Time }
	if code != 200 || json.Unmarshal(raw, &v) != nil || v.Due.IsZero() {
		t.Fatalf("the automation: %d %s", code, raw)
	}
	moveClockOn(t, clock, v.Due.Sub(time.Now()))
	ended := func(name string) (r xRun) {
		t.Helper()
		waitFor(t, name+" ends", func() bool {
			for _, e := range x.onControl(event.AutomationRunStarted) {
				if e.Automation.Name == name {
					r = x.automationRun(e.Automation.Run)
					return r.State != "working"
				}
			}
			return false
		})
		return r
	}
	told := func(turn string) string {
		for _, e := range x.onControl(event.TurnStarted) {
			if e.Turn == turn {
				return e.Text
			}
		}
		return ""
	}
	for name, want := range map[string]string{"short": "from the command\n", "upper": "from below\n"} {
		r := ended(name)
		if r.State != queue.TurnCompleted || r.Steps[0].Result != want || !strings.Contains(told(r.Steps[1].Turn), "The gate said: ") || !strings.Contains(told(r.Steps[1].Turn), "```\n"+want+"```") {
			t.Errorf("%s: %+v\nthe next step was told:\n%s", name, r, told(r.Steps[1].Turn))
		}
	}
	long := ended("long")
	first, rest, _ := strings.Cut(long.Steps[0].Result, "\n")
	if long.State != queue.TurnCompleted || !strings.HasPrefix(first, "[cut here: the last ") || !strings.Contains(first, " of 108905 bytes, and no more is kept. GET /api/v0/turns/"+long.Steps[0].Turn+" ") ||
		!strings.HasSuffix(rest, "\n19999\n20000\n") || strings.Contains(rest, "first-line") || len(rest) > queue.MaxCommandOutput || len(rest) < queue.MaxCommandOutput-100 {
		t.Errorf("the long one: %s, %d bytes after %q", long.State, len(rest), first)
	}
	if said := told(long.Steps[1].Turn); !strings.Contains(said, first) || !strings.Contains(said, "\n20000\n") {
		t.Errorf("the next step was told %d bytes", len(said))
	}
	fails := ended("fails")
	whole, _ := json.Marshal(fails)
	if fails.State != queue.TurnFailed || fails.Steps[0].State != "failed" || fails.Steps[1].State != "waiting" || fails.Error != "step gate failed: exit" || strings.Contains(string(whole), "PRIVATE-WORDS") {
		t.Errorf("the one that fails: %s", whole)
	}
	if code, raw := x.get("/api/v0/turns/" + fails.Steps[0].Turn); code != 200 || !strings.Contains(string(raw), "PRIVATE-WORDS") {
		t.Errorf("its turn: %d %s", code, raw)
	}
	for _, e := range x.onControl(event.AutomationStepEnded) {
		if e.Automation.Turn == fails.Steps[0].Turn && e.ErrorOf.Content() {
			t.Errorf("AgentBus's reason is told as content: %+v", e.ErrorOf)
		}
	}
}
