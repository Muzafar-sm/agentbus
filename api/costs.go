package api

// What work cost, summed by a key, an agent, a session or a turn. One read,
// one shape. It is summed from the record's replies when it is asked
// (store.Costs), and no sum is kept.
//
// Followed: the cloud bills' cost APIs, which take one group and one time
// range (from inclusive, to exclusive) and answer rows and a total, and
// Paperclip (server/src/services/costs.ts, byAgent), which orders by cost and
// counts the calls with no price beside each sum. Paperclip has a route per
// group, and LiteLLM keeps daily totals in tables of their own; here it is one
// route, and the record is the only place a cost is.

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// What GET /api/v0/costs sums by. A key is two things, so by=key is refused.
const (
	costsByActingKey   = "acting_key"
	costsByStartingKey = "starting_key"
	costsByAgent       = "agent"
	costsBySession     = "session"
	costsByTurn        = "turn"
)

const costByRefused = "by must be acting_key (the key a turn acted with, its agent's own), starting_key (the key that started the work), agent, session or turn"

// CostSum is what some model calls cost.
type CostSum struct {
	CostUSD         *float64         `json:"cost_usd" doc:"The sum of the calls' known costs, at API prices, as a turn's cost_usd is. Null when it is unknown: some calls are not counted and nothing else cost anything. Never 0 for an unknown cost."`
	CostComplete    bool             `json:"cost_complete" doc:"False when cost_usd is less than what the calls cost, or may be: calls are in not_counted, or the record lost events of a session in the sum (events.dropped)."`
	Calls           int              `json:"calls" doc:"The model calls that got a reply, side calls included, counted or not."`
	NotCountedCalls int              `json:"not_counted_calls" doc:"How many of calls have no cost, or only part of one, in cost_usd. 0 when every call is counted."`
	NotCounted      []CostNotCounted `json:"not_counted" doc:"Those calls by model and why, the most calls first. Empty when every call is counted."`
}

// CostNotCounted is some calls of one model that a sum does not hold.
type CostNotCounted struct {
	Model string `json:"model,omitempty" doc:"The model the reply named. Absent when it named none, such as a call the vendor refused."`
	Why   string `json:"why" enum:"no_price,no_usage,partial" doc:"no_price: the reply had usage, and nothing in it had a price when the call was recorded, such as a model AgentBus's price table did not hold yet. no_usage: the reply had no usage, as when the vendor refused the call or could not be reached. partial: only part of it had a price, or its count was cut short; the known part is in cost_usd."`
	Calls int    `json:"calls" doc:"How many calls."`
}

// CostRow is one key's, agent's, session's or turn's cost.
type CostRow struct {
	ID      string `json:"id,omitempty" doc:"What the row is of, as by says: a key's id (key_), an agent's (a_), a session's or a turn's. Absent on the one row of the calls the record names none for: no key (starting_key before 0.6.15, acting_key before 0.7.3), no saved agent (a turn that named only a harness), or, with by=turn, no turn (a harness's own check as it starts), one row a session."`
	Name    string `json:"name,omitempty" doc:"The key's or the agent's name. Absent for a session and a turn: read those by their id."`
	Session string `json:"session,omitempty" doc:"With by=turn: the turn's session."`
	Removed bool   `json:"removed,omitempty" doc:"The agent was removed, or the key was revoked or a key above it was. What it cost stays."`
	CostSum
}

// CostList is GET /api/v0/costs's reply.
type CostList struct {
	Store string     `json:"store" doc:"The store id. Send it back as store."`
	Seq   int64      `json:"seq" doc:"The seq the costs were summed at. Send it back as after."`
	By    string     `json:"by" enum:"acting_key,starting_key,agent,session,turn" doc:"What each row is of, as asked."`
	From  *time.Time `json:"from,omitempty" doc:"As asked. Absent for no start."`
	To    *time.Time `json:"to,omitempty" doc:"As asked. Absent for no end."`
	Total CostSum    `json:"total" doc:"The sum of every row the caller may read, on every page. Its cost_complete is false too when a session the caller may read lost events and has no row to say so, as when none of its replies was recorded."`
	Costs []CostRow  `json:"costs" doc:"The rows, the highest cost_usd first. A row whose cost is unknown comes after those with one."`
	// NextBefore is the before for the next page.
	NextBefore *int64 `json:"next_before" doc:"The before for the next page, of rows that cost less, or null when there are no more."`
}

