//go:build searchbench

package store

// The session of issue #782, made up: 15,779 calls in 3,000 turns, 184
// pieces a call (2.9 million entries), about 60,000 of them different, and a
// prompt of 4 KB a turn. Each search is measured as it was (searchold_test.go)
// and as it is, on one file:
//
//	AGENTBUS_SEARCH_BENCH=/a/scratch/folder go test -tags searchbench -run '^$' -bench SearchLongSession -benchtime 1x ./store
//
// The first run builds the file, once, writing the rows straight in: it is a
// measure of the reads.

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
)

const (
	longCalls  = 15779
	longTurns  = 3000
	longWindow = 184
)

func buildLongStore(b *testing.B, path string) {
	if _, err := os.Stat(path); err == nil {
		return
	}
	_ = os.Remove(path + ".building")
	s, err := Open(path + ".building")
	if err != nil {
		b.Fatal(err)
	}
	must := func(err error) {
		if err != nil {
			b.Fatal(err)
		}
	}
	r := rand.New(rand.NewPCG(7, 82))
	tx, err := s.w.Begin()
	must(err)
	piece, err := tx.Prepare(`INSERT INTO pieces(hash, bytes, size, created) VALUES(?, ?, ?, 0) ON CONFLICT DO NOTHING`)
	must(err)
	event, err := tx.Prepare(`INSERT INTO events(session, turn, kind, time, client, data) VALUES('s_long', ?, ?, 0, '', ?)`)
	must(err)
	keep := func(v any) string {
		j := rawJSON(v)
		h := body.Piece{JSON: j}.Hash()
		_, err := piece.Exec(h, []byte(j), len(j))
		must(err)
		return h
	}
	var window []pieceRef
	turn := -1
	for i := range longCalls {
		x := fmt.Sprintf("x-%016d", i)
		if at := i * longTurns / longCalls; at != turn {
			turn = at
			_, err := event.Exec(fmt.Sprintf("t_%016d", turn), "turn.started", string(rawJSON(map[string]any{"text": benchText(r, 4000)})))
			must(err)
		}
		t := fmt.Sprintf("t_%016d", turn)
		mark := ""
		if i%4000 == 500 {
			mark = " the old default was kept "
		}
		// Two new messages and a result a call, and the reply sent back.
		for k := range 3 {
			window = append(window, pieceRef{Kind: body.Message, Label: "user", Hash: keep(map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "tool_result", "tool_use_id": x, "content": fmt.Sprint(i, " ", k, " ", benchText(r, 300+r.IntN(3000)), mark)}}})})
		}
		if len(window) > longWindow {
			window = window[len(window)-longWindow:]
		}
		list, err := json.Marshal(window)
		must(err)
		text := benchText(r, 800)
		reply := keep(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "text", "text": text}}})
		_, err = tx.Exec(`INSERT INTO calls(exchange, session, vendor, time, size, top, pieces) VALUES(?, 's_long', 'anthropic', ?, 0, '{}', ?)`, x, i, string(list))
		must(err)
		_, err = tx.Exec(`INSERT INTO replies(exchange, hash, status, stop, time) VALUES(?, ?, 200, '', ?)`, x, reply, i)
		must(err)
		window = append(window, pieceRef{Kind: body.Message, Label: "assistant", Hash: reply})
		// Another session at work beside it: ten messages with a word the
		// long one never holds.
		var others []pieceRef
		for k := range 10 {
			others = append(others, pieceRef{Kind: body.Message, Label: "user", Hash: keep(map[string]any{"role": "user", "content": fmt.Sprint("elsewhere ", i, " ", k)})})
		}
		_, err = tx.Exec(`INSERT INTO calls(exchange, session, vendor, time, size, top, pieces) VALUES(?, 's_other', 'anthropic', ?, 0, '{}', ?)`, "o"+x, i, string(rawJSON(others)))
		must(err)
		_, err = tx.Exec(`INSERT INTO events(session, turn, kind, time, client, data) VALUES('s_other', 't_other', 'model.requested', 0, '', ?)`, string(rawJSON(map[string]any{"exchange": "o" + x})))
		must(err)
		_, err = event.Exec(t, "model.requested", string(rawJSON(map[string]any{"exchange": x})))
		must(err)
		_, err = event.Exec(t, "model.responded", string(rawJSON(map[string]any{"exchange": x, "text": text})))
		must(err)
	}
	must(tx.Commit())
	must(s.Close())
	if s, err = Open(path + ".building"); err != nil {
		b.Fatal(err)
	}
	must(s.ensureSearchIndex())
	must(s.fillSearchIndex(0, 0))
	_, err = s.w.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	must(err)
	must(s.Close())
	must(os.Rename(path+".building", path))
}

