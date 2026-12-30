package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

// Snapshot is every session as the stored events up to Seq describe it, or a
// page of them when Sessions bounded it.
type Snapshot struct {
	Store    string    `json:"store" doc:"The store id. Send it back as store."`
	Seq      int64     `json:"seq" doc:"The seq the snapshot was taken at. Send it back as after."`
	Sessions []Session `json:"sessions" doc:"Newest activity first."`
	// NextBefore is the before for the next, older page, set only by Sessions.
	NextBefore *int64 `json:"next_before,omitempty"`
}

// Session is one session in a snapshot.
type Session struct {
	ID      string `json:"id"`
	Harness string `json:"agent" doc:"The harness of the session's own agent (session.agent), set when the session is made (POST /api/v0/sessions agent) or by its first agent's turn: shell for a command session (run_command), whatever its turns ran; a session of an agent stays that agent's, a ! line in it included. Empty only for a session with no agent set."`
	// AgentID is the session's own agent, the fact Harness is read with.
	AgentID string    `json:"agent_id,omitempty" doc:"The session's own agent (session.agent): a saved agent's id, a default agent's (its harness name), or shell for a command session. Absent for a session with no agent set."`
	Client  string    `json:"client" doc:"The harness, from its latest event that named one."`
	Folder  string    `json:"folder" doc:"From the session's latest turn.started or run that names one, passing over a turn with no model. Empty for a session no such run started."`
	Started time.Time `json:"started"`
	Last    time.Time `json:"last" doc:"The time of the session's last activity: its latest event, such as a turn's or a model call's. A rename, an archive or bringing it back, a change of its agent, a stored preview and the removal of its files are no activity."`
	Open    bool      `json:"open" doc:"A run's child for this session is running: a run.started without its run.ended."`
	Turns   int       `json:"turns"`
	// FirstAgent and FirstAgentID are agent and agent_id, kept for clients
	// from before 0.6.15: a session has one agent since 0.6.14.
	FirstAgent   string `json:"first_agent,omitempty" doc:"The same as agent, kept for clients from before 0.6.15: a session has one agent. Absent for a session with no agent set."`
	FirstAgentID string `json:"first_agent_id,omitempty" doc:"The same as agent_id, kept for clients from before 0.6.15. Absent for a session with no agent set."`
	// Origin is the origin of the session's first turn: who started the session
	// when the person did not. kind asked marks a session another agent's turn
	// asked for (ask_agent). Absent for a session the person started. A view
	// can show only the person's sessions by hiding those with an asked origin,
	// nothing dropped from the record.
	Origin *event.Origin `json:"origin,omitempty" doc:"The origin of the session's first turn: kind asked when another agent's turn asked for this session (ask_agent), naming that turn. Absent for a session the person started."`
	// OpenedBy is the session that opened this one, as its session.created says:
	// what an archive follows (openBelowSQL). Origin is the first turn's, which
	// another session may have asked for.
	OpenedBy string `json:"opened_by,omitempty" doc:"The session that opened this one by asking for work or handing over a command. Archiving that session archives this one too. Absent when no session did, when a turn opened it with report none, and when a step of an automation's run did: it is below none. It can differ from origin, which is of the first turn."`
	// OwnerKeys are the keys its first session.created names (event.Owners),
	// empty for a session from before 0.7.6. Never sent: who started a
	// session is told only as the API's mine, worked out for each caller.
	OwnerKeys []string `json:"-"`
	// Usage sums the model.responded events that carried usage. It is nil when
	// none did: absent usage is unknown, never zero.
	Usage *event.Usage `json:"usage" doc:"Sums the replies that carried usage. Null when none did: unknown, never zero."`
	// CostUSD sums the cost_usd of every model.responded. CostComplete is
	// false when any of them lacks a complete cost, or a drop names the
	// session; CostUSD is then a lower bound, or nil when unknown
	// (event.KnownCost).
	CostUSD      *float64 `json:"cost_usd" doc:"Sums cost_usd over the session's model.responded events. Null when it is unknown: cost_complete is false and nothing in it has a known cost above $0. Never 0 for an unknown cost."`
	CostComplete bool     `json:"cost_complete" doc:"False when a reply lacks a complete cost, or a drop names the session."`
	// Resumable: POST /api/v0/turns with this session can run its next turn
	// now. It comes from AgentBus's own record, never from a vendor's resume
	// id alone, since AgentBus builds each turn's context itself: a session
	// AgentBus made (a session.created that names a workspace) is resumable
	// unless a run holds it open, whatever its turns ran (a shell turn
	// too). A session AgentBus did not make (first seen from a terminal) is
	// resumable when a run.ended gave it a resume_id and it is not open.
	// The API also sets it false for a closed session.
	Resumable bool `json:"resumable" doc:"True when POST /api/v0/turns can run this session's next turn now. A session AgentBus created (POST /api/v0/sessions) is resumable unless a turn's run holds it open or it is closed, whatever its turns ran, a shell turn included: AgentBus builds each turn's context from its own record. A session first seen from a terminal is resumable only once a run gave it the vendor's resume id, and not while open."`
	// Title is the title of the session's latest session.renamed, else the
	// text of its first turn.started that has text, the person's own words,
	// cut to TitleRunes. Absent with neither.
	Title string `json:"title,omitempty" doc:"The name from the session's latest session.renamed; without one, the person's words from the first turn.started with text, cut to 120 characters."`
	// Archived is when the session's latest session.archived set it archived,
	// nil when it is not archived (never archived, or the latest un-archived
	// it). An archive hides the session from the default list, and each
	// machine removes its home and copy (jobs/lifecycle.go).
	Archived *time.Time `json:"archived,omitempty" doc:"When the session was archived, by PATCH archived:true; absent when not archived. The list hides archived sessions unless archived=true. Its home and copy are removed; a message to it brings it back."`
	// Scratch, for a session with no working folder, is the session whose
	// scratch it runs in (ScratchOf). It has no workspace then, and no mode.
	Scratch ids.SessionID `json:"-"`
	// Workspace is where the session's turns run, and Mode is that
	// workspace's mode, folded in so a list need not read each workspace. The
	// workspace is the one the session's turn.started events name, or the
	// session's own id for a session migrated from before workspaces. The
	// mode comes from the workspace's workspace.created.
	Workspace string `json:"workspace,omitempty" doc:"The session's workspace, where its turns run (ws_ and 16 hex digits, or the session's own id for a migrated session). Absent for a session with no folder."`
	Mode      string `json:"mode,omitempty" doc:"The session's workspace mode: direct (the person's folder as it is) or copy (a copy behind a wall). Absent for a session with no folder."`

	// LastSeq is the seq of the session's latest activity (the same events that
	// set last, so not a rename or a stored preview). Sessions are ordered by
	// it, newest first, and it is the cursor a page is taken before. Not sent.
	LastSeq int64 `json:"-"`

	// Why cost_complete is false. Not sent: the contract has no field for
	// them.
	UsageMissing     int  `json:"-"` // model.responded events with no usage
	OutputIncomplete bool `json:"-"` // a call's output count was a lower bound
	CostMissing      int  `json:"-"` // model.responded events without cost_complete true
	EventsDropped    bool `json:"-"` // an events.dropped names this session or all
}

