package jobs

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
	"github.com/staysup/agentbus/store"
)

// lifeRig is control's record, queue, settings and agents on one test clock,
// with the lifecycle over them.
type lifeRig struct {
	t     *testing.T
	st    *store.Store
	q     *queue.Queue
	db    *settings.DB
	saved *agents.Store
	life  *Lifecycle
	now   atomic.Int64
	seq   int
}

func newLifeRig(t *testing.T) *lifeRig {
	t.Helper()
	l := &lifeRig{t: t}
	l.now.Store(time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC).UnixNano())
	var err error
	if l.st, err = store.Open(filepath.Join(t.TempDir(), "events.db")); err != nil {
		t.Fatal(err)
	}
	if l.q, err = openQueue(filepath.Join(t.TempDir(), "jobs.db"), l.clock, "own_0123456789abcdef"); err != nil {
		t.Fatal(err)
	}
	if l.db, err = settings.OpenDB(filepath.Join(t.TempDir(), settings.DBFile), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.q.Close(); l.db.Close(); l.st.Close() })
	l.db.SetSink(func(c settings.Change) error {
		_, err := l.st.AppendOnce(event.Event{ID: c.ID, Kind: event.SettingsChanged, Time: c.Time, Setting: c.Setting, Keys: c.Keys})
		return err
	}, t.Logf)
	if l.saved, err = agents.Open(l.q, event.Owner{Kind: event.OwnerPerson, ID: "o_test"}, l.clock); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{Queue: l.q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Record: l.st, Settings: l.db, Agents: l.saved}); err != nil {
		t.Fatal(err)
	}
	l.life = &Lifecycle{Queue: l.q, Record: l.st, Logf: t.Logf}
	return l
}

func (l *lifeRig) clock() time.Time     { return time.Unix(0, l.now.Load()).UTC() }
func (l *lifeRig) pass(d time.Duration) { l.now.Add(int64(d)) }

func (l *lifeRig) append(e event.Event) event.Event {
	l.t.Helper()
	l.seq++
	if e.ID == "" {
		e.ID = queue.NewID("evt_")
	}
	e.Time = l.clock()
	out, _, err := l.st.Append(e)
	if err != nil {
		l.t.Fatal(err)
	}
	return out
}

// catchUp writes what the queue owes the record, then queues what the record's
// decisions remove, as control's tick does.
func (l *lifeRig) catchUp() {
	l.t.Helper()
	if _, err := RecordDue(l.q, l.st, nil); err != nil {
		l.t.Fatal(err)
	}
	if err := l.life.CatchUp(); err != nil {
		l.t.Fatal(err)
	}
}

// machine is a runner of a machine of its own.
func (l *lifeRig) machine() queue.Runner {
	l.t.Helper()
	r, err := l.q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken(queue.NewID("tok_")),
		&queue.Capabilities{Wall: &queue.WallReport{Engine: "srt", Levels: []string{queue.WallCopy}, InPlace: true}, Machine: queue.NewID("con_")})
	if err != nil {
		l.t.Fatal(err)
	}
	return r
}

const lifeRef = "fld_0123456789abcdef"

// workspace makes a workspace of a folder on r's machine; session one in ws.
func (l *lifeRig) workspace(r queue.Runner) ids.WorkspaceID {
	no := false
	ws := queue.NewID("ws_")
	l.append(event.Event{ID: "wc_" + ws, Kind: event.WorkspaceCreated, Workspace: ws, Sandbox: &no, FolderRef: lifeRef, Machine: r.MachineID()})
	return ids.WorkspaceID(ws)
}

func (l *lifeRig) session(ws ids.WorkspaceID) string {
	s := queue.NewID("s_")
	l.append(event.Event{ID: "sc_" + s, Kind: event.SessionCreated, Session: s, Workspace: string(ws)})
	return s
}

