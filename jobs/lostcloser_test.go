package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// lostEnv is control with a clock the test moves: its queue, its record and
// the runner protocol a runner reaches them through.
type lostEnv struct {
	dir   string
	clock *atomic.Int64
	q     *queue.Queue
	st    *store.Store
	s     *Server
	rec   *flakyRecord
	srv   *httptest.Server
	tok   string
	seq   int
}

func newLostEnv(t *testing.T) *lostEnv {
	t.Helper()
	e := &lostEnv{dir: t.TempDir(), clock: &atomic.Int64{}}
	e.clock.Store(time.Date(2026, 12, 11, 9, 0, 0, 0, time.UTC).UnixNano())
	e.open(t)
	e.rec = &flakyRecord{Store: e.st}
	s, err := New(Config{Queue: e.q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: 200 * time.Millisecond, Record: e.rec})
	if err != nil {
		t.Fatal(err)
	}
	e.s, e.srv = s, httptest.NewServer(s)
	t.Cleanup(e.srv.Close)
	e.tok = enroll(t, e.srv, 4).Token
	return e
}

// flakyRecord is the record, whose reads of a turn's open runs fail while
// fail is set.
type flakyRecord struct {
	*store.Store
	fail atomic.Bool
}

func (r *flakyRecord) OpenHoldsOfTurn(turn string) ([]store.OpenHold, error) {
	if r.fail.Load() {
		return nil, errors.New("the record is not answering")
	}
	return r.Store.OpenHoldsOfTurn(turn)
}

// open opens the queue and the record from the env's folder, as a new
// process of control does.
func (e *lostEnv) open(t *testing.T) {
	t.Helper()
	q, err := openQueue(filepath.Join(e.dir, "jobs.db"), func() time.Time { return time.Unix(0, e.clock.Load()).UTC() }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(e.dir, "events.db"))
	if err != nil {
		q.Close()
		t.Fatal(err)
	}
	e.q, e.st = q, st
	t.Cleanup(func() { q.Close(); st.Close() })
}

// restart stops control's queue and record and opens them again.
func (e *lostEnv) restart(t *testing.T) {
	t.Helper()
	e.srv.Close()
	e.q.Close()
	e.st.Close()
	e.open(t)
}

func (e *lostEnv) now() time.Time { return time.Unix(0, e.clock.Load()).UTC() }

func (e *lostEnv) advance(d time.Duration) { e.clock.Add(int64(d)) }

func (e *lostEnv) ev(j queue.Job, kind event.Kind, hold string) event.Event {
	e.seq++
	return event.Event{ID: fmt.Sprintf("evt_%016x", e.seq), Kind: kind, Time: e.now(), Session: j.Session, Turn: j.Turn,
		Harness: "claude", Hold: hold}
}

// record sends evs as the attempt's record batch, and answers the status and
// how many were stored.
func (e *lostEnv) record(t *testing.T, base string, evs ...event.Event) (int, int) {
	t.Helper()
	b := RecordBatch{Number: 1}
	for _, x := range evs {
		raw, _ := json.Marshal(x)
		b.Events = append(b.Events, raw)
	}
	var ack RecordAck
	code := send(t, e.srv, e.tok, "POST", base+"/record", b, &ack)
	return code, ack.Stored
}

// lostTurns are the three turns lostScene runs: a and b lose their runner,
// c's runner keeps beating.
type lostTurns struct {
	a, b, c      queue.Job
	baseA, baseC string
}

