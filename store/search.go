package store

// Search: text search over one session's stored history, for an agent that
// reads its own earlier turns, and for a cockpit.
//
// What is searched:
//   - the messages (Anthropic) and input items (OpenAI Responses) of the
//     session's stored requests, tool results among them. A message comes
//     back in every later request of its conversation, so each piece is
//     searched once, in the first call that carried it. System blocks,
//     instructions and tool definitions (Anthropic's tool pieces, and codex's
//     additional_tools and tool_search_output items) are not searched: every
//     call repeats them, and they are the harness's, not the work's;
//   - each call's kept reply (the model's message as the harness sends it
//     back next), once, the same way; a codex reply, a list of output items,
//     item by item, each under its own hash as a request item would be, so
//     an item a later request carries is searched once, and an item with
//     tool definitions (toolItems) is left out;
//   - the text of three kinds of event: a turn's turn.started (the prompt as
//     sent), a program's own x.* event, and a model.responded whose reply is
//     not searched as a reply: none is kept (one that failed or was cut
//     off), or it is kept but its call's request is not.
//
// Inside a piece only the string values are read, decoded from JSON, so an
// escaped quote or é matches as the character it is. Ids, types, roles,
// signatures, encrypted reasoning and base64 data are skipped, but not in a
// tool call's input: its keys are the tool's, so an id there is what the agent
// asked for. A match ignores case, rune by rune (Unicode simple folding).
//
// How it finds them without reading a call's piece list: searchindex.go says
// which pieces may hold the query, and searchplaces.go where the session
// first carried each.
//
// A call with no model.requested event stored for it (the event queue fell
// behind) has no seq and no turn, so it is not searched.

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/body"
)

// SearchQuery picks a page of hits.
type SearchQuery struct {
	Session string
	Q       string
	// Before is the NextBefore of the previous page; empty for the newest.
	Before string
	Limit  int
	// SkipTurn leaves out the hits of this turn: the turn that searches, so
	// its own search call is never a hit. Empty: none is left out.
	SkipTurn string
	// MaxBytes bounds the hits' JSON on one page. A page holds at least one
	// hit.
	MaxBytes int
	// MaxScan bounds the text read for one page, in bytes. A page reads at
	// least one piece or event.
	MaxScan int
}

// SearchPageBytes and SearchScanBytes are the bounds the API uses.
const (
	SearchPageBytes = 1 << 20
	SearchScanBytes = 64 << 20
)

// SnippetRunes is how many characters a snippet keeps on each side of the
// match.
const SnippetRunes = 80

// SearchResult is one page of hits.
type SearchResult struct {
	Store string      `json:"store" doc:"The store id."`
	Hits  []SearchHit `json:"hits" doc:"Newest first. One hit per piece or event: its first match."`
	// NextBefore is the cursor of the next, older page.
	NextBefore *string `json:"next_before" doc:"Send it as before for the next, older page; null when nothing older is left. A page stops at limit hits, at 1 MiB of hits, or after reading 64 MiB of text, whichever comes first, so a page can hold fewer than limit hits, even none, and still have a next page."`
}

// SearchHit is one match.
type SearchHit struct {
	Source  string `json:"source" doc:"request: a message or input item of a call's request. reply: a call's kept reply. event: an event's text."`
	Turn    string `json:"turn" doc:"The turn of the call or event. Empty for traffic no turn id names."`
	Call    string `json:"call,omitempty" doc:"The model call, the exchange of its events. Absent on an event hit without one."`
	Piece   *int   `json:"piece,omitempty" doc:"On a request hit: the piece's index in the call's request, as GET /api/v0/turns/{id}/calls/{call}/pieces/{n} takes it."`
	Seq     int64  `json:"seq" doc:"The event the hit is ordered by: the call's model.requested for a request hit, its model.responded for a reply hit (model.requested when none is stored), the event itself for an event hit."`
	Kind    string `json:"kind" doc:"On a request or reply hit: the piece's kind, message or input_item. On an event hit: the event's kind."`
	Role    string `json:"role,omitempty" doc:"On a request or reply hit: the piece's label, a message's role or an input item's role or type."`
	Block   string `json:"block,omitempty" doc:"The type of the content block the match is in, such as text, tool_use, tool_result, thinking or function_call_output. Absent when the text is in no typed block."`
	Snippet string `json:"snippet" doc:"Up to 80 characters on each side of the first match, cut at whole characters; … marks a cut. Valid UTF-8; a NUL byte in the text stays a NUL character."`
	Read    string `json:"read" doc:"The path that returns the whole of what matched: the piece, the reply, or a one-event page of the session's events."`
}