// turn queues a turn of session in ws on r's machine.
func (l *lifeRig) turn(r queue.Runner, ws ids.WorkspaceID, session string, more ...func(*queue.Spec)) queue.Job {
	l.t.Helper()
	sp := queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: lifeRef, Machine: r.MachineID(), Workspace: ws, Session: ids.SessionID(session), Prompt: "hi"}
	for _, f := range more {
		f(&sp)
	}
	j, _, err := l.q.Create(queue.DefaultTeam, queue.KindTurn, "", sp, queue.Links{})
	if err != nil {
		l.t.Fatal(err)
	}
	return j
}

// take is r's next job, started; its kind is "" when there is none.
func (l *lifeRig) take(r queue.Runner) (queue.Job, queue.Attempt) {
	l.t.Helper()
	j, a, ok, err := l.q.Take(r.ID, time.Minute, queue.LaneInteractive)
	if err != nil {
		l.t.Fatal(err)
	}
	if ok {
		if _, _, err := l.q.Start(r.ID, a.ID, a.Number, time.Minute); err != nil {
			l.t.Fatal(err)
		}
	}
	return j, a
}

// end ends j as its runner would, with its events in the record.
func (l *lifeRig) end(r queue.Runner, j queue.Job, a queue.Attempt, res queue.Result) {
	l.t.Helper()
	f := queue.Finish{Status: queue.Finished}
	if j.Kind == queue.KindTurn {
		l.append(event.Event{Kind: event.TurnStarted, Session: j.Session, Turn: j.Turn, Workspace: string(j.Spec.Workspace)})
		f.Session, f.Workspace = j.Session, &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: lifeRef}
	}
	b, _ := json.Marshal(res)
	f.Result = b
	if _, err := EndAs(l.st, l.q, r.ID, a.ID, a.Number, j, f); err != nil {
		l.t.Fatal(err)
	}
}

// ran queues, takes and ends one turn.
func (l *lifeRig) ran(r queue.Runner, ws ids.WorkspaceID, session string, more ...func(*queue.Spec)) {
	l.t.Helper()
	want := l.turn(r, ws, session, more...)
	j, a := l.take(r)
	if j.ID != want.ID {
		l.t.Fatalf("took %s %s, want the turn %s", j.Kind, j.ID, want.ID)
	}
	l.end(r, j, a, queue.Result{})
}

// archive archives session as the API does, or brings it back.
func (l *lifeRig) archive(session string, on bool) event.Event {
	l.t.Helper()
	var out event.Event
	if err := l.life.Change(func() (err error) {
		out, _, err = l.st.SetArchived(event.Event{ID: queue.NewID("evt_"), Time: l.clock(), Session: session, Archived: on, ArchiveWhy: event.ArchivePerson})
		return err
	}); err != nil {
		l.t.Fatal(err)
	}
	return out
}

func (l *lifeRig) isArchived(session string) bool {
	l.t.Helper()
	m, err := l.st.ArchiveOf(session)
	if err != nil {
		l.t.Fatal(err)
	}
	return m.Archived
}

// removals are the remove jobs queued so far, oldest first.
func (l *lifeRig) removals() []queue.Job {
	l.t.Helper()
	all, err := l.q.List(queue.DefaultTeam, queue.Filter{}, 1000)
	if err != nil {
		l.t.Fatal(err)
	}
	var out []queue.Job
	for i := len(all) - 1; i >= 0; i-- {
		if all[i].Kind == queue.KindRemove {
			out = append(out, all[i])
		}
	}
	return out
}

