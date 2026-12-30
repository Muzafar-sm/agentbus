package jobs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/testwait"
)

type outcomeEnv struct {
	q   *queue.Queue
	st  *store.Store
	srv *httptest.Server
	tok string
	s   *Server
}

func newOutcomeEnv(t *testing.T) *outcomeEnv {
	t.Helper()
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: 200 * time.Millisecond, Record: st})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); st.Close() })
	startFinisher(t, s)
	return &outcomeEnv{q: q, st: st, srv: srv, tok: enroll(t, srv, 4).Token}
}

// take takes and starts the queue's next job, and answers its attempt's
// path.
func (e *outcomeEnv) take(t *testing.T, kind string) (queue.Job, string) {
	t.Helper()
	var taken TakenWork
	folders := kind == queue.KindFolder
	if code := send(t, e.srv, e.tok, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: laneOf(folders)}, &taken); code != 200 || taken.Job.Kind != kind {
		t.Fatalf("take: %d %+v", code, taken.Job)
	}
	base := "/api/v0/runner/attempts/" + taken.Attempt.ID
	if code := send(t, e.srv, e.tok, "POST", base+"/start", AttemptCall{Number: 1}, nil); code != 200 {
		t.Fatalf("start: %d", code)
	}
	return *taken.Job, base
}

func (e *outcomeEnv) finish(t *testing.T, base string, status, reason string, res queue.Result) int {
	t.Helper()
	b, _ := json.Marshal(res)
	return send(t, e.srv, e.tok, "POST", base+"/finish", FinishCall{Number: 1, Status: status, Reason: reason, Result: b}, nil)
}

func (e *outcomeEnv) kinds(t *testing.T, session string) map[event.Kind]int {
	t.Helper()
	recs, err := e.st.After(0, store.Filter{Session: session, Only: true}, 100)
	if err != nil {
		t.Fatal(err)
	}
	out := map[event.Kind]int{}
	for _, r := range recs {
		out[r.Kind]++
	}
	return out
}

// openRun puts turn j's run into the record as started, with no end: what a
// runner that sent the start and nothing more leaves. The finish then writes the
// run's end first (closeOpenRuns), as it writes a folder job's reference.
func openRun(t *testing.T, st *store.Store, j queue.Job) {
	t.Helper()
	if _, err := st.AppendOnce(event.Event{ID: "evt_rs_" + j.Turn, Kind: event.RunStarted, Time: time.Now().UTC(), Session: j.Session, Turn: j.Turn, Hold: "h"}); err != nil {
		t.Fatal(err)
	}
}

// What a copy's work wrote is control's to say, and retired: a runner cannot send
// one of its events, and a finish of an older runner that names changes ends its
// job and records none.
func TestNoRunnerWritesACopysOutcome(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	j, base := e.take(t, queue.KindTurn)
	for _, kind := range []event.Kind{event.TurnChanged, event.WorkspaceApplied, event.WorkspaceUpdated, event.WorkspaceDiscarded, event.WorkspaceClosed} {
		forged, _ := json.Marshal(event.Event{ID: "evt_" + string(kind), Kind: kind, Session: j.Session, Turn: j.Turn})
		if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: []json.RawMessage{forged}}, nil); code != 400 {
			t.Errorf("a runner's %s: %d", kind, code)
		}
	}
	call := FinishCall{Number: 1, Status: queue.Finished, Result: json.RawMessage(`{"changeset":"blob1","changes":{"count":1}}`)}
	if code := send(t, e.srv, e.tok, "POST", base+"/finish", call, nil); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	if k := e.kinds(t, j.Session); k[event.TurnChanged] != 0 {
		t.Fatalf("the record holds %v", k)
	}
}

