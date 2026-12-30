//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/api"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// callAPI sends a JSON body (or none) with the token and decodes a 2xx reply.
func callAPI(t *testing.T, svc *service, tok, method, path string, body, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, "http://"+svc.addr+path, rd)
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if out != nil && resp.StatusCode/100 == 2 {
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, b)
		}
	}
	return resp.StatusCode
}

// startTurn sends POST /api/v0/turns and answers its status and the job
// that runs the turn, read from svc's own queue: the job is internal, and the
// tests read its result and attempts there.
func startTurn(t *testing.T, svc *service, tok string, body map[string]any) (int, queue.Job) {
	t.Helper()
	var st struct {
		Session, Turn, State string
	}
	code := callAPI(t, svc, tok, "POST", "/api/v0/turns", firstTurnBody(t, svc, tok, body), &st)
	if code/100 != 2 {
		return code, queue.Job{}
	}
	if st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d with no turn", code)
	}
	return code, jobOfTurn(t, svc, st.Turn)
}

// queueTurn makes a turn job in svc's own queue, as the runner protocol
// carries it: spec is a queue.Spec as JSON, whose agent may name a saved
// agent, read through the API. It is for a test of what a runner does with a
// job, whatever its turn's start answers; POST /api/v0/turns waits for it.
func queueTurn(t *testing.T, svc *service, tok string, spec map[string]any) queue.Job {
	t.Helper()
	b, _ := json.Marshal(spec)
	var sp queue.Spec
	if err := json.Unmarshal(b, &sp); err != nil {
		t.Fatal(err)
	}
	if sp.Harness != "" {
		if code, raw := getAPI(t, svc, tok, "/api/v0/agents/"+sp.Harness); code == 200 {
			var ag struct {
				ID      string `json:"id"`
				Harness string `json:"harness"`
				Access  string `json:"access"`
				Model   string `json:"model"`
				KeyEnv  string `json:"key_env"`
				Box     string `json:"box"`
			}
			json.Unmarshal([]byte(raw), &ag)
			sp.Harness, sp.AgentID, sp.Access, sp.KeyEnv, sp.AgentBox = ag.Harness, ids.AgentID(ag.ID), ag.Access, ag.KeyEnv, ag.Box
			if sp.Model == "" {
				sp.Model = ag.Model
			}
		}
	}
	// A turn runs in a session's workspace, recorded on control before the job
	// (the 3-call flow). A continuation names its session; resolve its workspace.
	// A first turn creates both from the spec's folder and mode, and names them.
	if sp.Session != "" {
		if ws, found, err := svc.store.WorkspaceOf(sp.Session); err == nil && found {
			sp.Workspace = ws
		}
	} else {
		wsBody := map[string]any{"mode": "direct"}
		switch {
		case spec["folder_ref"] != nil:
			wsBody["folder_ref"] = spec["folder_ref"]
			if spec["machine"] != nil {
				wsBody["machine"] = spec["machine"]
			}
		case spec["folder"] != nil:
			wsBody["folder"] = spec["folder"]
		}
		var ws string
		var sc struct {
			Session string `json:"session"`
		}
		ws = newWorkspaceOf(t, svc, tok, wsBody)
		if code := callAPI(t, svc, tok, "POST", "/api/v0/sessions", map[string]any{"workspace": ws}, &sc); code != http.StatusCreated {
			t.Fatalf("POST /api/v0/sessions in %s: %d", ws, code)
		}
		sp.Workspace, sp.Session = ids.WorkspaceID(ws), ids.SessionID(sc.Session)
		// The job names the folder as the workspace keeps it: by reference,
		// on the machine whose runner registered it.
		var got struct {
			FolderRef string `json:"folder_ref"`
			Machine   string `json:"machine"`
		}
		if code := callAPI(t, svc, tok, "GET", "/api/v0/workspaces/"+ws, nil, &got); code != http.StatusOK {
			t.Fatalf("GET /api/v0/workspaces/%s: %d", ws, code)
		}
		if sp.Folder != "" {
			sp.Folder, sp.FolderRef, sp.Machine = "", got.FolderRef, got.Machine
		}
	}
	// Asked with tok's key, as POST /api/v0/turns asks: a turn of no key may
	// do nothing on the API.
	k, err := svc.queue.KeyByHash(api.HashOf(tok))
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := svc.queue.Create(queue.DefaultTeam, queue.KindTurn, "", sp, queue.Links{KeyID: k.ID, KeyName: k.Name})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// B15: the reviewTurn helper retired with the review route. A review is
// ask_agent with a prompt that names what to review.

// jobOfTurn is the job of a turn, from svc's own queue.
func jobOfTurn(t *testing.T, svc *service, turn string) queue.Job {
	t.Helper()
	j, err := svc.queue.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatalf("the job of turn %s: %v", turn, err)
	}
	return j
}