func (l *lifeRig) events(kind event.Kind) []event.Event {
	l.t.Helper()
	recs, err := l.st.After(0, store.Filter{}, 1000)
	if err != nil {
		l.t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		var e event.Event
		if r.Kind == kind && json.Unmarshal(r.Data, &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// An archive queues one removal, which its machine takes after every turn made
// before the archive, the running one and the queued one. A turn sent after it
// brings the session back and waits behind the removal. The record names what
// went, by which archive.
func TestArchiveRemovesBetweenTheTurnsAroundIt(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws := l.workspace(r)
	s := l.session(ws)
	l.ran(r, ws, s)
	running, a := func() (queue.Job, queue.Attempt) { l.turn(r, ws, s); return l.take(r) }()
	queued := l.turn(r, ws, s)

	arch := l.archive(s, true)
	if j, _ := l.take(r); j.ID != "" {
		t.Fatalf("took %s while a turn of the session runs", j.Kind)
	}
	after := l.turn(r, ws, s)
	if l.isArchived(s) {
		t.Error("a turn sent to an archived session did not bring it back")
	}
	if after.Spec.RecordSeq <= arch.Seq || queued.Spec.RecordSeq >= arch.Seq {
		t.Errorf("places in the record: queued %d, archive %d, after %d", queued.Spec.RecordSeq, arch.Seq, after.Spec.RecordSeq)
	}
	l.end(r, running, a, queue.Result{})
	j, a := l.take(r)
	if j.ID != queued.ID {
		t.Fatalf("took %s, want the turn queued before the archive", j.Kind)
	}
	l.end(r, j, a, queue.Result{})

	j, a = l.take(r)
	d := j.Spec.Remove
	if j.Kind != queue.KindRemove || d == nil || d.Event != arch.ID || d.Seq != arch.Seq || d.Session != s || d.Copy || d.Shared || d.Why != event.ArchivePerson {
		t.Fatalf("took %s %+v, want the removal of %s", j.Kind, d, arch.ID)
	}
	if k, _ := l.take(r); k.ID != "" {
		t.Fatalf("took %s beside the removal", k.Kind)
	}
	l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true, HomeBytes: 10}})
	got := l.events(event.FilesRemoved)
	if len(got) != 1 {
		t.Fatalf("%d files.removed, want 1", len(got))
	}
	e := got[0]
	if m := e.Removed; e.Machine != r.MachineID() || e.Session != s || e.Workspace != string(ws) || m == nil || *m != (event.Removed{Why: event.ArchivePerson, Event: arch.ID, Home: true, HomeBytes: 10}) {
		t.Errorf("files.removed %+v %+v", e, e.Removed)
	}
	if c := l.events(event.WorkspaceClosed); len(c) != 0 {
		t.Errorf("workspace.closed: %+v, want none", c)
	}
	if j, _ = l.take(r); j.ID != after.ID {
		t.Fatalf("took %s, want the later turn", j.Kind)
	}
	if n := len(l.removals()); n != 1 {
		t.Errorf("%d removals, want 1", n)
	}
}

// No session is archived by itself, however long it is idle: only a person
// archives one.
func TestIdleSessionIsNeverArchived(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws := l.workspace(r)
	s := l.session(ws)
	l.ran(r, ws, s)
	for range 3 {
		l.life.Tick()
		l.pass(365 * 24 * time.Hour)
	}
	l.life.Tick()
	if l.isArchived(s) || len(l.removals()) != 0 {
		t.Fatalf("three years idle: archived %v, %d removals", l.isArchived(s), len(l.removals()))
	}
}