var costsRoute = route{method: "GET", path: "/api/v0/costs", op: "listCosts", level: policy.Read, in: inItems, res: policy.Session,
	tag:     "Turns",
	summary: "Sum costs",
	doc: "What model calls cost, summed by a key, an agent, a session or a turn, the most expensive first, over a time range or in all. Nothing is limited by it.\n\n" +
		"**Two keys.** by=acting_key is the key a turn acted with: its agent's own (agent_key_id on its events). " +
		"by=starting_key is the key that started the work: the one the person's own turn was asked with, carried to every turn asked for below it, the results delivered back and the retries (key_id on its events). " +
		"Each call is in one row of each, so never add the two together.\n\n" +
		"**What is not counted.** A call with no known price is never counted as 0. not_counted_calls says how many are missing from a sum, and not_counted names their models and why. " +
		"A call is priced once, when it is recorded: a price AgentBus learns later counts for later calls only.\n\n" +
		"**Time.** A call belongs to the moment its reply was recorded (the time of its model.responded, by the clock of the machine that ran the turn), not to when its turn started. So a turn that runs over midnight is split between the two days. " +
		"from is included and to is not, so ranges that follow each other count each call once. " +
		"A turn still running counts with the replies it has so far. A call still waiting for its reply is not in calls yet.\n\n" +
		"**What was removed still cost.** An archived session, a removed agent and a revoked key keep their rows; removed marks the agent and the key.\n\n" +
		"**What you see.** Only what you may read, in the rows and in total: each turn is asked on its session, and a row of an agent or a key also takes reading that agent (listAgents) or that key (getKey; the calling key always reads itself). " +
		"What is left out is in no sum, and the reply does not say that something was. So total can differ between two values of by for a caller who may read the sessions and not every agent or key.\n\n" +
		"For one turn, or a session's turns in order, GET /api/v0/turns already gives each turn's cost.",
	query: []param{
		{name: "by", doc: "What to sum by: acting_key, starting_key, agent, session or turn.", required: true},
		{name: "from", doc: "Only calls whose reply came at this time or later, such as 2026-12-21T00:00:00Z (RFC 3339). Use Z, or write the + of an offset as %2B. Absent: from the start of the record."},
		{name: "to", doc: "Only calls whose reply came before this time (RFC 3339). Absent: up to now."},
		{name: "before", doc: "The previous page's next_before: how many rows, the most expensive, were shown already. This page starts after them.", integer: true, min: 1},
		{name: "limit", doc: "Rows per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit},
		{name: "store", doc: "The first page's store, to sum later pages at the same seq. With after."},
		{name: "after", doc: "The first page's seq, to sum later pages at the same seq. With store.", integer: true, min: 0}},
	replies:   []reply{ok(200, CostList{}, "The costs."), badRequest, mismatch, storeFailed},
	wrappable: true,
	serve:     plain((*API).costs)}

// costRange reads from and to. It has answered when ok is false.
func costRange(w http.ResponseWriter, r *http.Request) (from, to time.Time, ok bool) {
	q := r.URL.Query()
	for _, p := range []struct {
		name string
		at   *time.Time
	}{{"from", &from}, {"to", &to}} {
		if !q.Has(p.name) {
			continue
		}
		t, err := time.Parse(time.RFC3339, q.Get(p.name))
		// The record keeps a time as nanoseconds in 64 bits, which hold these
		// years whole.
		if err != nil || t.UTC().Year() < 1970 || t.UTC().Year() > 2200 {
			writeError(w, http.StatusBadRequest, p.name+" must be a time such as 2026-12-21T00:00:00Z")
			return from, to, false
		}
		*p.at = t.UTC()
	}
	if !from.IsZero() && !to.IsZero() && !from.Before(to) {
		writeError(w, http.StatusBadRequest, "from must be before to")
		return from, to, false
	}
	return from, to, true
}

// GET /api/v0/costs
func (a *API) costs(w http.ResponseWriter, r *http.Request) {
	by := r.URL.Query().Get("by")
	if !slices.Contains([]string{costsByActingKey, costsByStartingKey, costsByAgent, costsBySession, costsByTurn}, by) {
		writeError(w, http.StatusBadRequest, costByRefused)
		return
	}
	from, to, ok := costRange(w, r)
	if !ok {
		return
	}
	before, limit, ok := pageParams(w, r)
	if !ok {
		return
	}
	at, set, ok := a.cursor(w, r)
	if !ok {
		return
	}
	last := a.cfg.Store.Last()
	if !set {
		at = last
	} else if at > last {
		writeError(w, http.StatusBadRequest, "after is beyond the store's latest seq")
		return
	}
	q := store.CostQuery{At: at, From: from, To: to, Agents: by == costsByAgent}
	turns, err := a.cfg.Store.Costs(q)
	if err != nil {
		a.internal(w)
		return
	}
	lostAll, lost, err := a.cfg.Store.CostsLost(q)
	if err != nil {
		a.internal(w)
		return
	}
	c := callerOf(r)
	reads := costReads(c)
	row, err := a.costRows(c, by)
	if err != nil {
		a.internal(w)
		return
	}
	// A session whose every reply was lost has no turn below to say so.
	total := &costAdder{dropped: lostAll}
	for _, session := range lost {
		total.dropped = total.dropped || reads(session)
	}
	rows := map[[2]string]*costGroup{}
	for _, t := range turns {
		if !reads(t.Session) {
			continue
		}
		id := [2]string{costID(t, by)}
		if by == costsByTurn {
			id[1] = t.Session // the same turn id can be in two sessions
		}
		g := rows[id]
		if g == nil {
			g = &costGroup{}
			g.row, g.kept = row(id[0])
			g.row.Session = id[1]
			rows[id] = g
		}
		if g.kept {
			g.sum.add(t)
			total.add(t)
		}
	}
	out := CostList{Store: a.cfg.Store.ID(), Seq: at, By: by, Total: total.out(), Costs: []CostRow{}}
	if !from.IsZero() {
		out.From = &from
	}
	if !to.IsZero() {
		out.To = &to
	}
	for _, g := range rows {
		if g.kept {
			g.row.CostSum = g.sum.out()
			out.Costs = append(out.Costs, g.row)
		}
	}
	slices.SortFunc(out.Costs, func(x, y CostRow) int {
		return cmp.Or(cmp.Compare(costOrder(y), costOrder(x)), cmp.Compare(y.NotCountedCalls, x.NotCountedCalls),
			cmp.Compare(x.ID, y.ID), cmp.Compare(x.Session, y.Session))
	})
	// before is the place of the last row the previous page showed.
	lo := min(int(min(before, int64(len(out.Costs)))), len(out.Costs))
	hi := min(lo+limit, len(out.Costs))
	if hi < len(out.Costs) {
		next := int64(hi)
		out.NextBefore = &next
	}
	out.Costs = out.Costs[lo:hi]
	writeJSON(w, http.StatusOK, out)
}

// costOrder is r's cost to order by: an unknown one is below every known one.
func costOrder(r CostRow) float64 {
	if r.CostUSD == nil {
		return -1
	}
	return *r.CostUSD
}

// costID is what t is summed under, by by.
func costID(t store.TurnCost, by string) string {
	switch by {
	case costsByActingKey:
		return t.ActingKey
	case costsByStartingKey:
		return t.StartingKey
	case costsByAgent:
		return t.Agent
	case costsBySession:
		return t.Session
	}
	return t.Turn
}

// costReads says whether c may read the cost of a session's turns: its
// policy, asked on the session, once each.
func costReads(c *caller) func(session string) bool {
	seen := map[string]bool{}
	return func(session string) bool {
		in, ok := seen[session]
		if !ok {
			in = c.keepsIn("listCosts", session)
			seen[session] = in
		}
		return in
	}
}

// costRows gives the row for an id, with its name, and whether c may read what
// it is of. A session or a turn is decided on its session alone (costReads).
func (a *API) costRows(c *caller, by string) (func(id string) (CostRow, bool), error) {
	plain := func(id string) (CostRow, bool) { return CostRow{ID: id}, true }
	switch by {
	case costsByActingKey, costsByStartingKey:
		names := map[string]queue.NamedKey{}
		if a.cfg.Queue != nil {
			var err error
			if names, err = a.cfg.Queue.KeyNames(queue.DefaultTeam); err != nil {
				return nil, err
			}
		}
		own := ownKeyID(c)
		return func(id string) (CostRow, bool) {
			if id == "" {
				return plain(id)
			}
			k := names[id]
			return CostRow{ID: id, Name: k.Name, Removed: k.Ended}, id == own || c.readsKey(queue.Key{ID: id, Name: k.Name})
		}, nil
	case costsByAgent:
		type agent struct {
			name    string
			removed bool
		}
		known := map[string]agent{}
		if a.cfg.Queue != nil {
			rows, err := a.cfg.Queue.Agents()
			if err != nil {
				return nil, err
			}
			for _, r := range rows {
				var d struct {
					Name string `json:"name"`
				}
				// One whose data cannot be read is known by its id.
				_ = json.Unmarshal(r.Data, &d)
				known[r.ID] = agent{d.Name, r.State == agentrow.Removed}
			}
		}
		return func(id string) (CostRow, bool) {
			if id == "" {
				return plain(id)
			}
			g := known[id]
			ask := policy.Ask{Action: "listAgents", On: policy.Named(policy.Agent, cmp.Or(g.name, id))}
			if g.removed {
				ask.Also = policy.Named(policy.Agent, id)
			}
			return CostRow{ID: id, Name: g.name, Removed: g.removed}, c.Decide(ask).Allow
		}, nil
	}
	return plain, nil
}

// ownKeyID is the key c calls with, or the one its turn acts with.
func ownKeyID(c *caller) string {
	if c.KeyID != "" {
		return c.KeyID
	}
	for i := len(c.Chain) - 1; i >= 0; i-- {
		if k := c.Chain[i].Key; strings.HasPrefix(k, "key_") {
			return k
		}
	}
	return ""
}

// costGroup is a row as it is added up.
type costGroup struct {
	row  CostRow
	kept bool
	sum  costAdder
}

// costAdder adds turns' costs up.
type costAdder struct {
	usd     float64
	calls   int
	dropped bool
	missing map[CostNotCounted]int // by model and why, its Calls 0
}

func (s *costAdder) add(t store.TurnCost) {
	s.usd += t.USD
	s.calls += t.Calls
	s.dropped = s.dropped || t.Dropped
	for _, n := range t.NotCounted {
		if s.missing == nil {
			s.missing = map[CostNotCounted]int{}
		}
		s.missing[CostNotCounted{Model: n.Model, Why: n.Why}] += n.Calls
	}
}

func (s *costAdder) out() CostSum {
	out := CostSum{Calls: s.calls, NotCounted: make([]CostNotCounted, 0, len(s.missing))}
	for m, n := range s.missing {
		m.Calls = n
		out.NotCounted = append(out.NotCounted, m)
		out.NotCountedCalls += n
	}
	slices.SortFunc(out.NotCounted, func(x, y CostNotCounted) int {
		return cmp.Or(cmp.Compare(y.Calls, x.Calls), cmp.Compare(x.Model, y.Model), cmp.Compare(x.Why, y.Why))
	})
	out.CostComplete = out.NotCountedCalls == 0 && !s.dropped
	out.CostUSD = event.KnownCost(s.usd, out.CostComplete)
	return out
}