// A folder job's finish puts folder.registered into the record: the reference
// and machine, no path and no session. It is keyed by the reference and
// machine, not the job, so the many folder jobs of one folder record it once.
func TestFolderRegisteredKept(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: testConnector, Paths: []string{"/home/user/proj"}}); err != nil {
		t.Fatal(err)
	}
	res := queue.Result{FolderRef: "fld_0123456789abcdef"}
	_, base := e.take(t, queue.KindFolder)
	if code := e.finish(t, base, queue.Finished, "", res); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	// A second workspace types the same folder: another job, the same reference.
	if _, _, err := e.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: testConnector, Paths: []string{"/home/user/proj"}}); err != nil {
		t.Fatal(err)
	}
	_, base2 := e.take(t, queue.KindFolder)
	if code := e.finish(t, base2, queue.Finished, "", res); code != 200 {
		t.Fatalf("finish 2: %d", code)
	}

	recs, err := e.st.After(0, store.Filter{}, 200)
	if err != nil {
		t.Fatal(err)
	}
	var reg []event.Event
	for _, r := range recs {
		var ev event.Event
		if err := json.Unmarshal(r.Data, &ev); err != nil {
			t.Fatal(err)
		}
		if ev.Kind == event.FolderRegistered {
			reg = append(reg, ev)
		}
	}
	if len(reg) != 1 {
		t.Fatalf("folder.registered events: %d, want 1", len(reg))
	}
	if reg[0].FolderRef != "fld_0123456789abcdef" || reg[0].Machine != testConnector || reg[0].Folder != "" || reg[0].Session != "" {
		t.Fatalf("folder.registered: %+v", reg[0])
	}
}

// A folder job that carries a workspace (a POST /api/v0/workspaces on typed
// folders) makes it once its runner registered them: workspace.created under
// the job's own workspace id, each typed folder's reference filled in, in
// order, beside the folder_ref the request named. Its result names the
// workspace. One whose folders turn out to be one folder makes none, and
// its result says why.
func TestFolderJobMakesWorkspace(t *testing.T) {
	e := newOutcomeEnv(t)
	sb := true
	made := event.Event{Sandbox: &sb, IdempotencyKey: "k1", RequestHash: "h1", Folders: []event.WorkspaceFolderEntry{
		{Name: "a"}, {Name: "known", FolderRef: "fld_1111111111111111"}, {Name: "b"}}}
	j, _, err := e.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: testConnector, Paths: []string{"/p/a", "/p/b"}, Make: mustJSON(made)})
	if err != nil {
		t.Fatal(err)
	}
	_, base := e.take(t, queue.KindFolder)
	// The runner also names a workspace, which is control's to name: it is
	// ignored, and the workspace the check promised is still made.
	res := queue.Result{FolderRefs: []string{"fld_aaaaaaaaaaaaaaaa", "fld_bbbbbbbbbbbbbbbb"}, Workspace: "ws_0000000000000000"}
	if code := e.finish(t, base, queue.Finished, "", res); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	ws := queue.WorkspaceOfJob(j.ID)
	got, found, err := e.st.Workspace(ids.WorkspaceID(ws))
	if err != nil || !found {
		t.Fatalf("workspace %s: %v %v", ws, found, err)
	}
	if got.Machine != testConnector || len(got.Folders) != 3 || got.Folders[0].FolderRef != "fld_aaaaaaaaaaaaaaaa" ||
		got.Folders[1].FolderRef != "fld_1111111111111111" || got.Folders[2].FolderRef != "fld_bbbbbbbbbbbbbbbb" || got.Folders[0].Folder != "" {
		t.Fatalf("the workspace made: %+v", got)
	}
	if id, hash, found, err := e.st.CreatedByKey(event.WorkspaceCreated, "$.workspace", "k1"); err != nil || !found || id != ws || hash != "h1" {
		t.Fatalf("by its key: %s %s %v %v", id, hash, found, err)
	}
	ended := waitEnded(t, e.q, j.ID)
	if r, _ := queue.ReadResult(ended.Result); r.Workspace != ws || r.Refused != "" {
		t.Fatalf("result: %s", ended.Result)
	}

	// The two typed folders are one folder on their machine.
	one := event.Event{Sandbox: &sb, Folders: []event.WorkspaceFolderEntry{{Name: "a"}, {Name: "b"}}}
	j2, _, err := e.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: testConnector, Paths: []string{"/p/a", "/p/a/"}, Make: mustJSON(one)})
	if err != nil {
		t.Fatal(err)
	}
	_, base = e.take(t, queue.KindFolder)
	res = queue.Result{FolderRefs: []string{"fld_aaaaaaaaaaaaaaaa", "fld_aaaaaaaaaaaaaaaa"}}
	if code := e.finish(t, base, queue.Finished, "", res); code != 200 {
		t.Fatalf("finish: %d", code)
	}
	ended = waitEnded(t, e.q, j2.ID)
	if r, _ := queue.ReadResult(ended.Result); r.Workspace != "" || r.Refused != "folders names the same folder twice" {
		t.Fatalf("result: %s", ended.Result)
	}
	if _, found, _ := e.st.Workspace(ids.WorkspaceID(queue.WorkspaceOfJob(j2.ID))); found {
		t.Fatal("a workspace of one folder twice was made")
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// failingRecord is a record whose next writes fail: fail of them store
// nothing, after of them store the event and then fail, as a control that
// stops right after the write.
type failingRecord struct {
	*store.Store
	mu          sync.Mutex
	fail, after int
}

func (r *failingRecord) AppendOnce(e event.Event) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fail > 0 {
		r.fail--
		return false, errFailingRecord
	}
	if r.after > 0 {
		r.after--
		r.Store.AppendOnce(e)
		return false, errFailingRecord
	}
	return r.Store.AppendOnce(e)
}

