package api

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

var costDay = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

// costTurn is a turn of the record: its start, naming whose it is.
type costTurn struct {
	id, session, starting, acting string
	agent                         ids.AgentID
}

func (c costTurn) start(t *testing.T, e *env) costTurn {
	t.Helper()
	appendAll(t, e.store, event.Event{ID: "start-" + c.id, Kind: event.TurnStarted, Time: costDay, Session: c.session, Turn: c.id,
		Text: "go", KeyID: c.starting, AgentKeyID: c.acting, AgentID: c.agent})
	return c
}

var costCalls int

// reply records a reply of the turn at costDay plus after: at usd, or, with
// usd below 0, with usage and no price.
func (c costTurn) reply(t *testing.T, e *env, after time.Duration, model string, usd float64) {
	t.Helper()
	costCalls++
	ev := event.Event{ID: fmt.Sprintf("reply-%s-%d", c.id, costCalls), Kind: event.ModelResponded, Time: costDay.Add(after), Session: c.session,
		Turn: c.id, Model: model, Usage: &event.Usage{InputTokens: 1}}
	whole := usd >= 0
	ev.CostComplete = &whole
	if whole {
		ev.CostUSD = &usd
	}
	appendAll(t, e.store, ev)
}

// costsAs reads GET /api/v0/costs with key and query.
func costsAs(t *testing.T, e *env, key, query string) CostList {
	t.Helper()
	code, raw := with(t, e, key, "GET", "/api/v0/costs?"+query, "")
	var l CostList
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &l) != nil {
		t.Fatalf("costs?%s: %d %s", query, code, raw)
	}
	return l
}

// costLine is l in short: each row's id, cost and calls, then the total.
func costLine(l CostList) string {
	one := func(id string, s CostSum) string {
		usd := "?"
		if s.CostUSD != nil {
			usd = fmt.Sprintf("%g", math.Round(*s.CostUSD*1e6)/1e6)
		}
		if !s.CostComplete {
			usd += "+"
		}
		return fmt.Sprintf("%s=%s/%d", id, usd, s.Calls)
	}
	var out []string
	for _, r := range l.Costs {
		out = append(out, one(r.ID, r.CostSum))
	}
	return strings.Join(append(out, one("total", l.Total)), " ")
}

