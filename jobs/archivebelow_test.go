package jobs

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
)

// An archive takes the sessions below the one it names (store.SetArchived).
// These are its files and its turns.

// below makes a session that opener's turn opened, working in ws.
func (l *lifeRig) below(ws ids.WorkspaceID, opener string) string {
	s := queue.NewID("s_")
	l.append(event.Event{ID: "sc_" + s, Kind: event.SessionCreated, Session: s, Workspace: string(ws),
		Origin: &event.Origin{Kind: event.OriginAsked, Session: opener, Turn: "t_of_" + opener}})
	return s
}

// The scratch two sessions share goes when they are archived together.
func TestArchiveTogetherTakesTheScratch(t *testing.T) {
	l := newLifeRig(t)
	r, parent, _, in := scratchPair(l)
	child := l.below(ids.WorkspaceID(parent), parent)
	l.ran(r, ids.WorkspaceID(parent), child, in)
	for _, e := range l.events(event.SessionCreated) {
		if e.Session != parent && e.Session != child {
			l.archive(e.Session, true) // scratchPair's own second session, which nobody asked for
			j, a := l.take(r)
			l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
		}
	}
	l.archive(parent, true)
	for range 2 {
		j, a := l.take(r)
		if d := j.Spec.Remove; d == nil || string(d.Scratch) != parent || d.Shared {
			t.Fatalf("took %s %+v, want the scratch to go", j.Kind, d)
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Scratch: true}})
	}
}

// A session below whose first turn is still queued is archived too: that turn
// runs, and then its files go.
func TestArchiveTakesAChildThatHasNotRun(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws, own := l.workspace(r), l.workspace(r)
	parent := l.session(ws)
	l.ran(r, ws, parent)
	child := l.below(own, parent)
	first := l.turn(r, own, child)
	l.archive(parent, true)
	if !l.isArchived(child) {
		t.Fatal("the child whose first turn waits is open")
	}
	var order []string
	for {
		j, a := l.take(r)
		if j.ID == "" {
			break
		}
		if j.ID == first.ID {
			order = append(order, "turn")
		} else if d := j.Spec.Remove; d != nil && d.Session == child {
			order = append(order, "remove")
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{}})
	}
	if strings.Join(order, " ") != "turn remove" {
		t.Errorf("the child's work ran as %v, want its turn and then its removal", order)
	}
	if !l.isArchived(child) {
		t.Error("its first turn brought it back")
	}
}

// The same for a scratch: a turn that waits in it runs before it goes, though its
// session was archived meanwhile.
func TestAScratchStaysForATurnThatWaits(t *testing.T) {
	l := newLifeRig(t)
	r, parent, child, in := scratchPair(l)
	scratch := ids.WorkspaceID(parent)
	l.turn(r, scratch, child, in)
	running, a := l.take(r)
	l.archive(parent, true)
	late := l.below(scratch, child)
	waits := l.turn(r, scratch, late, in)
	l.archive(late, true)
	l.archive(child, true)
	l.end(r, running, a, queue.Result{})
	ran, went := false, 0
	for {
		j, a := l.take(r)
		if j.ID == "" {
			break
		}
		if d := j.Spec.Remove; d == nil {
			ran = ran || j.ID == waits.ID
		} else if d.Shared == ran {
			t.Errorf("a removal with the waiting turn run %v: the scratch stays %v", ran, d.Shared)
		} else if !d.Shared {
			went++
		}
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Scratch: ran}})
	}
	if !ran || went == 0 {
		t.Errorf("the waiting turn ran %v, removals that took the scratch %d", ran, went)
	}
}

