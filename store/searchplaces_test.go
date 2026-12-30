package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/testwait"
)

// fillPlaces runs the feeder's batches of places: all, or one.
func fillPlaces(t testing.TB, s *Store, all bool) {
	t.Helper()
	for {
		more, err := s.placeBatch()
		if err != nil {
			t.Fatal(err)
		}
		if !more || !all {
			return
		}
	}
}

// fakeSession makes up the calls of one session, in one agent's shapes, each
// as the steps that record it: its request, its two events, its reply.
type fakeSession struct {
	rnd    *rand.Rand
	id     string
	shape  string // claude, codex or opencode
	window []body.Piece
	n      int
}

var fakeWords = []string{"needle", "Needle", "tag", "hay", "étage", "ne", "x", "stage", "\u212Aelvin", "kelvin"}

func (f *fakeSession) text() string {
	var w []string
	for range 1 + f.rnd.IntN(4) {
		w = append(w, fakeWords[f.rnd.IntN(len(fakeWords))])
	}
	// Few different numbers, so some pieces are the same in two calls, and
	// in two sessions.
	return strings.Join(w, " ") + fmt.Sprint(" ", f.rnd.IntN(60))
}

func rawJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func (f *fakeSession) user() body.Piece {
	if f.shape == "codex" {
		return body.Piece{Kind: body.InputItem, Label: "user", JSON: rawJSON(map[string]any{"type": "message", "role": "user",
			"content": []any{map[string]any{"type": "input_text", "text": f.text()}}})}
	}
	return body.Piece{Kind: body.Message, Label: "user", JSON: rawJSON(map[string]any{"role": "user", "content": f.text()})}
}

// call is the next call's steps, in the order an agent makes them.
func (f *fakeSession) call(t *testing.T, s *Store) []func() {
	f.n++
	x := fmt.Sprintf("%s-x%d", f.id, f.n)
	turn := fmt.Sprintf("%s-t%d", f.id, f.n/4)
	now := time.Unix(1793858039+int64(f.n), 0).UTC()
	f.window = append(f.window, f.user())
	if len(f.window) > 8 {
		f.window = f.window[f.rnd.IntN(4):]
	}
	if f.rnd.IntN(12) == 0 { // a conversation made shorter
		f.window = f.window[len(f.window)-1:]
	}
	first := body.Piece{Kind: body.System, Label: "text", JSON: json.RawMessage(`{"type":"text","text":"needle in the system"}`)}
	if f.shape == "codex" {
		first = body.Piece{Kind: body.InputItem, Label: "additional_tools", JSON: json.RawMessage(`{"type":"additional_tools","tools":["needle"]}`)}
	}
	pieces := append([]body.Piece{first}, f.window...)

	var reply json.RawMessage
	switch f.shape {
	case "codex":
		items := []json.RawMessage{}
		for range f.rnd.IntN(4) {
			it, label := rawJSON(map[string]any{"type": "function_call", "call_id": "c", "name": "exec", "arguments": f.text()}), "function_call"
			switch f.rnd.IntN(4) {
			case 0:
				it, label = rawJSON(map[string]any{"type": "tool_search_output", "tools": []any{f.text()}}), "tool_search_output"
			case 1:
				it, label = rawJSON(map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": f.text()}}}), "assistant"
			}
			items = append(items, it)
			f.window = append(f.window, body.Piece{Kind: body.InputItem, Label: label, JSON: it})
		}
		reply = rawJSON(items)
	case "opencode":
		reply = rawJSON(map[string]any{"role": "assistant", "content": f.text(), "tool_calls": []any{
			map[string]any{"id": "needle", "type": "function", "function": map[string]any{"name": "bash", "arguments": f.text()}}}})
	default:
		reply = rawJSON(map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "toolu_needle",
			"name": "Bash", "input": map[string]any{"id": f.text()}}}})
	}
	if f.shape != "codex" {
		f.window = append(f.window, body.Piece{Kind: body.Message, Label: "assistant", JSON: reply})
	}

	event_ := func(kind event.Kind, id, exchange, text string) func() {
		return func() {
			mustAppend(t, s, event.Event{ID: id, Kind: kind, Session: f.id, Turn: turn, Exchange: exchange, Time: now, Text: text})
		}
	}
	var steps []func()
	if f.n%4 == 0 {
		steps = append(steps, event_(event.TurnStarted, "s"+x, "", f.text()))
	}
	if f.rnd.IntN(5) == 0 {
		steps = append(steps, event_("x.note", "n"+x, "", f.text()))
	}
	if f.rnd.IntN(10) != 0 { // else the queue dropped it
		steps = append(steps, event_(event.ModelRequested, "q"+x, x, ""))
	}
	if f.rnd.IntN(12) != 0 {
		steps = append(steps, func() {
			if err := s.KeepCall(body.Call{Exchange: x, Session: f.id, Vendor: f.shape, Time: now,
				Request: body.Request{Top: json.RawMessage(`{}`), Pieces: pieces}}); err != nil {
				t.Fatal(err)
			}
		})
	}
	if f.rnd.IntN(10) != 0 {
		text := ""
		if f.rnd.IntN(3) != 0 {
			text = f.text()
		}
		steps = append(steps, event_(event.ModelResponded, "r"+x, x, text))
	}
	if f.rnd.IntN(6) != 0 {
		steps = append(steps, func() {
			if err := s.KeepReply(body.Reply{Exchange: x, Status: 200, Time: now, Message: reply}); err != nil {
				t.Fatal(err)
			}
		})
	}
	return steps
}