func (r *failingRecord) set(fail, after int) {
	r.mu.Lock()
	r.fail, r.after = fail, after
	r.mu.Unlock()
}

func (r *failingRecord) remainingFailures() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fail
}

var errFailingRecord = errors.New("the record is not written")

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// newFailingEnv is an outcomeEnv whose record can fail and whose queue
// runs on clock.
func newFailingEnv(t *testing.T) (*outcomeEnv, *failingRecord, *testClock) {
	t.Helper()
	clock := &testClock{t: time.Now().UTC()}
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), clock.now, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	rec := &failingRecord{Store: st}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, MaxWait: 200 * time.Millisecond, Record: rec})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); st.Close() })
	return &outcomeEnv{q: q, st: st, srv: srv, tok: enroll(t, srv, 4).Token, s: s}, rec, clock
}

// up runs e's finisher, as a control that is running, until the answered
// func stops it (a control that stops) or the test ends.
func (e *outcomeEnv) up(t *testing.T) (down func()) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { e.s.RunFinisher(stop); close(done) }()
	down = sync.OnceFunc(func() { close(stop); <-done })
	t.Cleanup(down)
	return down
}

// ended waits for job id to end, and answers it.
func (e *outcomeEnv) ended(t *testing.T, id string) queue.Job {
	t.Helper()
	var j queue.Job
	testwait.Until(t, "job "+id+" to end", func() bool {
		var err error
		j, err = e.q.Get(queue.DefaultTeam, id)
		return err == nil && j.Ended != nil
	})
	return j
}

// turnEnded waits for the record to hold turn job j's
// turn.ended, the finisher's last write for it. A turn.ended names no
// session, so it is read by its turn alone.
func (e *outcomeEnv) turnEnded(t *testing.T, j queue.Job) {
	t.Helper()
	testwait.Until(t, "the record to hold turn.ended for job "+j.ID, func() bool {
		_, ok, err := e.st.EventByID("", j.Turn, endedID(j.ID))
		if err != nil {
			t.Fatal(err)
		}
		return ok
	})
}