// lostScene runs three turns. a opens two runs and ends one; b opens one;
// c opens one and its runner keeps beating. Then a's and b's leases run out
// and the queue's sweep marks them lost.
func lostScene(t *testing.T, e *lostEnv) lostTurns {
	t.Helper()
	var s lostTurns
	var bases []string
	var jobs []queue.Job
	for range 3 {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		var taken TakenWork
		if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: laneOf(false)}, &taken); code != 200 || taken.Job == nil {
			t.Fatalf("take: %d", code)
		}
		base := "/api/v0/runner/attempts/" + taken.Attempt.ID
		if code := send(t, e.srv, e.tok, "POST", base+"/start", AttemptCall{Number: 1}, nil); code != 200 {
			t.Fatalf("start: %d", code)
		}
		jobs, bases = append(jobs, *taken.Job), append(bases, base)
	}
	s.a, s.b, s.c, s.baseA, s.baseC = jobs[0], jobs[1], jobs[2], bases[0], bases[2]
	exit := 0
	endA2 := e.ev(s.a, event.RunEnded, "hold_a2")
	endA2.ExitCode = &exit
	for i, evs := range [][]event.Event{
		{e.ev(s.a, event.TurnStarted, ""), e.ev(s.a, event.RunStarted, "hold_a1"), e.ev(s.a, event.RunStarted, "hold_a2"), endA2},
		{e.ev(s.b, event.TurnStarted, ""), e.ev(s.b, event.RunStarted, "hold_b1")},
		{e.ev(s.c, event.TurnStarted, ""), e.ev(s.c, event.RunStarted, "hold_c1")},
	} {
		if code, n := e.record(t, bases[i], evs...); code != 200 || n != len(evs) {
			t.Fatalf("record turn %d: %d, stored %d of %d", i, code, n, len(evs))
		}
	}
	e.advance(Lease * 2 / 3)
	if code := send(t, e.srv, e.tok, "POST", s.baseC+"/heartbeat", AttemptCall{Number: 1}, nil); code != 200 {
		t.Fatalf("c's heartbeat: %d", code)
	}
	e.advance(Lease * 2 / 3)
	if n, err := e.q.Sweep(); err != nil || n != 2 {
		t.Fatalf("sweep expired %d (%v), want a's and b's", n, err)
	}
	return s
}

// closeLostBefore is CloseLost as it was before LostCloser (dc9c0ed): every
// open hold of the record, then the queue asked which of their turns were
// lost. The tests hold LostCloser to the same writes.
func closeLostBefore(q *queue.Queue, st *store.Store, now time.Time) (int, error) {
	holds, err := st.OpenHolds(st.Last())
	if err != nil || len(holds) == 0 {
		return 0, err
	}
	var turns []string
	for _, h := range holds {
		if h.Turn != "" {
			turns = append(turns, h.Turn)
		}
	}
	lost, err := q.Lost(turns)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, h := range holds {
		if !lost[h.Turn] {
			continue
		}
		if _, _, err := st.Append(event.Event{ID: queue.NewID("evt_"), Kind: event.RunEnded, Time: now,
			Session: h.Session, Turn: h.Turn, Hold: h.Hold, Unsettled: true, State: store.RunFailed,
			Error: RunnerLostText}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// runEnds lists the record's run.ended events, each with its turn named by
// its letter in s and without what two records each make at random: the
// event's id and seq, the record's owner, the session, turn and message ids.
func runEnds(t *testing.T, st *store.Store, s lostTurns) []string {
	t.Helper()
	recs, err := st.After(0, store.Filter{}, 10000)
	if err != nil {
		t.Fatal(err)
	}
	letter := map[string]string{s.a.Turn: "a", s.b.Turn: "b", s.c.Turn: "c"}
	var out []string
	for _, r := range recs {
		if r.Kind != event.RunEnded {
			continue
		}
		var e map[string]any
		if err := json.Unmarshal(r.Data, &e); err != nil {
			t.Fatal(err)
		}
		e["turn"] = letter[fmt.Sprint(e["turn"])]
		for _, k := range []string{"id", "seq", "owner", "from", "for", "session", "message", "agent_key_id"} {
			delete(e, k)
		}
		b, _ := json.Marshal(e)
		out = append(out, string(b))
	}
	slices.Sort(out)
	return out
}

// The sweep's closer writes what the sweep wrote before it read the queue
// first: one run.ended per open hold of a lost turn, unsettled, failed, with
// the same words, and nothing for a closed hold or a turn still running. It
// does so for a sweep that has run all along and for one a new process
// starts, after it was down past every grace.
func TestLostCloserWritesWhatCloseLostWrote(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			before, after := newLostEnv(t), newLostEnv(t)
			sb := lostScene(t, before)
			s := lostScene(t, after)
			if restart {
				before.advance(24 * time.Hour)
				after.advance(24 * time.Hour)
				after.restart(t)
			}
			now := after.now()
			nb, err := closeLostBefore(before.q, before.st, now)
			if err != nil {
				t.Fatal(err)
			}
			var c LostCloser
			na, err := c.Close(after.q, after.st, now)
			if err != nil {
				t.Fatal(err)
			}
			if na != 2 || nb != na {
				t.Fatalf("closed %d holds, before %d; want 2 each (a's open run and b's)", na, nb)
			}
			want, got := runEnds(t, before.st, sb), runEnds(t, after.st, s)
			if !slices.Equal(got, want) {
				t.Fatalf("run.ended written:\n%s\nwant, as before:\n%s", got, want)
			}
			for _, j := range []queue.Job{s.a, s.b} {
				if h, err := after.st.OpenHoldsOfTurn(j.Turn); err != nil || len(h) != 0 {
					t.Errorf("lost turn %s: open holds %v (%v)", j.Turn, h, err)
				}
			}
			if h, err := after.st.OpenHoldsOfTurn(s.c.Turn); err != nil || len(h) != 1 {
				t.Errorf("running turn: open holds %v (%v), want its one", h, err)
			}
			if n, err := c.Close(after.q, after.st, now); err != nil || n != 0 {
				t.Errorf("a second sweep closed %d (%v)", n, err)
			}
		})
	}
}

