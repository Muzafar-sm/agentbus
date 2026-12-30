package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// GET /api/v0/runners lists each runner for a person, one per machine: its
// machine, role, labels, harnesses and whether it is online. A connector of
// a build before 0.5 is listed only while no runner reports its machine,
// and none can register now. It never holds a token, and only the main
// token reads it.
func TestListRunners(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	register := func(body string) (int, string) {
		t.Helper()
		r := e.req(t, "POST", "/api/v0/runner/register", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+enrollTok)
		resp, raw := do(t, r)
		return resp.StatusCode, raw
	}
	const machine, gone = "con_0123456789abcdef", "con_fedcba9876543210"
	code, raw := register(`{"name":"mac","capacity":4,"labels":["gpu"],"protocol":26,"capabilities":{"os":"darwin","arch":"arm64","machine":"` + machine + `"}}`)
	var run jobs.Enrolled
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &run) != nil || run.Token == "" {
		t.Fatalf("register: %d %s", code, raw)
	}
	// Its report comes on a heartbeat, once it has probed its CLIs.
	r0 := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(`{"capacity":4,"protocol":26,"generation":1,"probed":true,"capabilities":{"os":"darwin","arch":"arm64","machine":"`+machine+`",`+
		`"inventory":{"turns":{"total":4},"folder_jobs":{"total":4},"cpus":8},`+
		`"wall":{"engine":"srt","levels":["copy","sandbox"]},`+
		`"clis":[{"name":"claude","installed":true,"version":"2.1.319","login":"yes"},{"name":"codex","installed":false}]}}`))
	r0.Header.Set("Authorization", "Bearer "+run.Token)
	if resp, raw := do(t, r0); resp.StatusCode != http.StatusOK {
		t.Fatalf("report: %d %s", resp.StatusCode, raw)
	}
	// The token added one runner; a new one is not spent, and the role is
	// refused on its body.
	e.api.cfg.Jobs.NewEnrollToken(enrollTok)
	if code, raw := register(`{"name":"mac","capacity":1,"protocol":26,"capabilities":{"role":"connector","machine":"` + machine + `"}}`); code != http.StatusBadRequest ||
		!strings.Contains(raw, "agentbus connector was retired") {
		t.Fatalf("a connector registered: %d %s", code, raw)
	}
	// Connectors a 0.4 control enrolled: one on the runner's machine, one on
	// a machine with no runner yet.
	for _, c := range []string{machine, gone} {
		if _, err := e.q.RegisterRunner(queue.DefaultTeam, "old", nil, queue.HashToken(queue.NewID("tok_")),
			&queue.Capabilities{Role: queue.RoleConnector, Machine: c}); err != nil {
			t.Fatal(err)
		}
	}

	resp, raw := do(t, e.req(t, "GET", "/api/v0/runners", nil))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/v0/runners: %d %s", resp.StatusCode, raw)
	}
	noToken(t, resp, raw)
	for _, tok := range []string{run.Token, enrollTok} {
		if strings.Contains(raw, tok) {
			t.Fatalf("a token in the answer: %s", raw)
		}
	}
	var list RunnerList
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list.Runners) != 2 {
		t.Fatalf("answer %s, %v; want the runner and the connector of a machine with no runner", raw, err)
	}
	// Control's record, beside the machines: its size and the free disk.
	if rec := list.Record; rec == nil || rec.DataFolder == "" || rec.FileBytes <= 0 || rec.UsedBytes <= 0 || rec.FreeDiskBytes <= 0 || rec.MeasuredSince == nil {
		t.Errorf("the record's size: %+v", rec)
	}
	var r, c RunnerInfo
	for _, rn := range list.Runners {
		if rn.ID == machine {
			r = rn
		} else {
			c = rn
		}
	}
	if strings.Contains(raw, run.Runner.ID) {
		t.Errorf("the runner's sign-in id %s is in the answer: %s", run.Runner.ID, raw)
	}
	if r.Name != "mac" || r.Role != "runner" || r.Machine != machine || !r.Online || r.Capacity != 4 || len(r.Labels) != 1 || r.Labels[0] != "gpu" ||
		r.OS != "darwin" || r.Arch != "arm64" || r.LastSeen.IsZero() || r.Enrolled.IsZero() {
		t.Errorf("runner %+v", r)
	}
	if len(r.Harnesses) != 2 || r.Harnesses[0].Name != "claude" || !r.Harnesses[0].Found || r.Harnesses[0].Version != "2.1.319" ||
		r.Harnesses[0].SignedIn == nil || !*r.Harnesses[0].SignedIn || r.Harnesses[0].Login != "yes" || r.Harnesses[0].Since == nil || r.Harnesses[0].Reason != "" ||
		r.Harnesses[1].Name != "codex" || r.Harnesses[1].Found || r.Harnesses[1].Login != "unknown" || r.Harnesses[1].Reason != queue.ReasonNotInstalled || r.Harnesses[1].SignedIn != nil {
		t.Errorf("runner harnesses %+v", r.Harnesses)
	}
	want := []string{"ARCH_ARM64", "CLI_CLAUDE", "CLI_CLAUDE_LOGGED_IN", "OS_DARWIN", "WALL_COPY", "WALL_SANDBOX"}
	// Its turns at once is the default its runner reported (4), never the
	// capacity its beat sent, and never worked out by control.
	if r.CapacitySet || r.Delegated.AtOnce != 4 {
		t.Errorf("runner turns at once: set %v, delegated %+v, want its default 4", r.CapacitySet, r.Delegated)
	}
	if r.ReportedAt == nil || r.Inventory == nil || r.Inventory.Turns.Total != 4 || r.Inventory.CPUs != 8 || r.Inventory.FolderJobs.Total != 4 || !slices.Equal(r.Traits, want) || r.OlderProtocol != 0 {
		t.Errorf("runner report: reported %v inventory %+v traits %v older %d", r.ReportedAt, r.Inventory, r.Traits, r.OlderProtocol)
	}
	if c.Role != "connector" || c.Machine != gone || c.Labels == nil || c.Harnesses == nil || len(c.Harnesses) != 0 {
		t.Errorf("connector %+v, want role connector of the machine with no runner, with empty lists", c)
	}

	// A minute and more without a word: offline, still listed.
	later := time.Now().Add(2 * time.Minute)
	e.api.cfg.Now = func() time.Time { return later }
	_, raw = do(t, e.req(t, "GET", "/api/v0/runners", nil))
	if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list.Runners) != 2 || list.Runners[0].Online || list.Runners[1].Online {
		t.Errorf("two minutes on: %s, want both listed offline", raw)
	}

	r2 := e.req(t, "GET", "/api/v0/runners", nil)
	r2.Header.Set("Authorization", "Bearer "+turnsTok)
	if resp, raw := do(t, r2); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("with the turns token: %d %s, want 401", resp.StatusCode, raw)
	}
	r3 := e.req(t, "GET", "/api/v0/runners", nil)
	r3.Header.Set("Authorization", "Bearer "+run.Token)
	if resp, raw := do(t, r3); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("with a runner's token: %d %s, want 401", resp.StatusCode, raw)
	}
}

