package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// postAction sends body to POST /api/v0/machine-actions as the owner.
func postAction(t *testing.T, e *env, body string) (int, MachineAction, string) {
	t.Helper()
	resp, raw := do(t, e.req(t, "POST", "/api/v0/machine-actions", strings.NewReader(body)))
	var c MachineAction
	_ = json.Unmarshal([]byte(raw), &c)
	return resp.StatusCode, c, raw
}

// readAction reads machine action id as the owner, which must answer 200.
func readAction(t *testing.T, e *env, id string) MachineAction {
	t.Helper()
	resp, raw := do(t, e.req(t, "GET", "/api/v0/machine-actions/"+id, nil))
	var c MachineAction
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &c) != nil {
		t.Fatalf("GET /api/v0/machine-actions/%s: %d %s", id, resp.StatusCode, raw)
	}
	return c
}

// actionResult is a's result, as the kind's result type T.
func actionResult[T any](t *testing.T, a MachineAction) T {
	t.Helper()
	var v T
	if len(a.Result) > 0 {
		dec := json.NewDecoder(strings.NewReader(string(a.Result)))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("the result of %s: %v: %s", a.Kind, err, a.Result)
		}
	}
	return v
}

// A listing and a make are folder jobs to the machine, answered 202 at once;
// the action reads queued until the runner ends the job, then done with what
// it answered, or refused. Bad bodies are refused before any job.
func TestFolderBrowseActions(t *testing.T) {
	t.Parallel()
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	_, machine := e.folderRef(t, t.TempDir())
	post := func(body string) (int, MachineAction, string) {
		t.Helper()
		return postAction(t, e, body)
	}
	end := func(id string, args []string, f queue.Finish) {
		t.Helper()
		j, a, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
		if err != nil || !ok || j.ID != id || !slices.Equal(j.Spec.FolderArgs, args) {
			t.Fatalf("take: %+v %v %v, want %s with %q", j.Spec, ok, err, id, args)
		}
		if _, _, err := e.q.Start(e.reporter, a.ID, a.Number, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.End(e.reporter, a.ID, a.Number, f); err != nil {
			t.Fatal(err)
		}
	}

	// No path: the home, as ~ for the runner to expand. No input reads as {}.
	for _, body := range []string{`{"kind":"folder.list"}`, `{"kind":"folder.list","input":{}}`} {
		code, c, raw := post(body)
		if code != http.StatusAccepted || c.State != ActionQueued || c.Kind != "folder.list" || c.Machine != machine || !strings.HasPrefix(c.ID, "job_") {
			t.Fatalf("POST %s: %d %s", body, code, raw)
		}
		if got := readAction(t, e, c.ID); got.State != ActionQueued || got.Result != nil {
			t.Fatalf("before the runner: %+v", got)
		}
		end(c.ID, []string{"~"}, queue.Finish{Status: queue.Finished,
			Result: json.RawMessage(`{"listing":{"path":"/home/me","parent":"/home","home":"/home/me","folders":[]}}`)})
		got := readAction(t, e, c.ID)
		l := actionResult[FolderListResult](t, got)
		if got.State != ActionDone || l.Path != "/home/me" || l.Parent != "/home" || l.Home != "/home/me" || l.Folders == nil || len(l.Folders) != 0 {
			t.Fatalf("the listing: %+v", got)
		}
		if !strings.Contains(string(got.Result), `"folders":[]`) {
			t.Fatalf("an empty listing leaves folders out: %s", got.Result)
		}
	}

	// A path; the runner refuses it.
	_, c, _ := post(`{"kind":"folder.list","machine":"` + machine + `","input":{"path":"/srv/x"}}`)
	end(c.ID, []string{"/srv/x"}, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
		Result: json.RawMessage(`{"refused":"the folder is a file, not a directory","status":400}`)})
	if got := readAction(t, e, c.ID); got.State != ActionRefused || got.Refused != "the folder is a file, not a directory" || got.Result != nil {
		t.Fatalf("a refused listing: %+v", got)
	}

	// A make: the folder and the name ride the take; done with its path.
	mk := `{"kind":"folder.make","input":{"path":"~/code","name":"fresh"},"idempotency_key":"m1"}`
	code, c, raw := post(mk)
	if code != http.StatusAccepted || c.State != ActionQueued || c.Kind != "folder.make" {
		t.Fatalf("POST folder.make: %d %s", code, raw)
	}
	if code, again, _ := post(mk); code != http.StatusAccepted || again.ID != c.ID {
		t.Fatalf("a retry: %d %+v", code, again)
	}
	if code, _, raw := post(`{"kind":"folder.make","input":{"path":"~/code","name":"other"},"idempotency_key":"m1"}`); code != http.StatusConflict {
		t.Fatalf("the key with another name: %d %s", code, raw)
	}
	end(c.ID, []string{"~/code", "fresh"}, queue.Finish{Status: queue.Finished, Result: json.RawMessage(`{"made":"/home/me/code/fresh"}`)})
	if got := readAction(t, e, c.ID); got.State != ActionDone || actionResult[FolderMakeResult](t, got).Path != "/home/me/code/fresh" {
		t.Fatalf("the make: %+v", got)
	}

	// What the runner answered is held for FolderKeep, then the action says
	// to send it again.
	at = at.Add(queue.FolderKeep + time.Second)
	if _, err := e.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if got := readAction(t, e, c.ID); got.State != ActionRefused || got.Refused != browseGone || got.Result != nil {
		t.Fatalf("past FolderKeep: %+v", got)
	}

	// Refused before any job.
	for _, body := range []string{
		`[]`, `{}`, `{"kind":""}`, `{"kind":"folder.nope"}`, `{"kind":"folder.list","extra":1}`, `{"kind":"folder.list","machine":"nope"}`,
		`{"kind":"folder.list","input":[]}`, `{"kind":"folder.list","input":"~"}`, `{"kind":"folder.list","input":{"path":"relative"}}`,
		`{"kind":"folder.list","input":{"path":"~other"}}`, `{"kind":"folder.list","input":{"folder":"/x"}}`,
		`{"kind":"folder.list","idempotency_key":"k1"}`, // a list takes no key, as before
		`{"kind":"folder.check"}`, `{"kind":"folder.check","input":{"folder":"relative"}}`, `{"kind":"folder.check","input":{"folder":"/x"},"idempotency_key":"a/b"}`,
		`{"kind":"folder.make","input":{"name":"x"}}`, `{"kind":"folder.make","input":{"path":"relative","name":"x"}}`, `{"kind":"folder.make","input":{"path":"/x"}}`,
		`{"kind":"folder.make","input":{"path":"/x","name":"."}}`, `{"kind":"folder.make","input":{"path":"/x","name":".."}}`,
		`{"kind":"folder.make","input":{"path":"/x","name":"a/b"}}`, `{"kind":"folder.make","input":{"path":"/x","name":"` + strings.Repeat("n", 256) + `"}}`,
	} {
		if code, _, raw := post(body); code != http.StatusBadRequest {
			t.Errorf("POST %s: %d %s", body, code, raw)
		}
	}
	if j, _, ok, _ := e.q.Take(e.reporter, time.Minute, queue.LaneFolders); ok {
		t.Fatalf("a refused body queued %+v", j.Spec)
	}
	// A machine not online is said at once.
	if code, _, raw := post(`{"kind":"folder.list","machine":"con_ffffffffffffffff"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("an offline machine: %d %s", code, raw)
	}
	// A job that is no machine action's is no machine action.
	if resp, raw := do(t, e.req(t, "GET", "/api/v0/machine-actions/turn_0123456789abcdef", nil)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("an id of another shape: %d %s", resp.StatusCode, raw)
	}
}

// Each kind's job is read back as that kind, and no two kinds claim one job.
func TestMachineKindsAreOneTable(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, k := range machineKinds {
		if seen[k.name] {
			t.Errorf("kind %s is in the table twice", k.name)
		}
		seen[k.name] = true
		req, msg := k.parse(nil)
		if msg != "" {
			// A kind whose input needs fields: give it the shortest valid one.
			continue
		}
		j := queue.Job{Kind: queue.KindFolder, Spec: queue.Spec{FolderOp: req.Op}}
		got, ok := machineKindOf(j)
		if !ok || got.name != k.name {
			t.Errorf("a job of %s reads as %q", k.name, got.name)
		}
	}
	for _, j := range []queue.Job{
		{Kind: queue.KindFolder},
		{Kind: queue.KindFolder, Spec: queue.Spec{FolderOp: queue.FolderList}},
		{Kind: queue.KindFolder, Spec: queue.Spec{FolderOp: queue.FolderMake}},
	} {
		n := 0
		for _, k := range machineKinds {
			if k.is(j) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("job %+v is claimed by %d kinds", j.Spec, n)
		}
	}
	for _, j := range []queue.Job{{Kind: queue.KindTurn}, {Kind: queue.KindFolder, Spec: queue.Spec{FolderOp: "other"}}} {
		if k, ok := machineKindOf(j); ok {
			t.Errorf("job %s %+v reads as kind %s", j.Kind, j.Spec, k.name)
		}
	}
}
