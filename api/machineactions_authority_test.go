package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
)

// A machine action is allowed to exactly the callers the folder routes it
// replaced allowed, in every mode: an API key and a Direct agent's turn may
// ask any kind and read the answer; a Copy agent's turn is
// refused the ask (403, the same words) and gets 404 for the read. want
// holds what the old routes answered (POST /api/v0/folders, POST
// /api/v0/folder-lists, POST /api/v0/folder-makes, GET
// /api/v0/folder-checks/{id}), each the same rule: the grant's
// workspace.create class, then a reach of the whole machine.
func TestMachineActionAuthorityIsTheFolderRoutes(t *testing.T) {
	t.Parallel()
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	withAgents(t, e)
	grants := map[string]run.Grant{}
	e.api.cfg.RunnerTokens = fakeTurns(e.store, grants)
	held, machine := e.folderRef(t, t.TempDir())
	modeSession := func(mode string) string {
		t.Helper()
		if mode == store.ModeCopy {
			return e.makeSession(t, e.copyWorkspace(t, held, machine)) // made before Copy was retired
		}
		resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(fmt.Sprintf(`{"folder_ref":%q,"machine":%q,"mode":%q}`, held, machine, mode))))
		var w store.Workspace
		if resp.StatusCode != http.StatusCreated || json.Unmarshal([]byte(raw), &w) != nil || w.Mode != mode {
			t.Fatalf("a %s workspace: %d %s", mode, resp.StatusCode, raw)
		}
		return e.makeSession(t, w.ID)
	}
	for _, mode := range []string{store.ModeDirect, store.ModeCopy} {
		s := modeSession(mode)
		grants["tok_"+mode] = run.Grant{Session: s, Turn: "t_" + mode, Root: s}
	}
	key := makeKeyAs(t, e, token, "script").Key

	// Each kind with an input it takes; the key is new each call, so a
	// keyed kind never answers an earlier call's action.
	n := 0
	body := func(kind string) string {
		n++
		switch kind {
		case "folder.check":
			return fmt.Sprintf(`{"kind":"folder.check","input":{"folder":"/x"},"idempotency_key":"k%d"}`, n)
		case "folder.list":
			return `{"kind":"folder.list","input":{"path":"/x"}}`
		case "folder.make":
			return fmt.Sprintf(`{"kind":"folder.make","input":{"path":"/x","name":"y"},"idempotency_key":"k%d"}`, n)
		}
		t.Fatalf("kind %s has no body in this test: give it one", kind)
		return ""
	}
	type answer struct {
		code int
		has  string // in the body, for a refusal
	}
	callers := []struct {
		name, tok  string
		post, read answer
	}{
		{"an API key", key, answer{http.StatusAccepted, ""}, answer{http.StatusOK, ""}},
		{"the main token", token, answer{http.StatusAccepted, ""}, answer{http.StatusOK, ""}},
		{"a Direct turn", "tok_direct", answer{http.StatusAccepted, ""}, answer{http.StatusOK, ""}},
		{"a Copy turn", "tok_copy", answer{http.StatusForbidden, agentPathRefused}, answer{http.StatusNotFound, noAction}},
	}
	for _, k := range machineKinds {
		if k.level != policy.Write {
			t.Fatalf("kind %s is at %v: say here what the callers get", k.name, k.level)
		}
		// An action the owner asked, which each caller reads.
		code, mine, raw := postAction(t, e, body(k.name))
		if code != http.StatusAccepted {
			t.Fatalf("the owner's %s: %d %s", k.name, code, raw)
		}
		for _, c := range callers {
			code, raw := callAs(t, e, c.tok, "POST", "/api/v0/machine-actions", body(k.name))
			if code != c.post.code || !strings.Contains(raw, c.post.has) {
				t.Errorf("%s asks %s: %d %s, want %d %q", c.name, k.name, code, raw, c.post.code, c.post.has)
			}
			if code == http.StatusAccepted {
				var a MachineAction
				if json.Unmarshal([]byte(raw), &a) != nil || a.Kind != k.name || a.Machine != machine || a.State != ActionQueued {
					t.Errorf("%s asks %s: %s", c.name, k.name, raw)
				}
			}
			code, raw = callAs(t, e, c.tok, "GET", "/api/v0/machine-actions/"+mine.ID, "")
			if code != c.read.code || !strings.Contains(raw, c.read.has) {
				t.Errorf("%s reads %s: %d %s, want %d %q", c.name, k.name, code, raw, c.read.code, c.read.has)
			}
		}
	}
	// A refused ask queued nothing: every job taken is one an allowed
	// caller asked for (the owner's, and three callers', for each kind).
	taken := 0
	for {
		j, a, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if j.Kind != queue.KindFolder {
			t.Fatalf("took %s", j.Kind)
		}
		taken++
		// Ended, so its place frees for the next.
		if _, _, err := e.q.Start(e.reporter, a.ID, a.Number, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.End(e.reporter, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
			Result: json.RawMessage(`{"refused":"not in this test","status":400}`)}); err != nil {
			t.Fatal(err)
		}
	}
	if want := 4 * len(machineKinds); taken != want {
		t.Fatalf("%d jobs queued, want %d: a refused caller queued one", taken, want)
	}

	// A typed folder's check made by POST /api/v0/workspaces is read under
	// the same rule.
	resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(`{"folder":"~/code","mode":"direct","idempotency_key":"w1"}`)))
	var chk MachineAction
	if resp.StatusCode != http.StatusAccepted || json.Unmarshal([]byte(raw), &chk) != nil || chk.Kind != "folder.check" {
		t.Fatalf("POST /api/v0/workspaces on a typed folder: %d %s", resp.StatusCode, raw)
	}
	for _, c := range callers {
		code, raw := callAs(t, e, c.tok, "GET", "/api/v0/machine-actions/"+chk.ID, "")
		if code != c.read.code || !strings.Contains(raw, c.read.has) {
			t.Errorf("%s reads a workspace's check: %d %s, want %d %q", c.name, code, raw, c.read.code, c.read.has)
		}
	}
}
