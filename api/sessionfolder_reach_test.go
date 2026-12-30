package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// An agent's turn token makes a session from a folder only within its own
// reach: a walled turn of the folders its workspace holds and never a
// direct workspace, found or made, and on its own machine only; a Direct
// turn as the person may; and a typed path only where its reach is the
// whole machine.
func TestSessionFromFolderHeldToTurnReach(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	copier := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	direct := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Direct","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	held, machine := e.folderRef(t, t.TempDir())
	other, _ := e.folderRef(t, t.TempDir())
	// A copy turn in a copy of held; a direct turn in held as it is (so
	// held has a direct workspace to find).
	copySess := e.makeSession(t, e.copyWorkspace(t, held, machine))
	directSess := e.makeSession(t, e.makeWorkspace(t, held, machine, false))
	grants["tok_copy"] = run.Grant{Session: copySess, Turn: "t_copy", Root: copySess}
	grants["tok_direct"] = run.Grant{Session: directSess, Turn: "t_direct", Root: directSess}
	post := func(tok, body string) (int, CreateSessionResponse, string) {
		t.Helper()
		code, raw := callAs(t, e, tok, "POST", "/api/v0/sessions", body)
		var sc CreateSessionResponse
		_ = json.Unmarshal([]byte(raw), &sc)
		return code, sc, raw
	}
	refused := func(tok, body, want string) {
		t.Helper()
		sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
		if code, _, raw := post(tok, body); code != http.StatusForbidden || !strings.Contains(raw, want) {
			t.Fatalf("%s %s: %d %s, want 403 %q", tok, body, code, raw, want)
		}
		if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
			t.Fatalf("%s %s: a refusal recorded %d sessions and %d workspaces", tok, body, s-sessions, w-workspaces)
		}
	}

	gone := func(tok, body string) {
		t.Helper()
		sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
		if code, _, raw := post(tok, body); code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Copier"))) {
			t.Fatalf("%s %s: %d %s, want 410", tok, body, code, raw)
		}
		if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
			t.Fatalf("%s %s: a refusal recorded %d sessions and %d workspaces", tok, body, s-sessions, w-workspaces)
		}
	}

	// Copy is retired (0.7.7): a copy turn's session of an agent saved in
	// Copy mode on a folder would be a new copy, so it is refused, of a folder
	// its workspace holds or not, by reference or typed.
	gone("tok_copy", fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, copier.ID, held))
	gone("tok_copy", fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, copier.ID, other))
	gone("tok_copy", fmt.Sprintf(`{"agent":%q,"folder":"/etc","machine":%q,"idempotency_key":"k"}`, copier.ID, machine))
	gone("tok_direct", fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, copier.ID, held))
	// Not the direct workspace held already has.
	refused("tok_copy", fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, direct.ID, held), turnWorkspaceRefused)
	// Nor a new direct workspace of a folder with none.
	refused("tok_copy", fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":%q}`, direct.ID, other, machine), agentNoWorkspace)
	// A direct turn holds the person's grant, on every machine (his call,
	// 2026-12-10).
	if code, sc, raw := post("tok_direct", fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":"con_ffffffffffffffff"}`, direct.ID, other)); code != http.StatusCreated {
		t.Fatalf("a direct turn's session on another machine: %d %s", code, raw)
	} else if ws := workspaceRecord(t, e, sc.Workspace); ws.Machine != "con_ffffffffffffffff" {
		t.Fatalf("its workspace is on %q, want the machine it named", ws.Machine)
	}
	// On its machine, a direct turn finds held's direct workspace.
	if code, sc, raw := post("tok_direct", fmt.Sprintf(`{"agent":%q,"folder_ref":%q}`, direct.ID, held)); code != http.StatusCreated {
		t.Fatalf("a direct turn's direct session: %d %s", code, raw)
	} else if ws := workspaceRecord(t, e, sc.Workspace); ws.Mode != store.ModeDirect || ws.FolderRef != held {
		t.Fatalf("its workspace %+v, want held as it is", ws)
	}
}