// Snapshot computes every session from the stored events.
func (s *Store) Snapshot() (Snapshot, error) {
	return s.snapshotAt(s.Last())
}

// Sessions is a page of the snapshot taken at a fixed seq, newest activity
// first (by the activity's time). at pins the snapshot: a negative at is no pin
// (the latest, and its seq is the page's seq), while 0 or more pins to that
// seq, so later pages pass the first page's seq back and every page is of the
// same snapshot -- without it a session's own activity would move it and the
// paging would skip it. before is the previous page's next_before, naming its
// last session by its unique last seq; the page is the sessions after it in the
// order. next_before is set to the last one shown when an older one was left
// out. The whole snapshot is still computed; the page bounds the answer.
func (s *Store) Sessions(at, before int64, limit int) (Snapshot, error) {
	// A pin above the latest seq would let later events in, which is what the
	// pin is for keeping out, so it is capped to the latest; the API rejects it
	// outright so a caller cannot page against a snapshot that never existed.
	hi := s.Last()
	if at >= 0 && at < hi {
		hi = at
	}
	snap, err := s.snapshotAt(hi)
	if err != nil {
		return snap, err
	}
	all := snap.Sessions
	if before > 0 {
		// before is the last session of the previous page, named by its unique
		// LastSeq. The next page is the sessions after it in the stable order,
		// so the order can be by time while the cursor stays a plain seq. A
		// before that names no session (stale, or not of this pin) pages past
		// the end.
		i := 0
		for i < len(all) && all[i].LastSeq != before {
			i++
		}
		if i < len(all) {
			all = all[i+1:]
		} else {
			all = nil
		}
	}
	if limit > 0 && len(all) > limit {
		all = all[:limit]
		// next_before is the last session shown, as GET /turns does it: the
		// next page is the sessions below it, so none repeats and none is
		// skipped.
		next := all[len(all)-1].LastSeq
		snap.NextBefore = &next
	}
	snap.Sessions = all
	return snap, nil
}

// TitleRunes bounds a session's title, "…" included.
const TitleRunes = 120

