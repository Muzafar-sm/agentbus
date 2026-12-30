package store

// Search as it was before the places (issue #782), kept as the measure of
// what a search must give: the same hits, order and cursors. It reads the
// piece list of every call of the session. It is a copy of the code at
// f39e2646c76408cc9956c5a76df84a5778d39321, but for its names.

import (
	"encoding/json"
	"fmt"
	"sort"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/event"
)

// oldSearch finds q in the session's stored history, newest first.
func (s *Store) oldSearch(q SearchQuery) (SearchResult, error) {
	res := SearchResult{Store: s.id, Hits: []SearchHit{}}
	before := key{seq: 1<<63 - 1}
	if q.Before != "" {
		k, err := parseCursor(q.Before)
		if err != nil {
			return res, err
		}
		before = k
	}
	// The index says which pieces cannot hold the query (searchindex.go):
	// they are left out of the candidates, unread. Everything else is read
	// and matched as before, so the hits are the same with or without it.
	cands, err := s.searchCandidates(q.Session, s.Last(), q.Q)
	if err != nil {
		return res, err
	}
	sort.Slice(cands, func(i, j int) bool { return cands[j].less(cands[i].key) })
	i := sort.Search(len(cands), func(i int) bool { return cands[i].less(before) })
	cands = cands[i:]

	m := newMatcher(q.Q)
	var reply searchReply
	size, scanned := 0, 0
	var last *key // the last candidate searched, whose hit (if any) is on this page
	stop := func() {
		if last != nil {
			c := last.String()
			res.NextBefore = &c
		}
	}
	for i := range cands {
		c := &cands[i]
		if len(res.Hits) == q.Limit || (last != nil && scanned >= q.MaxScan) {
			stop()
			return res, nil
		}
		if q.SkipTurn != "" && c.turn == q.SkipTurn {
			last = &c.key
			continue
		}
		text, err := s.oldCandidateText(c, &reply)
		if err != nil {
			return res, err
		}
		scanned += len(text)
		hit, ok := m.find(text, c)
		if ok {
			hit.Read = s.readPath(q.Session, c)
			b, err := json.Marshal(hit)
			if err != nil {
				return res, fmt.Errorf("store: search: %w", err)
			}
			if len(res.Hits) > 0 && size+len(b) > q.MaxBytes {
				stop() // last is the candidate before this one
				return res, nil
			}
			size += len(b)
			res.Hits = append(res.Hits, hit)
		}
		last = &c.key
	}
	return res, nil
}