// A runner that comes back after its lease ran out adds no run of its turn
// and no end of its own: the closer's end stands, once, and the sweep reads
// no lost turn again. A batch the record route checked while the attempt was
// current, and stored only after the lease ran out and the sweep had read
// the turn, has its run closed by the next sweep, once.
func TestLostCloserRunnerBackAfterLease(t *testing.T) {
	e := newLostEnv(t)
	s := lostScene(t, e)
	var c LostCloser
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 2 {
		t.Fatalf("closed %d (%v), want 2", n, err)
	}
	if left, _, err := e.q.LostTurns(c.mark); err != nil || len(left) != 0 {
		t.Fatalf("lost turns read again after one look: %+v (%v)", left, err)
	}
	// a's runner is back: its attempt is no longer current, and what it
	// sends of the run is not stored.
	if code := send(t, e.srv, e.tok, "POST", s.baseA+"/heartbeat", AttemptCall{Number: 1}, nil); code != 409 {
		t.Errorf("heartbeat after the lease ran out: %d, want 409", code)
	}
	exit := 0
	endA1 := e.ev(s.a, event.RunEnded, "hold_a1")
	endA1.ExitCode = &exit
	if code, n := e.record(t, s.baseA, e.ev(s.a, event.RunStarted, "hold_a3"), endA1); code != 200 || n != 0 {
		t.Errorf("record after the lease ran out: %d, stored %d, want none", code, n)
	}
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 0 {
		t.Errorf("sweep after the runner came back: closed %d (%v), want none", n, err)
	}
	if ends := runEndsOf(t, e.st, s.a, "hold_a1"); len(ends) != 1 || ends[0].State != store.RunFailed || !ends[0].Unsettled || ends[0].Error != RunnerLostText {
		t.Fatalf("a's run has ends %+v, want the closer's one", ends)
	}
	lateStart(t, e, s, &c, e.st)
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 1 {
		t.Fatalf("the sweep after the late start closed %d (%v), want 1", n, err)
	}
	if h, err := e.st.OpenHoldsOfTurn(s.c.Turn); err != nil || len(h) != 0 {
		t.Fatalf("c's runs still open: %+v (%v)", h, err)
	}
	if ends := runEndsOf(t, e.st, s.c, "hold_c2"); len(ends) != 1 || ends[0].State != store.RunFailed || !ends[0].Unsettled || ends[0].Error != RunnerLostText {
		t.Fatalf("c's late run has ends %+v, want one, as the sweep writes it", ends)
	}
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 0 {
		t.Errorf("a sweep after: closed %d (%v), want none", n, err)
	}
}

// lateStart has c's runner send a run's start, hold_c2. The route checks the
// attempt, which is current; then, before it stores the batch, c's lease
// runs out and c's sweep reads c's runs through rec, closing only its first,
// and moves its marks past c. The start is stored after that.
func lateStart(t *testing.T, e *lostEnv, s lostTurns, c *LostCloser, rec LostRecord) {
	t.Helper()
	swept := -1
	e.s.storing = func() {
		e.advance(Lease * 2)
		if n, err := e.q.Sweep(); err != nil || n != 1 {
			t.Errorf("sweep expired %d (%v), want c", n, err)
		}
		swept, _ = c.Close(e.q, rec, e.now())
	}
	t.Cleanup(func() { e.s.storing = nil })
	if code, n := e.record(t, s.baseC, e.ev(s.c, event.RunStarted, "hold_c2")); code != 200 || n != 1 {
		t.Fatalf("record c's run: %d, stored %d", code, n)
	}
	e.s.storing = nil
	if swept != 1 {
		t.Fatalf("the sweep in between closed %d of c's runs, want its first", swept)
	}
	if left, _, err := e.q.LostTurns(c.mark); err != nil || len(left) != 0 {
		t.Fatalf("the queue mark did not pass c: %+v (%v)", left, err)
	}
	if h, err := e.st.OpenHoldsOfTurn(s.c.Turn); err != nil || len(h) != 1 || h[0].Hold != "hold_c2" {
		t.Fatalf("c's runs open %+v (%v), want the late one", h, err)
	}
}

