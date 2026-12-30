package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

// pendingEnv is a jobs env whose clock stands still, so no sweep ends a
// folder check (queue.FolderWait never passes), with its machine's runner
// online. It answers the env and a workspace POST /api/v0/workspaces named
// on a typed folder, still being checked, with its check.
// pendingCheck is a typed folder's check that makes a workspace: the
// action's id, and the workspace its result names from the start.
type pendingCheck struct{ ID, Workspace string }

func pendingEnv(t *testing.T) (*env, pendingCheck) {
	t.Helper()
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	e.folderRef(t, t.TempDir()) // the machine's runner is online
	resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(`{"folder":"~/code","mode":"direct","idempotency_key":"w1"}`)))
	var c MachineAction
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &c) != nil || c.Kind != "folder.check" || actionResult[FolderCheckResult](t, c).Workspace == "" || c.State != ActionQueued {
		t.Fatalf("POST /api/v0/workspaces: %d %s", resp.StatusCode, raw)
	}
	return e, pendingCheck{ID: c.ID, Workspace: actionResult[FolderCheckResult](t, c).Workspace}
}

// endCheck takes check c as its machine's runner, and ends it through
// control's finisher (which makes the workspace) with finish f.
func endCheck(t *testing.T, e *env, c pendingCheck, f queue.Finish) {
	t.Helper()
	j, a, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
	if err != nil || !ok || j.ID != c.ID {
		t.Fatalf("take the check: %+v %v %v", j, ok, err)
	}
	if _, _, err := e.q.Start(e.reporter, a.ID, a.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.EndAs(e.store, e.q, e.reporter, a.ID, a.Number, j, f); err != nil {
		t.Fatal(err)
	}
}

// sessionAndTurn opens a session in workspace ws and starts its turn,
// answering both.
func sessionAndTurn(t *testing.T, e *env, ws string) (session string, st Started) {
	t.Helper()
	resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(fmt.Sprintf(`{"workspace":%q}`, ws))))
	var s CreateSessionResponse
	if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &s) != nil || s.Workspace != ws {
		t.Fatalf("POST /api/v0/sessions in a workspace still being checked: %d %s, want 201", resp.StatusCode, raw)
	}
	resp, raw = do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(turnBody(s.Session))))
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &st) != nil || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns in it: %d %s, want 202", resp.StatusCode, raw)
	}
	return s.Session, st
}

// turnBody is the keyed turn sessionAndTurn starts in session.
func turnBody(session string) string {
	return fmt.Sprintf(`{"session":%q,"agent":"claude","prompt":"hi","idempotency_key":"turn-%s"}`, session, session)
}

// A session posted while its workspace's folder is still being checked is
// accepted, never "no such workspace", and so is its turn. No runner takes
// the turn until the workspace is made; then it runs there, in its folder.
func TestSessionOnAWorkspaceStillCheckedRunsOnceItIsMade(t *testing.T) {
	t.Parallel()
	e, c := pendingEnv(t)
	session, st := sessionAndTurn(t, e, c.Workspace)
	if j, _, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneInteractive); err != nil || ok {
		t.Fatalf("a runner took %+v before the workspace was made (%v)", j, err)
	}
	const ref = "fld_0123456789abcdef"
	endCheck(t, e, c, queue.Finish{Status: queue.Finished, Result: json.RawMessage(`{"folder_ref":"` + ref + `"}`)})
	if _, ok, err := e.store.Workspace(ids.WorkspaceID(c.Workspace)); err != nil || !ok {
		t.Fatalf("the check made no workspace: %v", err)
	}
	// A retry of the turn, sent once the workspace is made, gets the same
	// turn: it was asked with no folders, as the first request was.
	var again Started
	resp, raw := do(t, e.req(t, "POST", "/api/v0/turns", strings.NewReader(turnBody(session))))
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &again) != nil || again.Turn != st.Turn {
		t.Fatalf("a retry once the workspace is made: %d %s, want turn %s", resp.StatusCode, raw, st.Turn)
	}
	j, _, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneInteractive)
	if err != nil || !ok || j.Turn != st.Turn {
		t.Fatalf("take the turn once the workspace is made: %+v %v %v", j, ok, err)
	}
	if j.Spec.FolderRef != ref || string(j.Spec.Workspace) != c.Workspace || j.Spec.Awaits != "" || j.Spec.Isolate {
		t.Fatalf("the turn's job %+v, want it in direct workspace %s on %s", j.Spec, c.Workspace, ref)
	}
}

