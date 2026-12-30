package queue

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A folder list or make job hands its folder out in FolderArgs only, so a
// runner that knows only Folder and TypedFolders refuses it. What its runner
// answers is held in memory, never in the queue's files, through Accept and
// End alike, and goes after FolderKeep.
func TestFolderBrowseJob(t *testing.T) {
	dir := t.TempDir()
	clk := &clock{t: time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)}
	q, err := openRooted(filepath.Join(dir, "jobs.db"), clk.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	conn := capsRunner(t, q, nil, &Capabilities{Wall: testWall(), Machine: conA})
	const home = "/home/very-private-home"

	list, _, err := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{"~"}, Op: FolderList})
	if err != nil || list.Spec.FolderOp != FolderList || len(list.Spec.FolderArgs) != 0 {
		t.Fatalf("list job %+v %v", list.Spec, err)
	}
	taken, _, ok, err := q.Take(conn.ID, lease, LaneFolders)
	if err != nil || !ok || taken.ID != list.ID || !slices.Equal(taken.Spec.FolderArgs, []string{"~"}) || taken.Spec.Folder != "" || taken.Spec.TypedFolders != nil {
		t.Fatalf("the list's take: %+v %v %v", taken.Spec, ok, err)
	}
	a := mustAttempt(t, q, list.ID)
	if _, _, err := q.Start(conn.ID, a, 1, lease); err != nil {
		t.Fatal(err)
	}
	// Accepted first, as control's finisher does: the answer is held, the
	// stored result has none of it, and the finisher's End of the stored
	// finish is the same finish, not a conflict.
	res := []byte(`{"listing":{"path":"` + home + `","parent":"/home","home":"` + home + `","folders":["secret-project"]}}`)
	if _, _, err := q.Accept(conn.ID, a, 1, Finish{Status: Finished, Result: res}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Accept(conn.ID, a, 1, Finish{Status: Finished, Result: res}); err != nil {
		t.Fatalf("the same finish again: %v", err)
	}
	// An End of the accepted attempt with another answer ends it, as the
	// finisher's End of the stored finish does, and keeps Accept's answer.
	if _, err := q.End(conn.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"listing":{"path":"/elsewhere"}}`)}); err != nil {
		t.Fatalf("the End after Accept: %v", err)
	}
	l, made, ok := q.FolderShown(list.ID)
	if !ok || l == nil || l.Path != home || !slices.Equal(l.Folders, []string{"secret-project"}) || made != "" {
		t.Fatalf("held: %+v %q %v", l, made, ok)
	}

	// A make, ended straight away (no finisher).
	mk, _, _ := q.RegisterFolder(DefaultTeam, FolderRequest{Machine: conA, Paths: []string{home, "new-secret"}, Op: FolderMake})
	if taken, _, ok, _ = q.Take(conn.ID, lease, LaneFolders); !ok || !slices.Equal(taken.Spec.FolderArgs, []string{home, "new-secret"}) {
		t.Fatalf("the make's take: %+v %v", taken.Spec, ok)
	}
	a = mustAttempt(t, q, mk.ID)
	q.Start(conn.ID, a, 1, lease)
	if _, err := q.End(conn.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"made":"` + home + `/new-secret"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, made, ok = q.FolderShown(mk.ID); !ok || made != home+"/new-secret" {
		t.Fatalf("the make held: %q %v", made, ok)
	}
	// A later finish of either attempt never replaces what its first held.
	q.End(conn.ID, a, 1, Finish{Status: Finished, Result: []byte(`{"made":"/elsewhere"}`)})
	if _, made, _ = q.FolderShown(mk.ID); made != home+"/new-secret" {
		t.Fatalf("a second finish replaced the make: %q", made)
	}
	q.Accept(conn.ID, mustAttempt(t, q, list.ID), 1, Finish{Status: Finished, Result: []byte(`{"listing":{"path":"/elsewhere"}}`)})
	if l, _, _ = q.FolderShown(list.ID); l == nil || l.Path != home {
		t.Fatalf("a second finish replaced the listing: %+v", l)
	}

	files, _ := filepath.Glob(filepath.Join(dir, "jobs.db*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); strings.Contains(string(b), "very-private-home") || strings.Contains(string(b), "secret") {
			t.Fatalf("%s holds what a listing or make named", filepath.Base(f))
		}
	}

	// Gone after FolderKeep.
	clk.add(FolderKeep + time.Second)
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, _, ok := q.FolderShown(list.ID); ok {
		t.Fatal("a listing held past FolderKeep")
	}
}