func waitJob(t *testing.T, svc *service, tok, id string) queue.Job {
	t.Helper()
	var j queue.Job
	waitFor(t, "job "+id+" to end", func() bool {
		var err error
		j, err = svc.queue.Get(queue.DefaultTeam, id)
		if err != nil {
			t.Fatalf("GET job: %v", err)
		}
		return j.Ended != nil
	})
	return j
}

// One process, one address, one token: a job made through the API runs on
// the built-in runner, and the turn it ran is in the record.
func TestUpRunsAJobOnItsOwnRunner(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := runService(t, home, nil, 0)
	tok := readToken(t, home)
	folder := t.TempDir()
	ownEnv(t).Setenv("ABTEST_FAKE_MARK", filepath.Join(folder, "made.txt"))

	code, j := startTurn(t, svc, tok, map[string]any{"idempotency_key": "one",
		"agent": "claude", "folder": folder, "prompt": "hello", "model": "haiku"})
	if code != http.StatusAccepted {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	j = waitJob(t, svc, tok, j.ID)
	if j.State != queue.Finished {
		t.Fatalf("job %s %s: %s", j.State, j.Reason, j.Result)
	}
	var res struct {
		Session string `json:"session"`
	}
	if err := json.Unmarshal(j.Result, &res); err != nil || res.Session == "" {
		t.Fatalf("result %s", j.Result)
	}
	// The turn ran in the folder itself (direct): the folder changed in place,
	// and AgentBus keeps no record of the change (0.6.5), so no turn.changed.
	if _, err := os.Stat(filepath.Join(folder, "made.txt")); err != nil {
		t.Fatalf("the turn did not run in the folder: %v", err)
	}
	var kinds []string
	for _, e := range runEvents(t, svc.store, res.Session) {
		kinds = append(kinds, e.Kind)
	}
	if slices.Contains(kinds, string(event.TurnChanged)) {
		t.Fatalf("a turn in the folder recorded changes: %v", kinds)
	}
	if len(kinds) < 4 || kinds[len(kinds)-1] != "run.ended" {
		t.Fatalf("record of the job's session: %v", kinds)
	}
	// The data folder holds the queue beside the record, and the runner's
	// own folder its identity. No enrollment token is written: no other
	// machine can join with one.
	for _, f := range []string{filepath.Join(home, "jobs.db"), filepath.Join(upRunnerState(home), "runner.json")} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s: %v", f, err)
		}
	}
	if _, err := os.Stat(filepath.Join(home, "enroll_token")); !os.IsNotExist(err) {
		t.Errorf("enroll_token written: %v", err)
	}
}

