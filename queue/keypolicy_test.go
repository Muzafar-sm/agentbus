package queue

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

func madeKey(t *testing.T, q *Queue, name, by string, spec policy.Spec) Key {
	t.Helper()
	k, err := q.CreateKey(DefaultTeam, name, spec, byRef(by), "h-"+name, time.Unix(1_800_000_000, 0))
	if err != nil {
		t.Fatalf("make %s: %v", name, err)
	}
	return k
}

// testRoot is the root key openRooted made.
func testRoot(t testing.TB, q *Queue) Key {
	t.Helper()
	id, err := rootOf(q.rd, DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	k, err := q.Key(DefaultTeam, id)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// agentKey is agent id's own key.
func agentKey(t testing.TB, q *Queue, id string) string {
	t.Helper()
	key, err := keyOfAgent(q.rd, Spec{AgentID: ids.AgentID(id)})
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// setLines gives key id the policy spec, asked by the root.
func setLines(t testing.TB, q *Queue, id string, version int, spec policy.Spec) {
	t.Helper()
	if _, err := q.UpdateKey(DefaultTeam, id, byRef(testRoot(t, q).ID), version, spec, nil, time.Unix(1_800_000_100, 0)); err != nil {
		t.Fatal(err)
	}
}

func lines(actions ...string) []policy.Rule {
	out := []policy.Rule{}
	for _, a := range actions {
		out = append(out, policy.Rule{Action: a})
	}
	return out
}

func mayDo(t *testing.T, q *Queue, ref, action, on string) bool {
	t.Helper()
	return policy.Decide(mustChain(t, q, ref), policy.Ask{Action: action, On: on}).Allow
}

// allow absent, allow [] and allow with lines stay three things in the store:
// as made, as changed, and once the queue is opened again.
func TestAllowStaysAsWrittenInTheStore(t *testing.T) {
	const owner ids.OwnerID = "own_0123456789abcdef"
	path := filepath.Join(t.TempDir(), "jobs.db")
	q, err := Open(path, nil, owner)
	if err != nil {
		t.Fatal(err)
	}
	root := madeKey(t, q, "root", "", policy.Root())
	want := map[string]string{
		madeKey(t, q, "absent", root.ID, policy.Spec{}).ID:                          `{}`,
		madeKey(t, q, "nothing", root.ID, policy.Spec{Allow: []policy.Rule{}}).ID:   `{"allow":[]}`,
		madeKey(t, q, "reads", root.ID, policy.Spec{Allow: lines("read")}).ID:       `{"allow":[{"action":"read"}]}`,
		madeKey(t, q, "loses send", root.ID, policy.Spec{Forbid: lines("send")}).ID: `{"forbid":[{"action":"send"}]}`,
	}
	changed := madeKey(t, q, "changed", root.ID, policy.Spec{})
	if _, err := q.UpdateKey(DefaultTeam, changed.ID, byRef(root.ID), 1, policy.Spec{Allow: []policy.Rule{}}, nil, time.Unix(1_800_000_100, 0)); err != nil {
		t.Fatal(err)
	}
	want[changed.ID] = `{"allow":[]}`
	check := func(when string) {
		t.Helper()
		for id, doc := range want {
			k, err := q.Key(DefaultTeam, id)
			if err != nil {
				t.Fatal(err)
			}
			if b, _ := json.Marshal(k.Policy); string(b) != doc {
				t.Errorf("%s: %s holds %s, want %s", when, k.Name, b, doc)
			}
			if got, stops := mayDo(t, q, id, "getVersion", ""), doc == `{"allow":[]}`; got == stops {
				t.Errorf("%s: %s reads: %v", when, k.Name, got)
			}
		}
	}
	check("as made")
	if err := q.Close(); err != nil {
		t.Fatal(err)
	}
	if q, err = Open(path, nil, owner); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	check("opened again")
}

// A new key's allow lines must be covered by every key above it, read in the
// insert's own transaction.
func TestAKeyHandsDownOnlyWhatItHas(t *testing.T) {
	q := keysQueue(t)
	root := testRoot(t, q)
	reader := madeKey(t, q, "reader", root.ID, policy.Spec{Allow: lines("read", "createKey")})
	below := madeKey(t, q, "below", reader.ID, policy.Spec{})
	var gap *policy.Gap
	if _, err := q.CreateKey(DefaultTeam, "writer", policy.Spec{Allow: lines("write")}, byRef(below.ID), "h-w", time.Now()); !errors.As(err, &gap) || gap.Key != reader.ID {
		t.Fatalf("a write key below a read key: %v, want a gap at %s", err, reader.ID)
	}
	if _, err := q.KeyByHash("h-w"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the refused key is kept: %v", err)
	}
	madeKey(t, q, "one", below.ID, policy.Spec{Allow: []policy.Rule{{Action: "getTurn", On: "Session::s1"}}})
}

// Who may change a key's policy, and to what (DESIGN_policy.md, section 6).
func TestUpdateKey(t *testing.T) {
	q := keysQueue(t)
	root := testRoot(t, q)
	asst := madeKey(t, q, "asst", root.ID, policy.Spec{Forbid: lines("send")})
	child := madeKey(t, q, "child", asst.ID, policy.Spec{Allow: lines("read", "write")})
	other := madeKey(t, q, "other", root.ID, policy.Spec{})
	update := func(id, by string, version int, spec policy.Spec) error {
		_, err := q.UpdateKey(DefaultTeam, id, byRef(by), version, spec, nil, time.Unix(1_800_000_100, 0))
		return err
	}
	var widens *KeyWidens
	var stale *KeyVersionError
	var gap *policy.Gap

	if err := update(child.ID, child.ID, 1, policy.Spec{Allow: lines("read", "write", "delete")}); !errors.As(err, &widens) {
		t.Errorf("a key widens itself: %v", err)
	}
	if err := update(child.ID, child.ID, 1, policy.Spec{Allow: lines("read")}); err != nil {
		t.Fatalf("a key narrows itself: %v", err)
	}
	if err := update(child.ID, child.ID, 1, policy.Spec{Allow: []policy.Rule{}}); !errors.As(err, &stale) || stale.Version != 2 {
		t.Errorf("a change of version 1 over version 2: %v", err)
	}
	if k, _ := q.Key(DefaultTeam, child.ID); k.Version != 2 || len(k.Policy.Allow) != 1 {
		t.Errorf("after a stale change: %+v", k)
	}
	if err := update(child.ID, other.ID, 2, policy.Spec{Allow: []policy.Rule{}}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("a key beside it: %v", err)
	}
	if err := update(asst.ID, child.ID, 1, policy.Spec{}); !errors.Is(err, ErrNotAbove) {
		t.Errorf("a key below it: %v", err)
	}
	// Above, it gives back what was taken, and no more than the chain covers.
	if err := update(child.ID, asst.ID, 2, policy.Spec{Allow: lines("read", "write")}); err != nil {
		t.Errorf("the key above gives write back: %v", err)
	}
	if err := update(asst.ID, root.ID, 1, policy.Spec{Allow: lines("read", "updateKey")}); err != nil {
		t.Fatal(err)
	}
	if err := update(child.ID, root.ID, 3, policy.Spec{Allow: lines("write")}); !errors.As(err, &gap) || gap.Key != asst.ID {
		t.Errorf("the root gives what the key between does not cover: %v", err)
	}
	// The root key: by itself alone, and back again.
	if err := update(root.ID, asst.ID, 1, policy.Spec{}); !errors.Is(err, ErrRootKey) {
		t.Errorf("a key changes the root: %v", err)
	}
	if err := update(root.ID, root.ID, 1, policy.Spec{Allow: lines("read", "permissions")}); err != nil {
		t.Fatal(err)
	}
	if err := update(root.ID, root.ID, 2, policy.Root()); err != nil {
		t.Errorf("the root takes its lines back: %v", err)
	}
	if err := update("key_0000000000000000", root.ID, 1, policy.Spec{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("no such key: %v", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, asst.ID); err != nil {
		t.Fatal(err)
	}
	if err := update(child.ID, root.ID, 3, policy.Spec{}); !errors.Is(err, ErrNotFound) {
		t.Errorf("a key below a revoked one: %v", err)
	}
	if err := update(other.ID, asst.ID, 1, policy.Spec{}); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("a revoked key asks: %v", err)
	}
}

// runningTurn makes a turn asked with key and starts it on a runner.
func runningTurn(t *testing.T, q *Queue, r Runner, key Key) Job {
	t.Helper()
	j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f" + key.Name, Prompt: "p"}, Links{KeyID: key.ID, KeyName: key.Name})
	if err != nil {
		t.Fatal(err)
	}
	startNext(t, q, r)
	return j
}

// startNext takes the runner's next job and starts it.
func startNext(t *testing.T, q *Queue, r Runner) {
	t.Helper()
	_, a, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	_, cancel, err := q.Start(r.ID, a.ID, a.Number, lease)
	if err != nil || cancel {
		t.Fatalf("start: cancel %v %v", cancel, err)
	}
}

// A turn acts with its agent's key alone. A turn whose asker's key is narrower
// than its agent's does what the agent's key may, and one whose asker's key is
// wider does no more than that.
func TestTheAgentsKeyDecidesWhateverTheAskersIs(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	root := testRoot(t, q)
	narrow := madeKey(t, q, "narrow", root.ID, policy.Spec{Allow: []policy.Rule{{Action: "startTurn"}}})
	setLines(t, q, agentKey(t, q, "a_1"), 1, policy.Spec{Allow: lines("read", "box")})
	for _, c := range []struct {
		name, agent string
		asker       Key
		writes      bool
	}{
		{"a narrow asker, an open agent", "a_builder", narrow, true},
		{"the root asks, a reading agent", "a_1", root, false},
	} {
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: ids.AgentID(c.agent), AgentBox: "none", Folder: "/" + c.agent, Prompt: "p"}, Links{KeyID: c.asker.ID, KeyName: c.asker.Name})
		if err != nil {
			t.Fatal(err)
		}
		for _, when := range []string{"waiting", "running"} {
			chain := mustChain(t, q, j.Turn)
			if len(chain) != 2 || chain[0].Key != root.ID || chain[1].Key != agentKey(t, q, c.agent) {
				t.Errorf("%s, %s: its chain is %+v, want the root and its agent's key", c.name, when, chain)
			}
			if got := mayDo(t, q, j.Turn, "stopTurn", "Session::s1"); got != c.writes {
				t.Errorf("%s, %s: it writes: %v, want %v", c.name, when, got, c.writes)
			}
			if !mayDo(t, q, j.Turn, "getTurn", "Session::s1") {
				t.Errorf("%s, %s: it does not read", c.name, when)
			}
			if when == "waiting" {
				startNext(t, q, r)
			}
		}
	}
}

// A running turn keeps the lines it started with: a narrowing of the key it
// acts with, or of one above it, reaches the agent's next turn and not this
// one.
func TestANarrowingReachesTheNextTurn(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	root := testRoot(t, q)
	own := agentKey(t, q, "claude")
	running := runningTurn(t, q, r, root)
	waiting, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/later", Prompt: "p"}, Links{KeyID: root.ID})
	if err != nil {
		t.Fatal(err)
	}
	writes := func(ref string) bool { return mayDo(t, q, ref, "startTurn", "Agent::x") }
	if !writes(running.Turn) || !writes(own) {
		t.Fatal("the turn and its key write before the change")
	}
	setLines(t, q, own, 1, policy.Spec{Allow: lines("read", "box")})
	if writes(own) {
		t.Error("the key writes after it was narrowed")
	}
	if !writes(running.Turn) {
		t.Error("the running turn lost the lines it started with")
	}
	// One started after the change has the new lines; and giving them back
	// does not reach it either.
	startNext(t, q, r)
	setLines(t, q, own, 2, policy.Spec{})
	if writes(waiting.Turn) {
		t.Error("the turn started under the narrower lines writes")
	}
	if !writes(own) || !writes(running.Turn) {
		t.Error("the key, or the first turn, does not write once the lines are given back")
	}
}

// The end of its agent's key lets a running turn finish with the lines it has,
// and make nothing new; the error names the key.
func TestTheEndOfTheAgentsKeyReachesTheNextTurn(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	own := agentKey(t, q, "claude")
	running := runningTurn(t, q, r, testRoot(t, q))
	if _, err := q.RevokeKey(DefaultTeam, own); err != nil {
		t.Fatal(err)
	}
	if !mayDo(t, q, running.Turn, "startTurn", "Agent::x") {
		t.Error("the running turn lost its lines")
	}
	_, err := q.CreateKey(DefaultTeam, "late", policy.Spec{}, byRef(running.Turn), "h-late", time.Now())
	var ended *KeyEnded
	if !errors.Is(err, ErrMakerRevoked) || !errors.As(err, &ended) || ended.ID != own {
		t.Errorf("the running turn makes a key: %v, want refused, naming %s", err, own)
	}
	asked := Links{Chain: &Chain{Root: running.Session, Depth: 1, By: running.Turn, BySession: running.Session}}
	if _, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "a_1", Folder: "/ask", Prompt: "p"}, asked); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("the running turn asks for a turn: %v", err)
	}
}