// The record first, the finish second, for every outcome kind. A finish
// whose outcome write fails, before or after the event is stored, leaves
// the job unfinished, never finished with no outcome. The finish is saved:
// its lease running out meanwhile changes nothing, another finish is
// refused, and once control's record works again (here, after a stop and a
// start) its finisher ends the job, with or without the runner sending the
// finish again. Each event is stored once.
func TestOutcomeBeforeFinish(t *testing.T) {
	for _, kind := range []string{queue.KindTurn, queue.KindFolder} {
		for _, stop := range []string{"before the event", "after the event"} {
			if kind == queue.KindTurn && stop == "after the event" {
				continue // the run is ended by then, so the next pass ends the job at once
			}
			for _, by := range []string{"runner sending it again", "start alone"} {
				t.Run(kind+" stopped "+stop+", ended at the "+by, func(t *testing.T) {
					e, rec, clock := newFailingEnv(t)
					down := e.up(t)
					var res queue.Result
					switch kind {
					case queue.KindTurn:
						if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
							t.Fatal(err)
						}
					case queue.KindFolder:
						if _, _, err := e.q.RegisterFolder(queue.DefaultTeam, queue.FolderRequest{Machine: testConnector, Paths: []string{"/x"}}); err != nil {
							t.Fatal(err)
						}
						res = queue.Result{FolderRef: "fld_0123456789abcdef"}
					}
					j, base := e.take(t, kind)
					if kind == queue.KindTurn {
						openRun(t, e.st, j)
					}
					if stop == "before the event" {
						rec.set(1<<30, 0)
					} else {
						rec.set(0, 1<<30)
					}
					if code := e.finish(t, base, queue.Finished, "", res); code != 500 {
						t.Fatalf("finish with the write failing: %d", code)
					}
					if j, _ = e.q.Get(queue.DefaultTeam, j.ID); j.Ended != nil {
						t.Fatalf("the job ended with no outcome in the record: %s %s", j.State, j.Result)
					}
					// The lease runs out while the outcome cannot be written.
					clock.add(time.Hour)
					if _, err := e.q.Sweep(); err != nil {
						t.Fatal(err)
					}
					if j, _ = e.q.Get(queue.DefaultTeam, j.ID); j.Ended != nil {
						t.Fatalf("a saved finish's job expired: %s %s", j.State, j.Reason)
					}
					other := res
					other.Error = "another"
					if code := e.finish(t, base, queue.Finished, "", other); code != 409 {
						t.Fatalf("another finish: %d", code)
					}
					down() // control stops; when it starts, its record works
					rec.set(0, 0)
					e.up(t)
					switch by {
					case "runner sending it again":
						if code := e.finish(t, base, queue.Finished, "", res); code != 200 {
							t.Fatalf("the same finish again: %d", code)
						}
					}
					j = e.ended(t, j.ID)
					if j.State != queue.Finished {
						t.Fatalf("job %s %s", j.State, j.Reason)
					}
					switch kind {
					case queue.KindTurn:
						// The finisher writes turn.ended after the job's end
						// (endAccepted), so the job can read as ended before
						// it. Wait for it: a failure armed below is for the
						// finish sent after, not for the finisher's last write.
						e.turnEnded(t, j)
						if k := e.kinds(t, j.Session); k[event.RunEnded] != 1 {
							t.Fatalf("the record holds %v", k)
						}
					case queue.KindFolder:
						if _, ok, err := e.st.EventByID("", "", registeredID("fld_0123456789abcdef", testConnector)); err != nil || !ok {
							t.Fatalf("no folder.registered (%v)", err)
						}
					}
					// A finish of a job already finished writes nothing.
					rec.set(1, 0)
					code := e.finish(t, base, queue.Finished, "", res)
					if left := rec.remainingFailures(); code != 200 || left != 1 {
						t.Fatalf("a finish already accepted: %d, writes %d", code, 1-left)
					}
				})
			}
		}
	}
}

// A turn's finish saved before control stopped, and the runner sending it
// again just as control starts: the start's finisher and the finish route
// meet on the same saved finish. Only the finisher ends it, from the saved
// finish, so the turn's run is ended once. 50 rounds.
func TestRestartAndFinishRouteRace(t *testing.T) {
	e, _, _ := newFailingEnv(t)
	for i := range 50 {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		j, base := e.take(t, queue.KindTurn)
		openRun(t, e.st, j)
		res, _ := json.Marshal(queue.Result{Session: j.Session, Output: fmt.Sprint(i)})
		call := FinishCall{Number: 1, Status: queue.Finished, Result: res}
		// Saved before the stop: what the route did then.
		held, err := e.q.Get(queue.DefaultTeam, j.ID)
		if err != nil || len(held.Attempts) != 1 {
			t.Fatalf("round %d: %+v %v", i, held.Attempts, err)
		}
		if _, _, err := e.q.Accept(held.Attempts[0].Runner, held.Attempts[0].ID, 1, call.finish()); err != nil {
			t.Fatal(err)
		}
		got := make(chan int, 1)
		go func() { got <- sendQuiet(e.srv, e.tok, base+"/finish", call) }()
		down := e.up(t) // control starts as the finish arrives
		code := <-got
		j = e.ended(t, j.ID)
		down()
		if code != 200 || j.State != queue.Finished {
			t.Fatalf("round %d: finish %d, job %s %s", i, code, j.State, j.Reason)
		}
		if k := e.kinds(t, j.Session); k[event.RunEnded] != 1 {
			t.Fatalf("round %d: the record holds %v", i, k)
		}
		if kept, _ := queue.ReadResult(j.Result); kept.Output != fmt.Sprint(i) {
			t.Fatalf("round %d: the job keeps %s", i, j.Result)
		}
	}
}

