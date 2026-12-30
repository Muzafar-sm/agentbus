package jobs

import (
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// scratchPair is a session with no folder and one it opened by asking, which
// have both run in its scratch on r.
func scratchPair(l *lifeRig) (r queue.Runner, parent, child string, in func(*queue.Spec)) {
	l.t.Helper()
	r, err := l.q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken(queue.NewID("tok_")),
		&queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: queue.NewID("con_"), Scratch: true})
	if err != nil {
		l.t.Fatal(err)
	}
	parent = queue.NewID("s_")
	l.append(event.Event{ID: "sc_" + parent, Kind: event.SessionCreated, Session: parent, Workspace: parent})
	child = l.session(ids.WorkspaceID(parent))
	in = func(sp *queue.Spec) {
		sp.FolderRef, sp.Machine, sp.Isolate, sp.Scratch = "", "", false, ids.SessionID(parent)
	}
	l.ran(r, ids.WorkspaceID(parent), parent, in)
	l.ran(r, ids.WorkspaceID(parent), child, in)
	return r, parent, child, in
}

// A scratch two sessions work in goes with the last of them to be archived,
// whichever that is, and the record says why it stayed and that it went.
func TestAScratchGoesWithItsLastOpenSession(t *testing.T) {
	for _, parentFirst := range []bool{true, false} {
		l := newLifeRig(t)
		r, parent, child, _ := scratchPair(l)
		first, last := parent, child
		if !parentFirst {
			first, last = child, parent
		}
		l.archive(first, true)
		j, a := l.take(r)
		if d := j.Spec.Remove; d == nil || d.Session != first || string(d.Scratch) != parent || !d.Shared || d.Copy {
			t.Fatalf("parent first %v: the first archive removes %+v, want its home only", parentFirst, d)
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
		l.archive(last, true)
		j, a = l.take(r)
		if d := j.Spec.Remove; d == nil || d.Session != last || string(d.Scratch) != parent || d.Shared {
			t.Fatalf("parent first %v: the last archive removes %+v, want the scratch too", parentFirst, d)
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true, Scratch: true, ScratchBytes: 7}})
		got := l.events(event.FilesRemoved)
		if len(got) != 2 {
			t.Fatalf("%d files.removed, want 2", len(got))
		}
		if e := got[0]; e.Removed.Scratch || e.Removed.Kept != sharedScratchWhy || e.Workspace != "" {
			t.Errorf("the first files.removed: %+v %+v", e, e.Removed)
		}
		if e := got[1]; !e.Removed.Scratch || e.Removed.ScratchBytes != 7 || e.Removed.Kept != "" {
			t.Errorf("the last files.removed: %+v", e.Removed)
		}
	}
}

// A removal that waits in the line leaves the scratch once a session that works
// there is open again when it is handed out: brought back by a turn or by the
// person alone, or opened by a turn that still ran, with no turn of its own yet.
func TestAWaitingRemovalLeavesAScratchInUse(t *testing.T) {
	for name, open := range map[string]func(l *lifeRig, r queue.Runner, parent, child string, in func(*queue.Spec)){
		"nothing": func(*lifeRig, queue.Runner, string, string, func(*queue.Spec)) {},
		"a turn to the other": func(l *lifeRig, r queue.Runner, parent, _ string, in func(*queue.Spec)) {
			l.turn(r, ids.WorkspaceID(parent), parent, in)
		},
		"a turn to the archived one": func(l *lifeRig, r queue.Runner, parent, child string, in func(*queue.Spec)) {
			l.turn(r, ids.WorkspaceID(parent), child, in)
		},
		"the other brought back": func(l *lifeRig, _ queue.Runner, parent, _ string, _ func(*queue.Spec)) { l.archive(parent, false) },
		"a new session, no turn": func(l *lifeRig, _ queue.Runner, parent, _ string, _ func(*queue.Spec)) {
			l.session(ids.WorkspaceID(parent))
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := newLifeRig(t)
			r, parent, child, in := scratchPair(l)
			l.archive(parent, true)
			j, a := l.take(r)
			l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
			l.archive(child, true)
			open(l, r, parent, child, in)
			j, a = l.take(r)
			if d := j.Spec.Remove; d == nil || d.Session != child || d.Shared != (name != "nothing") {
				t.Fatalf("the removal is %+v", d)
			}
			l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
		})
	}
}