// Its agent's key ended between a turn's take and its start: the start is told
// to stop, and the turn holds no lines.
func TestARevokeBeforeTheStart(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/f", Prompt: "p"}, Links{KeyID: testRoot(t, q).ID})
	if err != nil {
		t.Fatal(err)
	}
	_, a, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, err := q.RevokeKey(DefaultTeam, agentKey(t, q, "claude")); err != nil {
		t.Fatal(err)
	}
	if _, cancel, err := q.Start(r.ID, a.ID, a.Number, lease); err != nil || !cancel {
		t.Fatalf("start: cancel %v %v, want it told to stop", cancel, err)
	}
	if _, err := q.Chain(DefaultTeam, j.Turn); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("the turn's chain: %v, want ErrTreeRevoked", err)
	}
}

// An agent's key is made with its lines in the agent's own write, held to the
// key that makes it. One refused leaves no agent and no key.
func TestAnAgentsKeyTakesItsLines(t *testing.T) {
	q, _ := open(t)
	reader := madeKey(t, q, "reader", testRoot(t, q).ID, policy.Spec{Allow: lines("read", "createAgent")})
	add := func(id string, spec policy.Spec) error {
		_, err := q.AddAgent(id, json.RawMessage(`{"id":"`+id+`"}`), spec, agentrow.Change{Asker: byRef(reader.ID), Keys: []string{id}})
		return err
	}
	var gap *policy.Gap
	if err := add("a_wide", policy.Spec{Allow: lines("write")}); !errors.As(err, &gap) || gap.Key != reader.ID {
		t.Fatalf("an agent wider than its maker: %v, want a gap at %s", err, reader.ID)
	}
	if _, err := keyOfAgent(q.rd, Spec{AgentID: "a_wide"}); !errors.Is(err, ErrNoAgentKey) {
		t.Errorf("the refused agent has a row: %v", err)
	}
	if err := add("a_reads", policy.Spec{Allow: []policy.Rule{}}); err != nil {
		t.Fatal(err)
	}
	k, err := q.Key(DefaultTeam, agentKey(t, q, "a_reads"))
	if err != nil || k.MadeBy != reader.ID || k.Agent != "a_reads" || k.Policy == nil || k.Policy.Allow == nil || len(k.Policy.Allow) != 0 {
		t.Errorf("the agent's key: %+v %v, want made by the reader with an empty allow", k, err)
	}
}