func wantCosts(t *testing.T, what string, l CostList, want string) {
	t.Helper()
	if got := costLine(l); got != want {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// The same calls by each thing they are summed by, the highest first: the key
// a turn acted with and the key that started it are two sums, and no call of
// no agent or key is lost.
func TestCostsBySummedThing(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	a := costTurn{"t_a", "s1", "key_me", "key_writer", "a_writer"}.start(t, e)
	b := costTurn{"t_b", "s2", "key_me", "key_reviewer", "a_reviewer"}.start(t, e)
	c := costTurn{"t_c", "s2", "key_ci", "key_writer", "a_writer"}.start(t, e)
	bare := costTurn{id: "t_d", session: "s3"}.start(t, e)
	a.reply(t, e, time.Hour, "m", 1)
	a.reply(t, e, 2*time.Hour, "m", 0.5)
	b.reply(t, e, time.Hour, "m", 4)
	c.reply(t, e, time.Hour, "m", 0.25)
	bare.reply(t, e, time.Hour, "m", 0.1)
	for by, want := range map[string]string{
		"acting_key":   "key_reviewer=4/1 key_writer=1.75/3 =0.1/1 total=5.85/5",
		"starting_key": "key_me=5.5/3 key_ci=0.25/1 =0.1/1 total=5.85/5",
		"agent":        "a_reviewer=4/1 a_writer=1.75/3 =0.1/1 total=5.85/5",
		"session":      "s2=4.25/2 s1=1.5/2 s3=0.1/1 total=5.85/5",
		"turn":         "t_b=4/1 t_a=1.5/2 t_c=0.25/1 t_d=0.1/1 total=5.85/5",
	} {
		l := costsAs(t, e, token, "by="+by)
		wantCosts(t, by, l, want)
		if l.By != by || l.Seq != e.store.Last() || l.NextBefore != nil {
			t.Errorf("%s: %+v", by, l)
		}
	}
	if l := costsAs(t, e, token, "by=turn"); l.Costs[1].Session != "s1" {
		t.Errorf("a turn's row names session %q, want s1", l.Costs[1].Session)
	}
	// A turn's sum is the cost the turn itself shows.
	var one OneTurn
	if code := getJSON(t, e, "/api/v0/turns/t_a", &one); code != 200 || one.Turn.CostUSD == nil || *one.Turn.CostUSD != 1.5 {
		t.Errorf("the turn itself: %d %+v", code, one.Turn.CostUSD)
	}
}

// A call with no price is not counted, by model and why, never 0; and a sum of
// none but such calls is unknown.
func TestCostsShowWhatIsNotCounted(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	a := costTurn{id: "t_a", session: "s1"}.start(t, e)
	b := costTurn{id: "t_b", session: "s2"}.start(t, e)
	a.reply(t, e, 0, "priced", 2)
	a.reply(t, e, 0, "new-model", -1)
	b.reply(t, e, 0, "new-model", -1)
	no, half := false, 0.5
	appendAll(t, e.store,
		event.Event{ID: "refused", Kind: event.ModelResponded, Time: costDay, Session: "s1", Turn: "t_a", Status: 502, CostComplete: &no},
		event.Event{ID: "cut", Kind: event.ModelResponded, Time: costDay, Session: "s1", Turn: "t_a", Model: "priced", CostUSD: &half, CostComplete: &no,
			Usage: &event.Usage{InputTokens: 1, OutputIncomplete: true}})
	l := costsAs(t, e, token, "by=session")
	wantCosts(t, "sessions", l, "s1=2.5+/4 s2=?+/1 total=2.5+/5")
	if got, want := fmt.Sprint(l.Total.NotCountedCalls, l.Total.NotCounted), "4 [{new-model no_price 2} { no_usage 1} {priced partial 1}]"; got != want {
		t.Errorf("total is missing %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(l.Costs[1].NotCountedCalls, l.Costs[1].NotCounted), "1 [{new-model no_price 1}]"; got != want {
		t.Errorf("s2 is missing %s, want %s", got, want)
	}
	_, raw := with(t, e, token, "GET", "/api/v0/costs?by=session", "")
	if !strings.Contains(raw, `"id":"s2","cost_usd":null,"cost_complete":false`) {
		t.Errorf("an unknown cost does not read null: %s", raw)
	}
}

// A call belongs to the moment its reply came: a turn over midnight is in both
// days, from is in the range and to is not, and a turn still running counts
// so far.
func TestCostsOverATimeRange(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	a := costTurn{id: "t_a", session: "s1"}.start(t, e)
	a.reply(t, e, 23*time.Hour, "m", 1)
	a.reply(t, e, 24*time.Hour, "m", 2)
	a.reply(t, e, 25*time.Hour, "m", 4)
	for query, want := range map[string]string{
		"to=2026-12-22T00:00:00Z":                                               "t_a=1/1 total=1/1",
		"from=2026-12-22T00:00:00Z&to=2026-12-23T00:00:00Z":                     "t_a=6/2 total=6/2",
		"from=" + url.QueryEscape("2026-12-22T02:00:00+01:00"):                  "t_a=4/1 total=4/1",
		"from=2027-01-01T00:00:00Z":                                             "total=0/0",
		"from=2026-12-21T23:00:00.000000001Z&to=2026-12-22T00:00:00.000000001Z": "t_a=2/1 total=2/1",
	} {
		wantCosts(t, query, costsAs(t, e, token, "by=turn&"+query), want)
	}
	// It has a turn.started and no end: it runs. Its next reply counts at once.
	a.reply(t, e, 26*time.Hour, "m", 8)
	wantCosts(t, "after one more reply", costsAs(t, e, token, "by=turn"), "t_a=15/4 total=15/4")
}

// Pages go down by cost, each of the same sums: the first page's store and seq
// hold them while calls come in. total is of every page.
func TestCostsPages(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for i := range 5 {
		id := fmt.Sprintf("t_%d", i)
		costTurn{id: id, session: "s"}.start(t, e).reply(t, e, 0, "m", float64(i+1))
	}
	first := costsAs(t, e, token, "by=turn&limit=2")
	wantCosts(t, "first", first, "t_4=5/1 t_3=4/1 total=15/5")
	costTurn{id: "t_late", session: "s"}.start(t, e).reply(t, e, 0, "m", 100)
	pin := fmt.Sprintf("by=turn&limit=2&store=%s&after=%d", first.Store, first.Seq)
	second := costsAs(t, e, token, fmt.Sprintf("%s&before=%d", pin, *first.NextBefore))
	wantCosts(t, "second", second, "t_2=3/1 t_1=2/1 total=15/5")
	third := costsAs(t, e, token, fmt.Sprintf("%s&before=%d", pin, *second.NextBefore))
	wantCosts(t, "third", third, "t_0=1/1 total=15/5")
	if third.NextBefore != nil {
		t.Errorf("the last page names a next one: %d", *third.NextBefore)
	}
	wantCosts(t, "past the end", costsAs(t, e, token, pin+"&before=99"), "total=15/5")
}

func TestCostsRefusesABadQuestion(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	for query, says := range map[string]string{
		"":                                     "starting_key",
		"by=key":                               "acting_key",
		"by=session&from=yesterday":            "from must be a time",
		"by=session&to=2026-12-21":             "to must be a time",
		"by=session&from=9999-01-01T00:00:00Z": "from must be a time",
		"by=session&from=2026-12-21T00:00:00Z&to=2026-12-21T00:00:00Z": "from must be before to",
		"by=session&limit=0":                         "limit",
		"by=session&after=1":                         "together",
		"by=session&after=999&store=" + e.store.ID(): "beyond",
	} {
		if code, raw := with(t, e, token, "GET", "/api/v0/costs?"+query, ""); code != http.StatusBadRequest || !strings.Contains(raw, says) {
			t.Errorf("costs?%s: %d %s, want 400 with %q", query, code, raw, says)
		}
	}
}

// A caller reads the cost of what it may read, in the rows and in the total: a
// session, an agent or a key it may not read is in neither, and nothing says
// one was left out.
func TestCostsAreOfWhatTheCallerMayRead(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	writer := saveAgentBody(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	poster := saveAgentBody(t, e, `{"name":"Poster","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	wk, pk := agentKeyID(t, e, writer), agentKeyID(t, e, poster)
	reader := keyWith(t, e, token, "reader", `"policy":{"allow":[{"action":"read"}]}`)
	noS1 := keyWith(t, e, token, "no s1", `"policy":{"forbid":[{"action":"read","on":"Session::s1"}]}`)
	noPoster := keyWith(t, e, token, "no poster", `"policy":{"forbid":[{"action":"read","on":"Agent::Poster"},{"action":"permissions","on":"Key::`+pk+`"}]}`)
	nothing := keyWith(t, e, token, "nothing", `"policy":{"allow":[]}`)
	costTurn{"t_a", "s1", reader.ID, wk, writer}.start(t, e).reply(t, e, 0, "m", 1)
	costTurn{"t_b", "s2", noS1.ID, pk, poster}.start(t, e).reply(t, e, 0, "secret-model", -1)
	costTurn{"t_c", "s2", noS1.ID, wk, writer}.start(t, e).reply(t, e, 0, "m", 4)

	w, p := string(writer), string(poster)
	for _, c := range []struct{ who, key, by, want string }{
		{"root", token, "agent", w + "=5/2 " + p + "=?+/1 total=5+/3"},
		{"root", token, "acting_key", wk + "=5/2 " + pk + "=?+/1 total=5+/3"},
		{"no s1", noS1.Key, "session", "s2=4+/2 total=4+/2"},
		{"no s1", noS1.Key, "turn", "t_c=4/1 t_b=?+/1 total=4+/2"},
		{"no s1", noS1.Key, "agent", w + "=4/1 " + p + "=?+/1 total=4+/2"},
		{"no poster", noPoster.Key, "agent", w + "=5/2 total=5/2"},
		{"no poster", noPoster.Key, "acting_key", wk + "=5/2 total=5/2"},
		// Reading keys is at permissions, so a read key sees its own alone.
		{"reader", reader.Key, "starting_key", reader.ID + "=1/1 total=1/1"},
		{"reader", reader.Key, "acting_key", "total=0/0"},
		{"reader", reader.Key, "session", "s2=4+/2 s1=1/1 total=5+/3"},
	} {
		l := costsAs(t, e, c.key, "by="+c.by)
		wantCosts(t, c.who+" by "+c.by, l, c.want)
	}
	if _, raw := with(t, e, noPoster.Key, "GET", "/api/v0/costs?by=agent", ""); strings.Contains(raw, "secret-model") || strings.Contains(raw, p) {
		t.Errorf("the reply tells of what was left out: %s", raw)
	}
	if code, raw := with(t, e, nothing.Key, "GET", "/api/v0/costs?by=agent", ""); code != http.StatusForbidden || !strings.Contains(raw, "listCosts") {
		t.Errorf("a key that may do nothing: %d %s", code, raw)
	}

	// Removed and revoked: the cost stays, marked, under the name, and what
	// forbade the agent by its name still holds.
	for _, path := range []string{"/api/v0/agents/" + p, "/api/v0/keys/" + reader.ID} {
		if code, raw := with(t, e, token, "DELETE", path, ""); code/100 != 2 {
			t.Fatalf("DELETE %s: %d %s", path, code, raw)
		}
	}
	l := costsAs(t, e, token, "by=agent")
	if len(l.Costs) != 2 || l.Costs[1].Name != "Poster" || !l.Costs[1].Removed || l.Costs[0].Name != "Writer" || l.Costs[0].Removed {
		t.Errorf("after Poster was removed: %+v", l.Costs)
	}
	l = costsAs(t, e, token, "by=starting_key")
	if len(l.Costs) != 2 || l.Costs[1].Name != "reader" || !l.Costs[1].Removed || l.Costs[0].Name != "no s1" || l.Costs[0].Removed {
		t.Errorf("after reader was revoked: %+v", l.Costs)
	}
	wantCosts(t, "no poster, once it is removed", costsAs(t, e, noPoster.Key, "by=agent"), w+"=5/2 total=5/2")
}

// A harness's checks as it starts are of no turn. Two agents' checks in one
// session are two rows, and a caller that may read one agent sees its own alone,
// in the rows and in the total.
func TestCostsOfNoTurnAreOfWhatTheCallerMayRead(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	writer := saveAgentBody(t, e, `{"name":"Writer","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	poster := saveAgentBody(t, e, `{"name":"Poster","harness":"claude","access":"subscription","mode":"direct","box":"none"}`)
	noPoster := keyWith(t, e, token, "no poster", `"policy":{"forbid":[{"action":"read","on":"Agent::Poster"}]}`)
	costTurn{"t_a", "s1", "key_me", agentKeyID(t, e, writer), writer}.start(t, e)
	costTurn{"t_b", "s1", "key_me", agentKeyID(t, e, poster), poster}.start(t, e)
	whole := true
	for i, run := range []string{"t_a", "t_b", "t_a"} {
		usd := []float64{1, 10, 2}[i]
		appendAll(t, e.store, event.Event{ID: fmt.Sprintf("check-%d", i), Kind: event.ModelResponded, Time: costDay, Session: "s1", Probe: true, Run: run,
			Model: "m", Usage: &event.Usage{InputTokens: 1}, CostUSD: &usd, CostComplete: &whole})
	}
	w, p := string(writer), string(poster)
	wantCosts(t, "root", costsAs(t, e, token, "by=agent"), p+"=10/1 "+w+"=3/2 total=13/3")
	wantCosts(t, "no poster", costsAs(t, e, noPoster.Key, "by=agent"), w+"=3/2 total=3/2")
}

// A session whose every reply was lost has no row to be marked: the total says
// it may miss their cost, never a whole $0 or a whole sum of the others. Only
// a session the caller may read says so, and only for a range that ended after
// it began and began before the report.
func TestCostsTotalKnowsASessionThatLostEveryReply(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	noS1 := keyWith(t, e, token, "no s1", `"policy":{"forbid":[{"action":"read","on":"Session::s1"}]}`)
	day := 24 * time.Hour
	// s1 works on the 21st, and what it lost is reported on the 22nd.
	appendAll(t, e.store, event.Event{ID: "made-s1", Kind: event.SessionCreated, Time: costDay, Session: "s1"})
	costTurn{id: "t_a", session: "s1"}.start(t, e)
	appendAll(t, e.store, event.Event{ID: "drop-s1", Kind: event.EventsDropped, Time: costDay.Add(day), Dropped: 2, Sessions: []string{"s1"}})
	wantCosts(t, "nothing but the lost", costsAs(t, e, token, "by=session"), "total=?+/0")
	wantCosts(t, "nothing but the lost, to one who may not read it", costsAs(t, e, noS1.Key, "by=session"), "total=0/0")

	costTurn{id: "t_b", session: "s2"}.start(t, e).reply(t, e, 0, "m", 4)
	for _, by := range []string{"acting_key", "starting_key", "agent", "session", "turn"} {
		id := map[string]string{"session": "s2", "turn": "t_b"}[by]
		wantCosts(t, by, costsAs(t, e, token, "by="+by), id+"=4/1 total=4+/1")
		wantCosts(t, by+", to one who may not read s1", costsAs(t, e, noS1.Key, "by="+by), id+"=4/1 total=4/1")
	}
	for query, want := range map[string]string{
		"to=2026-12-21T00:00:00Z":                           "total=0/0",         // before s1 began
		"to=2026-12-22T00:00:00Z":                           "s2=4/1 total=4+/1", // s1's turn is in it, the report is not
		"from=2026-12-22T00:00:00Z&to=2026-12-23T00:00:00Z": "total=?+/0",        // the report is in it, s1's turn is not
		"from=2026-12-23T00:00:00Z":                         "total=0/0",         // after the report
	} {
		wantCosts(t, query, costsAs(t, e, token, "by=session&"+query), want)
	}

	// More sessions than the report can list: any of them may be the caller's.
	appendAll(t, e.store, event.Event{ID: "drop-all", Kind: event.EventsDropped, Time: costDay.Add(3 * day), Dropped: 300, AllSessions: true})
	wantCosts(t, "every session", costsAs(t, e, noS1.Key, "by=session&from=2026-12-24T00:00:00Z"), "total=?+/0")
}

// A turn in a copy reads the costs its key may, as every read: another session's
// too, and no other key's by name.
func TestACopyTurnReadsCostsAsItsKeyMay(t *testing.T) {
	t.Parallel()
	e := newJobsEnv(t)
	withAgents(t, e)
	jobTurnTokens(e)
	drafter := saveWorker(t, e, `{"name":"Drafter","harness":"claude","access":"subscription","mode":"direct"}`).ID
	mine, other := e.newSession(t, t.TempDir(), false), e.newSession(t, t.TempDir(), false)
	turn := startTurnOf(t, e, mine, drafter)
	costTurn{turn, mine, "key_x", agentKeyID(t, e, drafter), drafter}.start(t, e).reply(t, e, 0, "m", 1)
	costTurn{id: "t_other", session: other}.start(t, e).reply(t, e, 0, "m", 50)
	costTurn{id: "t_none"}.start(t, e).reply(t, e, 0, "m", 50)
	wantCosts(t, "the turn's", costsAs(t, e, "tok_"+turn, "by=session"), "=50/1 "+other+"=50/1 "+mine+"=1/1 total=101/3")
	wantCosts(t, "its own key's", costsAs(t, e, "tok_"+turn, "by=acting_key"), "=100/2 "+agentKeyID(t, e, drafter)+"=1/1 total=101/3")
	if l := costsAs(t, e, token, "by=session"); *l.Total.CostUSD != 101 {
		t.Errorf("the person's total: %s", costLine(l))
	}
}