// A session made from a typed folder answers 202 while its machine checks
// the folder, makes the session once the folder is registered when the same
// request is sent again, and answers a refused check's reason.
func TestSessionFromTypedFolder(t *testing.T) {
	t.Parallel()
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct"}`)
	_, machine := e.folderRef(t, t.TempDir())
	end := func(status, result string) {
		t.Helper()
		j, a, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
		if err != nil || !ok || j.Kind != queue.KindFolder {
			t.Fatalf("take: %+v %v %v", j, ok, err)
		}
		if _, _, err := e.q.Start(e.reporter, a.ID, a.Number, time.Minute); err != nil {
			t.Fatal(err)
		}
		f := queue.Finish{Status: status, Result: json.RawMessage(result)}
		if status == queue.Failed {
			f.Reason = queue.ReasonSetup
		}
		if _, err := e.q.End(e.reporter, a.ID, a.Number, f); err != nil {
			t.Fatal(err)
		}
	}
	body := fmt.Sprintf(`{"agent":%q,"folder":"~/code","machine":%q,"idempotency_key":"t1"}`, copier.ID, machine)
	sessions := countKindAPI(t, e, event.SessionCreated)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(body)))
	var chk MachineAction
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &chk) != nil || chk.State != ActionQueued || chk.Kind != "folder.check" {
		t.Fatalf("before the check: %d %s, want 202 checking", resp.StatusCode, raw)
	}
	if countKindAPI(t, e, event.SessionCreated) != sessions {
		t.Fatal("a session was recorded before its folder was checked")
	}
	if _, err := e.q.ByKey(queue.DefaultTeam, queue.FolderKeyPrefix+"session.t1"); err != nil {
		t.Fatalf("the check is not under its key: %v", err)
	}
	end(queue.Finished, `{"folder_ref":"fld_0123456789abcdef"}`)
	code, sc, raw := folderSession(t, e, body)
	if code != http.StatusCreated {
		t.Fatalf("after the check: %d %s, want 201", code, raw)
	}
	if ws := workspaceRecord(t, e, sc.Workspace); ws.Mode != store.ModeDirect || ws.FolderRef != "fld_0123456789abcdef" || ws.Machine != machine {
		t.Fatalf("its workspace %+v, want the registered folder itself", ws)
	}
	if _, again, _ := folderSession(t, e, body); again != sc {
		t.Fatalf("a retry: %+v, want %+v", again, sc)
	}

	// An agent saved in Copy mode is refused before its folder is checked:
	// no check is queued, and its key is not used.
	saved := saveCopyAgent(t, e, `{"name":"Copier","harness":"claude","access":"subscription","mode":"copy"}`)
	if code, _, raw := folderSession(t, e, fmt.Sprintf(`{"agent":%q,"folder":"~/code","machine":%q,"idempotency_key":"t3"}`, saved.ID, machine)); code != http.StatusGone {
		t.Fatalf("a Copy agent on a typed folder: %d %s, want 410", code, raw)
	}
	if _, err := e.q.ByKey(queue.DefaultTeam, queue.FolderKeyPrefix+"session.t3"); !errors.Is(err, queue.ErrNotFound) {
		t.Fatalf("the refused session queued a folder check: %v", err)
	}

	refusedBody := fmt.Sprintf(`{"agent":%q,"folder":"/no/such","machine":%q,"idempotency_key":"t2"}`, copier.ID, machine)
	folderSession(t, e, refusedBody)
	end(queue.Failed, `{"refused":"the folder does not exist on the chosen machine","status":400}`)
	if code, _, raw := folderSession(t, e, refusedBody); code != http.StatusBadRequest || !strings.Contains(raw, "does not exist") {
		t.Fatalf("a refused folder: %d %s, want 400 with the reason", code, raw)
	}
}

// Two requests at once with one key make one session and one workspace.
func TestSessionFromFolderConcurrentKey(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	copier := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct"}`)
	ref, machine := e.folderRef(t, t.TempDir())
	body := fmt.Sprintf(`{"agent":%q,"folder_ref":%q,"machine":%q,"idempotency_key":"same"}`, copier.ID, ref, machine)
	sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
	var wg sync.WaitGroup
	got := make([]CreateSessionResponse, 8)
	codes := make([]int, len(got))
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, raw := do(t, e.req(t, "POST", "/api/v0/sessions", strings.NewReader(body)))
			codes[i] = resp.StatusCode
			_ = json.Unmarshal([]byte(raw), &got[i])
		}()
	}
	wg.Wait()
	for i := range got {
		if codes[i] != http.StatusCreated || got[i] != got[0] {
			t.Fatalf("request %d: %d %+v, want 201 %+v", i, codes[i], got[i], got[0])
		}
	}
	if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions+1 || w != workspaces+1 {
		t.Fatalf("one key at once recorded %d sessions and %d workspaces, want one each", s-sessions, w-workspaces)
	}
}

// A command has no mode, and on a folder it ran in a new copy: Copy is
// retired, so a session of commands on a folder is refused, nothing is made,
// and it is not made direct for it.
func TestSessionFromFolderOfACommandIsRefused(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	ref, machine := e.folderRef(t, t.TempDir())
	sessions, workspaces := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated)
	code, _, raw := folderSession(t, e, fmt.Sprintf(`{"agent":"shell","folder_ref":%q,"machine":%q}`, ref, machine))
	if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CommandNoMode)) {
		t.Fatalf("%d %s, want 410 with queue.CommandNoMode", code, raw)
	}
	if s, w := countKindAPI(t, e, event.SessionCreated), countKindAPI(t, e, event.WorkspaceCreated); s != sessions || w != workspaces {
		t.Fatalf("a refusal recorded %d sessions and %d workspaces", s-sessions, w-workspaces)
	}
}

// madeBy is the session of the turn that made workspace id, from its
// workspace.created; empty for one the person made.
func madeBy(t *testing.T, e *env, id string) string {
	t.Helper()
	recs, err := e.store.After(0, store.Filter{}, 100000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		var ev event.Event
		if json.Unmarshal(r.Data, &ev) == nil && ev.Kind == event.WorkspaceCreated && ev.Workspace == id {
			if ev.Origin == nil {
				return ""
			}
			return ev.Origin.Session
		}
	}
	t.Fatalf("no workspace.created for %s", id)
	return ""
}