func BenchmarkSearchLongSession(b *testing.B) {
	dir := os.Getenv("AGENTBUS_SEARCH_BENCH")
	if dir == "" {
		b.Fatal("set AGENTBUS_SEARCH_BENCH to a scratch folder")
	}
	path := filepath.Join(dir, "long.db")
	buildLongStore(b, path)
	s, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	run := func(name string, f func(SearchQuery) (SearchResult, error), q string, pages int) {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				q := SearchQuery{Session: "s_long", Q: q, Limit: 3, MaxBytes: SearchPageBytes, MaxScan: SearchScanBytes}
				hits := 0
				for range pages {
					res, err := f(q)
					if err != nil {
						b.Fatal(err)
					}
					hits += len(res.Hits)
					if res.NextBefore == nil {
						break
					}
					q.Before = *res.NextBefore
				}
				b.ReportMetric(float64(hits), "hits")
			}
		})
	}
	queries := []struct{ name, q string }{{"common", "function"}, {"rare", "old default"}, {"nowhere", "haystack"}, {"only elsewhere", "elsewhere"}, {"two characters", "fu"}, {"two characters nowhere", "zq"}}
	run("before/common", s.oldSearch, "function", 1)
	run("before/nowhere", s.oldSearch, "haystack", 1)
	if _, err := s.w.Exec(`DELETE FROM meta WHERE key = 'search_places'`); err != nil {
		b.Fatal(err)
	}
	run("not filled/rare", s.Search, "old default", 1)
	b.Run("fill", func(b *testing.B) {
		for b.Loop() {
			if _, err := s.w.Exec(`DELETE FROM meta WHERE key = 'search_places'`); err != nil {
				b.Fatal(err)
			}
			batches, longest := 0, time.Duration(0)
			for {
				at := b.Elapsed()
				more, err := s.placeBatch()
				if err != nil {
					b.Fatal(err)
				}
				batches, longest = batches+1, max(longest, b.Elapsed()-at)
				if !more {
					break
				}
			}
			b.ReportMetric(float64(batches), "batches")
			b.ReportMetric(float64(longest.Milliseconds()), "longest-ms")
		}
		for _, name := range []string{"search_index_places", "search_index_calls", "search_index_events", "search_index_texts"} {
			var n int64
			if err := s.r.QueryRow(`SELECT COALESCE(SUM(pgsize), 0) FROM dbstat WHERE name LIKE ? || '%' OR name IN (SELECT name FROM sqlite_master WHERE tbl_name = ?)`, name, name).Scan(&n); err != nil {
				b.Fatal(err)
			}
			b.Logf("%s: %.1f MB", name, float64(n)/1e6)
		}
		var places int64
		_ = s.r.QueryRow(`SELECT COUNT(*) FROM search_index_places`).Scan(&places)
		b.Logf("%d places", places)
	})
	for _, q := range queries {
		run("after/"+q.name+"/page 1", s.Search, q.q, 1)
		run("after/"+q.name+"/20 pages", s.Search, q.q, 20)
	}
}
