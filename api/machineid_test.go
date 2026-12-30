package api

// One id per machine (queue/machines.go): every client route names a machine
// by the id the machine makes and keeps (con_...), and no reply holds a
// runner row's sign-in id (run_...).

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// signInID is the shape of a runner row's own id.
var signInID = regexp.MustCompile(`run_[0-9a-f]{16}`)

// A machine is reached by its machine id, and a runner's sign-in id answers
// 404 on every route that names a machine. Then every client GET route the
// description lists, with no id in its path, and the machine's own routes,
// answer with no sign-in id anywhere: the runner list, its row, the harnesses,
// the folders, and a session whose copy is on the machine.
func TestNoReplyNamesARunnersSignInID(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	const machine = "con_0123456789abcdef"
	register := e.req(t, "POST", "/api/v0/runner/register", strings.NewReader(`{"name":"mac","protocol":26,"capabilities":{"machine":"`+machine+`"}}`))
	register.Header.Set("Authorization", "Bearer "+enrollTok)
	resp, raw := do(t, register)
	var run jobs.Enrolled
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &run) != nil {
		t.Fatalf("register: %d %s", resp.StatusCode, raw)
	}
	report := jobs.RunnerBeat{Protocol: jobs.ProtocolVersion, Generation: 1, Probed: true, Capabilities: &queue.Capabilities{
		Machine: machine, Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true},
		Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}, FolderJobs: queue.Class{Total: 2}, CPUs: 4},
		CLIs:      []harness.Report{{Name: "claude", Installed: true, Version: "2.1.319", Login: harness.LoginYes}},
		Folders:   []queue.FolderInfo{{Ref: "fld_0123456789abcdef", Name: "repo"}}}}
	body, _ := json.Marshal(report)
	hb := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(string(body)))
	hb.Header.Set("Authorization", "Bearer "+run.Token)
	if resp, raw := do(t, hb); resp.StatusCode != http.StatusOK {
		t.Fatalf("report: %d %s", resp.StatusCode, raw)
	}
	// A session whose copy this runner holds.
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "p",
		FolderRef: "fld_0123456789abcdef", Machine: machine}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(run.Runner.ID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(run.Runner.ID, a.ID, 1, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.End(run.Runner.ID, a.ID, 1, queue.Finish{Status: queue.Finished, Session: j.Session,
		Result: []byte(`{"changeset":"` + strings.Repeat("1", 64) + `"}`), Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder}}); err != nil {
		t.Fatal(err)
	}
	seedWorkspaceOn(t, e.store, j.Session, "", "fld_0123456789abcdef", machine, false)

	// By its machine id it answers; by its sign-in id, 404 on every route.
	resp, raw = do(t, e.req(t, "GET", "/api/v0/runners/"+machine, nil))
	var one RunnerInfo
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &one) != nil || one.ID != machine || one.Machine != machine {
		t.Fatalf("GET by the machine id: %d %s", resp.StatusCode, raw)
	}
	for _, r := range []*http.Request{
		e.req(t, "GET", "/api/v0/runners/"+run.Runner.ID, nil),
		e.req(t, "PUT", "/api/v0/runners/"+run.Runner.ID+"/turns-at-once", strings.NewReader(`{"turns_at_once":3}`)),
		e.req(t, "POST", "/api/v0/runners/"+run.Runner.ID+"/remove", nil),
	} {
		if resp, raw := do(t, r); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s %s: %d %s, want 404", r.Method, r.URL.Path, resp.StatusCode, raw)
		}
	}
	resp, raw = do(t, e.req(t, "PUT", "/api/v0/runners/"+machine+"/turns-at-once", strings.NewReader(`{"turns_at_once":3}`)))
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &one) != nil || one.ID != machine || one.Capacity != 3 {
		t.Fatalf("PUT by the machine id: %d %s", resp.StatusCode, raw)
	}

	// The walk.
	paths := []string{"/api/v0/runners/" + machine, "/api/v0/sessions/" + j.Session}
	doc := loadSpec(t)
	for p, item := range doc.Paths.Map() {
		op := item.Get
		if op == nil || strings.Contains(p, "{") {
			continue
		}
		if ok := op.Responses.Status(200); ok != nil && ok.Value != nil && ok.Value.Content.Get("text/event-stream") != nil {
			continue // a stream holds the reply open
		}
		paths = append(paths, p)
	}
	read := 0
	for _, p := range paths {
		resp, raw := do(t, e.req(t, "GET", p, nil))
		if resp.StatusCode == http.StatusOK {
			read++
		}
		if strings.Contains(raw, run.Runner.ID) || signInID.MatchString(raw) {
			t.Errorf("GET %s (%d) names a runner's sign-in id: %s", p, resp.StatusCode, raw)
		}
	}
	if read < 10 {
		t.Errorf("only %d of %d routes answered 200: the walk read too little", read, len(paths))
	}
	resp, raw = do(t, e.req(t, "GET", "/api/v0/sessions/"+j.Session, nil))
	var s OneSession
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &s) != nil || s.Session.ID != j.Session || strings.Contains(raw, `"copy"`) {
		t.Errorf("the session, which names no copy: %d %s", resp.StatusCode, raw)
	}
}