// Every change of a key is due to the record with the lines and the version it
// set, in order, however many wait; and its making says the lines it was made
// with, though it was changed before that was told.
func TestEveryChangeOfAKeyIsDue(t *testing.T) {
	q, _ := open(t)
	key := madeKey(t, q, "key", testRoot(t, q).ID, policy.Spec{Forbid: lines("send")})
	setLines(t, q, key.ID, 1, policy.Spec{Forbid: lines("send", "delete")})
	setLines(t, q, key.ID, 2, policy.Spec{Allow: []policy.Rule{}})
	var got []string
	if _, err := q.SettleDue(100, func(d Due) error {
		if d.APIKey.ID == key.ID {
			b, _ := json.Marshal(d.APIKey.Policy)
			got = append(got, fmt.Sprintf("%s v%d %s", d.What, d.APIKey.Version, b))
		}
		return nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`key.made v1 {"forbid":[{"action":"send"}]}`,
		`key.updated v2 {"forbid":[{"action":"send"},{"action":"delete"}]}`,
		`key.updated v3 {"allow":[]}`,
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("due:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The turn of an on is asked with the on's own key, as it is when it fires: the
// one that registered it, or its turn's agent's. A reply that comes back to the
// session that asked is no new ask, so a line added since does not hold it back.
func TestAnOnAsksWithItsOwnKey(t *testing.T) {
	for _, c := range []struct {
		name, forbid string
		byTurn       bool
		to           string // "" is the asking session
		made         bool
	}{
		{"a key's on, on another agent's line", "Agent::Someone else", false, "s_home", true},
		{"a key's on", "Agent::Writer", false, "s_home", false},
		{"a turn's on to another session", "Agent::Writer", true, "s_other", false},
		{"a reply to the asking turn's session", "Agent::Writer", true, "", true},
	} {
		q, _ := open(t)
		root := testRoot(t, q)
		key := madeKey(t, q, "key", root.ID, policy.Spec{})
		asking, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "a_1", AgentBox: "none", Folder: "/x", Prompt: "p"}, Links{KeyID: root.ID})
		if err != nil {
			t.Fatal(err)
		}
		work, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "a_builder", AgentBox: "none", Folder: "/y", Prompt: "p"}, Links{KeyID: root.ID})
		if err != nil {
			t.Fatal(err)
		}
		maker, asks, to := Maker{Key: key.ID}, key.ID, c.to
		if c.byTurn {
			maker, asks = Maker{Session: asking.Session, Turn: asking.Turn}, agentKey(t, q, "a_1")
		}
		setLines(t, q, asks, 1, policy.Spec{Forbid: []policy.Rule{{Action: "startTurn", On: c.forbid}}})
		if to == "" {
			to = asking.Session
		}
		agent := func(ids.SessionID, Spec) (Spec, string, error) {
			return Spec{Harness: "claude", AgentID: "a_1", AgentBox: "none", AgentName: "Writer"}, "", nil
		}
		id, why, err := q.deliverResult(DefaultTeam, "on_1", to, maker, work, nil, nil, agent, nil)
		if err != nil || (id != "") != c.made || !c.made && why != "the policy refuses startTurn: forbid startTurn on Agent::Writer" {
			t.Errorf("%s: job %q why %q err %v, want made %v", c.name, id, why, err, c.made)
		}
	}
}

