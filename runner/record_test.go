package runner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A fake control for the record route: it keeps the event ids it is sent, and
// refuses a batch over the protocol's limit as the real one does.
type fakeControl struct {
	mu      sync.Mutex
	events  map[string]bool
	refused int
}

func (f *fakeControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/record") {
		var b jobs.RecordBatch
		if json.NewDecoder(r.Body).Decode(&b) != nil || len(b.Events) > jobs.MaxBatch {
			f.refused++
			markControl(w)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		for _, e := range b.Events {
			var ev struct{ ID string }
			json.Unmarshal(e, &ev)
			f.events[ev.ID] = true
		}
		json.NewEncoder(w).Encode(jobs.RecordAck{Stored: len(b.Events)})
	}
}

// A runner holds no secret, so it sends none of its model calls: control's
// relay recorded each from its own copy. It sends the turn's own events and,
// of a call's events, only those its gateway made itself (a refused tool
// call, a failed replay, a call it refused before the relay).
func TestForwardLeavesRelayedCallsToControl(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := st.KeepCall(body.Call{Exchange: "x-run-1", Session: "s1", Vendor: "anthropic", Time: now, Size: 2,
		Request: body.Request{Top: json.RawMessage(`{}`), Pieces: []body.Piece{{Kind: body.Message, Label: "user", JSON: json.RawMessage(`{"a":1}`)}}}}); err != nil {
		t.Fatal(err)
	}
	if err := st.KeepReply(body.Reply{Exchange: "x-run-1", Status: 200, Stop: "end_turn", Time: now, Message: json.RawMessage(`{"b":2}`)}); err != nil {
		t.Fatal(err)
	}
	evs := []event.Event{
		{ID: "own-start", Kind: event.TurnStarted},
		{ID: "gw-end", Kind: event.TurnCompleted, Exchange: "x-run-1"},
		{ID: "gw-req", Kind: event.ModelRequested, Exchange: "x-run-1"},
		{ID: "gw-tool", Kind: event.ToolRequested, Exchange: "x-run-1"},
		{ID: "gw-refused", Kind: event.ToolRefused, Exchange: "x-run-1"},
		{ID: "gw-replay", Kind: event.ReplayFailed, Exchange: "x-run-1"},
		{ID: "gw-shortened", Kind: event.HistoryShortened, Exchange: "x-run-1"},
		{ID: "gw-compacted", Kind: event.HistoryCompacted, Exchange: "x-run-1"},
		{ID: "gw-resp", Kind: event.ModelResponded, Exchange: "x-run-1"},
		{ID: "un-req", Kind: event.ModelRequested, Exchange: "x-run-2"},
		{ID: "un-resp", Kind: event.ModelResponded, Exchange: "x-run-2", Status: 502, Error: "the vendor could not be reached (dial)"},
		// A call the runner's gateway refused on its own, before the relay:
		// no credential, sent nowhere, so control never saw it (relayOnly).
		{ID: "gw-callrefused", Kind: event.CallRefused, Exchange: "x-run-2"},
		{ID: "own-closed", Kind: event.RunEnded},
	}
	for _, e := range evs {
		e.Time, e.Session, e.Turn = now, "s1", "t_1"
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	fc := &fakeControl{events: map[string]bool{}}
	srv := httptest.NewServer(fc)
	r := &Runner{cfg: Config{Queue: srv.URL, Store: st, Forward: true, NoSecrets: true, Logf: t.Logf, HTTP: srv.Client()}, token: "tok"}
	at := &attempt{r: r}
	at.a.ID, at.a.Number = "t_1", 1
	at.forward(context.Background(), "s1", true)
	srv.Close()
	st.Close()
	var sent []string
	for id := range fc.events {
		sent = append(sent, id)
	}
	want := map[string]bool{"own-start": true, "gw-refused": true, "gw-replay": true, "gw-shortened": true, "gw-compacted": true, "gw-callrefused": true, "own-closed": true}
	if len(fc.events) != len(want) {
		t.Fatalf("sent events %v, want the %d a no-secret runner sends", sent, len(want))
	}
	for id := range want {
		if !fc.events[id] {
			t.Fatalf("%s was not sent: %v", id, sent)
		}
	}
}

// call.refused carries an exchange, so a runner's gateway that refuses a call
// on its own (no credential, sent nowhere) must forward it even in no-secrets
// mode, else that refusal is missing from control's record.
func TestRelayOnlyHasCallRefused(t *testing.T) {
	if !relayOnly[event.CallRefused] {
		t.Fatal("call.refused is not forwarded to control")
	}
}

// Who records a call is one rule per turn (jobs/own.go): a turn on its tool's
// own login sent its calls to the vendor from this runner's gateway, so the
// runner sends every event of them, their plan readings too, and control's
// relay, which never saw them, records none. With the forward of a key turn
// (TestForwardLeavesRelayedCallsToControl) each call is recorded exactly
// once under each access.
func TestForwardSendsOwnLoginCalls(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	evs := []event.Event{
		{ID: "own-start", Kind: event.TurnStarted},
		{ID: "gw-req", Kind: event.ModelRequested, Exchange: "x-run-1"},
		{ID: "gw-tool", Kind: event.ToolRequested, Exchange: "x-run-1"},
		{ID: "gw-resp", Kind: event.ModelResponded, Exchange: "x-run-1"},
		{ID: "gw-plan", Kind: event.PlanUsage, Exchange: "x-run-1", Plan: &event.Plan{Subscription: "claude", Window: "7d"}},
		{ID: "gw-svc", Kind: event.VendorCalled, Exchange: "x-run-2"},
		{ID: "gw-refused", Kind: event.ToolRefused, Exchange: "x-run-1"},
		{ID: "own-closed", Kind: event.RunEnded},
		// The run's agent's probe, such as claude's quota check: no turn,
		// the run named instead (review t_efa3bbead6fe2aff P1).
		{ID: "gw-probe-req", Kind: event.ModelRequested, Exchange: "x-run-3", Probe: true, Run: "t_1"},
		{ID: "gw-probe-resp", Kind: event.ModelResponded, Exchange: "x-run-3", Probe: true, Run: "t_1"},
	}
	for _, e := range evs {
		e.Time, e.Session = now, "s1"
		if e.Run == "" {
			e.Turn = "t_1"
		}
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	// Another run's probe in the same session is not this run's.
	if _, _, err := st.Append(event.Event{ID: "other-probe", Kind: event.ModelRequested, Time: now, Session: "s1", Exchange: "x-run-9", Probe: true, Run: "t_2"}); err != nil {
		t.Fatal(err)
	}
	fc := &fakeControl{events: map[string]bool{}}
	srv := httptest.NewServer(fc)
	r := &Runner{cfg: Config{Queue: srv.URL, Store: st, Forward: true, NoSecrets: true, Logf: t.Logf, HTTP: srv.Client()}, token: "tok"}
	at := &attempt{r: r}
	at.a.ID, at.a.Number, at.a.OwnLogin = "t_1", 1, true
	at.job.Turn = "t_1"
	at.forward(context.Background(), "s1", true)
	srv.Close()
	st.Close()
	if fc.events["other-probe"] {
		t.Error("another run's probe was sent")
	}
	if len(fc.events) != len(evs) {
		t.Fatalf("sent %d events, want all %d of an own-login turn: %v", len(fc.events), len(evs), fc.events)
	}
	for _, e := range evs {
		if !fc.events[e.ID] {
			t.Errorf("%s was not sent", e.ID)
		}
	}
}

// The path alone ties an own-login turn's call to it: the session and turn
// of an attempt this runner runs on its tool's own login, with the account
// key its latest probe read for that harness, and nothing else.
func TestOwnLoginTurnByPath(t *testing.T) {
	acct := strings.Repeat("cd", 32)
	r := &Runner{attempts: map[string]*attempt{}, probed: []harness.Report{
		{Name: "claude", Installed: true, Login: harness.LoginYes, Account: acct},
		{Name: "codex", Installed: true, Login: harness.LoginYes},
	}}
	add := func(id, session, turn, h string, own bool) {
		at := &attempt{r: r}
		at.a.OwnLogin = own
		at.job.Kind, at.job.Session, at.job.Turn, at.job.Spec.Harness = queue.KindTurn, session, turn, h
		r.attempts[id] = at
	}
	add("a1", "s1", "t_own", "claude", true)
	add("a2", "s1", "t_key", "claude", false)
	add("a3", "s2", "t_cx", "codex", true)
	add("a4", "s3", "t_ended", "claude", true)
	// Its agent has ended: the vendor is closed to it (review
	// t_efa3bbead6fe2aff P1: an ended turn's calls still went through).
	r.CloseOwnLogin("s3", "t_ended")
	for _, c := range []struct {
		session, turn, h, account string
		ok                        bool
	}{
		{"s1", "t_own", "claude", acct, true},
		{"s2", "t_cx", "codex", "", true},
		{"s1", "t_key", "", "", false},
		{"s2", "t_own", "", "", false},
		{"s1", "", "", "", false},
		{"s1", "t_gone", "", "", false},
		{"s3", "t_ended", "", "", false},
	} {
		h, account, ok := r.OwnLoginTurn(c.session, c.turn)
		if h != c.h || account != c.account || ok != c.ok {
			t.Errorf("%s %s: %q %q %v", c.session, c.turn, h, account, ok)
		}
	}
}

// A turn's start reads its program's version from the latest probe (#347),
// by the harness's name: none before the first probe, and none for a program
// the probe did not find or that gave no version.
func TestProgramVersionIsTheProbesReading(t *testing.T) {
	r := &Runner{}
	if v := r.ProgramVersion("opencode"); v != "" {
		t.Errorf("before a probe: %q", v)
	}
	r.probed = []harness.Report{
		{Name: "codex", Installed: true, Version: "0.174.0", Login: harness.LoginUnknown},
		{Name: "opencode", Installed: true, Version: "1.19.6", Login: harness.LoginUnknown},
		{Name: "agy", Installed: true, Login: harness.LoginUnknown},
		{Name: "claude"},
	}
	for name, want := range map[string]string{"opencode": "1.19.6", "codex": "0.174.0", "agy": "", "claude": "", "shell": ""} {
		if v := r.ProgramVersion(name); v != want {
			t.Errorf("%s: %q, want %q", name, v, want)
		}
	}
}

// recordAndFinish is a control that keeps the event ids it is sent and
// answers every other call, finish included.
type recordAndFinish struct {
	fakeControl
	finished int
}

func (c *recordAndFinish) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/record"):
		c.fakeControl.ServeHTTP(w, r)
	case strings.HasSuffix(r.URL.Path, "/finish"):
		c.mu.Lock()
		c.finished++
		c.mu.Unlock()
		json.NewEncoder(w).Encode(queue.Job{})
	default:
		w.Write([]byte(`{}`))
	}
}