// sameSearch checks that Search gives, page by page, what it gave before the
// places: the same hits, order and cursors.
//
// With twice, a page may end elsewhere, and the hits of all pages must be the
// same. That is for a codex session: when the index ruled a reply out, the
// old way did not note its items as seen. A later call that carried one again
// had it read there in vain, and counted towards the page.
func sameSearch(t *testing.T, s *Store, when string, q SearchQuery, twice bool) {
	t.Helper()
	first := q
	for page := 0; ; page++ {
		if page > 2000 {
			t.Fatalf("%s: %+v: paging does not end", when, q)
		}
		want, err := s.oldSearch(q)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.Search(q)
		if err != nil {
			t.Fatalf("%s: %+v: %v", when, q, err)
		}
		if g, w := string(rawJSON(got)), string(rawJSON(want)); g != w {
			if g, w := allHits(t, s.Search, first), allHits(t, s.oldSearch, first); twice && g == w {
				return
			}
			t.Fatalf("%s: %+v\n got %s\nwant %s", when, q, g, w)
		}
		if want.NextBefore == nil {
			return
		}
		q.Before = *want.NextBefore
	}
}

// allHits is the hits of every page of q.
func allHits(t *testing.T, search func(SearchQuery) (SearchResult, error), q SearchQuery) string {
	t.Helper()
	hits := []SearchHit{}
	for {
		res, err := search(q)
		if err != nil {
			t.Fatal(err)
		}
		hits = append(hits, res.Hits...)
		if res.NextBefore == nil {
			return string(rawJSON(hits))
		}
		q.Before = *res.NextBefore
	}
}