// MadeBelow is what a revoke of a key would end: the keys below it at any
// depth, and the ons they, the turns of an agent that acts with one of them, and the
// turns they asked for registered, a timer that asks with that agent's key among them.
func TestMadeBelow(t *testing.T) {
	q, _ := open(t)
	root := testRoot(t, q)
	a := madeKey(t, q, "a", root.ID, policy.Spec{})
	b := madeKey(t, q, "b", a.ID, policy.Spec{})
	other := madeKey(t, q, "other", root.ID, policy.Spec{})
	if _, err := q.AddAgent("a_below", json.RawMessage(`{"id":"a_below"}`), policy.Spec{}, agentrow.Change{Asker: byRef(b.ID), Keys: []string{"a_below"}}); err != nil {
		t.Fatal(err)
	}
	turn := func(agent, folder string) Job {
		t.Helper()
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: ids.AgentID(agent), AgentBox: "none", Folder: folder, Prompt: "p"}, Links{KeyID: b.ID})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	below, beside := turn("a_below", "/x"), turn("a_1", "/y")
	want := map[string]bool{}
	for i, c := range []struct {
		m    Maker
		ends bool
	}{{Maker{Key: a.ID}, true}, {Maker{Session: below.Session, Turn: below.Turn}, true}, {Maker{Session: beside.Session, Turn: beside.Turn}, true}, {Maker{Key: other.ID}, false}} {
		on, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: fmt.Sprintf("s_w%d", i)}, fmt.Sprintf("s_to%d", i), "", "", c.m, 0)
		if err != nil {
			t.Fatal(err)
		}
		if c.ends {
			want[on.ID] = true
		}
	}
	timer, err := q.RegisterTimer(DefaultTeam, Timer{Every: "1h", Key: beside.Spec.AgentKey, Turn: json.RawMessage(`{}`)}, "", "", Maker{Session: beside.Session, Turn: beside.Turn})
	if err != nil {
		t.Fatal(err)
	}
	want[timer.ID] = true
	names := func(keys []Key) string {
		var out []string
		for _, k := range keys {
			out = append(out, k.Name)
		}
		slices.Sort(out)
		return strings.Join(out, ", ")
	}
	keys, ons, err := q.MadeBelow(DefaultTeam, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if names(keys) != "agent a_below, b" {
		t.Errorf("the keys below a: %s, want b and its agent's", names(keys))
	}
	for _, on := range ons {
		if !want[on.ID] {
			t.Errorf("on %s is listed as ended with a", on.ID)
		}
		delete(want, on.ID)
	}
	if len(want) != 0 {
		t.Errorf("ons not listed: %v", want)
	}
	// An agent's own key names that agent.
	if keys, _, err = q.MadeBelow(DefaultTeam, agentKey(t, q, "a_below")); err != nil || names(keys) != "agent a_below" {
		t.Errorf("below the agent's own key: %s %v", names(keys), err)
	}
}

