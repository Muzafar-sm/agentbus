package queue

import (
	"database/sql"
	"strconv"
	"strings"
	"sync"
)

// nowParam stands for the time of the call, in nanoseconds, in the text of a
// query (due, laneTake, barriersBefore, givenSQL). The time is
// bound, never written into the text: a runner's take, run every second by
// every runner polling, was a new statement for SQLite to parse at every call
// (2026-12-22: SQLite's parser was 59% of the api tests' CPU, and the take 37%).
// A query that holds it goes through boundNow, and its caller passes the time
// as its last argument.
const nowParam = ":now"

// boundNowText holds each query's text from boundNow, by its text before.
var boundNowText sync.Map

// boundNow is query with nowParam bound as one more parameter after its own:
// each plain ? becomes ?1, ?2 and so on in order, and every nowParam the
// next number, so the caller passes its arguments as before and the time
// last. A query with no nowParam is returned as it is. The text is the same
// at every call, so a prepared statement serves them all.
//
// Only plain ? parameters may stand beside it: a numbered or named one would
// take a number SQLite gives the next ?, so boundNow panics on one, as on any
// misuse a test meets at once.
func boundNow(query string) string {
	if !strings.Contains(query, nowParam) {
		return query
	}
	if s, ok := boundNowText.Load(query); ok {
		return s.(string)
	}
	var b strings.Builder
	n := 0
	var quote byte // the quote a literal or a quoted name is open with
	for i := 0; i < len(query); i++ {
		c := query[i]
		switch {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '\'' || c == '"' || c == '`':
			quote = c
		case c == '?':
			if i+1 < len(query) && query[i+1] >= '0' && query[i+1] <= '9' {
				panic("queue: boundNow: a numbered parameter in " + query)
			}
			n++
			b.WriteString("?" + strconv.Itoa(n))
			continue
		case (c == ':' || c == '@' || c == '$') && i+1 < len(query) && isNameByte(query[i+1]):
			if !strings.HasPrefix(query[i:], nowParam) || (i+len(nowParam) < len(query) && isNameByte(query[i+len(nowParam)])) {
				panic("queue: boundNow: a named parameter in " + query)
			}
			b.WriteString("\x00")
			i += len(nowParam) - 1
			continue
		}
		b.WriteByte(c)
	}
	if quote != 0 {
		panic("queue: boundNow: an open quote in " + query)
	}
	s := strings.ReplaceAll(b.String(), "\x00", "?"+strconv.Itoa(n+1))
	boundNowText.Store(query, s)
	return s
}

func isNameByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// stmtCache holds a connection pool's prepared statements, by their text.
// database/sql parses a query's text at every call that is not a prepared
// statement's, and SQLite's parser was most of a take's cost: the take, the
// longest query the queue has, ran at every poll of every runner.
type stmtCache struct {
	// prep prepares a statement: the writer's Prepare, which waits its turn
	// at the gate, or the readers' pool's.
	prep   func(string) (*sql.Stmt, error)
	once   sync.Once // prepareTakes, on the writer's
	mu     sync.Mutex
	m      map[string]*sql.Stmt
	closed bool
}

func newStmtCache(prep func(string) (*sql.Stmt, error)) *stmtCache {
	return &stmtCache{prep: prep, m: map[string]*sql.Stmt{}}
}

// prepare is text's statement, prepared on first use; nil when it cannot be
// prepared now, and the next call tries again. The lock is not held while
// SQLite prepares, so a reader never waits for another's prepare: two that
// prepare the same text at once keep the first, and the second closes its
// own. On the writer, never call it inside a transaction: preparing waits
// for the one connection the transaction holds, for good. Look one up there
// (has).
func (c *stmtCache) prepare(text string) *sql.Stmt {
	if s := c.has(text); s != nil {
		return s
	}
	s, err := c.prep(text)
	if err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		s.Close()
		return nil
	}
	if had, ok := c.m[text]; ok {
		s.Close()
		return had
	}
	c.m[text] = s
	return s
}

// has is text's statement if one was prepared, else nil.
func (c *stmtCache) has(text string) *sql.Stmt {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.m[text]
}

func (c *stmtCache) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.m {
		s.Close()
	}
	c.m, c.closed = map[string]*sql.Stmt{}, true
}

// takeKinds are the kinds laneFilter gives lane: a runner that takes turns,
// and one whose disk is too full to.
func takeKinds(lane Lane) []string {
	off := false
	a, _ := laneFilter(lane, 1, nil)
	b, _ := laneFilter(lane, 1, &Capabilities{Storage: &StorageReport{Taking: &off}})
	if a == b {
		return []string{a}
	}
	return []string{a, b}
}

// prepareTakes prepares every lane's take on the writer, once, before the
// first Take's transaction holds its one connection. That first take sweeps
// in a transaction anyway (takeIdle), so it waits for the writer as it did;
// every take after finds them prepared, and an idle one still holds no
// write connection.
func (q *Queue) prepareTakes() {
	q.wrStmts.once.Do(func() {
		for _, lane := range []Lane{LaneInteractive, LaneDelegated, LaneFolders} {
			for _, kinds := range takeKinds(lane) {
				q.wrStmts.prepare(boundNow(takeSQL(kinds)))
			}
		}
	})
}

// takeRow runs the take's query of kinds: in tx, by its statement on the
// writer (prepareTakes), and with tx nil, by its statement on the readers.
func (q *Queue) takeRow(tx *sql.Tx, kinds string, args ...any) *sql.Row {
	text := boundNow(takeSQL(kinds))
	if tx == nil {
		return q.readRow(text, args...)
	}
	if s := q.wrStmts.has(text); s != nil {
		return tx.Stmt(s).QueryRow(args...)
	}
	return tx.QueryRow(text, args...)
}

// readRow runs a read of every take (takeIdle) on the readers, by its
// prepared statement.
func (q *Queue) readRow(text string, args ...any) *sql.Row {
	if s := q.rdStmts.prepare(text); s != nil {
		return s.QueryRow(args...)
	}
	return q.rd.QueryRow(text, args...)
}
