package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

// identify stamps identity at the record's single write point. It reads the
// existing turn facts, not a sender's new identity fields. No historical
// event is rewritten, and no reader changes how it derives its facts.
func (s *Store) identify(x execer, e *event.Event) error {
	// A message id is control's fact, bound to a forwarded event from its job
	// (jobs/record.go) and written on control's own turn.ended; a turn's
	// first stored event is its own seed, so it keeps the id it came with.
	sent := e.Message
	e.From, e.To, e.Message = nil, "", ""
	e.For = &event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(s.owner)}
	turn := e.Turn
	if turn == "" && e.Probe {
		turn = e.Run
	}
	seed, found, err := identitySeed(x, e.Session, turn)
	if err != nil {
		return err
	}
	if !found && turn != "" {
		// Control binds a forwarded event's existing agent and origin to
		// its job, including when the runner sends it before the start.
		seed, found = *e, true
		seed.Message = sent
	}
	if found {
		e.To = ids.AgentID(seed.AgentID)
		// The key and the policy are the turn's, as control bound them to
		// its start from the job (jobs/record.go): every event of the turn
		// names them, a call control's relay stored too, and none keeps a
		// sender's own.
		// The cockpit sign-in it was asked through is named beside its key.
		e.KeyID, e.KeyName, e.AgentKeyID, e.Policy = seed.KeyID, seed.KeyName, seed.AgentKeyID, seed.Policy
		e.SignIn = seed.SignIn
		e.Message = seed.Message
		e.From, err = s.messageCaller(x, seed.Origin, map[string]bool{e.Session + "/" + turn: true})
		// The person, through the API key control bound to the turn's job
		// (jobs/record.go): its id and name, never its value. A retry's
		// person carries the key of the turn it repeats (messageCaller).
		withKey(e.From, seed)
	} else if e.Origin != nil {
		e.From, err = s.messageCaller(x, e.Origin, map[string]bool{})
	}
	return err
}

// withKey puts on c, when it is the person with no key yet, the API key
// seed's turn was asked with.
func withKey(c *event.Caller, seed event.Event) {
	if c != nil && c.Kind == event.CallerPerson && c.KeyID == "" && seed.KeyID != "" {
		c.KeyID, c.KeyName = seed.KeyID, seed.KeyName
	}
}

// identitySeed uses the start's existing agent and request-tree facts,
// or control's terminal event when a turn never started.
// A session disambiguates historical turns whose id was a conversation hash.
// Control's turn.ended has no session and names a globally unique turn id.
//
// Every stored event runs it, so it must not read the turn's rows one by one.
// With a session it names all three columns of events_turn_kind, so SQLite
// seeks only the start and end rows (its session or the empty one, three
// kinds). Before (2026-12-07), a filter on turn alone went through
// events_by_turn and read every event of the turn per write: a turn of 2,000
// events read about two million rows (an API test of one took 38 s, -race).
// Of the empty session it keeps control's turn.ended only, as before.
func identitySeed(x execer, session, turn string) (event.Event, bool, error) {
	var e event.Event
	if turn == "" {
		return e, false, nil
	}
	var raw string
	query, args := identitySeedAnySQL, []any{turn}
	if session != "" {
		query, args = identitySeedSQL, []any{session, turn, session}
	}
	err := x.QueryRow(query, args...).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return e, false, nil
	}
	if err != nil {
		return e, false, err
	}
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		return e, false, fmt.Errorf("%w: read turn %s: %w", ErrNeverStored, turn, err)
	}
	return e, true, nil
}

const identitySeedOrder = ` ORDER BY CASE kind WHEN 'turn.started' THEN 0 WHEN 'run.started' THEN 1 ELSE 2 END, seq LIMIT 1`

// identitySeedSQL is a turn's seed within its session, or control's
// turn.ended of no session. Arguments: session, turn, session.
const identitySeedSQL = `SELECT data FROM events WHERE session IN (?, '') AND turn = ?
	AND kind IN ('turn.started', 'run.started', 'turn.ended')
	AND (session = ? OR kind = 'turn.ended')` + identitySeedOrder

// identitySeedAnySQL is a turn's seed in any session. Argument: turn.
const identitySeedAnySQL = `SELECT data FROM events WHERE turn = ?
	AND kind IN ('turn.started', 'run.started', 'turn.ended')` + identitySeedOrder

func (s *Store) messageCaller(x execer, origin *event.Origin, seen map[string]bool) (*event.Caller, error) {
	// A timer's turn is asked for with the person's key, as a turn they send is.
	// So is a step's, of a run a key started.
	if origin == nil || origin.Kind == event.OriginOn || origin.Kind == event.OriginAutomation && origin.Turn == "" {
		return &event.Caller{Kind: event.CallerPerson, ID: ids.CallerID(s.owner)}, nil
	}
	key := origin.Session + "/" + origin.Turn
	if origin.Turn == "" || seen[key] {
		return nil, nil
	}
	seen[key] = true
	seed, found, err := identitySeed(x, origin.Session, origin.Turn)
	if err != nil {
		return nil, err
	}
	if origin.Kind == event.OriginRetry {
		// A retry repeats a message; the earlier turn is not its author.
		if !found {
			return nil, nil
		}
		c, err := s.messageCaller(x, seed.Origin, seen)
		withKey(c, seed)
		return c, err
	}
	return &event.Caller{Kind: event.CallerAgent, ID: ids.CallerID(seed.AgentID), Turn: ids.TurnID(origin.Turn)}, nil
}