// Two different finishes of one attempt sent at once: one is the job's,
// the other is refused, the job keeps the one taken, never the refused one's, and
// the turn's run is ended once.
func TestRacingFinishes(t *testing.T) {
	e, _, _ := newFailingEnv(t)
	e.up(t)
	for i := range 20 {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		j, base := e.take(t, queue.KindTurn)
		openRun(t, e.st, j)
		codes := make([]int, 2)
		var wg sync.WaitGroup
		for k, to := range []string{"A", "B"} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b, _ := json.Marshal(queue.Result{Output: to})
				codes[k] = sendQuiet(e.srv, e.tok, base+"/finish", FinishCall{Number: 1, Status: queue.Finished, Result: b})
			}()
		}
		wg.Wait()
		if !(codes[0] == 200 && codes[1] == 409 || codes[0] == 409 && codes[1] == 200) {
			t.Fatalf("round %d: answers %v, want one 200 and one 409", i, codes)
		}
		j, _ = e.q.Get(queue.DefaultTeam, j.ID)
		kept, _ := queue.ReadResult(j.Result)
		if want := map[bool]string{true: "A", false: "B"}[codes[0] == 200]; kept.Output != want {
			t.Fatalf("round %d: the job kept %q, want %q, the one taken", i, kept.Output, want)
		}
		if k := e.kinds(t, j.Session); k[event.RunEnded] != 1 {
			t.Fatalf("round %d: the record holds %v", i, k)
		}
	}
}

// A reader that polls a job while it finishes never sees it ended without
// its outcome in the record.
func TestNoFinishedJobWithoutOutcome(t *testing.T) {
	e, _, _ := newFailingEnv(t)
	e.up(t)
	for i := range 20 {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
			t.Fatal(err)
		}
		j, base := e.take(t, queue.KindTurn)
		openRun(t, e.st, j)
		stop, seen := make(chan struct{}), make(chan error, 1)
		go func() {
			for {
				select {
				case <-stop:
					seen <- nil
					return
				default:
				}
				got, err := e.q.Get(queue.DefaultTeam, j.ID)
				if err == nil && got.Ended != nil {
					if k, err := e.st.OpenHoldsOfTurn(got.Turn); err != nil || len(k) != 0 {
						seen <- fmt.Errorf("round %d: ended with its run open: %v", i, err)
						return
					}
				}
			}
		}()
		if code := e.finish(t, base, queue.Finished, "", queue.Result{Session: j.Session}); code != 200 {
			t.Fatalf("finish: %d", code)
		}
		close(stop)
		if err := <-seen; err != nil {
			t.Fatal(err)
		}
	}
}

// sendQuiet posts body to path as send does, from any goroutine: it
// answers the status, or 0 when the call fails.
func sendQuiet(srv *httptest.Server, tok, path string, body any) int {
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", srv.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	resp.Body.Close()
	return resp.StatusCode
}

// startFinisher runs s's finisher until the test ends, stopped before the
// queue and the record close.
func startFinisher(t *testing.T, s *Server) {
	t.Helper()
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { s.RunFinisher(stop); close(done) }()
	t.Cleanup(func() { close(stop); <-done })
}

// The snapshot route is retired (0.5.1): no runner of 0.5 asks for one, so
// an attempt's snapshot request is not a route.
func TestSnapshotRouteRetired(t *testing.T) {
	e := newOutcomeEnv(t)
	if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	_, base := e.take(t, queue.KindTurn)
	if code := send(t, e.srv, e.tok, "POST", base+"/snapshot", AttemptCall{Number: 1}, nil); code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
		t.Fatalf("snapshot: %d, want no route", code)
	}
}

// waitEnded waits for the finisher to end job id, and answers it as it then
// is.
func waitEnded(t *testing.T, q *queue.Queue, id string) queue.Job {
	t.Helper()
	var j queue.Job
	testwait.Until(t, "the finisher to end job "+id, func() bool {
		var err error
		j, err = q.Get(queue.DefaultTeam, id)
		if err != nil {
			t.Fatal(err)
		}
		return j.Ended != nil
	})
	return j
}

// A workspace of two typed folders whose runner answered one reference is
// refused, never made with a folder that has no reference (CodeRabbit,
// 2026-12-03): every typed folder needs its own.
func TestMadeWorkspaceNeedsEveryReference(t *testing.T) {
	two := event.Event{Folders: []event.WorkspaceFolderEntry{{Name: "a"}, {Name: "b"}}}
	j := queue.Job{ID: "job_0123456789abcdef", Spec: queue.Spec{Machine: "con_0123456789abcdef"}}
	if e, refused := madeWorkspace(two, []string{"fld_0123456789abcdef"}, j, time.Now()); refused == "" {
		t.Fatalf("made with too few references: %+v", e.Folders)
	}
	if _, refused := madeWorkspace(two, []string{"fld_0123456789abcdef", "fld_fedcba9876543210"}, j, time.Now()); refused != "" {
		t.Fatalf("refused with every reference: %s", refused)
	}
	if _, refused := madeWorkspace(event.Event{}, nil, j, time.Now()); refused == "" {
		t.Fatal("made with no folder")
	}
}