// A late start stored after the sweep passed its turn, whose close fails
// once, is closed by the next sweep: from the record and the queue alone,
// with the runner never coming back and no restart.
func TestLostCloserRetriesAFailedClose(t *testing.T) {
	e := newLostEnv(t)
	s := lostScene(t, e)
	var c LostCloser
	if n, err := c.Close(e.q, e.rec, e.now()); err != nil || n != 2 {
		t.Fatalf("closed %d (%v), want 2", n, err)
	}
	lateStart(t, e, s, &c, e.rec)
	e.rec.fail.Store(true)
	if _, err := c.Close(e.q, e.rec, e.now()); err == nil {
		t.Fatal("the sweep closed with the record not answering")
	}
	e.rec.fail.Store(false)
	if n, err := c.Close(e.q, e.rec, e.now()); err != nil || n != 1 {
		t.Fatalf("the next sweep closed %d (%v), want the late run", n, err)
	}
	if h, err := e.st.OpenHoldsOfTurn(s.c.Turn); err != nil || len(h) != 0 {
		t.Fatalf("c's runs still open: %+v (%v)", h, err)
	}
	if ends := runEndsOf(t, e.st, s.c, "hold_c2"); len(ends) != 1 || ends[0].Error != RunnerLostText {
		t.Fatalf("c's late run has ends %+v, want one", ends)
	}
}

// A sweep that finds no lost turn still moves its mark past every job that
// ended, so the next sweep does not read them again.
func TestLostCloserMovesPastJobsNotLost(t *testing.T) {
	e := newLostEnv(t)
	var ended queue.Job
	for range 3 {
		j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		if ended, err = e.q.Cancel(queue.DefaultTeam, j.ID); err != nil || ended.EndSeq == 0 {
			t.Fatalf("cancel: end number %d (%v)", ended.EndSeq, err)
		}
	}
	var c LostCloser
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 0 {
		t.Fatalf("closed %d (%v), want none", n, err)
	}
	if c.mark != ended.EndSeq+1 {
		t.Fatalf("mark %d after a sweep that found no lost turn, want %d, past the last job ended", c.mark, ended.EndSeq+1)
	}
}

// runEndsOf lists the run.ended events of one run of j's session.
func runEndsOf(t *testing.T, st *store.Store, j queue.Job, hold string) []event.Event {
	t.Helper()
	recs, err := st.After(0, store.Filter{Session: j.Session, Only: true}, 100)
	if err != nil {
		t.Fatal(err)
	}
	var ends []event.Event
	for _, r := range recs {
		var x event.Event
		if err := json.Unmarshal(r.Data, &x); err != nil {
			t.Fatal(err)
		}
		if x.Kind == event.RunEnded && x.Hold == hold {
			ends = append(ends, x)
		}
	}
	return ends
}

// A lost turn records no resources: control closes its run with no process
// state to read, so its run.ended and the turn say nothing of CPU or memory,
// never zero (event.Resources).
func TestLostTurnRecordsNoResources(t *testing.T) {
	e := newLostEnv(t)
	s := lostScene(t, e)
	var c LostCloser
	if n, err := c.Close(e.q, e.st, e.now()); err != nil || n != 2 {
		t.Fatalf("closed %d (%v), want 2", n, err)
	}
	for _, x := range runEndsOf(t, e.st, s.b, "hold_b1") {
		if x.Resources != nil {
			t.Errorf("the lost run's run.ended carries resources %+v", x.Resources)
		}
	}
	list, err := e.st.Turns(store.TurnQuery{Turn: s.b.Turn, Limit: 1})
	if err != nil || len(list.Turns) != 1 {
		t.Fatalf("the lost turn: %v %+v", err, list)
	}
	if got := list.Turns[0]; got.State != store.TurnFailed || got.Resources != nil {
		t.Fatalf("the lost turn: state %s, resources %+v; want failed with none", got.State, got.Resources)
	}
	b, _ := json.Marshal(list.Turns[0])
	if strings.Contains(string(b), `"resources"`) {
		t.Fatalf("the lost turn's view names resources: %s", b)
	}
}

