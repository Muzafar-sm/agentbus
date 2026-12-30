package jobs

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

const dueSecret = "the words of the prompt"

// dueEvents are the record's turn.asked, turn.taken, on.registered and
// on.removed, in order. None names a session of its own or holds a prompt.
func dueEvents(t *testing.T, st *store.Store) []event.Event {
	t.Helper()
	recs, err := st.After(0, store.Filter{}, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var out []event.Event
	for _, r := range recs {
		var e event.Event
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		switch e.Kind {
		case event.TurnAsked, event.TurnTaken, event.OnRegistered, event.OnRemoved:
			if e.Session != "" || e.JobSession == "" || strings.Contains(string(r.Data), dueSecret) {
				t.Errorf("%s: session %q, job_session %q: %s", e.Kind, e.Session, e.JobSession, r.Data)
			}
			out = append(out, e)
		}
	}
	return out
}

// dueNames is each event as "kind id", with an on.removed's why.
func dueNames(evs []event.Event) []string {
	out := []string{}
	for _, e := range evs {
		switch {
		case e.Kind == event.TurnAsked || e.Kind == event.TurnTaken:
			out = append(out, string(e.Kind)+" "+e.Turn)
		case e.On == nil:
			out = append(out, string(e.Kind)+" with no on")
		case e.On.Reason != "":
			out = append(out, string(e.Kind)+" "+e.On.ID+" "+e.On.Reason)
		default:
			out = append(out, string(e.Kind)+" "+e.On.ID)
		}
	}
	return out
}

func dueTurn(t *testing.T, q *queue.Queue, key, session string) queue.Job {
	t.Helper()
	j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, key,
		queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: dueSecret, Session: ids.SessionID(session)}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func dueOn(t *testing.T, q *queue.Queue, key, over, to string) queue.On {
	t.Helper()
	o, err := q.RegisterWatchOn(queue.DefaultTeam, queue.OnTurnCompleted, queue.OnFilter{Session: over}, to, "", key, queue.Maker{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

// dueWork does one of everything the queue owes the record, each request
// sent twice, and answers what the record must then hold, in order.
func dueWork(t *testing.T, q *queue.Queue) []string {
	t.Helper()
	a := dueTurn(t, q, "k1", "s_a")
	dueTurn(t, q, "k1", "s_a")
	on := dueOn(t, q, "k2", "s_a", "s_b")
	dueOn(t, q, "k2", "s_a", "s_b")
	dueOn(t, q, "", "s_a", "s_b") // the live on it finds
	for range 2 {
		if err := q.RemoveOn(queue.DefaultTeam, on.ID); err != nil {
			t.Fatal(err)
		}
	}
	b := dueTurn(t, q, "", "s_b")
	// An on over one turn ends as it fires, whatever became of its delivery.
	one, err := q.RegisterOn(queue.DefaultTeam, queue.OnTurnCompleted, a.Turn, "s_c", "", queue.Maker{Session: "s_b", Turn: b.Turn})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Cancel(queue.DefaultTeam, a.ID); err != nil {
		t.Fatal(err)
	}
	q.ReadReplyWith(func(string, string) (string, error) { return "reply", nil })
	for range 2 {
		if _, err := q.FireOns(queue.DefaultTeam, func(turn string) (bool, error) { return turn == a.Turn, nil }, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{"turn.asked " + a.Turn, "on.registered " + on.ID, "on.removed " + on.ID + " withdrawn",
		"turn.asked " + b.Turn, "on.registered " + one.ID}
	list, err := q.List(queue.DefaultTeam, queue.Filter{Kind: queue.KindTurn}, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, j := range list {
		if j.Links.ResultOf != nil {
			want = append(want, "turn.asked "+j.Turn)
		}
	}
	if len(want) != 6 {
		t.Fatalf("the on delivered %d turns, want 1", len(want)-5)
	}
	return append(want, "on.removed "+one.ID+" fired")
}

func checkDue(t *testing.T, st *store.Store, want []string) {
	t.Helper()
	if got := dueNames(dueEvents(t, st)); !slices.Equal(got, want) {
		t.Fatalf("the record holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Each turn job made, on registered and on ended is in the record once, in
// the order it came true, and a repeated request adds none. The page is
// small, so the order holds across pages too.
func TestDueFactsAreRecordedOnceInOrder(t *testing.T) {
	old := duePage
	duePage = 2
	t.Cleanup(func() { duePage = old })
	q, st := openQS(t)
	want := dueWork(t, q)
	if n, err := RecordDue(q, st, nil); err != nil || n != len(want) {
		t.Fatalf("recorded %d, %v; want %d", n, err, len(want))
	}
	if n, err := RecordDue(q, st, nil); err != nil || n != 0 {
		t.Fatalf("recorded %d again, %v", n, err)
	}
	checkDue(t, st, want)
}

// A stop between the queue's write and the record's loses nothing, and one
// between the record's write and the mark's writes nothing twice: the queue
// is closed and opened again at each of the two places, for every event.
func TestDueFactsSurviveAStop(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	open := func() *queue.Queue {
		q, err := openQueue(path, nil, "own_0123456789abcdef")
		if err != nil {
			t.Fatal(err)
		}
		return q
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q := open()
	want := dueWork(t, q)
	stopped := func() queue.Due {
		t.Helper()
		q.Close()
		q = open()
		due, err := q.DueFacts(1)
		if err != nil || len(due) != 1 {
			t.Fatalf("due after a stop: %d %v", len(due), err)
		}
		return due[0]
	}
	for range want {
		// Stopped before the event, then after it with its mark still set.
		if stored, err := st.AppendOnce(dueEvent(stopped())); err != nil || !stored {
			t.Fatalf("the event after a stop before it: stored %v, %v", stored, err)
		}
		d := stopped()
		if stored, err := st.AppendOnce(dueEvent(d)); err != nil || stored {
			t.Fatalf("the event after a stop after it: stored %v, %v; want no second", stored, err)
		}
		if err := q.KeepDue(d); err != nil {
			t.Fatal(err)
		}
	}
	defer q.Close()
	if n, err := RecordDue(q, st, nil); err != nil || n != 0 {
		t.Fatalf("still due at the end: %d %v", n, err)
	}
	checkDue(t, st, want)
}

// A write that fails holds back what came after it, so the record never has
// an on's end before its start.
func TestDueFactsKeepTheirOrderPastAFailure(t *testing.T) {
	q, st := openQS(t)
	want := dueWork(t, q)
	rec := &failingRecord{Store: st}
	rec.set(1, 0)
	if n, err := RecordDue(q, rec, nil); err == nil || n != 0 {
		t.Fatalf("with the record failing: %d %v", n, err)
	}
	checkDue(t, st, []string{})
	if _, err := RecordDue(q, rec, nil); err != nil {
		t.Fatal(err)
	}
	checkDue(t, st, want)
}

// The continue of a turn whose vendor could not be reached is made by its own
// insert (queue/retry.go), and has its turn.asked too, with its origin.
func TestContinueIsAsked(t *testing.T) {
	e := newRetryEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: dueSecret}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	first := e.run(t, agentFailed, func(j queue.Job) { e.call(t, j, 1, 502, gateway.Unreached) })
	next := e.queued(t, first.Session)
	if len(next) != 1 {
		t.Fatalf("%d turns queued, want the continue", len(next))
	}
	if _, err := RecordDue(e.q, e.st, nil); err != nil {
		t.Fatal(err)
	}
	checkDue(t, e.st, []string{"turn.asked " + first.Turn, "turn.taken " + first.Turn, "turn.asked " + next[0].Turn})
	if o := dueEvents(t, e.st)[2].Origin; o == nil || o.Kind != event.OriginRetry || o.Turn != first.Turn {
		t.Fatalf("the continue's origin %+v, want a retry of %s", o, first.Turn)
	}
}

// A job a runner is handed has its turn.asked in the record already, so no
// turn.started can come before it. A take that finds no work, as an idle
// runner's do, writes nothing.
func TestTakeRecordsTheAskFirst(t *testing.T) {
	e := newOutcomeEnv(t)
	before := e.st.Last()
	var none TakenWork
	send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &none)
	if none.Job != nil || e.st.Last() != before {
		t.Fatalf("an idle take: job %v, seq %d to %d", none.Job, before, e.st.Last())
	}
	j := dueTurn(t, e.q, "", "")
	e.take(t, queue.KindTurn) // and starts it
	checkDue(t, e.st, []string{"turn.asked " + j.Turn, "turn.taken " + j.Turn})
	if r := dueEvents(t, e.st)[1].Runner; r != testConnector {
		t.Fatalf("turn.taken by %q, want the machine %s", r, testConnector)
	}
}

// What came due is written as soon as the queue says so: no tick.
func TestRunDueWritesAtOnce(t *testing.T) {
	q, st := openQS(t)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); RunDue(stop, q, st, t.Logf) }()
	ch, cancel := st.Notify()
	defer cancel()
	j := dueTurn(t, q, "", "s_a")
	testwait.Recv(t, "the event", ch)
	on := dueOn(t, q, "", "s_a", "s_b")
	testwait.Recv(t, "the event", ch)
	if err := q.RemoveOn(queue.DefaultTeam, on.ID); err != nil {
		t.Fatal(err)
	}
	testwait.Recv(t, "the event", ch)
	close(stop)
	<-done
	checkDue(t, st, []string{"turn.asked " + j.Turn, "on.registered " + on.ID, "on.removed " + on.ID + " withdrawn"})
}

// Who registered an on is worded as every other by: an agent, with its turn
// and saved agent, or the person, with the key.
func TestOnRegisteredSaysWho(t *testing.T) {
	q, st := openQS(t)
	k, err := q.CreateKey(queue.DefaultTeam, "deploy", policy.Root(), nil, "h-deploy", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "a_builder", AgentBox: policy.BoxNone, Folder: "/x", Prompt: "x"}, queue.Links{})
	if err != nil {
		t.Fatal(err)
	}
	for to, m := range map[string]queue.Maker{"s_agent": {Session: j.Session, Turn: j.Turn}, "s_person": {Key: k.ID}} {
		if _, err := q.RegisterWatchOn(queue.DefaultTeam, queue.OnTurnCompleted, queue.OnFilter{Session: "s_w"}, to, "", "", m, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := RecordDue(q, st, nil); err != nil {
		t.Fatal(err)
	}
	want := map[string]event.By{
		"s_agent":  {Kind: event.ByAgent, Session: j.Session, Turn: j.Turn, Agent: "a_builder"},
		"s_person": {Kind: event.ByPerson, KeyID: k.ID, KeyName: "deploy"},
	}
	seen := 0
	for _, e := range dueEvents(t, st) {
		if e.Kind != event.OnRegistered {
			continue
		}
		seen++
		if e.By == nil || *e.By != want[e.JobSession] {
			t.Errorf("on to %s: by %+v, want %+v", e.JobSession, e.By, want[e.JobSession])
		}
	}
	if seen != 2 {
		t.Fatalf("%d on.registered, want 2", seen)
	}
}

// A message offered to a running turn as a note is in no turn view, so it has
// no turn.asked: none ever when that turn takes it in or it is withdrawn, and
// one, once a runner takes it, when it runs as a turn of its own.
func TestHiddenMessageIsAskedOnlyOnceItShows(t *testing.T) {
	for _, how := range []string{"taken in", "withdrawn", "runs as a turn"} {
		t.Run(how, func(t *testing.T) {
			q, st := openQS(t)
			r := newRunner(t, q)
			take := func(want string) queue.Attempt {
				t.Helper()
				j, a, ok, err := q.Take(r.ID, testLease, queue.LaneInteractive)
				if err != nil || !ok || j.ID != want {
					t.Fatalf("take: %s %v %v, want %s", j.ID, ok, err, want)
				}
				if _, _, err := q.Start(r.ID, a.ID, a.Number, testLease); err != nil {
					t.Fatal(err)
				}
				return a
			}
			a := dueTurn(t, q, "", "")
			at := take(a.ID)
			b := dueTurn(t, q, "", a.Session)
			if !b.Hidden() {
				t.Fatalf("the message is not hidden: steer %q", b.Links.Steer)
			}
			want := []string{"turn.asked " + a.Turn, "turn.taken " + a.Turn}
			if _, err := RecordDue(q, st, nil); err != nil {
				t.Fatal(err)
			}
			checkDue(t, st, want)
			fin := queue.Finish{Status: queue.Finished, Session: a.Session, Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}}
			switch how {
			case "taken in":
				notes, err := q.AttemptNotes(r.ID, at.ID, at.Number)
				if err != nil || len(notes) != 1 {
					t.Fatalf("notes %+v %v", notes, err)
				}
				fin.Notes = []int64{notes[0].ID}
			case "withdrawn":
				if _, err := q.Cancel(queue.DefaultTeam, b.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := q.End(r.ID, at.ID, at.Number, fin); err != nil {
				t.Fatal(err)
			}
			if how == "runs as a turn" {
				if _, err := RecordDue(q, st, nil); err != nil {
					t.Fatal(err)
				}
				checkDue(t, st, want) // still waiting, still hidden
				take(b.ID)
				want = append(want, "turn.asked "+b.Turn, "turn.taken "+b.Turn)
			}
			for range 2 {
				if _, err := RecordDue(q, st, nil); err != nil {
					t.Fatal(err)
				}
			}
			checkDue(t, st, want)
		})
	}
}

// slowRecord counts its writes, and holds the first until it is let go.
type slowRecord struct {
	*store.Store
	mu          sync.Mutex
	writes      int
	in, release chan struct{}
}

func (r *slowRecord) AppendOnce(e event.Event) (bool, error) {
	r.mu.Lock()
	r.writes++
	first := r.writes == 1
	r.mu.Unlock()
	if first {
		close(r.in)
		<-r.release
	}
	return r.Store.AppendOnce(e)
}

func (r *slowRecord) count() int { r.mu.Lock(); defer r.mu.Unlock(); return r.writes }

// Two passes at once, as a take's beside RunDue's, write a fact once: the
// second waits for the first, and returns with the fact in the record.
func TestDueFactsHaveOneWriter(t *testing.T) {
	q, st := openQS(t)
	rec := &slowRecord{Store: st, in: make(chan struct{}), release: make(chan struct{})}
	j := dueTurn(t, q, "", "s_a")
	errs := make(chan error, 2)
	pass := func() { _, err := RecordDue(q, rec, nil); errs <- err }
	go pass()
	testwait.Recv(t, "the first pass at its write", rec.in)
	go pass()
	// A second writer would get to its write while the first is held. A
	// count of yields, not a span of time: a right one can never fail.
	for i := 0; i < 200000 && rec.count() == 1; i++ {
		runtime.Gosched()
	}
	close(rec.release)
	for range 2 {
		if err := testwait.Recv(t, "a pass", errs); err != nil {
			t.Fatal(err)
		}
	}
	if n := rec.count(); n != 1 {
		t.Fatalf("%d writes of one fact, want 1", n)
	}
	checkDue(t, st, []string{"turn.asked " + j.Turn})
}

// A take whose turn.asked cannot be written hands nothing over, and gives its
// claim back at once: the next take runs the job, with no clock moved and no
// sweep, not a lease later. The claim was never handed over and goes as its
// lease running out would (queue.TestGiveBackQueuesAnUnstartedClaimAtOnce
// holds that it never starts), and the job's turn.asked is written once.
// (2026-12-23: the claim was kept, and the job waited out its 30 s lease.)
func TestTakeHandsOverNothingUnrecorded(t *testing.T) {
	e, rec, _ := newFailingEnv(t)
	j := dueTurn(t, e.q, "", "")
	rec.set(1, 0)
	var got TakenWork
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 500 || got.Job != nil {
		t.Fatalf("take with the record failing: %d %+v", code, got.Job)
	}
	first, err := e.q.Get(queue.DefaultTeam, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.State != queue.Queued || first.Attempt != "" {
		t.Fatalf("the job after the failed take: %s, attempt %q; want queued with none", first.State, first.Attempt)
	}
	got = TakenWork{}
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 200 || got.Job == nil || got.Job.ID != j.ID {
		t.Fatalf("take again: %d %+v", code, got.Job)
	}
	if got.Attempt.Number != 2 {
		t.Fatalf("the second take's attempt is number %d, want 2: the claim given back was the first", got.Attempt.Number)
	}
	checkDue(t, e.st, []string{"turn.asked " + j.Turn})
}

// A tick that cannot write what is due writes no turn's end either, so
// turn.asked is always before turn.ended.
func TestNoEndIsRecordedBeforeTheAsk(t *testing.T) {
	q, st := openQS(t)
	j := dueTurn(t, q, "", "s_a")
	if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
		t.Fatal(err)
	}
	rec := &failingRecord{Store: st}
	rec.set(1, 0)
	late := time.Now().Add(time.Hour)
	if n, last, err := RecordDueAndEnds(q, rec, nil, nil, late, 10); err == nil || n != 0 || last != nil {
		t.Fatalf("with the first write failing: %d ends, after %v, %v", n, last, err)
	}
	if ended, err := st.TurnEnded(j.Turn); err != nil || ended {
		t.Fatalf("turn.ended with no turn.asked: %v %v", ended, err)
	}
	if n, _, err := RecordDueAndEnds(q, rec, nil, nil, late, 10); err != nil || n != 1 {
		t.Fatalf("the next tick: %d ends, %v", n, err)
	}
	checkDue(t, st, []string{"turn.asked " + j.Turn})
}

// What a stop left is written as RunDue starts, with no signal.
func TestRunDueStartsWithAPass(t *testing.T) {
	q, st := openQS(t)
	j := dueTurn(t, q, "", "s_a")
	testwait.Recv(t, "the signal, read as a control that stopped did", q.Told())
	ch, cancel := st.Notify()
	defer cancel()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); RunDue(stop, q, st, t.Logf) }()
	testwait.Recv(t, "the event", ch)
	close(stop)
	<-done
	checkDue(t, st, []string{"turn.asked " + j.Turn})
}

// refusingRecord can never store one event.
type refusingRecord struct {
	*store.Store
	id string
}

func (r *refusingRecord) AppendOnce(e event.Event) (bool, error) {
	if e.ID == r.id {
		return false, store.ErrNeverStored
	}
	return r.Store.AppendOnce(e)
}

// A fact the record can never hold is logged once, by its kind and id, and
// holds back neither the facts after it nor the turns' ends.
func TestAFactNeverStoredHoldsBackNoOther(t *testing.T) {
	q, st := openQS(t)
	bad := dueTurn(t, q, "", "s_a")
	good := dueTurn(t, q, "", "s_b")
	for _, j := range []queue.Job{bad, good} {
		if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
			t.Fatal(err)
		}
	}
	var lines []string
	logf := func(f string, args ...any) { lines = append(lines, fmt.Sprintf(f, args...)) }
	rec := &refusingRecord{Store: st, id: "evt_tq_" + bad.ID}
	n, last, err := RecordDueAndEnds(q, rec, logf, nil, time.Now().Add(time.Hour), 10)
	if err != nil || n != 2 {
		t.Fatalf("%d ends recorded, %v; want 2", n, err)
	}
	if _, _, err := RecordDueAndEnds(q, rec, logf, last, time.Now().Add(time.Hour), 10); err != nil {
		t.Fatal(err)
	}
	checkDue(t, st, []string{"turn.asked " + good.Turn})
	if want := []string{"record.never_stored kind=turn.asked id=" + bad.ID}; !slices.Equal(lines, want) {
		t.Fatalf("logged %q, want %q", lines, want)
	}
}

// A turn a runner took and gave back before it started (its lease ran out)
// was never running, so it is taken only when a runner starts it. One that ran
// and was lost keeps its one turn.taken, by the runner that ran it, before its
// turn.ended, even when it was lost before the event was written. A start
// whose event cannot be written is not answered, and is answered once sent
// again.
func TestTurnTakenOnceItStarts(t *testing.T) {
	e, rec, clock := newFailingEnv(t)
	j := dueTurn(t, e.q, "", "")
	take := func() string {
		t.Helper()
		var got TakenWork
		if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 200 || got.Job == nil || got.Job.ID != j.ID {
			t.Fatalf("take: %d %+v", code, got.Job)
		}
		return "/api/v0/runner/attempts/" + got.Attempt.ID + "/start"
	}
	lose := func() {
		t.Helper()
		clock.add(time.Hour)
		if _, err := e.q.Sweep(); err != nil {
			t.Fatal(err)
		}
	}
	take()
	lose()
	asked := []string{"turn.asked " + j.Turn}
	if _, err := RecordDue(e.q, e.st, nil); err != nil {
		t.Fatal(err)
	}
	checkDue(t, e.st, asked)

	start := take()
	rec.set(1, 0)
	if code := send(t, e.srv, e.tok, "POST", start, AttemptCall{Number: 2}, nil); code != 500 {
		t.Fatalf("a start with the record failing: %d, want 500", code)
	}
	checkDue(t, e.st, asked)
	taken := append(asked, "turn.taken "+j.Turn)
	for range 2 {
		if code := send(t, e.srv, e.tok, "POST", start, AttemptCall{Number: 2}, nil); code != 200 {
			t.Fatalf("the start again: %d", code)
		}
		checkDue(t, e.st, taken)
	}
	lose()
	if n, _, err := RecordDueAndEnds(e.q, e.st, nil, nil, clock.now().Add(time.Hour), 10); err != nil || n != 1 {
		t.Fatalf("the lost turn's end: %d %v", n, err)
	}
	checkDue(t, e.st, taken)

	// Lost before its turn.taken was written.
	j = dueTurn(t, e.q, "", "")
	start = take()
	rec.set(1, 0)
	send(t, e.srv, e.tok, "POST", start, AttemptCall{Number: 1}, nil)
	lose()
	if n, _, err := RecordDueAndEnds(e.q, e.st, nil, nil, clock.now().Add(time.Hour), 10); err != nil || n != 1 {
		t.Fatalf("the second lost turn's end: %d %v", n, err)
	}
	checkDue(t, e.st, append(taken, "turn.asked "+j.Turn, "turn.taken "+j.Turn))
	if evs := dueEvents(t, e.st); evs[3].Runner != testConnector {
		t.Fatalf("taken by %q, want the machine that ran it", evs[3].Runner)
	}
}

// A message that became a turn was asked when a runner first took it, however
// late its event is written: here after it was given back, taken again,
// started, and lost. So it never reads later than its turn.taken.
func TestAskOfAMessageIsWhenItWasFirstTaken(t *testing.T) {
	e, _, clock := newFailingEnv(t)
	take := func(want string, start bool) time.Time {
		t.Helper()
		r, err := e.q.RunnerByToken(queue.HashToken(e.tok))
		if err != nil {
			t.Fatal(err)
		}
		at := clock.now()
		j, a, ok, err := e.q.Take(r.ID, testLease, queue.LaneInteractive)
		if err != nil || !ok || j.ID != want {
			t.Fatalf("take: %s %v %v, want %s", j.ID, ok, err, want)
		}
		if start {
			if _, _, err := e.q.Start(r.ID, a.ID, a.Number, testLease); err != nil {
				t.Fatal(err)
			}
		}
		if j.Links.Steer != queue.SteerOffered {
			if _, err := e.q.End(r.ID, a.ID, a.Number, queue.Finish{Status: queue.Finished, Session: j.Session,
				Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}}); err != nil {
				t.Fatal(err)
			}
		}
		return at
	}
	lose := func() {
		t.Helper()
		clock.add(time.Hour)
		if _, err := e.q.Sweep(); err != nil {
			t.Fatal(err)
		}
	}
	first := dueTurn(t, e.q, "", "")
	msg := dueTurn(t, e.q, "", first.Session)
	if !msg.Hidden() {
		t.Fatalf("the message is not hidden: steer %q", msg.Links.Steer)
	}
	clock.add(time.Second)
	take(first.ID, true)
	clock.add(time.Second)
	asked := take(msg.ID, false)
	lose()
	taken := take(msg.ID, true)
	lose()
	if _, err := RecordDue(e.q, e.st, nil); err != nil {
		t.Fatal(err)
	}
	evs := dueEvents(t, e.st)
	checkDue(t, e.st, []string{"turn.asked " + first.Turn, "turn.taken " + first.Turn, "turn.asked " + msg.Turn, "turn.taken " + msg.Turn})
	if !evs[2].Time.Equal(asked) || !evs[3].Time.Equal(taken) {
		t.Fatalf("asked %v, taken %v; want %v and %v", evs[2].Time, evs[3].Time, asked, taken)
	}
}

// A pass with no log says nothing and does not stop for it.
func TestNoLogIsNoFault(t *testing.T) {
	q, st := openQS(t)
	bad := dueTurn(t, q, "", "s_a")
	good := dueTurn(t, q, "", "s_b")
	rec := &failingRecord{Store: st}
	rec.set(1, 0)
	testwait.Recv(t, "the signal, so RunDue makes its first pass only", q.Told())
	stop := make(chan struct{})
	close(stop)
	RunDue(stop, q, rec, nil) // its write fails
	if _, err := RecordDue(q, &refusingRecord{Store: st, id: "evt_tq_" + bad.ID}, nil); err != nil {
		t.Fatal(err)
	}
	checkDue(t, st, []string{"turn.asked " + good.Turn})
}

// A message offered as a note becomes a turn when a runner takes it, so the
// claim itself makes its turn.asked due. A take that cannot write it gives
// the claim back, and the turn stays shown: the next take runs it, and its
// turn.asked and turn.taken are each written once, in order.
func TestAGivenBackNoteIsAskedOnce(t *testing.T) {
	e, rec, _ := newFailingEnv(t)
	e.up(t)
	a := dueTurn(t, e.q, "", "")
	ja, base := e.take(t, queue.KindTurn)
	b := dueTurn(t, e.q, "", a.Session)
	if !b.Hidden() {
		t.Fatalf("the message is not hidden: steer %q", b.Links.Steer)
	}
	// The session's copy is on this runner, so its next turn comes here.
	if code := send(t, e.srv, e.tok, "POST", base+"/finish", FinishCall{Number: 1, Status: queue.Finished, Result: []byte(`{}`),
		Session: string(a.Session), Workspace: &queue.Workspace{Kind: queue.WorkspaceFolder, FolderRef: "fld_0123456789abcdef"}}, nil); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	e.ended(t, a.ID)
	e.turnEnded(t, ja)
	rec.set(1, 0)
	var got TakenWork
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 500 || got.Job != nil {
		t.Fatalf("take with the record failing: %d %+v", code, got.Job)
	}
	got = TakenWork{}
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &got); code != 200 || got.Job == nil || got.Job.ID != b.ID {
		t.Fatalf("take again: %d %+v", code, got.Job)
	}
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/attempts/"+got.Attempt.ID+"/start", AttemptCall{Number: got.Attempt.Number}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	checkDue(t, e.st, []string{"turn.asked " + a.Turn, "turn.taken " + a.Turn, "turn.asked " + b.Turn, "turn.taken " + b.Turn})
}