// A runner that stops with an own-login turn's end kept on disk (control
// away): the next runner sends that turn's calls and plan readings before its
// finish, as the first would have. Control's relay never saw them (review
// t_bdc2e8b26a83de87 P1: the kept end lost the turn's own-login flag, so the
// next runner left every call out as the relay's).
func TestKeptOwnLoginEndSendsItsCalls(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now().UTC()
	evs := []event.Event{
		{ID: "own-start", Kind: event.TurnStarted},
		{ID: "gw-req", Kind: event.ModelRequested, Exchange: "x-run-1"},
		{ID: "gw-resp", Kind: event.ModelResponded, Exchange: "x-run-1"},
		{ID: "gw-plan", Kind: event.PlanUsage, Exchange: "x-run-1", Plan: &event.Plan{Subscription: "claude", Window: "7d"}},
		{ID: "own-closed", Kind: event.RunEnded},
	}
	for _, e := range evs {
		e.Time, e.Session, e.Turn = now, "s1", "t_1"
		if _, _, err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	finishes := t.TempDir()
	runnerAt := func(h http.Handler) *Runner {
		srv := httptest.NewServer(h)
		t.Cleanup(srv.Close)
		return &Runner{cfg: Config{Queue: srv.URL, Store: st, Forward: true, NoSecrets: true, Finishes: finishes, Logf: t.Logf, HTTP: srv.Client()},
			token: "tok", heartbeat: time.Hour}
	}
	// The first runner keeps the turn's end and is gone: control never
	// answered it.
	first := runnerAt(http.NotFoundHandler())
	at := &attempt{r: first, session: "s1", cancel: make(chan struct{}), stale: make(chan struct{})}
	at.job = queue.Job{ID: "job_1", Kind: queue.KindTurn, Turn: "t_1", Session: "s1"}
	// As control's start pinned it (queue.Attempt.OwnLogin): the kept end
	// keeps the attempt, so the decision goes with it.
	at.a.ID, at.a.Number, at.a.OwnLogin = "att_1", 1, true
	first.keep(at, queue.Finish{Status: queue.Finished, Session: "s1", Result: []byte(`{"state":"finished"}`)})

	control := &recordAndFinish{fakeControl: fakeControl{events: map[string]bool{}}}
	second := runnerAt(control)
	var wg sync.WaitGroup
	second.sendKept(context.Background(), &wg)
	wg.Wait()
	control.mu.Lock()
	defer control.mu.Unlock()
	if control.finished == 0 {
		t.Fatal("the kept end was not sent")
	}
	for _, e := range evs {
		if !control.events[e.ID] {
			t.Errorf("%s was not sent with the kept own-login end", e.ID)
		}
	}
}
