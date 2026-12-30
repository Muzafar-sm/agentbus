package jobs

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// A runner's turn reaches the control plane's record once, without the
// runner's path, and only for the runner's own current attempt.
func TestRecordRoute(t *testing.T) {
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
	a, b := enroll(t, srv, 1), enrollOther(t, srv, 1)
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, a.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
		t.Fatalf("take: %d", code)
	}
	turn, session := taken.Job.Turn, taken.Job.Session
	if session == "" || turn == "" || turn == taken.Attempt.ID {
		t.Fatalf("the turn job's session %q and turn %q", session, turn)
	}
	path := "/api/v0/runner/attempts/" + taken.Attempt.ID + "/record"
	evIn := func(id string, kind event.Kind, session, turn string) json.RawMessage {
		b, _ := json.Marshal(event.Event{ID: id, Kind: kind, Time: time.Now().UTC(), Session: session, Turn: turn,
			Folder: "/runner/worktrees/job_1", FolderRef: "fld_0123456789abcdef", Text: "p1",
			AgentID: "a_sender", Origin: &event.Origin{Kind: event.OriginAsked, Turn: "t_sender"},
			From: &event.Caller{Kind: event.CallerAgent, ID: "a_sender"}, To: "a_sender", For: &event.Owner{ID: "own_sender"}})
		return b
	}
	ev := func(id string, kind event.Kind, turn string) json.RawMessage { return evIn(id, kind, session, turn) }
	batch := RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_1", event.TurnStarted, turn), ev("evt_2", event.RunEnded, turn)}}
	var ack RecordAck
	if code := send(t, srv, a.Token, "POST", path, batch, &ack); code != 200 || ack.Stored != 2 {
		t.Fatalf("record: %d %+v", code, ack)
	}
	if code := send(t, srv, a.Token, "POST", path, batch, &ack); code != 200 || ack.Stored != 0 {
		t.Fatalf("the same batch again: %d %+v", code, ack)
	}
	// The two runners' runner.enrolled and the turn's turn.asked are in no session.
	recs, _ := st.After(0, store.Filter{Session: session, Only: true}, 100)
	if len(recs) != 2 {
		t.Fatalf("%d events stored, want 2", len(recs))
	}
	if all, _ := st.After(0, store.Filter{}, 100); len(all) != 5 || !strings.Contains(string(all[0].Data), `"kind":"runner.enrolled","time"`) || !strings.Contains(string(all[0].Data), `"runner":"`+testConnector+`"`) || strings.Contains(string(all[0].Data), a.Runner.ID) {
		t.Fatalf("%d events, first %s", len(all), all[0].Data)
	}
	for _, r := range recs {
		var e event.Event
		json.Unmarshal(r.Data, &e)
		if e.Folder != "" || e.FolderRef == "" {
			t.Fatalf("stored %s", r.Data)
		}
		if e.To != "claude" || e.From == nil || e.From.Kind != event.CallerPerson || string(e.From.ID) != st.Owner() || e.For == nil || string(e.For.ID) != st.Owner() {
			t.Fatalf("sender's identity was kept: from=%+v to=%s for=%+v", e.From, e.To, e.For)
		}
	}
	for name, c := range map[string]struct {
		tok  string
		body RecordBatch
		want int
	}{
		"another turn":    {a.Token, RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_3", event.TurnStarted, "t_other")}}, 400},
		"no id":           {a.Token, RecordBatch{Number: 1, Events: []json.RawMessage{ev("", event.TurnStarted, turn)}}, 400},
		"another runner":  {b.Token, RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_4", event.TurnStarted, turn)}}, 404},
		"another attempt": {a.Token, RecordBatch{Number: 2, Events: []json.RawMessage{ev("evt_5", event.TurnStarted, turn)}}, 409},
		"another session": {a.Token, RecordBatch{Number: 1, Events: []json.RawMessage{evIn("evt_6", event.SessionRenamed, "s_other", turn)}}, 400},
		"a drop marker":   {a.Token, RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_9", event.EventsDropped, turn)}}, 400},
		"two sessions": {a.Token, RecordBatch{Number: 1, Events: []json.RawMessage{ev("evt_7", event.TurnStarted, turn),
			evIn("evt_8", event.TurnStarted, "s_other", turn)}}, 400},
	} {
		if code := send(t, srv, c.tok, "POST", path, c.body, nil); code != c.want {
			t.Errorf("%s: %d, want %d", name, code, c.want)
		}
	}
}

func TestRunnerIdentityBeforeStart(t *testing.T) {
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok, Record: st})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	t.Cleanup(func() { srv.Close(); q.Close(); st.Close() })
	startFinisher(t, s)
	runner := enroll(t, srv, 1)
	makeJob(t, q, queue.Spec{Harness: "claude", AgentID: "a_target", AgentBox: "none", Folder: "/x", Prompt: "hi"})
	var taken TakenWork
	if code := send(t, srv, runner.Token, "POST", "/api/v0/runner/take", TakeRequest{Protocol: ProtocolVersion, Lane: queue.LaneInteractive}, &taken); code != 200 {
		t.Fatalf("take: %d", code)
	}
	if _, _, err := st.Append(event.Event{ID: "other-start", Kind: event.TurnStarted,
		Session: "other-session", Turn: "other-turn", AgentID: "a_other"}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(event.Event{ID: "before-start", Kind: event.ModelRequested,
		Session: taken.Job.Session, Turn: taken.Job.Turn, AgentID: "a_sender",
		Origin: &event.Origin{Kind: event.OriginAsked, Session: "other-session", Turn: "other-turn"}})
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/v0/runner/attempts/" + taken.Attempt.ID + "/record"
	var ack RecordAck
	if code := send(t, srv, runner.Token, "POST", path, RecordBatch{Number: 1, Events: []json.RawMessage{raw}}, &ack); code != 200 || ack.Stored != 1 {
		t.Fatalf("record: %d %+v", code, ack)
	}
	records, err := st.After(0, store.Filter{Turn: taken.Job.Turn}, 10)
	if err != nil || len(records) != 2 || records[0].Kind != event.TurnAsked { // control's own, then the runner's
		t.Fatalf("recorded events: %d %v", len(records), err)
	}
	var e event.Event
	if err := json.Unmarshal(records[1].Data, &e); err != nil {
		t.Fatal(err)
	}
	if e.From == nil || e.From.Kind != event.CallerPerson || string(e.From.ID) != st.Owner() ||
		e.To != "a_target" || e.AgentID != "a_target" || e.Origin != nil || e.For == nil || string(e.For.ID) != st.Owner() {
		t.Fatalf("identity before start: from=%+v to=%s for=%+v agent=%s origin=%+v", e.From, e.To, e.For, e.AgentID, e.Origin)
	}
}

// B15: TestRecordRouteReview retired with the review kind. A turn's runner may
// record only in the turn's own session; that scoping is covered by
// TestRecordRoute, now that a review is a normal turn.

// A turn whose runner was lost while it ran has its hold closed in the
// record, unsettled, so the session takes its next turn; a turn still
// running keeps its hold.
func TestCloseLost(t *testing.T) {
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return now }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close(); st.Close() })
	rn, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken("tok"), nil)
	if err != nil {
		t.Fatal(err)
	}
	var turns, attempts []string
	var sessions []string
	for range 2 {
		j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{})
		if err != nil {
			t.Fatal(err)
		}
		_, a, ok, err := q.Take(rn.ID, 30*time.Second, queue.LaneInteractive)
		if err != nil || !ok {
			t.Fatalf("take: %v %v", ok, err)
		}
		if _, _, err := q.Start(rn.ID, a.ID, a.Number, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		if _, _, err := st.Append(event.Event{ID: queue.NewID("evt_"), Kind: event.RunStarted, Time: now, Session: j.Session, Turn: j.Turn}); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, a.ID)
		turns, sessions = append(turns, j.Turn), append(sessions, j.Session)
	}
	if n, err := CloseLost(q, st, now); err != nil || n != 0 {
		t.Fatalf("before any lease ran out: %d %v", n, err)
	}
	// The second turn's runner still beats; the first's does not.
	now = now.Add(20 * time.Second)
	if _, _, err := q.Heartbeat(rn.ID, attempts[1], 1, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	now = now.Add(20 * time.Second)
	if _, err := q.Sweep(); err != nil {
		t.Fatal(err)
	}
	if n, err := CloseLost(q, st, now); err != nil || n != 1 {
		t.Fatalf("closed %d %v, want 1", n, err)
	}
	for i, open := range []bool{false, true} {
		c, err := st.Continuation(sessions[i])
		if err != nil || c.Open != open {
			t.Fatalf("session %d open %v, want %v (%v)", i, c.Open, open, err)
		}
	}
	if n, _ := CloseLost(q, st, now); n != 0 {
		t.Fatalf("closed again: %d", n)
	}
}

// A runner records the writes a turn's wall refused, in the batch that
// carries the turn's run.ended.
func TestRunnerKindsHasWallRefused(t *testing.T) {
	if !RunnerKinds[event.WallRefused] {
		t.Fatal("wall.refused is not an event a runner may send")
	}
}

// No runner sends an approval: no call waits for a person.
func TestRunnerSendsNoApproval(t *testing.T) {
	if RunnerKinds[event.ApprovalRequested] || RunnerKinds[event.ApprovalDecided] {
		t.Fatal("a runner may still send an approval event")
	}
}
