package runner

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/folders"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/workspace"
)

// A job that works in a folder stamps it used (folders.Use), so a folder in
// use stays listed past 30 days: a turn, a copy of several folders, an apply.
// A close, and a job of another machine, stamp nothing.
func TestJobsStampFolderUse(t *testing.T) {
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	reg, err := folders.Open(filepath.Join(t.TempDir(), "folders.json"))
	if err != nil {
		t.Fatal(err)
	}
	reg.SetClock(func() time.Time { return now })
	one, err := reg.Register(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	two, err := reg.Register(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &Runner{cfg: Config{Folders: reg, Logf: t.Logf}}
	used := func(ref string) time.Time {
		for _, f := range reg.List(10) {
			if f.Ref == ref {
				return f.Used
			}
		}
		return time.Time{}
	}
	mine := reg.Machine()
	cases := []struct {
		name  string
		job   queue.Job
		refs  []string
		stamp bool
	}{
		{"turn", queue.Job{Kind: queue.KindTurn, Spec: queue.Spec{FolderRef: one, Machine: mine}}, []string{one}, true},
		{"copy of several folders", queue.Job{Kind: queue.KindTurn, Spec: queue.Spec{Machine: mine,
			Folders: []workspace.Place{{Name: "a", Ref: one}, {Name: "b", Ref: two}}}}, []string{one, two}, true},
		{"command", queue.Job{Kind: queue.KindExec, Spec: queue.Spec{FolderRef: two, Machine: mine}}, []string{two}, true},
		{"removal", queue.Job{Kind: queue.KindRemove, Spec: queue.Spec{FolderRef: one, Machine: mine}}, []string{one}, false},
		{"another machine", queue.Job{Kind: queue.KindTurn, Spec: queue.Spec{FolderRef: one, Machine: "con_0000000000000000"}}, []string{one}, false},
	}
	for _, c := range cases {
		// 29 days on each time: a folder listed now was stamped within 30.
		// A case that stamps nothing moves an hour, so its folders are
		// still listed and their stamp can be read.
		if c.stamp {
			now = now.Add(29 * 24 * time.Hour)
		} else {
			now = now.Add(time.Hour)
		}
		before := map[string]time.Time{}
		for _, ref := range c.refs {
			before[ref] = used(ref)
		}
		r.useFolders(c.job)
		for _, ref := range c.refs {
			got := used(ref)
			if c.stamp && !got.Equal(now) {
				t.Errorf("%s: %s used %v, want %v", c.name, ref, got, now)
			}
			if !c.stamp && (got.IsZero() || !got.Equal(before[ref])) {
				t.Errorf("%s: %s stamped", c.name, ref)
			}
		}
	}
}
