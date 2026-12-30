package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"
)

// What calls cost, summed from the record: the replies themselves
// (model.responded), read when asked, through events_costs. No sum is stored,
// so none can disagree with the events.
//
// The store sums by turn, the finest thing a cost is of, with whose it is.
// The API adds the turns up (api/costs.go), since only it knows which of them
// the caller may read.

// Why a reply is not wholly counted.
const (
	// CostNoPrice: the reply had usage, and nothing in it has a known price.
	CostNoPrice = "no_price"
	// CostNoUsage: the reply had no usage, as when the vendor refused it.
	CostNoUsage = "no_usage"
	// CostPartial: part of the reply has a known price. That part is counted.
	CostPartial = "partial"
)

// NotCounted is some replies of one model that are not wholly counted, and why.
type NotCounted struct {
	Model string
	Why   string
	Calls int
}

// TurnCost is what one turn's replies in a range cost.
type TurnCost struct {
	Session, Turn string
	// StartingKey is the replies' key_id, ActingKey their agent_key_id, and
	// Agent the saved agent. Each is "" when the record names none.
	StartingKey, ActingKey, Agent string
	Calls                         int
	USD                           float64
	NotCounted                    []NotCounted
	// Dropped: an events.dropped names the turn's session, or all of them,
	// so the record may miss calls of it.
	Dropped bool
}

// CostQuery picks the replies to sum: those that came at From or later and
// before To, up to seq At. A zero From or To is no bound.
type CostQuery struct {
	At       int64
	From, To time.Time
	// Agents also finds the agent of a turn whose replies name none (before
	// 0.6.14), from its turn.started.
	Agents bool
}

// times are q's From and To as the record keeps a time.
func (q CostQuery) times() (from, to int64) {
	from, to = math.MinInt64, math.MaxInt64
	if !q.From.IsZero() {
		from = q.From.UnixNano()
	}
	if !q.To.IsZero() {
		to = q.To.UnixNano()
	}
	return from, to
}

// costsSQL sums the replies of a time range by turn, and by what is missing
// from each. Its arguments are the range's first time, the time it ends
// before, and the highest seq. Each field is spelled as events_costs spells
// it, so no reply's row is read. replies is materialized for that: grouping by a
// field of data itself made SQLite read every reply's row
// (TestHotReadsUseTheirIndexes).
const costsSQL = `WITH replies AS MATERIALIZED (SELECT session, turn,
			COALESCE(json_extract(data, '$.key_id'), '') AS starting,
			COALESCE(json_extract(data, '$.agent_key_id'), '') AS acting,
			COALESCE(json_extract(data, '$.to'), '') AS agent,
			COALESCE(json_extract(data, '$.model'), '') AS model,
			json_extract(data, '$.cost_usd') AS usd,
			CASE WHEN COALESCE(json_extract(data, '$.cost_complete'), 0) = 1 THEN ''
				WHEN json_extract(data, '$.cost_usd') IS NOT NULL THEN '` + CostPartial + `'
				WHEN COALESCE(json_type(data, '$.usage'), 'null') = 'object' THEN '` + CostNoPrice + `'
				ELSE '` + CostNoUsage + `' END AS why
			FROM events INDEXED BY events_costs
			WHERE kind = 'model.responded' AND time >= ? AND time < ? AND seq <= ?)
		SELECT session, turn, why, CASE WHEN why = '' THEN '' ELSE model END AS missing,
			starting, acting, agent, COUNT(*), COALESCE(SUM(usd), 0)
		FROM replies GROUP BY session, turn, starting, acting, agent, why, missing`

// turnAgentSQL is the agent a turn's start names. Arguments: session, turn.
const turnAgentSQL = `SELECT COALESCE(json_extract(data, '$.agent_id'), '') FROM events INDEXED BY events_turn_started
		WHERE kind = 'turn.started' AND turn <> '' AND session = ? AND turn = ?`