// OpenWork is the turns a key is named on that run or wait, and their ons:
// none that ended, none of another key, by an index, and for a revoked key
// too, whose ons have ended. Reading it stops nothing.
func TestOpenWork(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	root := testRoot(t, q)
	key, other := madeKey(t, q, "key", root.ID, policy.Spec{}), madeKey(t, q, "other", root.ID, policy.Spec{})
	running := runningTurn(t, q, r, key)
	queued := func(folder string, k Key) Job {
		t.Helper()
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: folder, Prompt: "p"}, Links{KeyID: k.ID})
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	waiting, over, theirs := queued("/w", key), queued("/o", key), queued("/t", other)
	if _, err := q.Cancel(DefaultTeam, over.ID); err != nil {
		t.Fatal(err)
	}
	on := func(turn Job, n int) string {
		t.Helper()
		o, err := q.RegisterWatchOn(DefaultTeam, OnTurnCompleted, OnFilter{Session: fmt.Sprintf("s_w%d", n)}, turn.Session, "", "", Maker{Session: turn.Session, Turn: turn.Turn}, 0)
		if err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	mine := on(running, 1)
	on(theirs, 2)
	check := func(when string, live int) {
		t.Helper()
		turns, ons, found, err := q.OpenWork(DefaultTeam, key.ID)
		if err != nil || !found || len(turns) != 2 || turns[0].Turn != running.Turn || turns[1].Turn != waiting.Turn || len(ons) != live || live == 1 && ons[0].ID != mine {
			t.Fatalf("%s: turns %+v, ons %+v, found %v, %v", when, turns, ons, found, err)
		}
	}
	check("a live key", 1)
	if _, err := q.RevokeKey(DefaultTeam, key.ID); err != nil {
		t.Fatal(err)
	}
	check("a revoked key", 0)
	if j := get(t, q, running.ID); j.State != Running || j.CancelRequested {
		t.Errorf("the running turn after the reads: %+v", j)
	}
	if _, _, found, err := q.OpenWork(DefaultTeam, "key_0000000000000000"); err != nil || found {
		t.Errorf("no such key: found %v %v", found, err)
	}
	rows, err := q.db.Query("EXPLAIN QUERY PLAN "+openOfKeySQL, key.ID, DefaultTeam)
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
	if all := strings.Join(plan, " | "); !strings.Contains(all, "SEARCH jobs USING INDEX jobs_maker_key") || strings.Contains(all, "SCAN") {
		t.Errorf("the plan: %s", all)
	}
}