// A full disk holds the turns, and an archive's removal passes them to free the
// space. It ends the turn it passed, so that turn keeps no scratch: with
// nothing left to run there, the last removal takes it.
func TestAScratchIsNotKeptForATurnItsRemovalEnds(t *testing.T) {
	for _, held := range []string{"alone", "parent", "child"} {
		l := newLifeRig(t)
		r, parent, other, in := scratchPair(l)
		l.archive(other, true)
		j, a := l.take(r)
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
		scratch := ids.WorkspaceID(parent)
		on, removals := parent, 1
		if held != "alone" {
			child := l.below(scratch, parent)
			l.ran(r, scratch, child, in)
			if removals = 2; held == "child" {
				on = child
			}
		}
		waits := l.turn(r, scratch, on, in)
		full, caps := false, *r.Caps
		caps.Storage = &queue.StorageReport{State: queue.DiskFull, Taking: &full}
		if _, err := l.q.RunnerBeat(r.ID, queue.Beat{Generation: 1, Report: &caps}); err != nil {
			t.Fatal(err)
		}
		l.archive(parent, true)
		went := 0
		for range removals {
			j, a := l.take(r)
			d := j.Spec.Remove
			if d == nil {
				t.Fatalf("%s: took %s %s, want a removal", held, j.Kind, j.ID)
			}
			if !d.Shared {
				went++
			}
			l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Scratch: !d.Shared}})
		}
		if j, err := l.q.Get(queue.DefaultTeam, waits.ID); err != nil || j.State != queue.Failed {
			t.Errorf("%s: the turn that waited reads %q, %v", held, j.State, err)
		}
		if went == 0 {
			t.Errorf("%s: the scratch stays, with nothing left to use it", held)
		}
	}
}

// fire is the control loop's deliveries, over the record.
func (l *lifeRig) fire() {
	l.t.Helper()
	l.catchUp()
	if _, _, err := RecordTurnEnds(l.q, l.st, nil, l.clock().Add(time.Hour), 50); err != nil {
		l.t.Fatal(err)
	}
	read := func(kind string, after int64, limit int) ([]queue.RecordEvent, error) {
		evs, err := l.st.EventsOfKind(kind, after, limit)
		var out []queue.RecordEvent
		for _, e := range evs {
			out = append(out, queue.RecordEvent{ID: e.ID, Seq: e.Seq, Session: e.Session, Turn: e.Turn})
		}
		return out, err
	}
	for range 2 {
		if _, err := l.q.FireOns(queue.DefaultTeam, l.st.Ended, nil, nil, nil); err != nil {
			l.t.Fatal(err)
		}
		if _, err := l.q.FireWatchOns(queue.DefaultTeam, read, nil, nil, nil); err != nil {
			l.t.Fatal(err)
		}
	}
}

// results are the turns of session that carry a result.
func (l *lifeRig) results(session string) (n int) {
	l.t.Helper()
	all, err := l.q.List(queue.DefaultTeam, queue.Filter{Session: session}, 100)
	if err != nil {
		l.t.Fatal(err)
	}
	for _, j := range all {
		if j.Links.ResultOf != nil {
			n++
		}
	}
	return n
}

// A result never brings an archived session back, whatever delivers it: an
// asker's on, done or every, an on a key made, an on over one turn, or a
// command's end. It starts no turn, the record says why once, and a message
// still brings the session back, with nothing delivered late. The same result
// reaches a session that is open.
func TestAResultBringsNoArchivedSessionBack(t *testing.T) {
	for _, kind := range []string{"done", "every", "a key's on", "one turn", "command"} {
		for _, archived := range []bool{true, false} {
			t.Run(kind, func(t *testing.T) {
				l := newLifeRig(t)
				l.q.ReadReplyWith(func(string, string) (string, error) { return "the reply", nil })
				r := l.machine()
				ws, own := l.workspace(r), l.workspace(r)
				parent := l.session(ws)
				asker := l.turn(r, ws, parent)
				j, a := l.take(r)
				l.end(r, j, a, queue.Result{})
				child := l.below(own, parent)
				maker := queue.Maker{Session: parent, Turn: asker.Turn}
				report := queue.OnReportDone
				switch kind {
				case "every":
					report = queue.OnReportEvery
				case "a key's on":
					maker = queue.Maker{}
				}
				if kind != "one turn" {
					if _, err := l.q.RegisterWatchOn(queue.DefaultTeam, queue.OnTurnCompleted, queue.OnFilter{Session: child}, parent, report, "", maker, l.st.Last()); err != nil {
						t.Fatal(err)
					}
				}
				work := l.turn(r, own, child, func(sp *queue.Spec) {
					if kind == "command" {
						sp.Harness, sp.Prompt = "shell", "make gate"
					}
				})
				if kind == "one turn" {
					if _, err := l.q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, work.Turn, parent, "", maker); err != nil {
						t.Fatal(err)
					}
				}
				running, a := l.take(r)
				if running.ID != work.ID {
					t.Fatalf("took %s, want the child's turn", running.Kind)
				}
				if archived {
					l.archive(parent, true)
				}
				l.end(r, running, a, queue.Result{})
				l.fire()
				refused := l.events(event.DeliveryRefused)
				if !archived {
					if l.results(parent) != 1 || len(refused) != 0 {
						t.Fatalf("an open session heard %d results, %d refused", l.results(parent), len(refused))
					}
					return
				}
				if !l.isArchived(parent) || !l.isArchived(child) || l.results(parent) != 0 {
					t.Fatalf("after the result: parent archived %v, child %v, %d results", l.isArchived(parent), l.isArchived(child), l.results(parent))
				}
				if len(refused) != 1 || refused[0].Session != parent || !strings.Contains(refused[0].Error, "archived") || refused[0].Origin == nil || refused[0].Origin.Turn != work.Turn {
					t.Errorf("delivery.refused: %+v", refused)
				}
				l.turn(r, ws, parent)
				l.fire()
				if l.isArchived(parent) || !l.isArchived(child) || l.results(parent) != 0 {
					t.Errorf("after a message: parent archived %v, child %v, %d results", l.isArchived(parent), l.isArchived(child), l.results(parent))
				}
			})
		}
	}
}