// Costs is what each turn's replies that q picks cost, in no order. The replies
// of no turn come by session, keys and agent.
func (s *Store) Costs(q CostQuery) ([]TurnCost, error) {
	from, to := q.times()
	dropAll, dropped, err := s.dropsSince(from, q.At)
	if err != nil {
		return nil, err
	}
	rows, err := s.r.Query(costsSQL, from, to, q.At)
	if err != nil {
		return nil, fmt.Errorf("store: sum costs: %w", err)
	}
	defer rows.Close()
	// A turn is one key's and one agent's, so its replies are one TurnCost,
	// those that name fewer of them (from before a field existed) too. The
	// replies of no turn, a harness's checks as it starts, can be of several in
	// one session: each key and agent has a TurnCost of its own.
	type key struct{ session, turn, starting, acting, agent string }
	at := map[key]int{}
	var out []TurnCost
	for rows.Next() {
		var r TurnCost
		var n NotCounted
		if err := rows.Scan(&r.Session, &r.Turn, &n.Why, &n.Model, &r.StartingKey, &r.ActingKey, &r.Agent, &n.Calls, &r.USD); err != nil {
			return nil, fmt.Errorf("store: sum costs: %w", err)
		}
		k := key{session: r.Session, turn: r.Turn}
		if r.Turn == "" {
			k.starting, k.acting, k.agent = r.StartingKey, r.ActingKey, r.Agent
		}
		i, ok := at[k]
		if !ok {
			i = len(out)
			at[k] = i
			out = append(out, TurnCost{Session: r.Session, Turn: r.Turn, Dropped: dropAll || dropped[r.Session]})
		}
		t := &out[i]
		t.StartingKey, t.ActingKey, t.Agent = max(t.StartingKey, r.StartingKey), max(t.ActingKey, r.ActingKey), max(t.Agent, r.Agent)
		t.Calls += n.Calls
		t.USD += r.USD
		if n.Why != "" {
			t.NotCounted = append(t.NotCounted, n)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: sum costs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("store: sum costs: %w", err)
	}
	if !q.Agents {
		return out, nil
	}
	st, err := s.r.Prepare(turnAgentSQL)
	if err != nil {
		return nil, fmt.Errorf("store: read a turn's agent: %w", err)
	}
	defer st.Close()
	for i := range out {
		t := &out[i]
		if t.Agent != "" || t.Turn == "" {
			continue
		}
		if err := st.QueryRow(t.Session, t.Turn).Scan(&t.Agent); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: read a turn's agent: %w", err)
		}
	}
	return out, nil
}

// sessionBeganSQL is when a session began, null when the record cannot say. Its
// arguments: the session, and the highest seq. A session AgentBus made has one
// of these kinds first, written before its first model call and never through
// the gateway's queue, so never dropped. One seen only through the gateway has
// none: its first event may be a later call than those it lost. turn.started is
// not one of them: gateways before 0.6.10 stored it from a model call.
const sessionBeganSQL = `SELECT CASE WHEN MIN(CASE WHEN kind IN ('session.created', 'session.registered', 'session.agent', 'run.started') THEN time END) = MIN(time) THEN MIN(time) END
		FROM events INDEXED BY events_activity WHERE session = ? AND seq <= ?`

// CostsLost is the sessions that may have lost replies q picks, whether or not
// another reply of theirs is left for Costs to mark: all of them, or those
// named, in no order. A drop does not say when its events were lost, only that
// it was before the report. So it may be of any range that began before the
// report, except one that ended before the session began. Where the record
// cannot say when that was, no earlier range is left out.
func (s *Store) CostsLost(q CostQuery) (all bool, sessions []string, err error) {
	from, to := q.times()
	all, named, err := s.dropsSince(from, q.At)
	if err != nil || all {
		return all, nil, err
	}
	for id := range named {
		var began sql.NullInt64
		if err := s.r.QueryRow(sessionBeganSQL, id, q.At).Scan(&began); err != nil {
			return false, nil, fmt.Errorf("store: read when a session began: %w", err)
		}
		if !began.Valid || began.Int64 < to {
			sessions = append(sessions, id)
		}
	}
	return false, sessions, nil
}

// dropsSince reads the events.dropped stored up to seq hi whose time is from
// or later, as drops does: one reported before a range began lost nothing in
// it.
func (s *Store) dropsSince(from, hi int64) (all bool, named map[string]bool, err error) {
	return s.dropsWhere(`time >= ? AND seq <= ?`, from, hi)
}