// Search gives the same hits, order and cursors as the way that read every
// call's list, on random sessions in the shapes of three agents, with pieces
// repeated, calls, events and replies stored late and lost, and the places
// filled to every stage.
func TestSearchGivesWhatItGaveBeforeThePlaces(t *testing.T) {
	for seed := range uint64(16) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			s := open(t, filepath.Join(t.TempDir(), "events.db"))
			rnd := rand.New(rand.NewPCG(seed, 782))
			s.placeBounds = placeBounds{batch: 1 + rnd.IntN(12), rare: rnd.IntN(2) * 1000, chunk: 1 + rnd.IntN(20)}
			var sessions []*fakeSession
			for i, shape := range []string{"claude", "codex", "opencode"} {
				sessions = append(sessions, &fakeSession{rnd: rnd, id: fmt.Sprint("s", i), shape: shape})
			}
			compare := func(when string) {
				t.Helper()
				for _, f := range sessions {
					q := SearchQuery{Session: f.id, Q: []string{"needle", "TAG", "ne", "x", "étage", "KELVIN", "nowhere", "needle 1", "stage"}[rnd.IntN(9)],
						Limit: 1 + rnd.IntN(8), MaxBytes: SearchPageBytes, MaxScan: SearchScanBytes}
					switch rnd.IntN(4) {
					case 0:
						q.MaxScan = 1 + rnd.IntN(2000)
					case 1:
						q.MaxBytes = 1 + rnd.IntN(1500)
					case 2:
						q.SkipTurn = fmt.Sprintf("%s-t%d", f.id, rnd.IntN(1+f.n/4))
					}
					sameSearch(t, s, when, q, f.shape == "codex")
				}
			}
			var late []func()
			for i := range 90 {
				for _, step := range sessions[rnd.IntN(3)].call(t, s) {
					if rnd.IntN(8) == 0 {
						late = append(late, step)
						continue
					}
					step()
					if len(late) > 0 && rnd.IntN(8) == 0 {
						j := rnd.IntN(len(late))
						late[j]()
						late = append(late[:j], late[j+1:]...)
					}
				}
				// The feeder: at rest at first (records from before the
				// change), then behind, then abreast.
				if i > 30 && rnd.IntN(3) == 0 {
					// search_index part filled: the places stop where it does.
					if err := s.fillSearchIndex(1+rnd.Int64N(int64(2*i)), 1+rnd.Int64N(int64(2*i))); err != nil {
						t.Fatal(err)
					}
					for range rnd.IntN(4) {
						fillPlaces(t, s, false)
					}
				}
				if i%9 == 0 {
					compare(fmt.Sprint("after call ", i))
				}
				if i == 65 && seed%4 == 0 {
					turn := fmt.Sprintf("s0-t%d", []int{rnd.IntN(3), sessions[0].n / 4}[seed/4%2])
					h, err := s.HoldingOf("s0", turn)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := s.RemoveTurn("s0", turn, h); err != nil {
						t.Fatal(err)
					}
					if _, err := s.SweepPieces(); err != nil {
						t.Fatal(err)
					}
					compare("after a turn was removed")
				}
			}
			for _, step := range late {
				step()
			}
			compare("late ones stored")
			withIndex(t, s, "full")
			for range 6 {
				compare("full")
			}
			// Folding the whole record again changes nothing: the rows the
			// feeder wrote bit by bit are those of one pass.
			was := dumpPlaces(t, s)
			if _, err := s.w.Exec(`DELETE FROM meta WHERE key = 'search_places'`); err != nil {
				t.Fatal(err)
			}
			withIndex(t, s, "full")
			if now := dumpPlaces(t, s); now != was {
				t.Errorf("filled again:\n%s\nwas\n%s", now, was)
			}
		})
	}
}

func dumpPlaces(t *testing.T, s *Store) string {
	t.Helper()
	var b strings.Builder
	for _, q := range []string{
		`SELECT session || ' ' || seq || '.' || sub || ' ' || hex(hash) || ' ' || made || '.' || pos || ' ' || piece || ' ' || item || ' ' || reply || kind || label FROM search_index_places ORDER BY session, seq, sub`,
		`SELECT session || ' ' || seq || ' ' || kind || ' ' || turn || ' ' || call || ' ' || size FROM search_index_events ORDER BY session, seq`} {
		if err := eachRow(s.r, func(r *sql.Rows) error {
			var l string
			err := r.Scan(&l)
			b.WriteString(l + "\n")
			return err
		}, q); err != nil {
			t.Fatal(err)
		}
	}
	return b.String()
}

