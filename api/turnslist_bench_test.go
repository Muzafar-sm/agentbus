package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/queue/queuetest"
	"github.com/staysup/agentbus/store"
)

// GET /api/v0/turns?limit=100 on a record of 2,000 turns of 20 calls each,
// with 20 turns waiting. With 10,000 turns (2026-12-27, M1 Pro): 28 ms a page,
// 17 ms for one session's, the same with and without each turn's machine.
func BenchmarkTurnsList(b *testing.B) {
	dir := b.TempDir()
	st, err := store.Open(filepath.Join(dir, "events.db"))
	if err != nil {
		b.Fatal(err)
	}
	q, err := queuetest.Open(filepath.Join(dir, "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { q.Close(); st.Close() })
	t0, n := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), 0
	var batch []event.Event
	add := func(e event.Event) {
		n++
		e.ID, e.Time = fmt.Sprintf("e-%d", n), t0.Add(time.Duration(n)*time.Second)
		batch = append(batch, e)
	}
	body, cost, done, code := strings.Repeat("x", 1000), 0.01, true, 0
	for i := range 2000 {
		s, t := fmt.Sprintf("s_%d", i%20), fmt.Sprintf("t_%d", i)
		add(event.Event{Kind: event.TurnAsked, Turn: t, JobSession: s})
		add(event.Event{Kind: event.TurnTaken, Turn: t, JobSession: s, Runner: "con_00000000000000aa"})
		add(event.Event{Kind: event.TurnStarted, Session: s, Turn: t, Text: body, Harness: "claude", Folder: "/f"})
		add(event.Event{Kind: event.RunStarted, Session: s, Turn: t, Hold: "h_" + t, Harness: "claude", Folder: "/f"})
		for range 20 {
			add(event.Event{Kind: event.ModelRequested, Session: s, Turn: t})
			add(event.Event{Kind: event.ModelResponded, Session: s, Turn: t, Text: body,
				Usage: &event.Usage{InputTokens: 10, OutputTokens: 2}, CostUSD: &cost, CostComplete: &done})
		}
		add(event.Event{Kind: event.RunEnded, Session: s, Turn: t, Hold: "h_" + t, ExitCode: &code})
		if len(batch) > 2000 {
			if _, err := st.AppendOnceAll(batch); err != nil {
				b.Fatal(err)
			}
			batch = batch[:0]
		}
	}
	if _, err := st.AppendOnceAll(batch); err != nil {
		b.Fatal(err)
	}
	for range 20 {
		if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f", Prompt: "do it", Machine: "con_00000000000000aa"}, queue.Links{}); err != nil {
			b.Fatal(err)
		}
	}
	a, err := New(Config{Store: st, Keys: keysIn(q, token), Port: "1", BaseURL: "http://127.0.0.1:1", Queue: q})
	if err != nil {
		b.Fatal(err)
	}
	for _, path := range []string{"/api/v0/turns?limit=100", "/api/v0/turns?limit=100&session=s_3", "/api/v0/turns/t_1000"} {
		b.Run(path, func(b *testing.B) {
			for range b.N {
				r := httptest.NewRequest("GET", "http://127.0.0.1:1"+path, nil)
				r.Header.Set("Authorization", "Bearer "+token)
				w := httptest.NewRecorder()
				a.ServeHTTP(w, r)
				if w.Code != http.StatusOK {
					b.Fatalf("list: %d %s", w.Code, w.Body.String())
				}
			}
		})
	}
}