// A check that is refused ends the turn waiting for it failed, with the
// check's own reason, and a session posted after that is refused with it.
func TestRefusedCheckEndsTheWaitingTurnWithItsReason(t *testing.T) {
	t.Parallel()
	e, c := pendingEnv(t)
	_, st := sessionAndTurn(t, e, c.Workspace)
	const why = "the folder does not exist on the chosen machine"
	endCheck(t, e, c, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
		Result: json.RawMessage(`{"refused":"` + why + `","status":400}`)})
	j, err := e.q.JobByTurn(queue.DefaultTeam, st.Turn)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := queue.ReadResult(j.Result)
	if j.State != queue.Failed || res.Refused != why {
		t.Fatalf("the waiting turn: %s %+v, want failed with %q", j.State, res, why)
	}
	resp, raw := do(t, e.req(t, "GET", "/api/v0/turns/"+st.Turn, nil))
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, `"failed"`) || !strings.Contains(raw, why) {
		t.Fatalf("GET /api/v0/turns/%s: %d %s, want failed with the check's reason", st.Turn, resp.StatusCode, raw)
	}
	resp, raw = do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(fmt.Sprintf(`{"workspace":%q}`, c.Workspace))))
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(raw, why) {
		t.Fatalf("a session after the refusal: %d %s, want 400 with the reason", resp.StatusCode, raw)
	}
}

// GET /api/v0/workspaces/{id} on a workspace still being made is 404 that
// says so and names its folder check, the state to wait on (gap b26f4f7,
// 2026-12-12: it said only "no such workspace"). Once made it is the
// workspace; once refused, the 404 says why.
func TestGetWorkspaceNamesItsCheck(t *testing.T) {
	t.Parallel()
	get := func(e *env, ws string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "GET", "/api/v0/workspaces/"+ws, nil))
		return resp.StatusCode, raw
	}
	e, c := pendingEnv(t)
	if code, raw := get(e, c.Workspace); code != http.StatusNotFound || !strings.Contains(raw, "still being made") || !strings.Contains(raw, "/api/v0/machine-actions/"+c.ID) {
		t.Fatalf("a workspace still being made: %d %s, want 404 naming check %s", code, raw, c.ID)
	}
	endCheck(t, e, c, queue.Finish{Status: queue.Finished, Result: json.RawMessage(`{"folder_ref":"fld_0123456789abcdef"}`)})
	if code, raw := get(e, c.Workspace); code != http.StatusOK || !strings.Contains(raw, c.Workspace) {
		t.Fatalf("the workspace once made: %d %s, want 200", code, raw)
	}

	e, c = pendingEnv(t)
	const why = "the folder does not exist on the chosen machine"
	endCheck(t, e, c, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
		Result: json.RawMessage(`{"refused":"` + why + `","status":400}`)})
	if code, raw := get(e, c.Workspace); code != http.StatusNotFound || !strings.Contains(raw, why) || !strings.Contains(raw, c.ID) {
		t.Fatalf("a workspace whose check was refused: %d %s, want 404 with why", code, raw)
	}
	if code, raw := get(e, "ws_0123456789abcdef"); code != http.StatusNotFound || !strings.Contains(raw, "no such workspace") {
		t.Fatalf("a workspace nobody named: %d %s", code, raw)
	}
}