// longSession keeps n calls, each carrying every message before it, one of
// them with the word, all under one turn per call.
func longSession(t testing.TB, s *Store, session string, n int) {
	t.Helper()
	now := time.Unix(1793858039, 0).UTC()
	var pieces []body.Piece
	for i := range n {
		word := "hay"
		if i == n/2 {
			word = "a needle"
		}
		x := fmt.Sprintf("%s-x%d", session, i)
		pieces = append(pieces, body.Piece{Kind: body.Message, Label: "user", JSON: rawJSON(map[string]any{"role": "user", "content": fmt.Sprint(word, " in ", session, " number ", i)})})
		if err := s.KeepCall(body.Call{Exchange: x, Session: session, Vendor: "anthropic", Time: now,
			Request: body.Request{Top: json.RawMessage(`{}`), Pieces: pieces}}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Append(event.Event{ID: x, Kind: event.ModelRequested, Session: session, Turn: x, Exchange: x, Time: now}); err != nil {
			t.Fatal(err)
		}
	}
}

// SQLite hands out the rowid of a deleted call, reply or piece again. A
// record that lost its newest turn, was swept, or gave its pages back starts
// its index again, so what is kept next is found.
func TestSearchAfterRowsAreRemoved(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	longSession(t, s, "s1", 3)
	withIndex(t, s, "full")
	h, err := s.HoldingOf("s1", "s1-x2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemoveTurn("s1", "s1-x2", h); err != nil {
		t.Fatal(err)
	}
	withIndex(t, s, "full")
	if n, err := s.SweepPieces(); err != nil || n != 1 {
		t.Fatalf("swept %d, %v", n, err)
	}
	keepSearchReply(t, s, "again", 1, 0)
	withIndex(t, s, "full")
	if res := search(t, s, SearchQuery{Q: "needle again"}); len(res.Hits) != 1 {
		t.Errorf("what took the removed rows' place: %+v", res.Hits)
	}
	// Pages to give back.
	if _, err := s.w.Exec(`CREATE TABLE spare (b BLOB); INSERT INTO spare VALUES (zeroblob(100000)); DROP TABLE spare`); err != nil {
		t.Fatal(err)
	}
	if n, err := s.ReturnFreePages(); err != nil || n == 0 {
		t.Fatalf("gave back %d bytes, %v", n, err)
	}
	if _, ok, err := readPlaceMark(s.r); err != nil || ok || s.placesTo != 0 {
		t.Errorf("the places' mark stands after the file was written again (%v)", err)
	}
	if res := search(t, s, SearchQuery{Q: "needle again"}); len(res.Hits) != 1 {
		t.Errorf("after the pages were given back: %+v", res.Hits)
	}
}

// Events alone wake an idle feeder once there are placeWakeEvents of them.
func TestEventsWakeTheSearchFeeder(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	var evs []event.Event
	add := func(n int) {
		t.Helper()
		evs = evs[:0]
		for range n {
			evs = append(evs, event.Event{ID: fmt.Sprint("e", s.Last(), "-", len(evs)), Kind: "x.note", Session: "s1", Turn: "t", Text: "hay"})
		}
		if _, err := s.AppendOnceAll(evs); err != nil {
			t.Fatal(err)
		}
	}
	add(5)
	s.StartSearchIndex(t.Logf)
	filled := func() bool {
		m, ok, err := readPlaceMark(s.r)
		return err == nil && ok && m.event == s.Last()
	}
	testwait.Until(t, "the first fill", filled)
	add(placeWakeEvents)
	testwait.Until(t, "the events to wake the feeder", filled)
}

// A session whose rows lie far apart asks the index about each run of them,
// never about the other sessions' matches between.
func TestSearchSkipsOtherSessionsMatches(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	note := func(session string, i int) event.Event {
		return event.Event{ID: fmt.Sprint(session, i), Kind: "x.note", Session: session, Turn: "t", Text: "a needle"}
	}
	evs := []event.Event{note("s1", 0)}
	for i := range placeGap + 1 {
		evs = append(evs, note("s2", i))
	}
	if _, err := s.AppendOnceAll(append(evs, note("s1", 1))); err != nil {
		t.Fatal(err)
	}
	withIndex(t, s, "full")
	matches := 0
	s.indexMatchRead = func() { matches++ }
	if res := search(t, s, SearchQuery{Q: "needle"}); len(res.Hits) != 2 || matches != 2 {
		t.Errorf("%d hits after %d matches read, want 2 and 2", len(res.Hits), matches)
	}
}

// The rule of issue #782: a search reads no call's piece list. With the
// places filled, every list is made unreadable, and the hits are the same.
// What it reads of the index follows the matches, not the session.
func TestSearchReadsNoCallsList(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	longSession(t, s, "s1", 60)
	want := rawJSON(search(t, s, SearchQuery{Q: "needle"}))
	withIndex(t, s, "full")
	if _, err := s.w.Exec(`UPDATE calls SET pieces = 'not a list'`); err != nil {
		t.Fatal(err)
	}
	reads, matches := 0, 0
	s.pieceRead = func(string) { reads++ }
	s.indexMatchRead = func() { matches++ }
	if got := rawJSON(search(t, s, SearchQuery{Q: "needle"})); string(got) != string(want) {
		t.Errorf("got %s\nwant %s", got, want)
	}
	if reads != 1 || matches != 1 {
		t.Errorf("read %d pieces and %d matches, want the one that holds the word", reads, matches)
	}
	// A common word's page reads its own hits, not every match.
	reads, matches = 0, 0
	s.placeBounds.rare, s.placeBounds.chunk = 5, 5
	if res := search(t, s, SearchQuery{Q: "number", Limit: 3}); len(res.Hits) != 3 || res.NextBefore == nil {
		t.Errorf("a page of a common word: %+v", res)
	}
	if reads != 3 || matches > 6+5 {
		t.Errorf("a page of 3 read %d pieces and %d matches of 60", reads, matches)
	}
	// Two characters: no index, and the scan limit bounds the page.
	reads = 0
	if res := search(t, s, SearchQuery{Q: "ee", MaxScan: 1}); len(res.Hits) != 0 || res.NextBefore == nil || reads != 1 {
		t.Errorf("a page of a short word with a small scan limit read %d pieces: %+v", reads, res)
	}
}

// Each read of a search on a filled index searches an index: none walks a
// table, whatever the session's length.
func TestSearchReadsUseTheirIndexes(t *testing.T) {
	s := newStore(t)
	withIndex(t, s, "full")
	walk := regexp.MustCompile(`^SCAN (events|calls|c|search_index_\w+)( USING.*)?$`)
	for _, c := range []struct {
		name, q string
		args    []any
		want    string
	}{
		{"the session's new events", placeSessionSQL, []any{"s", 9}, "events_session_kind (session=? AND kind=? AND rowid>?)"},
		{"calls kept since", placeCallsSQL, []any{9, -1}, "calls USING INTEGER PRIMARY KEY (rowid>?)"},
		{"replies kept since", placeRepliesSQL, []any{9, -1}, "r USING INTEGER PRIMARY KEY (rowid>?)"},
		{"the session's calls kept since", placeSessionCallsSQL, []any{"s", 9}, "calls USING INDEX calls_session (session=?)"},
		{"the session's replies kept since", placeSessionRepliesSQL, []any{"s", 9}, "c USING INDEX calls_session (session=?)"},
		{"a piece's place", placeByHashSQL, []any{"s", []byte{1}}, "search_index_places_hash (session=? AND hash=?)"},
		{"the places of a match", placesByPieceSQL, []any{"s", 1}, "search_index_places_piece (session=? AND piece=?)"},
		{"the places before", placesBeforeSQL, []any{"s", 9, 9, 5}, "PRIMARY KEY (session=? AND (seq,sub)<(?,?))"},
		{"the events before", placeEventsBefore, []any{"s", 9, 5}, "PRIMARY KEY (session=? AND seq<?)"},
		{"the session's span", placesSpanSQL, []any{"s"}, "search_index_places_piece (session=?)"},
	} {
		plan := planOf(t, s, c.q, c.args...)
		all := strings.Join(plan, " | ")
		if !strings.Contains(all, c.want) || strings.Contains(all, "TEMP B-TREE") && !strings.HasPrefix(c.name, "the session's ") {
			t.Errorf("%s: plan %q, want %q and no sort", c.name, all, c.want)
		}
		for _, step := range plan {
			if walk.MatchString(step) {
				t.Errorf("%s walks a table: %q", c.name, all)
			}
		}
	}
}

// The fill goes on after a restart where it stopped, and an older AgentBus's
// work on the same file in between is folded in: its rows are past the mark.
// With search_index of another version, or empty again, no hit is lost.
func TestSearchPlacesAcrossARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s.placeBounds.batch = 10
	longSession(t, s, "s1", 40)
	withIndex(t, s, "full")
	if _, err := s.w.Exec(`DELETE FROM meta WHERE key = 'search_places'`); err != nil {
		t.Fatal(err)
	}
	fillPlaces(t, s, false)
	half, _, err := readPlaceMark(s.r)
	if err != nil || half.event != 10 {
		t.Fatalf("mark %+v, %v: want one batch of 10 events", half, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The older one: it keeps calls, and fills nothing here.
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	longSession(t, s, "s2", 5)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = open(t, path)
	if now, ok, err := readPlaceMark(s.r); err != nil || !ok || now != half {
		t.Fatalf("mark %+v after a restart (%v), want %+v", now, err, half)
	}
	for _, session := range []string{"s1", "s2"} {
		sameSearch(t, s, "half filled", SearchQuery{Session: session, Q: "needle", Limit: 1, MaxBytes: SearchPageBytes, MaxScan: SearchScanBytes}, false)
	}
	s.StartSearchIndex(t.Logf)
	testwait.Until(t, "the feeder to fill the places", func() bool {
		m, ok, err := readPlaceMark(s.r)
		return err == nil && ok && m.event == s.Last()
	})
	for _, session := range []string{"s1", "s2"} {
		sameSearch(t, s, "filled", SearchQuery{Session: session, Q: "needle", Limit: 1, MaxBytes: SearchPageBytes, MaxScan: SearchScanBytes}, false)
	}
	s.stopIndex()
	// search_index emptied and not refilled yet: the places are all read.
	if _, err := s.w.Exec(`UPDATE meta SET value = '0 0 0' WHERE key = 'search_index'`); err != nil {
		t.Fatal(err)
	}
	if res := search(t, s, SearchQuery{Q: "needle"}); len(res.Hits) != 1 {
		t.Errorf("with search_index of another version: %+v", res)
	}
	if err := s.ensureSearchIndex(); err != nil {
		t.Fatal(err)
	}
	if res := search(t, s, SearchQuery{Q: "needle"}); len(res.Hits) != 1 {
		t.Errorf("with search_index empty again: %+v", res)
	}
}

// A batch holds the writer's lock for a bounded time: it places no more
// calls than its bound.
func TestSearchPlacesBatchIsBounded(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	longSession(t, s, "s1", placeBatchCalls+20)
	if err := s.ensureSearchIndex(); err != nil {
		t.Fatal(err)
	}
	if err := s.fillSearchIndex(0, 0); err != nil {
		t.Fatal(err)
	}
	fillPlaces(t, s, false)
	var calls int
	if err := s.r.QueryRow(`SELECT COUNT(*) FROM search_index_calls WHERE refs >= 0`).Scan(&calls); err != nil || calls != placeBatchCalls {
		t.Errorf("one batch placed %d calls (%v), want %d", calls, err, placeBatchCalls)
	}
}

// A rewrite of the record leaves the places out, as they name rows by rowid,
// though meta's mark is copied: the copy is searched without them, and they
// are filled again.
func TestSearchPlacesAfterARewrite(t *testing.T) {
	dir := t.TempDir()
	was, now := filepath.Join(dir, "events.db"), filepath.Join(dir, "new.db")
	s, err := Open(was)
	if err != nil {
		t.Fatal(err)
	}
	longSession(t, s, "s1", 20)
	withIndex(t, s, "full")
	want := rawJSON(search(t, s, SearchQuery{Q: "needle"}).Hits)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckpointFile(was); err != nil {
		t.Fatal(err)
	}
	if _, err := Compact(was, now, nil); err != nil {
		t.Fatal(err)
	}
	if rep, err := VerifyCompact(was, now, nil); err != nil || !rep.OK() {
		t.Fatalf("the copy: %+v, %v", rep, err)
	}
	c := open(t, now)
	if _, ok, err := readPlaceMark(c.r); err != nil || ok {
		t.Errorf("the copy's mark stands with no tables (%v)", err)
	}
	for _, mode := range []string{"", "full"} {
		withIndex(t, c, mode)
		if got := rawJSON(search(t, c, SearchQuery{Q: "needle"}).Hits); string(got) != string(want) {
			t.Errorf("index %q: got %s, want %s", mode, got, want)
		}
	}
	if _, ok, err := readPlaceMark(c.r); err != nil || !ok {
		t.Errorf("the places were not filled again (%v)", err)
	}
}