// A machine that ran agentbus login is listed as pending, with no code and no
// token, until the person types its code to approve it, or refuses it. Only
// the main token decides; a turns token or the machine's own is refused. The
// machine asks as a runner of a build before 0.6.5 does, with its report of
// the retired wall: control accepts it and lists nothing of it.
func TestPendingMachines(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ask := func() jobs.LoginStarted {
		t.Helper()
		r := e.req(t, "POST", "/api/v0/runner/login", strings.NewReader(`{"name":"vm","capacity":2,"protocol":26,"capabilities":{"os":"linux","arch":"arm64",`+
			`"sandbox":{"can":false,"why":"AppArmor refuses user namespaces"}}}`))
		r.Header.Del("Authorization")
		r.Header.Set("Content-Type", "application/json") // as agentbus join sends it
		resp, raw := do(t, r)
		var l jobs.LoginStarted
		if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &l) != nil {
			t.Fatalf("login: %d %s", resp.StatusCode, raw)
		}
		return l
	}
	a, b := ask(), ask()
	resp, raw := do(t, e.req(t, "GET", "/api/v0/runners", nil))
	var list RunnerList
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 0 || len(list.Pending) != 2 {
		t.Fatalf("list: %d %s", resp.StatusCode, raw)
	}
	for _, secret := range []string{a.Code, b.Code, strings.ReplaceAll(a.Code, "-", ""), a.Token, b.Token} {
		if strings.Contains(raw, secret) {
			t.Fatalf("a code or token is in the list: %s", raw)
		}
	}
	p := list.Pending[0]
	if p.ID != a.Login || p.Name != "vm" || p.OS != "linux" || strings.Contains(raw, "sandbox") || p.Expires.IsZero() {
		t.Fatalf("pending %+v", p)
	}
	post := func(path, body, tok string) (int, string) {
		t.Helper()
		var r *http.Request
		if body == "" {
			r = e.req(t, "POST", path, nil)
		} else {
			r = e.req(t, "POST", path, strings.NewReader(body))
		}
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, raw := do(t, r)
		return resp.StatusCode, raw
	}
	approve := "/api/v0/runners/pending/" + a.Login + "/approve"
	if code, raw := post(approve, `{"code":"`+a.Code+`"}`, turnsTok); code != http.StatusUnauthorized {
		t.Fatalf("turns token approves: %d %s", code, raw)
	}
	if code, raw := post(approve, `{"code":"`+a.Code+`"}`, a.Token); code != http.StatusUnauthorized {
		t.Fatalf("the machine approves itself: %d %s", code, raw)
	}
	if code, _ := post(approve, `{"code":"BBBB-CCCC"}`, ""); code != http.StatusBadRequest && a.Code != "BBBB-CCCC" {
		t.Fatalf("a wrong code: %d", code)
	}
	if code, _ := post(approve, `{}`, ""); code != http.StatusBadRequest {
		t.Fatalf("no code: %d", code)
	}
	if code, _ := post("/api/v0/runners/pending/lgn_0000000000000000/approve", `{"code":"`+a.Code+`"}`, ""); code != http.StatusNotFound {
		t.Fatalf("no such machine: %d", code)
	}
	if code, raw := post(approve, `{"code":"`+strings.ToLower(a.Code)+`"}`, ""); code != http.StatusNoContent || raw != "" {
		t.Fatalf("approve: %d %s, want 204 with no body", code, raw)
	}
	// Approved, it is no machine yet: its runner's first report names it.
	_, raw = do(t, e.req(t, "GET", "/api/v0/runners", nil))
	if json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 0 {
		t.Fatalf("approved, before its first report: %s", raw)
	}
	const machine = "con_00000000000000aa"
	hb := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(`{"protocol":26,"generation":1,"probed":true,"capabilities":{"os":"linux","arch":"arm64","machine":"`+machine+`"}}`))
	hb.Header.Set("Authorization", "Bearer "+a.Token)
	if resp, raw := do(t, hb); resp.StatusCode != http.StatusOK {
		t.Fatalf("report: %d %s", resp.StatusCode, raw)
	}
	rn := RunnerInfo{ID: machine}
	if code, _ := post(approve, `{"code":"`+a.Code+`"}`, ""); code != http.StatusConflict {
		t.Fatalf("approved twice: %d", code)
	}
	refuse := "/api/v0/runners/pending/" + b.Login + "/refuse"
	if code, _ := post(refuse, "", turnsTok); code != http.StatusUnauthorized {
		t.Fatalf("turns token refuses: %d", code)
	}
	if code, _ := post(refuse, "", ""); code != http.StatusNoContent {
		t.Fatalf("refuse: %d", code)
	}
	_, raw = do(t, e.req(t, "GET", "/api/v0/runners", nil))
	if json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 1 || len(list.Pending) != 0 || list.Runners[0].ID != rn.ID ||
		list.Runners[0].Name != "vm" || list.Runners[0].OS != "linux" || strings.Contains(raw, "sandbox") {
		t.Fatalf("after: %s", raw)
	}

	// Remove: main token only, and an online runner is refused.
	remove := "/api/v0/runners/" + rn.ID + "/remove"
	if code, _ := post(remove, "", turnsTok); code != http.StatusUnauthorized {
		t.Fatalf("turns token removes: %d", code)
	}
	if code, raw := post(remove, "", ""); code != http.StatusConflict || !strings.Contains(raw, "online") {
		t.Fatalf("remove online: %d %s", code, raw)
	}
	if code, _ := post("/api/v0/runners/run_0000000000000000/remove", "", ""); code != http.StatusNotFound {
		t.Fatalf("remove none: %d", code)
	}
}