// A turn of a session below that cannot reach its vendor is not gone on with
// once the session went with the one above it.
func TestNoRetryInASessionArchivedWithItsParent(t *testing.T) {
	for _, how := range []string{"open", "archived", "archived, no removal queued yet"} {
		archived := how != "open"
		l := newLifeRig(t)
		r := l.machine()
		ws, own := l.workspace(r), l.workspace(r)
		parent := l.session(ws)
		child := l.below(own, parent)
		l.turn(r, own, child)
		j, a := l.take(r)
		switch how {
		case "archived":
			l.archive(parent, true)
		case "archived, no removal queued yet":
			if _, _, err := l.st.SetArchived(event.Event{ID: "evt_now", Time: l.clock(), Session: parent, Archived: true, ArchiveWhy: event.ArchivePerson}); err != nil {
				t.Fatal(err)
			}
		}
		x := j.Turn + "-x"
		l.append(event.Event{Kind: event.TurnStarted, Session: child, Turn: j.Turn, Workspace: string(own)})
		l.append(event.Event{Kind: event.ModelRequested, Session: child, Turn: j.Turn, Exchange: x})
		l.append(event.Event{Kind: event.ModelResponded, Session: child, Turn: j.Turn, Exchange: x, Status: 502, Error: gateway.Unreached})
		b, _ := json.Marshal(queue.Result{})
		f := queue.Finish{Status: queue.Failed, Reason: queue.ReasonAgent, Session: child, Result: b,
			Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: lifeRef}}
		if _, _, err := l.q.Accept(r.ID, a.ID, a.Number, f); err != nil {
			t.Fatal(err)
		}
		got, err := endAccepted(l.st, l.q, queue.AcceptedFinish{Runner: r.ID, Attempt: a.ID, Number: a.Number, Job: j, Finish: f})
		if err != nil {
			t.Fatal(err)
		}
		want := queue.ReasonContinued
		if archived {
			want = queue.ReasonUnreachable
		}
		if got.Reason != want || l.isArchived(child) != archived {
			t.Errorf("%s: the turn ended %q, the child archived %v; want %q", how, got.Reason, l.isArchived(child), want)
		}
	}
}

// An ask opens its session and then sends its turn. An archive that falls between
// the two archives the new session, and the turn brings it back. Its home's
// removal still stands before that turn, as the archive was first.
func TestAnAskAcrossTheArchiveBringsItsSessionBack(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws := l.workspace(r)
	parent := l.session(ws)
	l.turn(r, ws, parent)
	running, a := l.take(r)
	late := l.below(ws, parent)
	l.archive(parent, true)
	if !l.isArchived(late) {
		t.Fatal("the session opened before the archive is open")
	}
	turn := l.turn(r, ws, late)
	if l.isArchived(late) {
		t.Fatal("the ask's turn did not bring its session back")
	}
	l.end(r, running, a, queue.Result{})
	removed := 0
	for {
		j, a := l.take(r)
		if j.Kind != queue.KindRemove {
			if j.ID != turn.ID {
				t.Errorf("took %s %s, want the ask's turn", j.Kind, j.ID)
			}
			break
		}
		removed++
		l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
	}
	if removed != 2 {
		t.Errorf("%d removals before the turn, want 2", removed)
	}
}
