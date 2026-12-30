//go:build integration

package api

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// startAgentEnv is askModeEnv: lead (direct) and worker (copy).
func startAgentEnv(t *testing.T) (e *env, dir string, lead, worker SavedAgent) {
	t.Helper()
	e, dir = askEnv(t)
	withAgents(t, e)
	lead = saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	worker = saveWorker(t, e, `{"name":"Worker","harness":"claude","access":"subscription","mode":"direct"}`)
	return e, dir, lead, worker
}

// startAgent calls start_agent with tok and answers its result: the turn,
// session and workspace, or the tool's error text.
func startAgent(t *testing.T, e *env, tok string, id int, args map[string]any) (turn, session, workspace, failed string) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": "start_agent", "arguments": args})
	code, out := as(t, e, tok, "POST", "/api/v0/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"tools/call","params":%s}`, id, params))
	if code != 200 {
		t.Fatalf("mcp start_agent: %d %s", code, out)
	}
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(out), &env); err != nil || len(env.Result.Content) == 0 {
		t.Fatalf("mcp reply %s: %v", out, err)
	}
	if env.Result.IsError {
		return "", "", "", env.Result.Content[0].Text
	}
	var r struct{ Turn, Session, Workspace string }
	if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &r); err != nil {
		t.Fatalf("start_agent output %q: %v", env.Result.Content[0].Text, err)
	}
	return r.Turn, r.Session, r.Workspace, ""
}