// searchCandidates lists what Search reads for session, up to seq hi, in no
// order. A piece the index says cannot hold query q (searchFilter) is left
// out, but still counts as seen, so what it stands for is searched nowhere
// else: a match is never in it, so no hit is lost.
func (s *Store) searchCandidates(session string, hi int64, q string) ([]candidate, error) {
	type model struct {
		requested, responded int64
		turn                 string
	}
	calls := map[string]*model{}
	rows, err := s.r.Query(`SELECT seq, kind, turn, COALESCE(json_extract(data, '$.exchange'), '') FROM events
		WHERE session = ? AND seq <= ? AND kind IN ('model.requested', 'model.responded') ORDER BY seq`, session, hi)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	for rows.Next() {
		var seq int64
		var kind, turn, exchange string
		if err := rows.Scan(&seq, &kind, &turn, &exchange); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: search: %w", err)
		}
		if exchange == "" {
			continue
		}
		c := calls[exchange]
		if c == nil {
			c = &model{}
			calls[exchange] = c
		}
		switch {
		case kind == string(event.ModelRequested) && c.requested == 0:
			c.requested, c.turn = seq, turn
		case kind == string(event.ModelResponded) && c.responded == 0:
			c.responded = seq
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: search: %w", err)
	}
	rows.Close()

	type stored struct {
		exchange string
		refs     []pieceRef
		reply    string // the kept reply's hash, or ""
		m        *model
	}
	var list []stored
	rows, err = s.r.Query(`SELECT c.exchange, c.pieces, COALESCE(r.hash, '') FROM calls c
		LEFT JOIN replies r ON r.exchange = c.exchange WHERE c.session = ?`, session)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	for rows.Next() {
		var st stored
		var refs string
		if err := rows.Scan(&st.exchange, &refs, &st.reply); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: search: %w", err)
		}
		if st.m = calls[st.exchange]; st.m == nil || st.m.requested == 0 {
			continue // no model.requested: no seq, no turn
		}
		if err := json.Unmarshal([]byte(refs), &st.refs); err != nil {
			rows.Close()
			return nil, fmt.Errorf("store: search: %w", err)
		}
		list = append(list, st)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("store: search: %w", err)
	}
	rows.Close()
	// In the order the calls were made, so a piece is searched in the first
	// call that carried it, and a reply sent back in the next request is
	// searched as the reply.
	sort.Slice(list, func(i, j int) bool { return list[i].m.requested < list[j].m.requested })
	// The index is asked of this session's searched pieces only.
	var hashes []string
	asked := map[string]bool{}
	for _, st := range list {
		for _, r := range st.refs {
			if searchedRef(r) && !asked[r.Hash] {
				asked[r.Hash] = true
				hashes = append(hashes, r.Hash)
			}
		}
		if st.reply != "" && !asked[st.reply] {
			asked[st.reply] = true
			hashes = append(hashes, st.reply)
		}
	}
	filter := s.searchFilter(s.r, q, hashes)

	var out []candidate
	seen := map[string]bool{}
	// replied names the calls whose kept reply is searched, as the reply or
	// as the same bytes in a later request. Only their model.responded text
	// is left out below: a reply kept without its call (the body queue
	// dropped the request) is searched through its event's text instead.
	replied := map[string]bool{}
	for _, st := range list {
		for n, r := range st.refs {
			if !searchedRef(r) || seen[r.Hash] {
				continue
			}
			seen[r.Hash] = true
			if filter.skips(r.Hash) {
				continue
			}
			out = append(out, candidate{key: key{st.m.requested, n + 1}, source: "request", turn: st.m.turn,
				call: st.exchange, piece: n, hash: r.Hash, kind: r.Kind, label: r.Label})
		}
		if st.reply != "" {
			replied[st.exchange] = true
		}
		if st.reply == "" || seen[st.reply] {
			continue
		}
		seen[st.reply] = true
		// A reply with no match holds none in any of its items either: it
		// is not read, not even to split it.
		if filter.skips(st.reply) {
			continue
		}
		k := key{st.m.responded, 0}
		if st.m.responded == 0 {
			k = key{st.m.requested, len(st.refs) + 1}
		}
		items, err := s.replyItems(st.reply)
		if err != nil {
			return nil, err
		}
		if items == nil {
			out = append(out, candidate{key: k, source: "reply", turn: st.m.turn, call: st.exchange,
				item: -1, hash: st.reply, kind: body.Message, label: "assistant"})
			continue
		}
		// A codex reply is a list of output items, and a later request
		// carries them one by one (own replay sends them back byte for
		// byte). Each item is a candidate of its own under the hash a
		// request piece of the same bytes has, so it is searched once, and
		// an item carrying tool definitions is left out as in a request.
		for i, it := range items {
			label := itemLabel(it)
			h := body.Piece{JSON: it}.Hash()
			if toolItems[label] || seen[h] {
				continue
			}
			seen[h] = true
			out = append(out, candidate{key: key{k.seq, k.sub + i}, source: "reply", turn: st.m.turn, call: st.exchange,
				item: i, hash: st.reply, kind: body.InputItem, label: label})
		}
	}

	// json_type, not a comparison of the text: SQLite's text functions stop
	// at a NUL, which a prompt can hold.
	rows, err = s.r.Query(`SELECT seq, kind, turn, COALESCE(json_extract(data, '$.exchange'), '') FROM events
		WHERE session = ? AND seq <= ? AND json_type(data, '$.text') = 'text' AND (
			kind IN ('turn.started', 'model.responded') OR kind GLOB 'x.*')`, session, hi)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.seq, &c.kind, &c.turn, &c.call); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
		if c.kind == string(event.ModelResponded) && replied[c.call] {
			continue // searched as its reply
		}
		c.source = "event"
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	return out, nil
}

func (s *Store) oldCandidateText(c *candidate, reply *searchReply) ([]byte, error) {
	if c.source == "event" {
		var d string
		if err := s.r.QueryRow(`SELECT data FROM events WHERE seq = ?`, c.seq).Scan(&d); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
		return []byte(d), nil
	}
	if c.source == "reply" && c.item >= 0 {
		if reply.hash != c.hash {
			if s.pieceRead != nil {
				s.pieceRead(c.hash)
			}
			items, err := s.replyItems(c.hash)
			if err != nil {
				return nil, err
			}
			*reply = searchReply{hash: c.hash, items: items}
		}
		if c.item >= len(reply.items) {
			return nil, fmt.Errorf("store: search: a reply item is missing")
		}
		return reply.items[c.item], nil
	}
	if s.pieceRead != nil {
		s.pieceRead(c.hash)
	}
	var data []byte
	if err := s.r.QueryRow(`SELECT bytes FROM pieces WHERE hash = ?`, c.hash).Scan(&data); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	return data, nil
}

// replyItems reads a kept reply and returns its items when it is a list (a
// codex reply's output items), else nil (an Anthropic message).
func (s *Store) replyItems(hash string) ([]json.RawMessage, error) {
	var data []byte
	if err := s.r.QueryRow(`SELECT bytes FROM pieces WHERE hash = ?`, hash).Scan(&data); err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	items, ok := body.Elements(data)
	if !ok {
		return nil, nil
	}
	if items == nil {
		items = []json.RawMessage{}
	}
	return items, nil
}