// A machine that signs in again with the same data folder (a second agentbus
// join, which names the machine's id) keeps one row: by its machine id, with
// its turns at once and its sessions, which the new sign-in takes. The
// pending list names the machine the person approves; once approved, the old
// sign-in's token works no more.
func TestMachineSignedInAgainKeepsItsRow(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	const machine = "con_00000000000000dd"
	beat := func(tok string, gen int64) {
		t.Helper()
		body, _ := json.Marshal(jobs.RunnerBeat{Protocol: jobs.ProtocolVersion, Generation: gen, Probed: true, Capabilities: &queue.Capabilities{
			Machine: machine, Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true},
			Inventory: &queue.Inventory{Turns: queue.Class{Total: 2}, FolderJobs: queue.Class{Total: 2}, CPUs: 4},
			Folders:   []queue.FolderInfo{{Ref: "fld_00000000000000dd", Name: "repo"}}}})
		r := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(string(body)))
		r.Header.Set("Authorization", "Bearer "+tok)
		if resp, raw := do(t, r); resp.StatusCode != http.StatusOK {
			t.Fatalf("report: %d %s", resp.StatusCode, raw)
		}
	}
	join := func() (jobs.LoginStarted, string) {
		t.Helper()
		r := e.req(t, "POST", "/api/v0/runner/login", strings.NewReader(`{"name":"vm","protocol":26,"capabilities":{"os":"linux","machine":"`+machine+`"}}`))
		r.Header.Del("Authorization")
		r.Header.Set("Content-Type", "application/json") // as agentbus join sends it
		resp, raw := do(t, r)
		var l jobs.LoginStarted
		if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &l) != nil {
			t.Fatalf("login: %d %s", resp.StatusCode, raw)
		}
		resp, raw = do(t, e.req(t, "GET", "/api/v0/runners", nil))
		var list RunnerList
		if json.Unmarshal([]byte(raw), &list) != nil || len(list.Pending) != 1 || list.Pending[0].Machine != machine {
			t.Fatalf("the pending list, want the request naming %s: %d %s", machine, resp.StatusCode, raw)
		}
		if resp, raw := do(t, e.req(t, "POST", "/api/v0/runners/pending/"+l.Login+"/approve", strings.NewReader(`{"code":"`+l.Code+`"}`))); resp.StatusCode/100 != 2 {
			t.Fatalf("approve: %d %s", resp.StatusCode, raw)
		}
		rn, err := e.q.RunnerByToken(queue.HashToken(l.Token))
		if err != nil {
			t.Fatal(err)
		}
		return l, rn.ID
	}
	first, firstID := join()
	beat(first.Token, 1)
	// The row as the list names it.
	resp, raw := do(t, e.req(t, "GET", "/api/v0/runners", nil))
	var list RunnerList
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 1 {
		t.Fatalf("after the first sign-in: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := do(t, e.req(t, "PUT", "/api/v0/runners/"+list.Runners[0].ID+"/turns-at-once", strings.NewReader(`{"turns_at_once":5}`))); resp.StatusCode != 200 {
		t.Fatalf("turns at once: %d %s", resp.StatusCode, raw)
	}
	// A session on the machine, its copy held by the first sign-in.
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "p",
		FolderRef: "fld_00000000000000dd", Machine: machine}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, a, ok, err := e.q.Take(firstID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := e.q.Start(firstID, a.ID, 1, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.End(firstID, a.ID, 1, queue.Finish{Status: queue.Finished, Session: j.Session,
		Result: []byte(`{"changeset":"` + strings.Repeat("1", 64) + `"}`), Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder}}); err != nil {
		t.Fatal(err)
	}

	second, secondID := join()
	// Approved, the machine is the new sign-in's at once.
	r := e.req(t, "POST", "/api/v0/runner/heartbeat", strings.NewReader(`{"protocol":26,"generation":2}`))
	r.Header.Set("Authorization", "Bearer "+first.Token)
	if resp, raw := do(t, r); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("the old sign-in beats: %d %s, want 401", resp.StatusCode, raw)
	}
	beat(second.Token, 1)
	resp, raw = do(t, e.req(t, "GET", "/api/v0/runners", nil))
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &list) != nil || len(list.Runners) != 1 {
		t.Fatalf("after the second sign-in: %d %s, want one row", resp.StatusCode, raw)
	}
	if r := list.Runners[0]; r.ID != machine || r.Capacity != 5 || !r.CapacitySet || len(r.Folders) != 1 {
		t.Fatalf("the machine's row: %+v, want %s with its turns at once 5 and its folder", r, machine)
	}
	// The session's next turn goes to the new sign-in.
	next, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Session: ids.SessionID(j.Session), Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "again"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	got, _, ok, err := e.q.Take(secondID, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || got.ID != next.ID {
		t.Fatalf("the new sign-in takes the session's next turn: %v %v", ok, err)
	}
}