// Removing an agent queues its home's removal on every machine a turn of it
// ran on in that home, each once its own turns end, and on no other.
func TestAgentRemovalGoesToEachMachine(t *testing.T) {
	l := newLifeRig(t)
	ag, err := l.saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: "Own", Harness: "claude", Access: agents.Subscription, Home: agents.HomeAgent})
	if err != nil {
		t.Fatal(err)
	}
	in := func(sp *queue.Spec) {
		sp.AgentID, sp.AgentHome, sp.AgentMode = ag.ID, queue.HomeAgent, settings.ModeDirect
	}
	a, b, c := l.machine(), l.machine(), l.machine()
	wa, wb, wc := l.workspace(a), l.workspace(b), l.workspace(c)
	l.ran(a, wa, l.session(wa), in)
	l.ran(b, wb, l.session(wb), in)
	l.ran(c, wc, l.session(wc))
	l.turn(b, wb, l.session(wb), in)
	run, at := l.take(b)
	if err := l.saved.Remove(ag.ID); err != nil {
		t.Fatal(err)
	}
	l.catchUp()
	if rm := l.removals(); len(rm) != 2 {
		t.Fatalf("%d removals, want one for each of two machines", len(rm))
	}
	for _, r := range []queue.Runner{a, b, c} {
		if j, _ := l.take(r); j.ID != "" {
			t.Fatalf("took %s while a turn of the agent runs", j.Kind)
		}
	}
	l.end(b, run, at, queue.Result{})
	for _, r := range []queue.Runner{a, b} {
		j, at := l.take(r)
		if d := j.Spec.Remove; d == nil || d.Agent != ag.ID || d.Session != "" || d.Why != event.RemovedAgentRemoved {
			t.Fatalf("took %s %+v, want the agent's home", j.Kind, d)
		}
		l.end(r, j, at, queue.Result{Removed: &queue.RemovedFiles{Home: true, HomeBytes: 5}})
	}
	if j, _ := l.take(c); j.ID != "" {
		t.Errorf("a machine the agent never ran on took %s", j.Kind)
	}
	got := l.events(event.FilesRemoved)
	if len(got) != 2 || got[0].Session != "" || got[0].Removed.Agent != ag.ID || got[0].Machine == got[1].Machine {
		t.Errorf("files.removed: %+v", got)
	}
}

// Removing an agent that works in the person's home takes its cache: a removal
// that names its key goes to each machine a turn in the box acted with that
// key on, a command the agent handed over too, and to no machine where it ran
// with no box, which gave it no cache.
func TestAgentRemovalTakesItsCache(t *testing.T) {
	l := newLifeRig(t)
	ag, err := l.saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: "Cached", Harness: "claude", Access: agents.Subscription})
	if err != nil {
		t.Fatal(err)
	}
	in := func(sp *queue.Spec) { sp.AgentID, sp.AgentMode, sp.AgentBox = ag.ID, settings.ModeDirect, "" }
	boxed, command, bare, never := l.machine(), l.machine(), l.machine(), l.machine()
	ws := l.workspace(boxed)
	asker := l.turn(boxed, ws, l.session(ws), in)
	j, at := l.take(boxed)
	wc := l.workspace(command)
	made, _, err := l.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "shell", AgentID: "shell", FolderRef: lifeRef, Machine: command.MachineID(),
		Workspace: wc, Session: ids.SessionID(l.session(wc)), Prompt: "true"}, queue.Links{Chain: &queue.Chain{Root: asker.Session, Depth: 1, By: asker.Turn, BySession: asker.Session}})
	if err != nil {
		t.Fatal(err)
	}
	l.end(boxed, j, at, queue.Result{})
	// A command an agent's turn handed over is delegated work, which takes a
	// place of its machine's.
	places := 1
	if _, err := l.q.SetTurnsAtOnce(queue.DefaultTeam, command.MachineID(), &places); err != nil {
		t.Fatal(err)
	}
	if j, at, _, err = l.q.Take(command.ID, time.Minute, queue.LaneDelegated); err != nil || j.ID != made.ID {
		t.Fatalf("took %q (%v), want the command", j.ID, err)
	}
	if _, _, err := l.q.Start(command.ID, at.ID, at.Number, time.Minute); err != nil {
		t.Fatal(err)
	}
	l.end(command, j, at, queue.Result{})
	bs := queue.NewID("s_")
	l.append(event.Event{ID: "sc_" + bs, Kind: event.SessionCreated, Session: bs})
	l.ran(bare, l.workspace(bare), bs, in, func(sp *queue.Spec) { sp.AgentBox = "none" })
	wn := l.workspace(never)
	l.ran(never, wn, l.session(wn))
	if err := l.saved.Remove(ag.ID); err != nil {
		t.Fatal(err)
	}
	l.catchUp()
	got := map[string]string{}
	for _, j := range l.removals() {
		if j.Spec.Remove.Agent != ag.ID {
			t.Errorf("a removal of %q", j.Spec.Remove.Agent)
		}
		got[j.Spec.Machine] = j.Spec.Remove.Key
	}
	if key := made.Spec.AgentKey; key == "" || len(got) != 2 || got[boxed.MachineID()] != key || got[command.MachineID()] != key {
		t.Errorf("removals by machine %v, want %s and %s with the key %q", got, boxed.MachineID(), command.MachineID(), key)
	}
}