// A session archived before its first turn started is on no machine yet. Its
// removal waits behind that turn and goes to the machine that ran it, also when
// another refused it first. With the turn stopped, it ends on any.
func TestArchiveBeforeTheFirstTurnStarts(t *testing.T) {
	for _, tc := range []string{"runs", "refused, then runs", "stopped"} {
		t.Run(tc, func(t *testing.T) {
			l := newLifeRig(t)
			one, _, _, _ := scratchPair(l)
			two, _, _, _ := scratchPair(l)
			s := queue.NewID("s_")
			l.append(event.Event{ID: "sc_" + s, Kind: event.SessionCreated, Session: s, Workspace: s})
			in := func(sp *queue.Spec) {
				sp.FolderRef, sp.Machine, sp.Isolate, sp.Scratch = "", "", false, ids.SessionID(s)
			}
			first := l.turn(one, ids.WorkspaceID(s), s, in)
			if tc == "refused, then runs" {
				l.turn(one, ids.WorkspaceID(s), s, in)
			}
			l.archive(s, true)
			if n := len(l.removals()); n != 1 {
				t.Fatalf("%d removals queued, want 1", n)
			}
			switch tc {
			case "refused, then runs":
				j, a := l.take(one)
				if _, err := l.q.End(one.ID, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: []byte(`{"refused":"no program"}`)}); err != nil || j.ID != first.ID {
					t.Fatalf("the refusal of %s: %v", j.ID, err)
				}
				fallthrough
			case "runs":
				j, a := l.take(two)
				if j.Kind != queue.KindTurn {
					t.Fatalf("took %s before the turn", j.Kind)
				}
				l.end(two, j, a, queue.Result{})
				if j, _ := l.take(one); j.ID != "" {
					t.Fatalf("the other machine took %s", j.Kind)
				}
			case "stopped":
				if _, err := l.q.Cancel(queue.DefaultTeam, first.ID); err != nil {
					t.Fatal(err)
				}
			}
			j, a := l.take(two)
			if d := j.Spec.Remove; d == nil || d.Session != s || string(d.Scratch) != s || d.Shared || j.Spec.Machine != two.MachineID() {
				t.Fatalf("took %s %+v on %q, want the removal on the machine that ran it", j.Kind, d, j.Spec.Machine)
			}
			l.end(two, j, a, queue.Result{Removed: &queue.RemovedFiles{Scratch: true}})
			if got := l.events(event.FilesRemoved); len(got) != 1 || got[0].Machine != two.MachineID() {
				t.Errorf("files.removed: %+v", got)
			}
		})
	}
}