// Two processes' worth of agentbus: a server with the queue and no runner,
// and a runner with its own gateway and record that takes jobs from it. A
// job made on the server runs on the runner and ends there; its result comes
// back to the server. The turn's events stay in the runner's record.
func TestServerAndRunner(t *testing.T) {
	t.Parallel()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	look := func(string) (string, error) { return self, nil }
	serverHome, runnerHome := t.TempDir(), t.TempDir()
	loginFake(t)
	server, err := startT(t, config{mode: modeServer, listen: "127.0.0.1:0", home: serverHome, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(server.stop)
	if server.eng != nil {
		t.Fatal("a server has an engine: it runs no turns")
	}
	tok := readToken(t, serverHome)
	folder := t.TempDir()
	// Relative: the fake agent writes it in its own folder, the session's copy.
	ownEnv(t).Setenv("ABTEST_FAKE_MARK", "made.txt")

	// The server has no folders of its own, and no connector is connected
	// yet to check a path: creating the workspace is refused. The runner owns
	// the folder (-folder), and the server knows it by its reference.
	if code, _, _ := postAPI(t, server, tok, "/api/v0/workspaces", []byte(`{"folder":`+jsonStr(folder)+`,"mode":"direct"}`)); code != 503 {
		t.Fatalf("POST /api/v0/workspaces with a path on the server and no connector: %d, want 503", code)
	}
	fr, err := runnerFolders(runnerHome)
	if err != nil {
		t.Fatal(err)
	}
	ref, connector := folders.Ref(folder), fr.Machine()

	// With no runner yet, a turn waits in the server's queue. Its workspace is
	// the folder by reference (no path resolved on the server), recorded as
	// control does once a machine is online.
	ws, no := queue.NewID("ws_"), false
	if _, _, err := server.store.Append(event.Event{ID: "wc_" + ws, Kind: event.WorkspaceCreated, Time: time.Now().UTC(),
		Workspace: ws, FolderRef: ref, Machine: connector, Sandbox: &no, Mode: store.ModeDirect}); err != nil {
		t.Fatal(err)
	}
	sess := openSessionIn(t, server, tok, ws)
	code, queued := startTurn(t, server, tok, map[string]any{"session": sess, "agent": "claude",
		"prompt": "hello", "model": "haiku"})
	if code != 202 {
		t.Fatalf("POST /api/v0/turns: %d", code)
	}
	if strings.Contains(fmt.Sprint(queued.Spec), folder) {
		t.Fatalf("the server keeps the folder's path: %+v", queued.Spec)
	}
	// No runner is signed in yet, so nothing can take it.
	if j := waitState(t, server, tok, queued.ID); j.State != queue.Queued {
		t.Fatalf("with no runner the job is %s", j.State)
	}

	signInRunner(t, "http://"+server.addr, tok, runnerHome, "far")
	r, err := startT(t, config{mode: modeRunner, listen: "127.0.0.1:0", home: stateOf(runnerHome), work: workOf(runnerHome), upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, lookPath: look, noReplay: true,
		server: "http://" + server.addr, runnerName: "far", folders: []string{folder}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.stop)
	if r.queue != nil {
		t.Fatal("a runner keeps a queue")
	}
	j := waitJob(t, server, tok, queued.ID)
	var res struct {
		Session string `json:"session"`
		State   string `json:"state"`
	}
	if err := json.Unmarshal(j.Result, &res); err != nil || j.State != queue.Finished || res.State != "completed" ||
		res.Session != j.Session || len(j.Attempts) != 1 || !j.Attempts[0].TurnStarted {
		t.Fatalf("job %s %s: %s", j.State, j.Reason, j.Result)
	}
	turn := j.Turn
	// The runner's own record is not read here: once control holds the
	// whole finished turn, the runner deletes it from its store (d9a1222),
	// so whether it is still there depends on timing. Control's record is
	// the one that must hold it.
	// The runner sent the turn to the server's record at its end, without
	// the path of its folder.
	if list, _ := server.store.Turns(store.TurnQuery{Turn: turn, Limit: 1}); len(list.Turns) != 1 || list.Turns[0].Session != j.Session ||
		list.Turns[0].Folder != "" {
		t.Fatalf("the server's record of the runner's turn: %+v", list.Turns)
	}
	// POST /api/v0/turns on the server runs on the runner too, and answers
	// with the turn. Its workspace is the folder by reference.
	sess2 := newSessionOf(t, server, tok, map[string]any{"folder_ref": ref, "machine": connector, "mode": "direct"})
	code, out, raw := postRun(t, server, tok, map[string]any{"session": sess2, "agent": "claude", "prompt": "again"})
	// postRun asks again with the same idempotency_key while the turn is
	// queued. On a slow machine the fake turn can end before that second
	// ask, which then rightly answers the same turn as completed and
	// existing (macOS CI, 2026-12-09, run 48405126427). Either answer shows
	// the turn ran on the runner.
	if st := out["state"]; code != 202 || out["turn"] == "" || (st != "working" && st != "completed") {
		t.Fatalf("POST /api/v0/turns on the server: %d %s", code, raw)
	}
	// The runner reported its folder by reference and its name, never its path.
	var fl struct {
		Folders []queue.RunnerFolder `json:"folders"`
	}
	if code, raw := getAPI(t, server, tok, "/api/v0/folders"); code != 200 || json.Unmarshal([]byte(raw), &fl) != nil ||
		len(fl.Folders) != 1 || fl.Folders[0].Ref != ref || fl.Folders[0].Machine != connector ||
		fl.Folders[0].Name != filepath.Base(folder) || strings.Contains(raw, folder) {
		t.Fatalf("GET /api/v0/folders: %d %s", code, raw)
	}
	// The runner's own service keeps no queue and no keys: it takes no turns
	// itself, and answers no key, not even control's, nor writes a token file.
	if code, _, raw := postAPI(t, r, tok, "/api/v0/turns", []byte(`{"session":"s_none","agent":"claude","prompt":"x"}`)); code != 401 {
		t.Fatalf("POST /api/v0/turns on the runner: %d %s, want 401", code, raw)
	}
	if _, err := os.Stat(filepath.Join(runnerHome, tokenFile)); err == nil {
		t.Fatal("the runner wrote a token file")
	}
}

func waitState(t *testing.T, svc *service, tok, id string) queue.Job {
	t.Helper()
	j, err := svc.queue.Get(queue.DefaultTeam, id)
	if err != nil {
		t.Fatalf("GET job: %v", err)
	}
	return j
}