// What is stored and is no policy allows nothing, in a key's column and in the
// lines a turn started with: never everything above it, and never the key's lines
// as they are now.
func TestStoredLinesThatAreNoPolicyAllowNothing(t *testing.T) {
	q, _ := open(t)
	r := runner(t, q, 5)
	root := testRoot(t, q)
	key := madeKey(t, q, "key", root.ID, policy.Spec{})
	running := runningTurn(t, q, r, root)
	for _, bad := range []string{`{"forbid":[null]}`, `{"allow":[null]}`, `{"allow":null}`, `{"forbid":[{"action":"read","on":""}]}`,
		`{"forbid":[{}]}`, `{"forbids":[]}`, `{"Forbid":[]}`, `null`, `[]`, `direct`, ``} {
		if _, err := q.db.Exec(`UPDATE api_keys SET policy = ? WHERE id = ?`, bad, key.ID); err != nil {
			t.Fatal(err)
		}
		if mayDo(t, q, key.ID, "getVersion", "") {
			t.Errorf("a key whose column holds %q reads", bad)
		}
		if bad == "" || bad == "direct" {
			continue // no JSON, so no link could hold it
		}
		if _, err := q.db.Exec(`UPDATE attempts SET lines = ?`, `[{"key":"`+root.ID+`","policy":`+bad+`}]`); err != nil {
			t.Fatal(err)
		}
		if mayDo(t, q, running.Turn, "getVersion", "") {
			t.Errorf("a turn that started with %s reads", bad)
		}
	}
	for _, bad := range []string{`null`, `[]`, `{`} {
		if _, err := q.db.Exec(`UPDATE attempts SET lines = ?`, bad); err != nil {
			t.Fatal(err)
		}
		if mayDo(t, q, running.Turn, "getVersion", "") {
			t.Errorf("a turn whose kept lines are %s reads by the key's lines of now", bad)
		}
	}
	// A name AgentBus does not know is a line all the same.
	if _, err := q.db.Exec(`UPDATE api_keys SET policy = ? WHERE id = ?`, `{"allow":[{"action":"read"},{"action":"fly","on":"Kite::red"}]}`, key.ID); err != nil {
		t.Fatal(err)
	}
	k, err := q.Key(DefaultTeam, key.ID)
	if err != nil || k.Policy == nil || !mayDo(t, q, key.ID, "getVersion", "") || len(k.Policy.Warnings(nil)) != 2 {
		t.Errorf("a line with an unknown name: %+v %v, want kept, with its warnings", k.Policy, err)
	}
}