// ErrSearchCursor: a before that no page gave.
var ErrSearchCursor = errors.New("store: before is not a search cursor")

var searchCursor = regexp.MustCompile(`^(0|[1-9][0-9]{0,17})\.(0|[1-9][0-9]{0,8})$`)

// key orders candidates: by seq, then by sub within one seq.
type key struct {
	seq int64
	sub int
}

func (k key) less(o key) bool { return k.seq < o.seq || k.seq == o.seq && k.sub < o.sub }

func (k key) String() string { return strconv.FormatInt(k.seq, 10) + "." + strconv.Itoa(k.sub) }

func parseCursor(s string) (key, error) {
	m := searchCursor.FindStringSubmatch(s)
	if m == nil {
		return key{}, ErrSearchCursor
	}
	seq, err1 := strconv.ParseInt(m[1], 10, 64)
	sub, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return key{}, ErrSearchCursor
	}
	return key{seq, sub}, nil
}

// candidate is one thing to search: a piece of a call, a reply, or an event.
type candidate struct {
	key
	source     string
	turn, call string
	piece      int // a request piece's index
	// item, on a reply candidate, is the index of one output item of a
	// codex reply (a JSON list); -1 for a reply searched whole.
	item        int
	hash        string
	kind, label string
	// made is the seq of the call's model.requested, which names its turn
	// and call. row, when not 0, is the rowid of the piece to read, for a
	// candidate whose hash is not read yet.
	made, row int64
	// skip marks an event the index says cannot hold the query: it is not
	// read, and counts size bytes towards the page's bound.
	skip bool
	size int
}