// The end of an agent's key ends its home as the agent's removal does: a
// revoke of a key above two agents' keys takes both homes, each once, and
// leaves the home of an agent beside them. An agent that is only below the
// revoked key is not removed.
func TestARevokedKeyTakesTheHomesBelowIt(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	k, err := l.q.CreateKey(queue.DefaultTeam, "maker", policy.Spec{}, nil, "h-maker", l.clock())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(as agents.Editor, name string) ids.AgentID {
		ag, err := as.Create(agents.Fields{Mode: settings.ModeDirect, Name: name, Harness: "claude", Access: agents.Subscription, Home: agents.HomeAgent})
		if err != nil {
			t.Fatal(err)
		}
		ws := l.workspace(r)
		l.ran(r, ws, l.session(ws), func(sp *queue.Spec) {
			sp.AgentID, sp.AgentHome, sp.AgentMode = ag.ID, queue.HomeAgent, settings.ModeDirect
		})
		return ag.ID
	}
	one, two := mk(l.saved.As(queue.PersonBy(queue.Cause{}, k.ID, "", ""), nil), "One"), mk(l.saved.As(queue.PersonBy(queue.Cause{}, k.ID, "", ""), nil), "Two")
	beside := mk(l.saved.As(nil, nil), "Beside")
	if _, err := l.q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	l.catchUp()
	l.catchUp()
	got := map[ids.AgentID]int{}
	for _, j := range l.removals() {
		if j.Spec.Remove.Why != event.RemovedKeyRevoked {
			t.Errorf("why %q, want %q", j.Spec.Remove.Why, event.RemovedKeyRevoked)
		}
		got[j.Spec.Remove.Agent]++
	}
	if len(got) != 2 || got[one] != 1 || got[two] != 1 || got[beside] != 0 {
		t.Errorf("homes to remove: %v, want %s and %s once each", got, one, two)
	}
	for _, id := range []ids.AgentID{one, two, beside} {
		if _, err := l.saved.Get(id); err != nil {
			t.Errorf("%s: %v, want it still saved", id, err)
		}
	}
}

// A machine that goes away in the middle of a removal gets it again: the job
// is never lost with its lease, however long the machine is off.
func TestRemovalWaitsForItsMachine(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws := l.workspace(r)
	s := l.session(ws)
	l.ran(r, ws, s)
	l.archive(s, true)
	first, a := l.take(r)
	l.pass(40 * 24 * time.Hour)
	if _, err := l.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	again, b := l.take(r)
	if again.ID != first.ID || b.ID == a.ID {
		t.Fatalf("took %q after the machine came back, want the removal %q again", again.ID, first.ID)
	}
	// What the first attempt sends now changes nothing.
	if _, err := l.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished}); err == nil {
		t.Error("the lost attempt's finish was taken")
	}
	l.end(r, again, b, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
	if n := len(l.events(event.FilesRemoved)); n != 1 {
		t.Errorf("%d files.removed, want 1", n)
	}
}