// The two sources of a session's title, each a query of session, text and seq
// to finish with more conditions and GROUP BY session.
const (
	firstText = `SELECT session, json_extract(data, '$.text'), MIN(seq) FROM events
		WHERE kind = 'turn.started'
			AND COALESCE(json_extract(data, '$.probe'), 0) <> 1
			AND COALESCE(json_extract(data, '$.text'), '') <> ''`
	latestRename = `SELECT session, COALESCE(json_extract(data, '$.title'), ''), MAX(seq) FROM events
		WHERE kind = 'session.renamed'`
	// A session created with a title (POST /api/v0/sessions) keeps it until a
	// rename: it wins over the first message (the person named the session) and
	// loses to a later rename.
	createdTitle = `SELECT session, COALESCE(json_extract(data, '$.title'), ''), MAX(seq) FROM events
		WHERE kind = 'session.created' AND COALESCE(json_extract(data, '$.title'), '') <> ''`
	// The session's latest session.archived: its archived flag and time, from
	// the row MAX(seq) picks. archived 1 means archived at that time, 0 (the
	// un-archive, which omits the field) means not.
	latestArchived = `SELECT session, COALESCE(json_extract(data, '$.archived'), 0), time, MAX(seq) FROM events
		WHERE kind = 'session.archived'`
)

// Rename stores e, a session.renamed, with OldTitle set to the session's title
// before it: the latest rename, else its first message cut to TitleRunes, as
// Snapshot computes it. The title is read and e written under one lock, so
// two renames each name the title the other left.
func (s *Store) Rename(e event.Event) (event.Event, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return e, ErrClosed
	}
	old := ""
	for i, q := range []string{firstText, createdTitle, latestRename} {
		var id, text string
		var seq int64
		err := s.r.QueryRow(q+` AND session = ? GROUP BY session`, e.Session).Scan(&id, &text, &seq)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return e, fmt.Errorf("store: read title: %w", err)
		}
		old = titleOf(i == 0, text)
	}
	e.Kind = event.SessionRenamed
	e.OldTitle = old
	out, _, err := s.appendLocked(e)
	return out, err
}

// SetArchived records e, a session.archived with e.Archived set, unless the
// session is already in that state: then the first archive time is kept, and
// changed is false. An archive also takes every open session below it
// (openBelowSQL), each with an event of its own that names e's session
// (ArchivedWith), whether or not e's session was archived already. All of it is
// read and written under one lock and in one transaction, so there is never
// half an archive, and the latest event wins. Bringing a session back brings
// back that one only. It does not check the session exists; the caller does.
// Like Rename, it works on a session that has no workspace row yet.
func (s *Store) SetArchived(e event.Event) (out event.Event, changed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return e, false, ErrClosed
	}
	was, err := s.ArchiveOf(e.Session)
	if err != nil {
		return e, false, err
	}
	e.Kind = event.SessionArchived
	var evs []event.Event
	if changed = was.Archived != e.Archived; changed {
		evs = append(evs, e)
	}
	if e.Archived {
		below, err := s.openBelow(e.Session)
		if err != nil {
			return e, false, err
		}
		for _, session := range below {
			b := e
			b.ID, b.Session, b.ArchivedWith = e.ID+"_"+session, session, e.Session
			evs = append(evs, b)
		}
	}
	if len(evs) == 0 {
		return e, false, nil
	}
	all, _, err := s.appendOnceAllLocked(evs)
	if err != nil {
		return e, false, err
	}
	if changed {
		e = all[0]
	}
	return e, changed, nil
}

// openBelowSQL is every session below ?1 that is not archived, oldest first:
// those it opened by asking, as their session.created says (SessionOpening), at
// any depth, below an archived one too. UNION keeps each once, so a circle ends.
const openBelowSQL = `WITH RECURSIVE opened(session, opener, seq) AS MATERIALIZED (
		SELECT session, json_extract(data, '$.origin.session'), seq FROM events
		WHERE kind = 'session.created' AND COALESCE(json_extract(data, '$.origin.session'), '') <> ''
	), below(session, seq) AS (
		SELECT session, seq FROM opened WHERE opener = ?1
		UNION SELECT o.session, o.seq FROM below b CROSS JOIN opened o ON o.opener = b.session
	)
	SELECT b.session FROM below b WHERE b.session <> ?1
		AND COALESCE((SELECT json_extract(a.data, '$.archived') FROM events a WHERE a.kind = 'session.archived' AND a.session = b.session
			ORDER BY a.seq DESC LIMIT 1), 0) = 0
	ORDER BY b.seq`

