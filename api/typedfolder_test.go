package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// Control knows a machine's folders from its report only (DESIGN_0_6_11
// 3.1a): a folder its runner still holds in folders.json but no longer
// reports is gone from control at the next report. It leaves the list, a
// workspace cannot name it, and its machine's home is not asked through it.
func TestDroppedFolderLeavesControl(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	keep, machine := e.folderRef(t, t.TempDir())
	gone, _ := e.folderRef(t, t.TempDir())
	// The machine's next report holds only keep.
	e.gen++
	c := &queue.Capabilities{Machine: machine, Folders: []queue.FolderInfo{{Ref: keep, Name: "keep"}}}
	if _, err := e.q.RunnerBeat(e.reporter, queue.Beat{Generation: e.gen, Report: c, Probed: true}); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.fr.Path(gone); !ok {
		t.Fatal("the machine's own registry lost the folder; the test needs it there")
	}

	resp, raw := do(t, e.req(t, "GET", "/api/v0/folders", nil))
	var list FolderList
	if resp.StatusCode != 200 || json.Unmarshal([]byte(raw), &list) != nil {
		t.Fatalf("GET /api/v0/folders: %d %s", resp.StatusCode, raw)
	}
	if len(list.Folders) != 1 || list.Folders[0].Ref != keep || list.Folders[0].Since == nil || list.Folders[0].ReportedAt == nil {
		t.Fatalf("folders: %s", raw)
	}
	body := fmt.Sprintf(`{"folder_ref":%q,"mode":"direct"}`, gone)
	if resp, raw := do(t, e.req(t, "POST", "/api/v0/workspaces", strings.NewReader(body))); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a workspace of the dropped folder: %d %s", resp.StatusCode, raw)
	}
	if resp, raw := do(t, e.req(t, "GET", "/api/v0/folders/"+gone+"/home-files", nil)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("the home of the dropped folder's machine: %d %s", resp.StatusCode, raw)
	}
}

// A typed path is a folder job to its machine, answered 202 at once with
// the check: control waits for no runner inside the request. The check
// reads checking until the machine's runner ends the job, then the
// reference, or the refusal in its own words. A retry under the same key
// answers the same check.
func TestRegisterFolderAnswersAtOnce(t *testing.T) {
	t.Parallel()
	// The queue's clock stands still, so no sweep ends the check
	// (queue.FolderWait never passes), and the test ends it only after the
	// answer: a route that waited for the check to end never answers, and
	// the test binary's -timeout names this test.
	at := time.Now()
	e := newJobsEnvAt(t, func() time.Time { return at })
	_, machine := e.folderRef(t, t.TempDir()) // the machine's runner is online
	post := func(body string) (int, MachineAction, string) {
		t.Helper()
		return postAction(t, e, body)
	}
	// Nothing takes the check, and the answer says it is still checking.
	code, c, raw := post(`{"kind":"folder.check","input":{"folder":"~/code"},"idempotency_key":"f1"}`)
	if code != http.StatusAccepted || c.State != ActionQueued || c.Kind != "folder.check" || c.Machine != machine || !strings.HasPrefix(c.ID, "job_") || c.Result != nil {
		t.Fatalf("POST /api/v0/machine-actions: %d %s", code, raw)
	}
	if code, again, _ := post(`{"kind":"folder.check","input":{"folder":"~/code"},"idempotency_key":"f1"}`); code != http.StatusAccepted || again.ID != c.ID {
		t.Fatalf("a retry: %d %+v, want check %s", code, again, c.ID)
	}
	if code, _, raw := post(`{"kind":"folder.check","input":{"folder":"~/other"},"idempotency_key":"f1"}`); code != http.StatusConflict {
		t.Fatalf("the key with another folder: %d %s", code, raw)
	}
	read := func(id string) MachineAction {
		t.Helper()
		return readAction(t, e, id)
	}
	if got := read(c.ID); got.State != ActionQueued {
		t.Fatalf("before the runner: %+v", got)
	}
	// The machine's runner takes it, with the path, and registers it.
	end := func(result string) {
		t.Helper()
		j, a, ok, err := e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
		if err != nil || !ok || j.Kind != queue.KindFolder {
			t.Fatalf("take: %+v %v %v", j, ok, err)
		}
		if j.Spec.Folder == "" {
			t.Fatal("the runner was not handed the path")
		}
		if _, _, err := e.q.Start(e.reporter, a.ID, a.Number, time.Minute); err != nil {
			t.Fatal(err)
		}
		if _, err := e.q.End(e.reporter, a.ID, a.Number, queue.Finish{Status: queue.Finished, Result: json.RawMessage(result)}); err != nil {
			t.Fatal(err)
		}
	}
	end(`{"folder_ref":"fld_0123456789abcdef"}`)
	if got := read(c.ID); got.State != ActionDone || actionResult[FolderCheckResult](t, got).FolderRef != "fld_0123456789abcdef" || got.Refused != "" {
		t.Fatalf("after the runner: %+v", got)
	}

	// A folder its machine refuses: the check says why.
	_, c, _ = post(`{"kind":"folder.check","input":{"folder":"/no/such"}}`)
	e.q.Take(e.reporter, time.Minute, queue.LaneFolders)
	j, err := e.q.Get(queue.DefaultTeam, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.q.End(e.reporter, j.Attempt, 1, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup,
		Result: json.RawMessage(`{"refused":"the folder does not exist on the chosen machine","status":400}`)}); err != nil {
		t.Fatal(err)
	}
	if got := read(c.ID); got.State != ActionRefused || got.Refused != "the folder does not exist on the chosen machine" || got.Result != nil {
		t.Fatalf("a refused folder: %+v", got)
	}
	// No such check, or a job that is no folder check.
	if resp, _ := do(t, e.req(t, "GET", "/api/v0/machine-actions/job_ffffffffffffffff", nil)); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("no such check: %d", resp.StatusCode)
	}
	// A machine not online is said at once, before any job.
	if code, _, raw := post(`{"kind":"folder.check","machine":"con_ffffffffffffffff","input":{"folder":"/x"}}`); code != http.StatusServiceUnavailable {
		t.Fatalf("an offline machine: %d %s", code, raw)
	}
}