// Control stopped after it wrote an archive and before it queued the removal:
// the next pass queues it, once; so does a turn that brings the session back
// first. An archive from before archives removed anything removes nothing.
func TestArchiveWithNoJobIsCaughtUp(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	one, two, three := l.workspace(r), l.workspace(r), l.workspace(r)
	s1, s2, s3 := l.session(one), l.session(two), l.session(three)
	for ws, s := range map[ids.WorkspaceID]string{one: s1, two: s2, three: s3} {
		l.ran(r, ws, s)
	}
	l.append(event.Event{Kind: event.SessionArchived, Session: s3, Archived: true})
	l.append(event.Event{Kind: event.SessionArchived, Session: s1, Archived: true, ArchiveWhy: event.ArchivePerson})
	for range 2 {
		if err := l.life.CatchUp(); err != nil {
			t.Fatal(err)
		}
	}
	if rm := l.removals(); len(rm) != 1 || rm[0].Spec.Remove.Session != s1 {
		t.Fatalf("caught up %d removals, want the one of %s", len(rm), s1)
	}
	l.append(event.Event{Kind: event.SessionArchived, Session: s2, Archived: true, ArchiveWhy: event.ArchivePerson})
	after := l.turn(r, two, s2)
	var order []string
	for {
		j, a := l.take(r)
		if j.ID == "" {
			break
		}
		if j.Spec.Workspace == two {
			order = append(order, j.Kind)
		}
		l.end(r, j, a, queue.Result{})
	}
	if strings.Join(order, " ") != "remove turn" {
		t.Errorf("the archived session's work ran as %v, want its removal and then turn %s", order, after.ID)
	}
}

// A machine taken off control is never waited for: the record says nothing
// could be removed there.
func TestRemovalOnARemovedMachine(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	before, after := l.workspace(r), l.workspace(r)
	s1, s2 := l.session(before), l.session(after)
	l.ran(r, before, s1)
	l.ran(r, after, s2)
	l.archive(s1, true) // queued, and then its machine goes
	l.pass(time.Hour)   // off for long enough to be removed
	if err := l.q.RemoveRunner(queue.DefaultTeam, r.MachineID()); err != nil {
		t.Fatal(err)
	}
	if _, err := l.q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if _, err := CloseLostRemovals(l.q, l.st); err != nil {
		t.Fatal(err)
	}
	l.archive(s2, true)
	got := l.events(event.FilesRemoved)
	if len(got) != 2 {
		t.Fatalf("%d files.removed, want one for each session", len(got))
	}
	for _, e := range got {
		if e.Removed.Home || e.Removed.Copy || e.Removed.Error != queue.MachineRemovedWhy || e.Machine != r.MachineID() {
			t.Errorf("files.removed %+v, want why nothing went", e.Removed)
		}
	}
}

