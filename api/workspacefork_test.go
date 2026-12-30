package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// POST /api/v0/workspaces with from made a workspace from another's copy.
// The field is gone: it makes none, whatever else the body says, and records
// nothing. One made before reads back with from.
func TestCreateWorkspaceFrom(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	post := func(body string) (int, string) {
		t.Helper()
		resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(body)))
		return resp.StatusCode, raw
	}
	const machine = "con_0123456789abcdef"
	src := e.copyWorkspace(t, "fld_0123456789abcdef", machine)
	before, _ := e.store.Workspaces()
	for _, body := range []string{
		`{"from":{"workspace":"` + src + `","checkpoint":"base"},"idempotency_key":"f1"}`,
		`{"from":{"workspace":"` + src + `","checkpoint":"base"}}`,
		`{"from":{"workspace":"` + src + `","checkpoint":"base"},"mode":"direct"}`,
		`{"from":{"workspace":"ws_dead0000dead0000","checkpoint":"base"}}`,
	} {
		if code, raw := post(body); code != http.StatusBadRequest || !strings.Contains(raw, badWorkspace) {
			t.Errorf("%s: %d %s, want 400", body, code, raw)
		}
	}
	if after, _ := e.store.Workspaces(); len(after) != len(before) {
		t.Fatalf("a refused fork was recorded: %d workspaces, was %d", len(after), len(before))
	}

	// A fork made before Copy was retired.
	fork := queue.NewID("ws_")
	sb := true
	if _, _, err := e.store.Append(event.Event{ID: "wc_" + fork, Kind: event.WorkspaceCreated, Time: time.Now().UTC(), Workspace: fork,
		FolderRef: "fld_0123456789abcdef", Machine: machine, Sandbox: &sb, Mode: store.ModeCopy,
		MadeFrom: &event.WorkspaceFrom{Workspace: src, Checkpoint: "base"}}); err != nil {
		t.Fatal(err)
	}
	resp, raw := do(t, e.req(t, "GET", "/api/v0/workspaces/"+fork, nil))
	if resp.StatusCode != http.StatusOK || !strings.Contains(raw, `"from":{"workspace":"`+src+`","checkpoint":"base"}`) {
		t.Fatalf("get fork: %d %s", resp.StatusCode, raw)
	}
}