// A machine's turns at once is set on its row by the main token, 1 to 64, or
// returned to its default with null; the list shows it at once, and a beat
// does not change it. A turn token, or a body out of range, is refused.
func TestSetTurnsAtOnce(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	const machine = "con_00000000000000bb"
	rn, err := e.q.RegisterRunner(queue.DefaultTeam, "mac", nil, queue.HashToken(queue.NewID("tok_")),
		&queue.Capabilities{OS: "darwin", Machine: machine, Inventory: &queue.Inventory{Turns: queue.Class{Total: 3}, FolderJobs: queue.Class{Total: 4}, CPUs: 6}})
	if err != nil {
		t.Fatal(err)
	}
	put := func(body, tok string) (int, string) {
		t.Helper()
		r := e.req(t, "PUT", "/api/v0/runners/"+machine+"/turns-at-once", strings.NewReader(body))
		if tok != "" {
			r.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, raw := do(t, r)
		return resp.StatusCode, raw
	}
	listed := func() RunnerInfo {
		t.Helper()
		_, raw := do(t, e.req(t, "GET", "/api/v0/runners", nil))
		var list RunnerList
		if err := json.Unmarshal([]byte(raw), &list); err != nil || len(list.Runners) != 1 {
			t.Fatalf("list %s %v", raw, err)
		}
		return list.Runners[0]
	}
	if r := listed(); r.Capacity != 3 || r.CapacitySet || r.Delegated.AtOnce != 3 || r.Inventory.Turns.Total != 3 {
		t.Fatalf("before: %+v, want the reported default 3", r)
	}
	code, raw := put(`{"turns_at_once":5}`, "")
	var got RunnerInfo
	if code != 200 || json.Unmarshal([]byte(raw), &got) != nil || got.Capacity != 5 || !got.CapacitySet {
		t.Fatalf("set 5: %d %s", code, raw)
	}
	// The inventory stays the runner's report: its default, beside the value set.
	if r := listed(); r.Capacity != 5 || !r.CapacitySet || r.Delegated.AtOnce != 5 || r.Inventory.Turns.Total != 3 {
		t.Fatalf("listed after set: %+v", r)
	}
	if _, err := e.q.RunnerBeat(rn.ID, queue.Beat{}); err != nil {
		t.Fatal(err)
	}
	if r := listed(); r.Capacity != 5 {
		t.Fatalf("after a beat: %d, want 5", r.Capacity)
	}
	for _, bad := range []string{`{"turns_at_once":0}`, `{"turns_at_once":65}`, `{"turns_at_once":"4"}`, `{"turns_at_once":2.5}`, `{}`, `{"turns_at_once":4,"x":1}`, `[]`} {
		if code, raw := put(bad, ""); code != 400 {
			t.Errorf("%s: %d %s, want 400", bad, code, raw)
		}
	}
	if code, raw := put(`{"turns_at_once":4}`, turnsTok); code != http.StatusUnauthorized {
		t.Errorf("with the turns token: %d %s, want 401", code, raw)
	}
	if code, _ := put(`{"turns_at_once":null}`, ""); code != 200 {
		t.Fatalf("null: %d", code)
	}
	if r := listed(); r.Capacity != 3 || r.CapacitySet {
		t.Fatalf("after null: %+v, want the default 3", r)
	}
	r := e.req(t, "PUT", "/api/v0/runners/run_0000000000000000/turns-at-once", strings.NewReader(`{"turns_at_once":4}`))
	if resp, raw := do(t, r); resp.StatusCode != 404 {
		t.Errorf("no such runner: %d %s", resp.StatusCode, raw)
	}
}