// Only the end of an agent's key removes its home: an edit of the agent does
// not, nor the end of a key that is above no agent's. An agent made and removed
// before the record is read gives one removal, which cites the key's end. An
// archive that is the record's very first event is not passed over.
func TestOnlyTheKeysEndRemovesAnAgentsHome(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	first := l.append(event.Event{Kind: event.SessionArchived, Session: "s_none", Archived: true, ArchiveWhy: event.ArchivePerson})
	if first.Seq != 1 {
		t.Fatalf("the archive is event %d, want the record's first", first.Seq)
	}
	mk := func(name string) agents.Agent {
		ag, err := l.saved.Create(agents.Fields{Mode: settings.ModeDirect, Name: name, Harness: "claude", Access: agents.Subscription, Home: agents.HomeAgent})
		if err != nil {
			t.Fatal(err)
		}
		ws := l.workspace(r)
		l.ran(r, ws, l.session(ws), func(sp *queue.Spec) {
			sp.AgentID, sp.AgentHome, sp.AgentMode = ag.ID, queue.HomeAgent, settings.ModeDirect
		})
		return ag
	}
	kept, gone := mk("Kept"), mk("Short")
	if _, err := l.saved.Update(kept.ID, agents.Fields{Name: "Kept two", Harness: "claude", Access: agents.Subscription}); err != nil {
		t.Fatal(err)
	}
	k, err := l.q.CreateKey(queue.DefaultTeam, "script", policy.Spec{}, nil, "h-script", l.clock())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.q.RevokeKey(queue.DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	if err := l.saved.Remove(gone.ID); err != nil {
		t.Fatal(err)
	}
	l.catchUp()
	rm := l.removals()
	if len(rm) != 1 || rm[0].Spec.Remove.Agent != gone.ID {
		t.Fatalf("%d removals %+v, want the one of %s", len(rm), rm, gone.ID)
	}
	cited := false
	for _, e := range l.events(event.KeyRevoked) {
		cited = cited || e.ID == rm[0].Spec.Remove.Event && e.KeyID == gone.KeyID && e.AgentID == gone.ID
	}
	if !cited {
		t.Errorf("the removal cites %s, want the end of the agent's key", rm[0].Spec.Remove.Event)
	}
	if at, err := l.st.Cursor(lifecycleCursor(event.SessionArchived)); err != nil || at != 1 {
		t.Errorf("the archives are read to %d (%v), want 1", at, err)
	}
}

// A session archived while its first turn waits for its folder's check is
// removed once that turn ran (Agy review, P3): the waiting turn says where.
func TestArchiveWhileTheFolderIsChecked(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	ws := ids.WorkspaceID(queue.NewID("ws_"))
	s := l.session(ws) // the record has the session, and no workspace.created yet
	first := l.turn(r, ws, s)
	l.archive(s, true)
	j, a := l.take(r)
	if j.ID != first.ID {
		t.Fatalf("took %s %s, want the first turn", j.Kind, j.ID)
	}
	l.end(r, j, a, queue.Result{})
	if j, _ = l.take(r); j.Kind != queue.KindRemove || j.Spec.Remove.Session != s || j.Spec.Remove.Workspace != ws {
		t.Fatalf("took %q %+v after it, want the removal of its home", j.Kind, j.Spec.Remove)
	}
}

// An archive leaves the copy a session of an older release worked in: its removal
// asks for no copy, on that session's machine, and the workspace is not closed in
// the record. So it is with one an older
// control had queued, which names the copy: files.removed says that it stays.
func TestArchiveLeavesTheCopy(t *testing.T) {
	l := newLifeRig(t)
	r := l.machine()
	yes := true
	ws := queue.NewID("ws_")
	l.append(event.Event{ID: "wc_" + ws, Kind: event.WorkspaceCreated, Workspace: ws, Sandbox: &yes, FolderRef: lifeRef, Machine: r.MachineID()})
	s := l.session(ids.WorkspaceID(ws))
	l.archive(s, true)
	j, a := l.take(r)
	if d := j.Spec.Remove; d == nil || d.Session != s || d.Copy || d.Shared || string(d.Workspace) != ws {
		t.Fatalf("the archive removes %+v, want the session's home only", d)
	}
	l.end(r, j, a, queue.Result{Removed: &queue.RemovedFiles{Home: true}})
	if e := l.events(event.FilesRemoved); len(e) != 1 || !e[0].Removed.Home || e[0].Removed.Copy {
		t.Errorf("files.removed: %+v, want the home's", e)
	}
	if c := l.events(event.WorkspaceClosed); len(c) != 0 {
		t.Errorf("the workspace reads closed: %+v", c)
	}

	old := queue.Job{ID: "job_old", Kind: queue.KindRemove, State: queue.Finished, Spec: queue.Spec{Machine: r.MachineID(),
		Remove: &queue.Removal{Event: "evt_old", Session: s, Workspace: ids.WorkspaceID(ws), Copy: true}}}
	if e, ok := RemovedOf(old, queue.Result{Removed: &queue.RemovedFiles{Home: true}}, l.clock()); !ok || e.Removed.Copy || e.Removed.Kept != copyStaysWhy {
		t.Errorf("files.removed of a removal that names the copy: %+v", e.Removed)
	}
}