// workspacesMade counts the workspace.created events of the record.
func workspacesMade(t *testing.T, e *env) int {
	t.Helper()
	evs, err := e.store.EventsOfKind("workspace.created", 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

// A Direct turn starts a Direct agent with start_agent. The agent gets a new
// workspace of the same folder, its own, so its turn runs while the asker's
// is still running (no shared lane), and the asker hears back exactly once.
func TestStartAgentFromADirectTurnReportsOnce(t *testing.T) {
	t.Parallel()
	e, dir, lead, _ := startAgentEnv(t)
	root := e.firstTurn(t, t.TempDir(), string(lead.ID), "root")
	tok := tokenOf(t, dir, "root")
	home := workspaceOf(t, e, root.Session)

	turn, session, ws, failed := startAgent(t, e, tok, 1, map[string]any{"agent": string(lead.ID), "prompt": "quick"})
	if failed != "" {
		t.Fatalf("start_agent: %s", failed)
	}
	w := workspaceOf(t, e, session)
	if w.ID != ws || w.ID == home.ID || w.Mode != store.ModeDirect || w.FolderRef != home.FolderRef || w.FolderRef == "" || w.From != nil {
		t.Fatalf("the started agent's workspace %+v, want a new direct workspace of %s beside %s", w, home.FolderRef, home.ID)
	}
	if again, s2, _, _ := startAgent(t, e, tok, 1, map[string]any{"agent": string(lead.ID), "prompt": "quick"}); again != turn || s2 != session {
		t.Fatalf("a retry made %s in %s, want %s in %s", again, s2, turn, session)
	}
	// Its turn runs before the asker's ends: it holds no place in the
	// asker's lane.
	if started := waitAskedTurn(t, e, session); started.Origin == nil || started.Origin.Kind != event.OriginAsked || started.Origin.Turn != root.Turn {
		t.Fatalf("the started turn's origin %+v, want asked by %s", started.Origin, root.Turn)
	}
	release(dir, "root")
	got := deliverUntil(t, e, root.Session, 1)
	// The sweep once more: a second delivery would show now.
	if _, _, err := jobs.RecordTurnEnds(e.q, e.store, nil, time.Now().Add(time.Hour), 200); err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.FireWatchOns(queue.DefaultTeam, recordReader(e.store), nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if again := deliverUntil(t, e, root.Session, 1); len(got) != 1 || len(again) != 1 || got[0].Origin.Session != session {
		t.Fatalf("the asker heard %d then %d results (%+v), want one from %s", len(got), len(again), got, session)
	}
}

// Copy is retired (0.7.7): start_agent of an agent saved in Copy mode fails at
// its workspace step with the words, and nothing is made.
func TestStartAgentOfACopyAgentMakesNothing(t *testing.T) {
	t.Parallel()
	e, dir, lead, worker := askModeEnv(t)
	e.firstTurn(t, gitRepo(t), string(lead.ID), "root")
	tok := tokenOf(t, dir, "root")
	before := workspacesMade(t, e)
	_, _, _, failed := startAgent(t, e, tok, 1, map[string]any{"agent": string(worker.ID), "prompt": "quick"})
	if want := queue.CopyAgentRetired("Worker"); !strings.Contains(failed, "410") || !strings.Contains(failed, quoted(want)) {
		t.Fatalf("start_agent of a Copy agent: %q, want 410 with %q", failed, want)
	}
	if after := workspacesMade(t, e); after != before {
		t.Fatalf("a refused start_agent made %d workspaces", after-before)
	}
	release(dir, "root")
}

// A key that a folder check holds, made by a folder.check machine action, made no
// workspace. A workspace asked under it, with a mode wider than its agent's,
// is refused as a request of other fields, and nothing is made.
func TestAFolderCheckKeyDoesNotSkipTheModeCheck(t *testing.T) {
	t.Parallel()
	e, _, lead, worker := startAgentEnv(t)
	root := e.firstTurn(t, t.TempDir(), string(lead.ID), "root")
	home := workspaceOf(t, e, root.Session)
	resp, raw := do(t, e.req(t, "POST", "/api/v0/machine-actions", strings.NewReader(fmt.Sprintf(`{"kind":"folder.check","input":{"folder":%q},"idempotency_key":"k1"}`, t.TempDir()))))
	if resp.StatusCode/100 != 2 {
		t.Fatalf("register a folder: %d %s", resp.StatusCode, raw)
	}
	before := workspacesMade(t, e)
	body := fmt.Sprintf(`{"folder_ref":%q,"machine":%q,"agent":%q,"mode":"direct","idempotency_key":"k1"}`, home.FolderRef, home.Machine, worker.ID)
	resp, raw = do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(body)))
	if resp.StatusCode != 409 || !strings.Contains(raw, workspaceConflict) {
		t.Fatalf("a wider mode under a folder check's key: %d %s, want 409", resp.StatusCode, raw)
	}
	if after := workspacesMade(t, e); after != before {
		t.Fatalf("a refused workspace made %d workspaces", after-before)
	}
}

// start_agent's timeout_minutes is its turn's time limit, and one out of
// bounds makes no workspace.
func TestStartAgentSetsItsTurnsTimeLimit(t *testing.T) {
	t.Parallel()
	e, dir, lead, _ := startAgentEnv(t)
	e.firstTurn(t, t.TempDir(), string(lead.ID), "root")
	defer release(dir, "root")
	tok := tokenOf(t, dir, "root")
	before := workspacesMade(t, e)
	if _, _, _, failed := startAgent(t, e, tok, 1, map[string]any{"agent": string(lead.ID), "prompt": "quick", "timeout_minutes": 241}); failed != commandBadTimeout {
		t.Fatalf("241 minutes: %q, want %q", failed, commandBadTimeout)
	}
	if n := workspacesMade(t, e); n != before {
		t.Fatalf("a refused start made %d workspaces", n-before)
	}
	turn, _, _, failed := startAgent(t, e, tok, 2, map[string]any{"agent": string(lead.ID), "prompt": "quick", "timeout_minutes": 7})
	if failed != "" {
		t.Fatal(failed)
	}
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil || j.Spec.TimeLimit != 7*60 {
		t.Fatalf("the turn's limit is %d seconds (%v), want 420", j.Spec.TimeLimit, err)
	}
}
