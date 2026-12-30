package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// treeJob makes a turn job with links, as the API makes the person's and an
// agent's.
func treeJob(t *testing.T, q *Queue, l Links) Job {
	t.Helper()
	j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, l)
	if err != nil {
		t.Fatal(err)
	}
	return j
}

// A revoke marks one key. It and every key below it are refused from their
// next use, at any depth, and nothing else changes: turns that run or wait are
// left as they are. A key made by a turn is below that turn's agent's key.
func TestRevokeOnlyMarksTheKey(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	mk := func(name, madeBy string) Key {
		t.Helper()
		k, err := q.CreateKey(DefaultTeam, name, policy.Spec{}, byRef(madeBy), "h-"+name, now)
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	top := mk("top", "")
	other := mk("other", "")
	below := mk("below", top.ID)
	deeper := mk("deeper", below.ID)
	started := treeJob(t, q, Links{KeyID: top.ID, KeyName: top.Name})
	asked := treeJob(t, q, Links{Chain: &Chain{Root: "s_root", Depth: 1, By: started.Turn, BySession: "s_root"}})
	byTurn := mk("by turn", asked.Turn)
	if byTurn.MadeBy != asked.Spec.AgentKey || !strings.HasPrefix(byTurn.MadeBy, "key_") {
		t.Errorf("a key a turn made is made by %q, want its agent's key %q", byTurn.MadeBy, asked.Spec.AgentKey)
	}
	k, err := q.RevokeKey(DefaultTeam, top.ID)
	if err != nil || k.ID != top.ID {
		t.Fatalf("revoke: %+v %v", k, err)
	}
	for _, k := range []Key{top, below, deeper} {
		if _, err := q.KeyByHash("h-" + k.Name); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s after the revoke: %v, want refused", k.Name, err)
		}
	}
	for _, k := range []Key{other, byTurn} {
		if _, err := q.KeyByHash("h-" + k.Name); err != nil {
			t.Errorf("%s, not below it: %v, want it to work", k.Name, err)
		}
	}
	var marked int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE revoked IS NOT NULL`).Scan(&marked); err != nil || marked != 1 {
		t.Errorf("keys marked revoked: %d %v, want the one", marked, err)
	}
	for _, j := range []Job{started, asked} {
		if got := get(t, q, j.ID); got.Ended != nil || got.CancelRequested {
			t.Errorf("the revoke touched job %s: %s", j.ID, got.State)
		}
	}
	if _, err := q.RevokeKey(DefaultTeam, top.ID); err != ErrNotFound {
		t.Errorf("a second revoke: %v, want ErrNotFound", err)
	}
}

// All below an ask belongs to the key that asked. Once it has ended, nothing new is
// made with it, by the turn it asked for or by one below that, and neither may send.
// So it is with the turn's agent's key.
func TestNothingNewBelowAnEndedKey(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	k, err := q.CreateKey(DefaultTeam, "leaked", policy.Spec{}, nil, "h-leaked", now)
	if err != nil {
		t.Fatal(err)
	}
	parent := treeJob(t, q, Links{KeyID: k.ID, KeyName: k.Name})
	builder := treeJob(t, q, Links{Chain: &Chain{Root: "s_root", Depth: 1, By: parent.Turn, BySession: "s_root"}})
	if _, err := q.RevokeKey(DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "the result"}
	for name, l := range map[string]Links{
		"its own ask":                      {KeyID: k.ID, KeyName: k.Name},
		"a delivery of an on the key made": {ResultOf: &ResultOf{Job: "job_other", Turn: "t_other"}, MadeBy: k.ID},
	} {
		if _, _, err := q.Create(DefaultTeam, KindTurn, "", spec, l); !errors.Is(err, ErrTreeRevoked) {
			t.Errorf("%s: %v, want ErrTreeRevoked", name, err)
		}
	}
	for _, j := range []Job{parent, builder} {
		if err := q.Live(DefaultTeam, j.Turn); !errors.Is(err, ErrTreeRevoked) {
			t.Errorf("turn %s may still send: %v", j.Turn, err)
		}
	}
	for name, l := range map[string]Links{
		"its turn's ask":                    {Chain: &Chain{Root: "s_root", Depth: 1, By: parent.Turn}},
		"its turn's turn's ask":             {Chain: &Chain{Root: "s_root", Depth: 2, By: builder.Turn}},
		"a delivery of an on the turn made": {ResultOf: &ResultOf{Job: builder.ID, Turn: builder.Turn}, Chain: &Chain{Root: "s_root", Depth: 1, By: parent.Turn}, MadeBy: parent.Turn},
	} {
		var ended *KeyEnded
		if _, _, err := q.Create(DefaultTeam, KindTurn, "", spec, l); !errors.As(err, &ended) || ended.ID != k.ID {
			t.Errorf("%s: %v, want it refused, naming %s", name, err, k.ID)
		}
	}
	if _, err := q.CreateKey(DefaultTeam, "late", policy.Spec{}, byRef(parent.Turn), "h-late", now); !errors.Is(err, ErrMakerRevoked) {
		t.Errorf("a key its turn makes: %v", err)
	}
	if _, err := q.AddAgent("a_late", json.RawMessage(`{"id":"a_late"}`), policy.Spec{}, agentrow.Change{Asker: byRef(parent.Turn), Keys: []string{"a_late"}}); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("an agent its turn makes: %v", err)
	}
	// With the agent's key ended alone, each of those is refused.
	parent = treeJob(t, q, Links{})
	if _, err := q.RevokeKey(DefaultTeam, parent.Spec.AgentKey); err != nil {
		t.Fatal(err)
	}
	spec.Harness = "codex" // an agent whose own key works
	for name, l := range map[string]Links{
		"an ask":                      {Chain: &Chain{Root: "s_root", Depth: 1, By: parent.Turn}},
		"a delivery of an on it made": {ResultOf: &ResultOf{Job: builder.ID, Turn: builder.Turn}, MadeBy: parent.Turn},
	} {
		if _, _, err := q.Create(DefaultTeam, KindTurn, "", spec, l); !errors.Is(err, ErrTreeRevoked) {
			t.Errorf("%s of an agent whose key ended: %v, want ErrTreeRevoked", name, err)
		}
	}
}

// A turn whose vendor could not be reached is not continued once the key that asked
// for it, or its agent's, has ended.
func TestAContinueNeedsTheTurnsKeys(t *testing.T) {
	for _, c := range []struct {
		name  string
		agent bool
	}{{"the key that asked ended", false}, {"the agent's key ended", true}} {
		t.Run(c.name, func(t *testing.T) {
			q, _ := open(t)
			r := runner(t, q, 1)
			k, err := q.CreateKey(DefaultTeam, "asked", policy.Spec{}, nil, "h-asked", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			j := treeJob(t, q, Links{KeyID: k.ID, KeyName: k.Name})
			_, a := take(t, q, r)
			if _, _, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil {
				t.Fatal(err)
			}
			ends := k.ID
			if c.agent {
				ends = j.Spec.AgentKey
			}
			if _, err := q.RevokeKey(DefaultTeam, ends); err != nil {
				t.Fatal(err)
			}
			if _, err := q.End(r.ID, a.ID, a.Number, firstEnd(j, Finish{Status: Failed, Reason: ReasonAgent, Unreached: true})); err != nil {
				t.Fatal(err)
			}
			if w, err := q.Waiting(DefaultTeam); err != nil || len(w) != 0 {
				t.Errorf("%d turns wait (%v), want none", len(w), err)
			}
		})
	}
}

// A asks B, and B asks C. Each turn, and all C makes, belongs to the keys of all before
// it, once each: the end of A's key reaches B and C, and that of B's reaches C and not
// A. The API key that asked reaches them all, and an agent only spoken of reaches none.
func TestAChainBelongsToEveryKeyInIt(t *testing.T) {
	for ends, reaches := range map[string]int{"asks": 0, "a_a": 0, "a_b": 1, "a_c": 2, "a_named": 9} {
		q := keysQueue(t)
		key := map[string]string{"asks": madeKey(t, q, "asks", "", policy.Spec{}).ID}
		for _, a := range []string{"a_a", "a_b", "a_c", "a_named"} {
			own, err := q.AddAgent(a, json.RawMessage(`{"id":"`+a+`"}`), policy.Spec{}, agentrow.Change{Keys: []string{a}})
			if err != nil {
				t.Fatal(err)
			}
			key[a] = own
		}
		ask := func(agent string, l Links) Job {
			t.Helper()
			j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: ids.AgentID(agent), AgentBox: "none", Folder: "/x", Prompt: "do as a_named, " + key["a_named"] + ", says"}, l)
			if err != nil {
				t.Fatal(err)
			}
			return j
		}
		by := func(j Job, depth int) Links {
			return Links{Chain: &Chain{Root: "s_root", Depth: depth, By: j.Turn, BySession: string(j.Session)}}
		}
		a := ask("a_a", Links{KeyID: key["asks"]})
		b := ask("a_b", by(a, 1))
		c := ask("a_c", by(b, 2))
		// Once more round, by the same three: no key is named twice.
		again := ask("a_c", by(ask("a_b", by(ask("a_a", by(c, 3)), 4)), 5))
		if keys, err := q.TurnKeys(DefaultTeam, again.Turn); err != nil || len(keys) != 4 {
			t.Errorf("a turn six deep belongs to %v %v, want the four", keys, err)
		}
		command, _, err := q.create(DefaultTeam, KindExec, "", Spec{Folder: "/x", Prompt: "ls"}, by(c, 3), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		folder, _, err := q.create(DefaultTeam, KindFolder, "", Spec{Machine: conA}, Links{ApplyBy: &By{Kind: SenderAgent, Turn: c.Turn}}, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		maker := Maker{Session: c.Session, Turn: c.Turn}
		if _, err := q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: key["a_c"], Turn: json.RawMessage(`{}`)}, "", "", maker); err != nil {
			t.Fatal(err)
		}
		if _, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_w"}, c.Session, "", "", maker, 0); err != nil {
			t.Fatal(err)
		}

		if _, err := q.RevokeKey(DefaultTeam, key[ends]); err != nil {
			t.Fatal(err)
		}
		for i, j := range []Job{a, b, c, again, command, folder} {
			want := i >= reaches && reaches < 9
			if err := q.tx(func(tx *sql.Tx) error { return jobLive(tx, DefaultTeam, j.ID) }); errors.Is(err, ErrTreeRevoked) != want {
				t.Errorf("%s ended: work %d starts: %v, want it refused %v", ends, i, err, want)
			}
			if j.Turn == "" {
				continue
			}
			if err := q.Live(DefaultTeam, j.Turn); errors.Is(err, ErrTreeRevoked) != want {
				t.Errorf("%s ended: work %d sends: %v, want it refused %v", ends, i, err, want)
			}
			if j := get(t, q, j.ID); j.CancelRequested {
				t.Errorf("%s ended: work %d was told to stop", ends, i)
			}
		}
		if ons, err := q.ListOns(DefaultTeam); err != nil || (len(ons) == 0) != (reaches < 9) {
			t.Errorf("%s ended: the ons left are %+v %v", ends, ons, err)
		}
	}
}

// An agent is changed and removed with its own key or one above it: not from below it,
// and not from beside it.
func TestAnAgentIsRuledFromAbove(t *testing.T) {
	q := keysQueue(t)
	add := func(id, by string) string {
		t.Helper()
		key, err := q.AddAgent(id, json.RawMessage(`{}`), policy.Spec{}, agentrow.Change{Asker: byRef(by)})
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	above := add("a_above", testRoot(t, q).ID)
	below := add("a_below", above)
	beside := add("a_beside", testRoot(t, q).ID)
	if err := q.SetAgent("a_above", json.RawMessage(`{"x":1}`), agentrow.Change{Asker: byRef(below)}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("changed from below: %v", err)
	}
	if err := q.RemoveAgent("a_above", agentrow.Change{Asker: byRef(below)}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("removed from below: %v", err)
	}
	if k, err := q.Key(DefaultTeam, above); err != nil || k.Version != 1 {
		t.Errorf("its key after both: %+v %v", k, err)
	}
	if err := q.SetAgent("a_above", json.RawMessage(`{"x":1}`), agentrow.Change{Asker: byRef(beside)}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("changed from beside: %v", err)
	}
	if err := q.RemoveAgent("a_above", agentrow.Change{Asker: byRef(beside)}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("removed from beside: %v", err)
	}
	for _, by := range []string{above, testRoot(t, q).ID, ""} {
		if err := q.SetAgent("a_above", json.RawMessage(`{"x":2}`), agentrow.Change{Asker: byRef(by)}); err != nil {
			t.Errorf("changed by %s: %v", by, err)
		}
	}
	if err := q.RemoveAgent("a_below", agentrow.Change{Asker: byRef(above)}); err != nil {
		t.Errorf("removed from above: %v", err)
	}
	if err := q.RemoveAgent("a_above", agentrow.Change{Asker: byRef(testRoot(t, q).ID)}); err != nil {
		t.Errorf("removed by the root: %v", err)
	}
}

// An on is removed with a key it belongs to or one above it.
func TestAnOnIsRemovedFromAbove(t *testing.T) {
	q := keysQueue(t)
	root := testRoot(t, q).ID
	mid := madeKey(t, q, "mid", root, policy.Spec{})
	beside := madeKey(t, q, "beside", root, policy.Spec{})
	for _, by := range []string{mid.ID, root, ""} {
		o, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_w"}, "s_to", "", "", Maker{Key: mid.ID}, 0)
		if err != nil {
			t.Fatal(err)
		}
		if err := q.RemoveOnBy(DefaultTeam, o.ID, byRef(beside.ID)); !errors.Is(err, ErrNotAbove) {
			t.Errorf("removed from beside: %v", err)
		}
		if err := q.RemoveOnBy(DefaultTeam, o.ID, byRef(by)); err != nil {
			t.Errorf("removed by %q: %v", by, err)
		}
	}
}

// A message joins a turn that runs only when the end of each key it was asked with
// reaches that turn. Any other is a turn of its own, which that end does reach.
func TestAMessageJoinsNoTurnItsKeyDoesNotReach(t *testing.T) {
	q := keysQueue(t)
	root := testRoot(t, q).ID
	asks := madeKey(t, q, "asks", root, policy.Spec{})
	beside := madeKey(t, q, "beside", root, policy.Spec{})
	r := runner(t, q, 1)
	busy := message(t, q, "", steerSpec("", "build it"), Links{KeyID: asks.ID})
	at := (&runRig{timerRig: &timerRig{t: t, q: q}}).begin(r, busy)
	for _, c := range []struct {
		key  string
		note bool
	}{{asks.ID, true}, {root, true}, {beside.ID, false}} {
		m := message(t, q, busy.Session, steerSpec("", "and more"), Links{KeyID: c.key})
		if (m.Links.Steer == SteerOffered) != c.note {
			t.Errorf("asked with %s: steer %q", c.key, m.Links.Steer)
		}
	}
	notes, err := q.AttemptNotes(r.ID, at.ID, at.Number)
	if err != nil || len(notes) != 2 {
		t.Errorf("the turn is given %d notes %v, want the two whose keys reach it", len(notes), err)
	}
}

// A job made before work carried its keys has those it names, and no more.
func TestAnOlderJobHasTheKeysItNames(t *testing.T) {
	q := keysQueue(t)
	asks := madeKey(t, q, "asks", "", policy.Spec{})
	j := treeJob(t, q, Links{KeyID: asks.ID})
	if _, err := q.db.Exec(`DELETE FROM carries`); err != nil {
		t.Fatal(err)
	}
	if keys, err := q.TurnKeys(DefaultTeam, j.Turn); err != nil || len(keys) != 2 || keys[0] != asks.ID || keys[1] != j.Spec.AgentKey {
		t.Errorf("it belongs to %v %v, want %s and %s", keys, err, asks.ID, j.Spec.AgentKey)
	}
	// One below a run, from a build that kept the run's keys alone.
	if _, err := q.db.Exec(`INSERT INTO carries(id, kind, name) VALUES(?, 'key', 'key_run')`, j.ID); err != nil {
		t.Fatal(err)
	}
	if keys, err := q.TurnKeys(DefaultTeam, j.Turn); err != nil || !slices.Equal(keys, []string{"key_run", asks.ID, j.Spec.AgentKey}) {
		t.Errorf("below a run it belongs to %v %v, want the key that asked too", keys, err)
	}
}

// The end of a key finds its ons among the live ones, never through the work it has done.
func TestAKeysEndReadsNoHistory(t *testing.T) {
	q := keysQueue(t)
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+endKeyOnsSQL, "key_x", DefaultTeam, 1, OnKeyEnded)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	got := strings.Join(plan, "\n")
	if err := rows.Err(); err != nil || !strings.Contains(got, "ons USING INDEX ons_into (team=?)") ||
		!strings.Contains(got, "(id=? AND kind=?") || strings.Contains(got, "carries_name") {
		t.Errorf("it reads: %v\n%s", err, got)
	}
}

// A message of another key is a turn of its own, not a note for the turn that runs there,
// and two ons over one session are one only when the same keys made them: neither is
// handed one that ends without it.
func TestKeysMixInNoTurnAndNoOn(t *testing.T) {
	q, _ := open(t)
	other := madeKey(t, q, "other", "", policy.Spec{})
	j, _, _ := running(t, q)
	if m := message(t, q, string(j.Session), steerSpec("", "and this"), Links{KeyID: other.ID}); m.Links.Steer != "" {
		t.Errorf("a message of a key the turn does not belong to: steer %q", m.Links.Steer)
	}
	on := func(key string) string {
		t.Helper()
		o, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: "s_w"}, "s_to", "", "", Maker{Key: key}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	mine, theirs := on(testRoot(t, q).ID), on(other.ID)
	if mine == theirs || on(other.ID) != theirs {
		t.Errorf("ons %s and %s", mine, theirs)
	}
}

// The time of a key's end is read under the queue's lock, so of two ends the one that
// waited for the other is never the earlier. The clock moves with each reading, and
// the transaction reads it as it begins.
func TestAKeysEndIsTimedUnderTheLock(t *testing.T) {
	var at atomic.Int64
	at.Store(1_800_000_000)
	q, err := Open(filepath.Join(t.TempDir(), "jobs.db"), func() time.Time { return time.Unix(at.Add(1), 0) }, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	k, err := q.CreateKey(DefaultTeam, "k", policy.Spec{}, nil, "h-k", time.Unix(1, 0))
	if err != nil {
		t.Fatal(err)
	}
	own, err := q.AddAgent("a_1", json.RawMessage(`{"id":"a_1"}`), policy.Spec{}, agentrow.Change{Keys: []string{"a_1"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		key    string
		before int64 // readings up to the transaction's own
		end    func() error
	}{
		{k.ID, 1, func() error { _, err := q.RevokeKey(DefaultTeam, k.ID); return err }},
		{own, 2, func() error { return q.RemoveAgent("a_1", agentrow.Change{Keys: []string{"a_1"}}) }},
	} {
		was := at.Load()
		if err := c.end(); err != nil {
			t.Fatal(err)
		}
		var revoked int64
		if err := q.db.QueryRow(`SELECT revoked FROM api_keys WHERE id = ?`, c.key).Scan(&revoked); err != nil || time.Unix(0, revoked).Unix() <= was+c.before {
			t.Errorf("%s ended at reading %d, before the lock was held: %v", c.key, time.Unix(0, revoked).Unix()-was, err)
		}
	}
}