func (s *Store) openBelow(session string) ([]string, error) {
	rows, err := s.r.Query(openBelowSQL, session)
	if err != nil {
		return nil, fmt.Errorf("store: read the sessions below: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("store: read the sessions below: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read the sessions below: %w", err)
	}
	return out, nil
}

// ArchiveMark is a session's latest session.archived.
type ArchiveMark struct {
	ID       string
	Seq      int64
	Time     time.Time
	Archived bool
	Why      string // empty on one from before 0.7.2, which removed nothing
}

// ArchiveOf is session's latest session.archived, the zero mark for a session
// never archived.
func (s *Store) ArchiveOf(session string) (ArchiveMark, error) {
	var m ArchiveMark
	var when int64
	err := s.r.QueryRow(`SELECT json_extract(data, '$.id'), seq, time, COALESCE(json_extract(data, '$.archived'), 0), COALESCE(json_extract(data, '$.archive_why'), '')
		FROM events WHERE kind = 'session.archived' AND session = ? ORDER BY seq DESC LIMIT 1`, session).Scan(&m.ID, &m.Seq, &when, &m.Archived, &m.Why)
	if errors.Is(err, sql.ErrNoRows) {
		return ArchiveMark{}, nil
	}
	if err != nil {
		return m, fmt.Errorf("store: read archived: %w", err)
	}
	m.Time = time.Unix(0, when).UTC()
	return m, nil
}

// OpenSessionsIn says whether a session of workspace ws other than except is
// not archived: one that may still use its copy. A session is of the
// workspace its session.created or a turn.started of it names, or of its own
// id, for one from before workspaces. With after set, only a session created
// after that place in the record counts.
func (s *Store) OpenSessionsIn(ws ids.WorkspaceID, except string, after int64) (bool, error) {
	var open bool
	err := s.r.QueryRow(`SELECT EXISTS (SELECT 1 FROM (
			SELECT session FROM events WHERE kind = 'session.created' AND json_extract(data, '$.workspace') = ?1
			UNION SELECT session FROM events WHERE kind = 'turn.started' AND json_extract(data, '$.workspace') = ?1
			UNION SELECT session FROM events WHERE session = ?1) o
		WHERE o.session <> '' AND o.session <> ?2
			AND COALESCE((SELECT json_extract(a.data, '$.archived') FROM events a WHERE a.kind = 'session.archived' AND a.session = o.session
				ORDER BY a.seq DESC LIMIT 1), 0) = 0
			AND (?3 = 0 OR EXISTS (SELECT 1 FROM events c WHERE c.kind = 'session.created' AND c.session = o.session AND c.seq > ?3)))`,
		string(ws), except, after).Scan(&open)
	if err != nil {
		return false, fmt.Errorf("store: read the workspace's sessions: %w", err)
	}
	return open, nil
}

// titleOf is the title text gives: a rename's as it is, a first message's
// (first true) on one line, each run of spaces, line breaks and other
// control characters made one space, as a rename must be.
func titleOf(first bool, text string) string {
	if first {
		text = strings.Join(strings.FieldsFunc(text, func(r rune) bool {
			return unicode.IsSpace(r) || unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
		}), " ")
	}
	return title(text)
}

// title is text cut to TitleRunes runes, ending in "…" when cut.
func title(text string) string {
	if utf8.RuneCountInString(text) <= TitleRunes {
		return text
	}
	r := []rune(text)
	return string(r[:TitleRunes-1]) + "…"
}

// drops reads the events.dropped up to seq hi: all is true when one said every
// session lost events, and named holds each session one listed.
func (s *Store) drops(hi int64) (all bool, named map[string]bool, err error) {
	return s.dropsWhere(`seq <= ?`, hi)
}

// dropsWhere is drops over the events.dropped that where picks.
func (s *Store) dropsWhere(where string, args ...any) (all bool, named map[string]bool, err error) {
	rows, err := s.r.Query(`SELECT json_extract(data, '$.all_sessions'), json_extract(data, '$.sessions')
		FROM events INDEXED BY events_kind WHERE kind = 'events.dropped' AND `+where, args...)
	if err != nil {
		return false, nil, fmt.Errorf("store: read drops: %w", err)
	}
	defer rows.Close()
	named = map[string]bool{}
	for rows.Next() {
		var allSessions sql.NullInt64
		var list sql.NullString
		if err := rows.Scan(&allSessions, &list); err != nil {
			return false, nil, fmt.Errorf("store: read drops: %w", err)
		}
		if allSessions.Int64 == 1 {
			all = true
		}
		for _, id := range decodeList(list.String) {
			named[id] = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, nil, fmt.Errorf("store: read drops: %w", err)
	}
	return all, named, nil
}

func decodeList(s string) []string {
	if s == "" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil
	}
	return out
}