// A removal queued before the first turn started knows its machine once that turn
// did: with the machine removed from AgentBus, the record says what stays there,
// and nothing waits for it.
func TestAWaitingRemovalOnARemovedMachine(t *testing.T) {
	l := newLifeRig(t)
	r, _, _, _ := scratchPair(l)
	s := queue.NewID("s_")
	l.append(event.Event{ID: "sc_" + s, Kind: event.SessionCreated, Session: s, Workspace: s})
	l.turn(r, ids.WorkspaceID(s), s, func(sp *queue.Spec) {
		sp.FolderRef, sp.Machine, sp.Isolate, sp.Scratch = "", "", false, ids.SessionID(s)
	})
	l.archive(s, true)
	j, a := l.take(r)
	l.end(r, j, a, queue.Result{})
	l.pass(2 * queue.RunnerFresh) // only a machine that is offline is removed
	if err := l.q.RemoveRunner(queue.DefaultTeam, r.MachineID()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := CloseLostRemovals(l.q, l.st); err != nil {
		t.Fatal(err)
	}
	if got := l.events(event.FilesRemoved); len(got) != 1 || got[0].Machine != r.MachineID() || got[0].Removed.Error != queue.MachineRemovedWhy {
		t.Errorf("files.removed: %+v", got)
	}
}

// A removal follows its scratch while it waits, and is held to no machine of its
// own: not one that only refused the first turn, though it is removed from
// AgentBus since, nor one that took the removal and was lost with it.
func TestAWaitingRemovalIsHeldToNoMachine(t *testing.T) {
	queued := func(t *testing.T, turns int, before ...func(l *lifeRig, one queue.Runner)) (l *lifeRig, one, two queue.Runner, s string, first queue.Job) {
		l = newLifeRig(t)
		one, _, _, _ = scratchPair(l)
		two, _, _, _ = scratchPair(l)
		s = queue.NewID("s_")
		l.append(event.Event{ID: "sc_" + s, Kind: event.SessionCreated, Session: s, Workspace: s})
		for i := range turns {
			j := l.turn(one, ids.WorkspaceID(s), s, func(sp *queue.Spec) {
				sp.FolderRef, sp.Machine, sp.Isolate, sp.Scratch = "", "", false, ids.SessionID(s)
			})
			if i == 0 {
				first = j
			}
		}
		for _, f := range before {
			f(l, one)
		}
		l.archive(s, true)
		return
	}
	goes := func(t *testing.T, l *lifeRig, r queue.Runner, s string) {
		t.Helper()
		j, a := l.take(r)
		if d := j.Spec.Remove; d == nil || string(d.Scratch) != s || j.Spec.Machine != r.MachineID() {
			t.Fatalf("took %s %+v on %q, want the removal", j.Kind, d, j.Spec.Machine)
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Scratch: true}})
		if got := l.events(event.FilesRemoved); len(got) != 1 || got[0].Machine != r.MachineID() || got[0].Removed.Error != "" {
			t.Errorf("files.removed: %+v", got)
		}
	}
	refuse := func(t *testing.T, l *lifeRig, r queue.Runner, a queue.Attempt) {
		t.Helper()
		if _, err := l.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Failed, Reason: queue.ReasonSetup, Result: []byte(`{"refused":"no program"}`)}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("archived as the first turn is refused", func(t *testing.T) {
		var a queue.Attempt
		l, one, two, s, _ := queued(t, 1, func(l *lifeRig, one queue.Runner) { _, a = l.take(one) })
		refuse(t, l, one, a)
		goes(t, l, two, s)
	})
	t.Run("the refusing machine is removed", func(t *testing.T) {
		l, one, two, s, _ := queued(t, 2)
		_, a := l.take(one)
		refuse(t, l, one, a)
		l.pass(2 * queue.RunnerFresh)
		if err := l.q.RemoveRunner(queue.DefaultTeam, one.MachineID()); err != nil {
			t.Fatal(err)
		}
		if _, err := l.q.Sweep(); err != nil {
			t.Fatal(err)
		}
		j, a := l.take(two)
		if j.Kind != queue.KindTurn {
			t.Fatalf("took %s, want the second turn", j.Kind)
		}
		l.end(two, j, a, queue.Result{})
		goes(t, l, two, s)
	})
	t.Run("the taking machine is lost", func(t *testing.T) {
		l, one, two, s, first := queued(t, 1)
		if _, err := l.q.Cancel(queue.DefaultTeam, first.ID); err != nil {
			t.Fatal(err)
		}
		if j, _ := l.take(one); j.Kind != queue.KindRemove {
			t.Fatalf("took %q, want the removal", j.Kind)
		}
		l.pass(time.Hour)
		if _, err := l.q.Sweep(); err != nil {
			t.Fatal(err)
		}
		goes(t, l, two, s)
	})
}
