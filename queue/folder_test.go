package queue

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A folder job goes only to the runner of the machine it names, in a folder
// place. Take hands it the path; the stored job never holds it.
func TestFolderJob(t *testing.T) {
	q, clk := open(t)
	plain := capsRunner(t, q, nil, nil)
	connB := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	connA := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	capsRunner(t, q, nil, &Capabilities{Role: RoleConnector, Machine: "con_cccccccccccccccc"})
	if got, err := q.Machines(DefaultTeam); err != nil || len(got) != 2 || got[0].ID != conA || got[1].ID != conB || got[0].Name == "" {
		t.Fatalf("machines %v %v", got, err)
	}
	j, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"/home/me/code"}})
	if err != nil || j.Kind != KindFolder || j.Spec.Folder != "" || j.Spec.Machine != conA || j.Turn != "" || j.Session != "" {
		t.Fatalf("folder job %+v %v", j, err)
	}
	for _, r := range []Runner{plain, connB} {
		if got := takesFolder(t, q, r); got != "" {
			t.Fatalf("%s took the folder job", got)
		}
	}
	if got := takes(t, q, connA); got != "" {
		t.Fatalf("a turn place took the folder job %s", got)
	}
	taken, _, ok, err := q.Take(connA.ID, lease, LaneFolders)
	if err != nil || !ok || taken.ID != j.ID || taken.Spec.Folder != "/home/me/code" {
		t.Fatalf("the named connector took %+v %v %v", taken.Spec, ok, err)
	}
	a := mustAttempt(t, q, j.ID)
	if _, _, err := q.Start(connA.ID, a, 1, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(connA.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"folder_ref":"` + refX + `"}`)}); err != nil {
		t.Fatal(err)
	}
	got, err := q.Get(DefaultTeam, j.ID)
	if res, _ := ReadResult(got.Result); err != nil || got.Spec.Folder != "" || res.FolderRef != refX {
		t.Fatalf("after its end: %+v %s (%v)", got.Spec, got.Result, err)
	}
	if err := q.ForgetFolder(DefaultTeam, j.ID); err != nil {
		t.Fatal(err)
	}

	// One no connector takes: ForgetFolder ends it.
	w, _, _ := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conB, Paths: []string{"/home/me/other"}})
	if err := q.ForgetFolder(DefaultTeam, w.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Get(DefaultTeam, w.ID); got.Ended == nil || got.State != Cancelled {
		t.Fatalf("forgotten: %+v", got)
	}

	// A connector not seen within RunnerFresh is not listed.
	clk.add(RunnerFresh + time.Second)
	if _, _, _, err := q.Take(connB.ID, lease, LaneFolders); err != nil {
		t.Fatal(err)
	}
	if got, _ := q.Machines(DefaultTeam); len(got) != 1 || got[0].ID != conB {
		t.Fatalf("machines after a minute: %v", got)
	}
}

// The path never reaches the queue's files, not even its journal, and a
// folder job past FolderWait ends.
func TestFolderPathNeverStored(t *testing.T) {
	dir := t.TempDir()
	clk := &clock{t: time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)}
	q, err := openRooted(filepath.Join(dir, "jobs.db"), clk.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	conn := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	const path = "/home/me/very-private-folder-name"
	lost, _, _ := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{path}})
	if j, _, ok, _ := q.Take(conn.ID, lease, LaneFolders); !ok || j.Spec.Folder != path {
		t.Fatalf("take: %+v %v", j.Spec, ok)
	}
	waiting, _, _ := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conB, Paths: []string{path + "-2"}})
	files, _ := filepath.Glob(filepath.Join(dir, "jobs.db*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "very-private-folder-name") {
			t.Fatalf("%s holds the path", filepath.Base(f))
		}
	}
	if len(files) == 0 {
		t.Fatal("no queue file read")
	}

	// The lease runs out with no API left, as after a restart: both jobs
	// are past FolderWait, so the sweep ends them, and neither goes out again.
	clk.add(lease + time.Second)
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{lost.ID, waiting.ID} {
		if got, _ := q.Get(DefaultTeam, id); got.Ended == nil {
			t.Errorf("job %s did not end: %+v", id, got)
		}
	}
	if _, _, ok, _ := q.Take(conn.ID, lease, LaneFolders); ok {
		t.Fatal("an ended folder job was taken again")
	}
	// Nor is either path still in memory: one went with its take, the other
	// with the sweep.
	q.typedMu.Lock()
	held := len(q.typed)
	q.typedMu.Unlock()
	if held != 0 {
		t.Fatalf("control still holds %d typed paths", held)
	}
}

// A folder job of several typed folders hands them out in TypedFolders, once:
// an attempt taken again after its lease ran out gets no path, and its
// runner refuses it. A retry under the request's key is the same job; one
// that types another folder under the key is a conflict.
func TestFolderJobPaths(t *testing.T) {
	q, clk := open(t)
	conn := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	req := FolderRequest{Machine: conA, Paths: []string{"/src/a", "~/b"}, Key: "k1"}
	j, created, err := q.RegisterFolder(DefaultTeam, req)
	if err != nil || !created {
		t.Fatalf("%v %v", created, err)
	}
	again, created, err := q.RegisterFolder(DefaultTeam, req)
	if err != nil || created || again.ID != j.ID {
		t.Fatalf("a retry: %s %v %v, want %s", again.ID, created, err, j.ID)
	}
	other := req
	other.Paths = []string{"/src/a", "/src/c"}
	if _, _, err := q.RegisterFolder(DefaultTeam, other); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("another folder under the key: %v", err)
	}
	if _, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA}); !errors.Is(err, ErrTypedCount) {
		t.Fatalf("no path: %v", err)
	}
	taken, _, ok, err := q.Take(conn.ID, lease, LaneFolders)
	if err != nil || !ok || taken.ID != j.ID || taken.Spec.Folder != "" || strings.Join(taken.Spec.TypedFolders, ",") != "/src/a,~/b" {
		t.Fatalf("take: %+v %v %v", taken.Spec, ok, err)
	}
	clk.add(lease + time.Second)
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if again, _, ok, _ := q.Take(conn.ID, lease, LaneFolders); ok && (again.Spec.Folder != "" || len(again.Spec.TypedFolders) != 0) {
		t.Fatalf("taken again with its paths: %+v", again.Spec)
	}
}

// WorkspaceOfJob names a folder job's workspace by the job's own digits.
func TestWorkspaceOfJob(t *testing.T) {
	if got := WorkspaceOfJob("job_0123456789abcdef"); got != "ws_0123456789abcdef" {
		t.Fatal(got)
	}
}

// A home job goes only to the runner of the machine it names, in a folder
// place, never a turn place. DropHome removes it once ended, and the next
// AskHome removes any an earlier caller left.
func TestHomeJob(t *testing.T) {
	q, _ := open(t)
	connB := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conB})
	connA := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	j, err := q.AskHome(DefaultTeam, conA)
	if err != nil || j.Kind != KindHome || j.Spec.Machine != conA || j.Session != "" {
		t.Fatalf("home job %+v %v", j, err)
	}
	if got := takesFolder(t, q, connB); got != "" {
		t.Fatalf("another machine took the home job: %s", got)
	}
	if got := takes(t, q, connA); got != "" {
		t.Fatalf("a turn place took the home job: %s", got)
	}
	if got := takesFolder(t, q, connA); got != j.ID {
		t.Fatalf("the machine took %q, want %s", got, j.ID)
	}
	a := mustAttempt(t, q, j.ID)
	if _, _, err := q.Start(connA.ID, a, 1, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(connA.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"home":[{"path":"~/.gitconfig","kind":"file","size":7}]}`)}); err != nil {
		t.Fatal(err)
	}
	got, err := q.Get(DefaultTeam, j.ID)
	if res, _ := ReadResult(got.Result); err != nil || len(res.Home) != 1 || res.Home[0].Size != 7 {
		t.Fatalf("after its end: %s %v", got.Result, err)
	}
	if err := q.DropHome(DefaultTeam, j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Get(DefaultTeam, j.ID); err == nil {
		t.Fatal("a read home job is kept")
	}
	// One its caller left: cancelled, then gone at the next ask.
	left, _ := q.AskHome(DefaultTeam, conB)
	if _, err := q.Cancel(DefaultTeam, left.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.AskHome(DefaultTeam, conB); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Get(DefaultTeam, left.ID); err == nil {
		t.Fatal("a home job left ended is kept")
	}
}

// Two callers ask at once: the second ask never drops the first's answer,
// ended and not yet read (review of 2026-11-14, P1). Only a job its caller
// gave up on goes.
func TestHomeJobConcurrentAsks(t *testing.T) {
	q, _ := open(t)
	connA := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	first, err := q.AskHome(DefaultTeam, conA)
	if err != nil {
		t.Fatal(err)
	}
	if got := takesFolder(t, q, connA); got != first.ID {
		t.Fatalf("took %q, want %s", got, first.ID)
	}
	a := mustAttempt(t, q, first.ID)
	if _, _, err := q.Start(connA.ID, a, 1, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(connA.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"home":[{"path":"~/.gitconfig","kind":"file","size":7}]}`)}); err != nil {
		t.Fatal(err)
	}
	// The second caller asks before the first reads.
	second, err := q.AskHome(DefaultTeam, conA)
	if err != nil {
		t.Fatal(err)
	}
	got, err := q.Get(DefaultTeam, first.ID)
	if res, _ := ReadResult(got.Result); err != nil || len(res.Home) != 1 {
		t.Fatalf("the first caller's answer: %s %v", got.Result, err)
	}
	if err := q.DropHome(DefaultTeam, first.ID); err != nil {
		t.Fatal(err)
	}
	// The second caller gives up; the next ask drops its job.
	if _, err := q.Cancel(DefaultTeam, second.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.AskHome(DefaultTeam, conA); err != nil {
		t.Fatal(err)
	}
	if _, err := q.Get(DefaultTeam, second.ID); err == nil {
		t.Fatal("a home job its caller gave up on is kept")
	}
}

// GET /api/v0/folders is the runners' reports (DESIGN_0_6_11 3.1a): each
// folder row says when it first appeared, by control's clock, and keeps that
// time while later reports still hold it. A folder a newer report no longer
// holds is gone at once, since the report is replaced whole. A report not
// confirmed by a probe for StaleAfter intervals lists its folders with the
// reason, as its CLIs read unknown.
func TestFolderRowsFromReport(t *testing.T) {
	q, clk := open(t)
	r := capsRunner(t, q, nil, &Capabilities{Machine: conA})
	report := func(gen int64, refs ...string) {
		t.Helper()
		c := &Capabilities{Machine: conA}
		for _, ref := range refs {
			c.Folders = append(c.Folders, FolderInfo{Ref: ref, Name: "n" + ref[len(ref)-1:]})
		}
		if _, err := q.RunnerBeat(r.ID, Beat{Generation: gen, Report: c, Probed: true, ProbeEvery: time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	list := func() map[string]RunnerFolder {
		t.Helper()
		fs, err := q.Folders(DefaultTeam)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]RunnerFolder{}
		for _, f := range fs {
			out[f.Ref] = f
		}
		return out
	}
	const a, b, c = "fld_000000000000000a", "fld_000000000000000b", "fld_000000000000000c"
	t0 := clk.now()
	report(1, a, b)
	got := list()
	if len(got) != 2 || got[a].Since == nil || !got[a].Since.Equal(t0) || got[a].ReportedAt == nil || got[a].Reason != "" || got[a].Machine != conA {
		t.Fatalf("first report: %+v", got)
	}
	clk.add(30 * time.Second)
	t1 := clk.now()
	report(2, a, c) // b dropped, c new
	got = list()
	if _, ok := got[b]; ok || len(got) != 2 {
		t.Fatalf("a dropped folder is still listed: %+v", got)
	}
	if !got[a].Since.Equal(t0) || !got[c].Since.Equal(t1) || !got[a].ReportedAt.Equal(t1) {
		t.Fatalf("since: a %v c %v reported %v; want %v %v %v", got[a].Since, got[c].Since, got[a].ReportedAt, t0, t1, t1)
	}
	// b comes back: a new row, so a new since.
	clk.add(time.Second)
	report(3, a, b, c)
	if got = list(); !got[b].Since.Equal(clk.now()) {
		t.Fatalf("b again: since %v, want %v", got[b].Since, clk.now())
	}
	// No probed beat for StaleAfter intervals: the rows read stale.
	clk.add(StaleAfter*time.Minute + time.Second)
	for ref, f := range list() {
		if f.Reason != ReasonStale {
			t.Errorf("%s: reason %q, want stale", ref, f.Reason)
		}
	}
}

// Two requests under one key that resolved to different workspaces, an
// agent's mode changed between them, match by the request's hash: the second
// gets the first's job. Another request under the key is a conflict.
func TestRegisterFolderMatchesByRequestHash(t *testing.T) {
	q, _ := open(t)
	capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	req := func(made, hash string) FolderRequest {
		return FolderRequest{Machine: conA, Paths: []string{"/home/me/code"}, Key: "k1", Make: json.RawMessage(made), Hash: hash}
	}
	first, created, err := q.RegisterFolder(DefaultTeam, req(`{"mode":"copy"}`, "h1"))
	if err != nil || !created {
		t.Fatalf("first: %v %v", created, err)
	}
	again, created, err := q.RegisterFolder(DefaultTeam, req(`{"mode":"sandbox"}`, "h1"))
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("the same request resolved otherwise: %s %v %v, want %s", again.ID, created, err, first.ID)
	}
	if _, _, err := q.RegisterFolder(DefaultTeam, req(`{"mode":"copy"}`, "h2")); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("another request under the key: %v, want a conflict", err)
	}
	if got, err := q.ByKey(DefaultTeam, FolderKeyPrefix+"k1"); err != nil || got.ID != first.ID || got.Spec.MakeHash != "h1" {
		t.Fatalf("by key: %+v %v", got, err)
	}
	if _, err := q.ByKey(DefaultTeam, FolderKeyPrefix+"none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an unknown key: %v", err)
	}
}
