package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
)

// bigList is a store and queue the shape of a coordinator's: one session of
// bigTurns turns, each with replies, tool calls and a run, and small
// sessions beside it.
type bigList struct {
	st  *store.Store
	q   *queue.Queue
	api *API
}

func newBigList(tb testing.TB, bigTurns, small int) *bigList {
	tb.Helper()
	dir := tb.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		tb.Fatal(err)
	}
	q, err := queuetest.Open(filepath.Join(dir, "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { q.Close(); st.Close() })
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	n := 0
	var batch []event.Event
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if _, err := st.AppendOnceAll(batch); err != nil {
			tb.Fatal(err)
		}
		batch = batch[:0]
	}
	add := func(e event.Event) {
		n++
		e.ID = fmt.Sprintf("e-%d", n)
		e.Time = t0.Add(time.Duration(n) * time.Second)
		batch = append(batch, e)
		if len(batch) >= 2000 {
			flush()
		}
	}
	turn := func(sess string, i, replies int) {
		tid := fmt.Sprintf("t_%s_%d", sess, i)
		add(event.Event{Kind: event.TurnStarted, Session: sess, Turn: tid, Text: "do it", Harness: "claude", Folder: "/f", Workspace: "ws_" + sess})
		hold := "h_" + tid
		add(event.Event{Kind: event.RunStarted, Session: sess, Turn: tid, Hold: hold, Harness: "claude", Folder: "/f"})
		cost, done := 0.01, true
		for r := 0; r < replies; r++ {
			add(event.Event{Kind: event.ModelRequested, Session: sess, Turn: tid, Client: "claude-cli/2.1"})
			add(event.Event{Kind: event.ModelResponded, Session: sess, Turn: tid, Client: "claude-cli/2.1",
				Usage: &event.Usage{InputTokens: 10, OutputTokens: 2}, CostUSD: &cost, CostComplete: &done})
		}
		if i%4 == 0 {
			ap := "ap_" + tid
			add(event.Event{Kind: event.ApprovalRequested, Session: sess, Turn: tid, Approval: ap})
			add(event.Event{Kind: event.ApprovalDecided, Session: sess, Turn: tid, Approval: ap})
		}
		code := 0
		add(event.Event{Kind: event.RunEnded, Session: sess, Turn: tid, Hold: hold, ExitCode: &code})
		j, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f", Session: ids.SessionID(sess), Prompt: "do it"}, queue.Links{})
		if err != nil {
			tb.Fatal(err)
		}
		if _, err := q.Cancel(queue.DefaultTeam, j.ID); err != nil {
			tb.Fatal(err)
		}
	}
	for i := 0; i < small; i++ {
		sess := fmt.Sprintf("s_small%04d", i)
		add(event.Event{Kind: event.SessionCreated, Session: sess, Workspace: "ws_" + sess})
		for k := 0; k < 3; k++ {
			turn(sess, k, 3)
		}
	}
	for i := 0; i < bigTurns; i++ {
		turn("s_big", i, 20)
	}
	flush()
	a, err := New(Config{Store: st, Keys: keysIn(q, token), Port: "1", BaseURL: "http://127.0.0.1:1", Queue: q})
	if err != nil {
		tb.Fatal(err)
	}
	return &bigList{st: st, q: q, api: a}
}

// list is one GET /api/v0/sessions, after one new event, as the cockpit asks
// for it after events arrive.
func (b *bigList) list(tb testing.TB, i int) {
	if _, _, err := b.st.Append(event.Event{ID: fmt.Sprintf("x-%d", i), Kind: event.ModelRequested, Session: "s_big", Turn: "t_s_big_0", Time: time.Now()}); err != nil {
		tb.Fatal(err)
	}
	r := httptest.NewRequest("GET", "http://127.0.0.1:1/api/v0/sessions", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	b.api.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		tb.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
}

// GET /api/v0/sessions on a store with one session of 2,000 turns and 300
// small ones. 0.7.1: 10.8 ms a list before the held calls were read by the
// page's turns (7.3 ms of it reading every approval in the record), 5.8 ms
// after, one synced append per list included.
func BenchmarkSessionsListBigSession(b *testing.B) {
	l := newBigList(b, 2000, 300)
	l.list(b, -1) // the first fold, from the start
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.list(b, i)
	}
}

// GET /api/v0/sessions on a store of 3,000 sessions of three turns each, a
// page of 100, as the cockpit asks for it after events arrive. It holds the
// cost of mine (sessionsMine): two reads of the queue for the page, never
// one per row.
func BenchmarkSessionsListThousands(b *testing.B) {
	l := newBigList(b, 1, 3000)
	l.list(b, -1) // the first fold, from the start
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		l.list(b, i)
	}
}