// A take that settles a lost turn itself, before the sweep's look, closes the
// turn in the record before it hands out the session's next one: a runner
// told to start it reads the session's turn as ended, never as still running.
// While the record cannot be read the next turn is not handed out, and its
// claim goes back.
func TestTakeClosesTheLostTurnBeforeTheNext(t *testing.T) {
	e := newLostEnv(t)
	const session = "0123456789abcdef"
	var turns []queue.Job
	for range 2 {
		j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: session, Prompt: "hi"}, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, j)
	}
	take := func() (int, TakenWork) {
		var w TakenWork
		return send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: laneOf(false)}, &w), w
	}
	code, w := take()
	if code != 200 || w.Job == nil || w.Job.ID != turns[0].ID {
		t.Fatalf("the first take: %d %+v", code, w.Job)
	}
	first, base := *w.Job, "/api/v0/runner/attempts/"+w.Attempt.ID
	if code := send(t, e.srv, e.tok, "POST", base+"/start", AttemptCall{Number: 1}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	if code, n := e.record(t, base, e.ev(first, event.TurnStarted, ""), e.ev(first, event.RunStarted, "hold_1")); code != 200 || n != 2 {
		t.Fatalf("record: %d, stored %d", code, n)
	}
	if code, _ := take(); code != 204 {
		t.Fatalf("a take while the turn runs: %d, want none", code)
	}

	// Its lease runs out, and no sweep looks: the take is first.
	e.advance(Lease + time.Second)
	e.rec.fail.Store(true)
	if code, w := take(); code != 500 || w.Job != nil {
		t.Fatalf("a take while the record cannot be read: %d %+v, want 500", code, w.Job)
	}
	e.rec.fail.Store(false)
	code, w = take()
	if code != 200 || w.Job == nil || w.Job.ID != turns[1].ID {
		t.Fatalf("the take after the lease: %d %+v, want the next turn", code, w.Job)
	}
	if h, err := e.st.OpenHoldsOfTurn(first.Turn); err != nil || len(h) != 0 {
		t.Fatalf("the next turn is out while the lost one is open: %+v (%v)", h, err)
	}
	if ends := runEndsOf(t, e.st, first, "hold_1"); len(ends) != 1 || ends[0].State != store.RunFailed || !ends[0].Unsettled || ends[0].Error != RunnerLostText {
		t.Fatalf("the lost run's ends: %+v", ends)
	}
	if n, err := e.s.CloseLost(); err != nil || n != 0 {
		t.Fatalf("the sweep's look after: closed %d (%v), want none", n, err)
	}
}

// The lost runner's batch with its run's start passes the attempt check, and
// then a take settles the lease, looks, and hands out the session's next
// turn. The start, stored only now, is dropped: it would show the session
// running to the turn just handed out.
func TestLateStartIsNotStoredAfterTheNextTurnIsOut(t *testing.T) {
	e := newLostEnv(t)
	const session = "0123456789abcdef"
	var turns []queue.Job
	for range 2 {
		j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: session, Prompt: "hi"}, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		turns = append(turns, j)
	}
	take := func() (int, TakenWork) {
		var w TakenWork
		return send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: laneOf(false)}, &w), w
	}
	code, w := take()
	if code != 200 || w.Job == nil || w.Job.ID != turns[0].ID {
		t.Fatalf("the first take: %d %+v", code, w.Job)
	}
	first, base := *w.Job, "/api/v0/runner/attempts/"+w.Attempt.ID
	if code := send(t, e.srv, e.tok, "POST", base+"/start", AttemptCall{Number: 1}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	e.s.checked = func() {
		e.advance(Lease + time.Second)
		if code, w := take(); code != 200 || w.Job == nil || w.Job.ID != turns[1].ID {
			t.Errorf("the take in between: %d %+v, want the next turn", code, w.Job)
		}
	}
	t.Cleanup(func() { e.s.checked = nil })
	if code, n := e.record(t, base, e.ev(first, event.TurnStarted, ""), e.ev(first, event.RunStarted, "hold_1")); code != 200 || n != 0 {
		t.Errorf("the late batch: %d, stored %d, want none", code, n)
	}
	if h, err := e.st.OpenHoldsOfTurn(first.Turn); err != nil || len(h) != 0 {
		t.Fatalf("the next turn is out while the lost one is open: %+v (%v)", h, err)
	}
}
