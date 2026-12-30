package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// A keyed workspace request that names an agent is answered from what its
// key made before the agent is read: its mode can change between a request
// and its retry. Each case is one a review found (2026-12-12). The clock
// stands still and nothing takes a folder check, so a check stays running
// until the test says otherwise.
func TestWorkspaceRetryIsAnsweredByItsKey(t *testing.T) {
	t.Parallel()
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	ref, machine := e.folderRef(t, t.TempDir())
	withAgents(t, e)
	lead := saveAgent(t, e, "POST", "/api/v0/agents", `{"name":"Lead","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	worker := saveWorker(t, e, `{"name":"Worker","harness":"claude","access":"subscription","mode":"direct"}`)
	post := func(body string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(body)))
		return resp.StatusCode, raw
	}

	// A mode sent with one agent, retried naming another: other fields, 409.
	code, raw := post(fmt.Sprintf(`{"folder_ref":%q,"machine":%q,"agent":%q,"mode":"direct","idempotency_key":"k-agent"}`, ref, machine, lead.ID))
	if code != http.StatusCreated {
		t.Fatalf("a direct workspace for a direct agent: %d %s", code, raw)
	}
	code, raw = post(fmt.Sprintf(`{"folder_ref":%q,"machine":%q,"agent":%q,"mode":"direct","idempotency_key":"k-agent"}`, ref, machine, worker.ID))
	if code != http.StatusConflict || !strings.Contains(raw, workspaceConflict) {
		t.Fatalf("the key retried naming another agent: %d %s, want 409", code, raw)
	}

	// A typed folder whose check is still running: the agent reads otherwise by
	// then (one saved in Copy mode), and the retry gets the same check.
	for _, c := range []struct{ name, folders string }{
		{"one", `"folder":"~/one"`},
	} {
		saveAgent(t, e, "PUT", "/api/v0/agents/"+string(worker.ID), `{"name":"Worker","harness":"claude","access":"subscription","mode":"direct"}`)
		body := fmt.Sprintf(`{%s,"agent":%q,"idempotency_key":"k-typed-%s"}`, c.folders, worker.ID, c.name)
		var first, again MachineAction
		code, raw = post(body)
		if code != http.StatusAccepted || json.Unmarshal([]byte(raw), &first) != nil || first.ID == "" {
			t.Fatalf("%s typed: %d %s, want the check", c.name, code, raw)
		}
		e.copyAgent(t, worker.ID)
		code, raw = post(body)
		if code != http.StatusAccepted || json.Unmarshal([]byte(raw), &again) != nil || again.ID != first.ID || again.State != ActionQueued {
			t.Fatalf("%s typed, retried after the agent became copy: %d %s, want check %s", c.name, code, raw, first.ID)
		}
	}
	// A new key for the agent saved in Copy mode is refused, whatever mode the
	// body sends, and makes no check.
	for key, folders := range map[string]string{"k-typed-three": `"folder":"~/three"`, "k-typed-two": `"folder":"~/two","mode":"direct"`} {
		code, raw = post(fmt.Sprintf(`{%s,"agent":%q,"idempotency_key":%q}`, folders, worker.ID, key))
		if code != http.StatusGone || !strings.Contains(raw, quoted(queue.CopyAgentRetired("Worker"))) {
			t.Fatalf("%s for a Copy agent: %d %s, want 410", key, code, raw)
		}
		if _, err := e.q.ByKey(queue.DefaultTeam, queue.FolderKeyPrefix+key); !errors.Is(err, queue.ErrNotFound) {
			t.Fatalf("%s: a refused request made a folder check: %v", key, err)
		}
	}
	if _, err := e.q.ByKey(queue.DefaultTeam, queue.FolderKeyPrefix+"k-typed-one"); err != nil {
		t.Fatalf("the check of k-typed-one is not under its key: %v", err)
	}

}