// Search finds q in the session's stored history, newest first.
func (s *Store) Search(q SearchQuery) (SearchResult, error) {
	res := SearchResult{Store: s.id, Hits: []SearchHit{}}
	before := key{seq: 1<<63 - 1}
	if q.Before != "" {
		k, err := parseCursor(q.Before)
		if err != nil {
			return res, err
		}
		before = k
	}
	// One snapshot for the whole page, so the index, the places and the
	// record agree. The index leads from the query to its pieces, and the
	// places from them to where this session first carried each
	// (searchplaces.go). They come newest first, as they are needed.
	tx, err := s.r.Begin()
	if err != nil {
		return res, fmt.Errorf("store: search: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	cands, err := s.newCandidates(tx, q.Session, q.Q, before)
	if err != nil {
		return res, err
	}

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
	for {
		c, err := cands.next()
		if err != nil {
			return res, err
		}
		if c == nil {
			return res, nil
		}
		if len(res.Hits) == q.Limit || (last != nil && scanned >= q.MaxScan) {
			stop()
			return res, nil
		}
		if q.SkipTurn != "" && c.turn == q.SkipTurn {
			last = &c.key
			continue
		}
		if c.skip {
			scanned += c.size
			last = &c.key
			continue
		}
		text, err := s.candidateText(tx, c, &reply)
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
}

// Items of a reply share a sequence number and are searched together.
// A search only needs to keep the last reply it split.
type searchReply struct {
	hash  string
	items []json.RawMessage
}

func (s *Store) candidateText(q querier, c *candidate, reply *searchReply) ([]byte, error) {
	if c.source == "event" {
		var d string
		if err := q.QueryRow(`SELECT data FROM events WHERE seq = ?`, c.seq).Scan(&d); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
		return []byte(d), nil
	}
	if c.row != 0 {
		if err := q.QueryRow(`SELECT hash FROM pieces WHERE rowid = ?`, c.row).Scan(&c.hash); err != nil {
			return nil, fmt.Errorf("store: search: %w", err)
		}
	}
	if c.item >= 0 && reply.hash == c.hash {
		return reply.at(c.item)
	}
	if s.pieceRead != nil {
		s.pieceRead(c.hash)
	}
	data, err := pieceBytes(q, c.hash)
	if err != nil {
		return nil, fmt.Errorf("store: search: %w", err)
	}
	if c.item < 0 {
		return data, nil
	}
	items, _ := splitReply(data)
	*reply = searchReply{hash: c.hash, items: items}
	return reply.at(c.item)
}

func (r *searchReply) at(item int) ([]byte, error) {
	if item >= len(r.items) {
		return nil, fmt.Errorf("store: search: a reply item is missing")
	}
	return r.items[item], nil
}

// pieceBytes reads a kept piece.
func pieceBytes(q querier, hash string) (b []byte, err error) {
	err = q.QueryRow(`SELECT bytes FROM pieces WHERE hash = ?`, hash).Scan(&b)
	return b, err
}

// splitReply is a kept reply's items when it is a list (a codex reply's
// output items); list is false for an Anthropic message.
func splitReply(data []byte) (items []json.RawMessage, list bool) { return body.Elements(data) }

// eventText is the text of an event that Search reads.
func eventText(data []byte) (string, bool) {
	var e struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(data, &e) != nil {
		return "", false
	}
	return e.Text, true
}

// itemLabel names an output item as the OpenAI adapter names an input item:
// a message by its role, anything else by its type.
func itemLabel(raw json.RawMessage) string {
	if t := body.Label(raw, "type"); t != "" && t != "message" {
		return t
	}
	return body.Label(raw, "role")
}

// readPath is the API path that returns the whole of c.
func (s *Store) readPath(session string, c *candidate) string {
	switch {
	case c.turn == "":
	case c.source == "request":
		return "/api/v0/turns/" + c.turn + "/calls/" + c.call + "/pieces/" + strconv.Itoa(c.piece)
	case c.source == "reply":
		return "/api/v0/turns/" + c.turn + "/calls/" + c.call + "/pieces/reply"
	}
	return "/api/v0/sessions/" + session + "/events?store=" + s.id + "&after=" + strconv.FormatInt(c.seq-1, 10) + "&limit=1"
}

// toolItems are the OpenAI input items that carry tool definitions, by their
// type (the label the adapter gives an input item that is not a message):
// codex-cli 0.164.0 sends its tools as an additional_tools item, and a tool
// search's output loads more. They are left out like Anthropic's tool pieces,
// by kind, never by their text.
var toolItems = map[string]bool{"additional_tools": true, "tool_search_output": true}

// skipKeys are the JSON keys whose string values are not text of the work.
var skipKeys = map[string]bool{
	"type": true, "id": true, "tool_use_id": true, "call_id": true, "role": true, "status": true,
	"signature": true, "encrypted_content": true, "data": true, "media_type": true, "cache_control": true,
}

// callBlocks are the Anthropic blocks whose input is a tool call's arguments
// as JSON. OpenAI's calls carry theirs as one string, read whole.
var callBlocks = map[string]bool{"tool_use": true, "server_tool_use": true, "mcp_tool_use": true}

// matcher finds one query in text, ignoring case.
type matcher struct {
	q []rune
	// ascii marks the ASCII bytes the query's first rune folds to, so most
	// positions are refused without decoding a rune.
	ascii  [utf8.RuneSelf]bool
	first  []rune // every rune the first folds to, the first included
	nonASC bool   // first folds to a rune outside ASCII
}

func newMatcher(q string) *matcher {
	m := &matcher{q: []rune(q)}
	if len(m.q) == 0 {
		return m
	}
	r := m.q[0]
	for f := r; ; {
		m.first = append(m.first, f)
		if f < utf8.RuneSelf {
			m.ascii[f] = true
		} else {
			m.nonASC = true
		}
		if f = unicode.SimpleFold(f); f == r {
			break
		}
	}
	return m
}

// find searches a candidate's data and makes its hit.
func (m *matcher) find(data []byte, c *candidate) (SearchHit, bool) {
	hit := SearchHit{Source: c.source, Turn: c.turn, Call: c.call, Seq: c.seq, Kind: c.kind}
	if c.source == "event" {
		text, ok := eventText(data)
		if !ok {
			return hit, false
		}
		snip, ok := m.snippet(text)
		hit.Snippet = snip
		return hit, ok
	}
	if c.source == "request" {
		p := c.piece
		hit.Piece = &p
	}
	hit.Role = c.label
	var v any
	if json.Unmarshal(data, &v) != nil {
		// Not JSON: read the bytes as text.
		snip, ok := m.snippet(string(data))
		hit.Snippet = snip
		return hit, ok
	}
	found := false
	walk(v, "", false, func(text, block string) bool {
		if snip, ok := m.snippet(text); ok {
			hit.Snippet, hit.Block, found = snip, block, true
			return true
		}
		return false
	})
	return hit, found
}

// walk calls f on every string value of v outside skipKeys, with the type of
// the object nearest around it, until f returns true. In a tool call's input
// (input) no key is skipped, and the type stays the call's: a key named type
// there is the tool's own.
func walk(v any, block string, input bool, f func(text, block string) bool) bool {
	switch x := v.(type) {
	case string:
		return f(x, block)
	case []any:
		for _, e := range x {
			if walk(e, block, input, f) {
				return true
			}
		}
	case map[string]any:
		if t, ok := x["type"].(string); ok && !input {
			block = t
		}
		// In a fixed order, so the same piece always gives the same hit.
		keys := make([]string, 0, len(x))
		for k := range x {
			if input || !skipKeys[k] {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			if walk(x[k], block, input || k == "input" && callBlocks[block], f) {
				return true
			}
		}
	}
	return false
}

// snippet finds the query in text and cuts the text around the first match.
func (m *matcher) snippet(text string) (string, bool) {
	i, j := m.index(text)
	if i < 0 {
		return "", false
	}
	start := i
	for n := 0; n < SnippetRunes && start > 0; n++ {
		_, size := utf8.DecodeLastRuneInString(text[:start])
		start -= size
	}
	end := j
	for n := 0; n < SnippetRunes && end < len(text); n++ {
		_, size := utf8.DecodeRuneInString(text[end:])
		end += size
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…")
	}
	b.WriteString(text[start:end])
	if end < len(text) {
		b.WriteString("…")
	}
	return strings.ToValidUTF8(b.String(), "�"), true
}

// match reports whether s holds the query.
func (m *matcher) match(s string) bool { i, _ := m.index(s); return i >= 0 }

// index is the byte span of the first match of the query in s, or -1, -1.
func (m *matcher) index(s string) (int, int) {
	if len(m.q) == 0 {
		return -1, -1
	}
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if m.ascii[c] {
				if n, ok := m.prefix(s[i:]); ok {
					return i, i + n
				}
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if m.nonASC && m.isFirst(r) {
			if n, ok := m.prefix(s[i:]); ok {
				return i, i + n
			}
		}
		i += size
	}
	return -1, -1
}

func (m *matcher) isFirst(r rune) bool {
	for _, f := range m.first {
		if f == r {
			return true
		}
	}
	return false
}

// prefix reports whether s starts with the query, ignoring case, and how many
// bytes of s the match takes.
func (m *matcher) prefix(s string) (int, bool) {
	n := 0
	for _, qr := range m.q {
		if n >= len(s) {
			return 0, false
		}
		r, size := utf8.DecodeRuneInString(s[n:])
		if r != qr && !foldsTo(r, qr) {
			return 0, false
		}
		n += size
	}
	return n, true
}

// foldsTo reports whether a and b are the same rune under simple folding.
func foldsTo(a, b rune) bool {
	for f := unicode.SimpleFold(a); f != a; f = unicode.SimpleFold(f) {
		if f == b {
			return true
		}
	}
	return false
}
