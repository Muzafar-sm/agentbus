package queue

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// signInOf is a sign-in of by's key, by the secret's hash.
func signInOf(t *testing.T, q *Queue, by *By, hash string, now time.Time) SignIn {
	t.Helper()
	s, _, err := q.CreateSignIn(DefaultTeam, "cockpit, Dec 28", by, hash, nil, now)
	if err != nil {
		t.Fatalf("sign in: %v", err)
	}
	return s
}

// through is a person who asks through sign-in s of its key.
func through(s SignIn) *By { return PersonBy(Cause{}, s.Key, "", s.ID) }

// A sign-in is of the key that made its code, or of the root key for one no key
// made, and the door finds that key, live, with its chain as it is now: a
// narrowing of the key reaches it. It is no key: no key is made, none is
// listed, and none is counted. With every key revoked, one no key made is of a
// new root: agentbus open is the way back in.
func TestASignInIsOfTheKeyThatMadeItsCode(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	root := testRoot(t, q)
	narrow := madeKey(t, q, "narrow", root.ID, policy.Spec{})
	before, err := q.Keys(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	if s := signInOf(t, q, nil, "h-open", now); s.Key != root.ID {
		t.Fatalf("agentbus open's sign-in is of %s, want the root %s", s.Key, root.ID)
	}
	signInOf(t, q, byRef(narrow.ID), "h-code", now)
	s, k, err := q.SignInByHash("h-code")
	if err != nil || s.Key != narrow.ID || k.ID != narrow.ID || len(k.Chain) != 2 {
		t.Fatalf("by its hash: %+v %+v %v, want a sign-in of %s with its chain", s, k, err, narrow.ID)
	}
	if _, err := q.KeyByHash("h-code"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a sign-in's secret works as a key: %v", err)
	}
	if after, _ := q.Keys(DefaultTeam); len(after) != len(before) {
		t.Errorf("%d keys after two sign-ins, want %d: a sign-in is no key", len(after), len(before))
	}
	if _, err := q.UpdateKey(DefaultTeam, narrow.ID, byRef(root.ID), 1, policy.Spec{Forbid: lines("startTurn")}, nil, now); err != nil {
		t.Fatal(err)
	}
	if _, k, _ := q.SignInByHash("h-code"); policy.Decide(k.Chain, policy.Ask{Action: "startTurn", On: "Agent::x"}).Allow {
		t.Error("its key is narrowed, and the sign-in still starts turns")
	}
	if _, err := q.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatal(err)
	}
	back := signInOf(t, q, nil, "h-back", now)
	if _, k, err := q.SignInByHash("h-back"); err != nil || back.Key == root.ID || k.MadeBy != "" || !policy.Decide(k.Chain, policy.Ask{Action: "createKey", On: "Key::x"}).Allow {
		t.Errorf("agentbus open with every key revoked: %+v %+v %v, want a sign-in of a new root", back, k, err)
	}
}

// Ending a sign-in ends that browser's access and nothing else: its key, the
// key's other sign-ins, and what was made and asked for through it (a key, an
// agent, a turn that waits) all go on. Its end is due for the record, with who
// ended it. Ended, it ends nothing more.
func TestEndingASignInLeavesItsKeyAndAllItMade(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	held := madeKey(t, q, "held", "", policy.Spec{})
	s := signInOf(t, q, byRef(held.ID), "h-in", now)
	other := signInOf(t, q, byRef(held.ID), "h-other", now)
	made, err := q.CreateKey(DefaultTeam, "from the browser", policy.Spec{}, through(s), "h-made", now)
	if err != nil || made.MadeBy != held.ID {
		t.Fatalf("a key made through the sign-in: %+v %v, want made by %s", made, err, held.ID)
	}
	agentKey, err := q.AddAgent("a_browser", json.RawMessage(`{"id":"a_browser"}`), policy.Spec{}, agentrow.Change{Asker: through(s), Keys: []string{"a_browser"}})
	if err != nil {
		t.Fatal(err)
	}
	turn := treeJob(t, q, Links{KeyID: held.ID, KeyName: held.Name, SignIn: s.ID})
	if _, err := q.SettleDue(100, func(Due) error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := q.EndSignIn(DefaultTeam, held.ID, s.ID, through(s), json.RawMessage(`{"kind":"person","signin":"`+s.ID+`"}`)); err != nil {
		t.Fatalf("the sign-in ends itself: %v", err)
	}
	if _, _, err := q.SignInByHash("h-in"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the ended sign-in: %v, want ErrNotFound", err)
	}
	for what, err := range map[string]error{
		"its key":        q.Live(DefaultTeam, held.ID),
		"the key made":   q.Live(DefaultTeam, made.ID),
		"the agent made": q.Live(DefaultTeam, agentKey),
		"the turn":       q.Live(DefaultTeam, turn.Turn),
		"the turn waits": q.tx(func(tx *sql.Tx) error { return jobLive(tx, DefaultTeam, turn.ID) }),
	} {
		if err != nil {
			t.Errorf("%s after the sign-in ended: %v, want it to go on", what, err)
		}
	}
	if _, _, err := q.SignInByHash("h-other"); err != nil {
		t.Errorf("the key's other sign-in: %v, want it to work", err)
	}
	var told []Due
	if _, err := q.SettleDue(100, func(d Due) error { told = append(told, d); return nil }, nil); err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 || told[0].What != DueSignInEnded || told[0].SignIn.ID != s.ID || told[0].SignIn.Why != SignInEnded ||
		told[0].SignIn.KeyName != "held" || string(told[0].Actor) != `{"kind":"person","signin":"`+s.ID+`"}` {
		t.Errorf("due: %+v, want the one sign-in's end, by itself", told)
	}
	if _, err := q.EndSignIn(DefaultTeam, held.ID, s.ID, nil, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an ended sign-in ended again: %v, want ErrNotFound", err)
	}
	if ss, err := q.SignIns(DefaultTeam, held.ID, byRef(held.ID)); err != nil || len(ss) != 1 || ss[0].ID != other.ID {
		t.Errorf("the key's sign-ins: %+v %v, want the other alone", ss, err)
	}
}

// The end of a key ends its sign-ins, and so does the end of a key above it,
// by the one question asked of every key: no event of their own, and they
// trade for nothing more.
func TestEndingTheKeyEndsItsSignIns(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	top := madeKey(t, q, "top", "", policy.Spec{})
	mid := madeKey(t, q, "mid", top.ID, policy.Spec{})
	signInOf(t, q, byRef(mid.ID), "h-mid", now)
	signInOf(t, q, byRef(top.ID), "h-top", now)
	if _, err := q.RevokeKey(DefaultTeam, mid.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.SignInByHash("h-mid"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a sign-in of a revoked key: %v, want ErrNotFound", err)
	}
	if _, _, err := q.SignInByHash("h-top"); err != nil {
		t.Errorf("a sign-in of the key above: %v, want it to work", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, top.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.SignInByHash("h-top"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a sign-in of a revoked key: %v, want ErrNotFound", err)
	}
	if _, err := q.SignIns(DefaultTeam, top.ID, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("the sign-ins of a revoked key: %v, want ErrNotFound", err)
	}
}

// A row of api_keys a sign-in left before 0.7.7 (signin 1) is no key: its
// token is refused, it is neither listed nor counted, it takes no policy, and
// work that names it, such as a turn asked through it that waits, goes on.
// The proof against a data folder 0.7.6 wrote is in the change's report; this
// row is the shape that data holds.
func TestAnOldSignInRowGivesNoAccess(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	root := testRoot(t, q)
	if _, err := q.db.Exec(`INSERT INTO api_keys (id, team, name, signin, key_hash, created, policy, made_by) VALUES ('key_00000000000000aa', ?, 'cockpit, Chrome, Dec 9', 1, 'h-old', ?, '{}', ?)`,
		DefaultTeam, nanos(now), root.ID); err != nil {
		t.Fatal(err)
	}
	const old = "key_00000000000000aa"
	turn := treeJob(t, q, Links{KeyID: old, KeyName: "cockpit, Chrome, Dec 9"})
	if _, err := q.KeyByHash("h-old"); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old sign-in's token: %v, want ErrNotFound", err)
	}
	if _, err := q.Key(DefaultTeam, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("the old sign-in by its id: %v, want ErrNotFound", err)
	}
	ks, err := q.Keys(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ks {
		if k.ID == old {
			t.Errorf("the old sign-in is listed as a key: %+v", k)
		}
	}
	if err := q.tx(func(tx *sql.Tx) error {
		live, err := liveKeys(tx, DefaultTeam)
		for _, id := range live {
			if id == old {
				t.Error("the old sign-in counts as a key")
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := q.UpdateKey(DefaultTeam, old, byRef(root.ID), 1, policy.Spec{}, nil, now); !errors.Is(err, ErrNotFound) {
		t.Errorf("a policy for the old sign-in: %v, want ErrNotFound", err)
	}
	if err := q.Live(DefaultTeam, turn.Turn); err != nil {
		t.Errorf("a turn asked through it: %v, want it to go on", err)
	}
	if err := q.tx(func(tx *sql.Tx) error { return jobLive(tx, DefaultTeam, turn.ID) }); err != nil {
		t.Errorf("a turn asked through it that waits: %v, want it to start", err)
	}
	// It is no key to revoke, or to ask the work of.
	if _, err := q.RevokeKey(DefaultTeam, old); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoke the old sign-in: %v, want ErrNotFound", err)
	}
	if _, _, found, err := q.OpenWork(DefaultTeam, old); found || err != nil {
		t.Errorf("the work of the old sign-in: found %t, %v, want no such key", found, err)
	}
	// The browser signed out, or past the old limit, before the upgrade: the same.
	if _, err := q.db.Exec(`UPDATE api_keys SET revoked = ? WHERE id = ?`, nanos(now), old); err != nil {
		t.Fatal(err)
	}
	if err := q.Live(DefaultTeam, turn.Turn); err != nil {
		t.Errorf("a turn asked through it, once it was revoked: %v, want it to go on", err)
	}
	if err := q.tx(func(tx *sql.Tx) error { return jobLive(tx, DefaultTeam, turn.ID) }); err != nil {
		t.Errorf("a turn asked through it that waits, once it was revoked: %v, want it to start", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Live(DefaultTeam, turn.Turn); !errors.Is(err, ErrTreeRevoked) {
		t.Errorf("a turn asked through it, once the key it was a sign-in of ended: %v, want ErrTreeRevoked", err)
	}
}

// A key holds at most MaxSignIns live sign-ins, each key apart: one more ends
// the one used longest ago, of that key alone, and is due for the record with
// reason limit. Sign-ins take no place of MaxKeys: agentbus open works with
// every place taken.
func TestASignInLimitIsTenPerKey(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	a := madeKey(t, q, "a", "", policy.Spec{})
	b := madeKey(t, q, "b", "", policy.Spec{})
	var first SignIn
	for i := 0; i < MaxSignIns; i++ {
		for _, k := range []Key{a, b} {
			s, ended, err := q.CreateSignIn(DefaultTeam, "cockpit", byRef(k.ID), fmt.Sprintf("h-%s-%d", k.Name, i), nil, now.Add(time.Duration(i)*time.Minute))
			if err != nil || ended != nil {
				t.Fatalf("sign-in %d of %s: ended %+v, err %v", i, k.Name, ended, err)
			}
			if i == 0 && k.ID == a.ID {
				first = s
			}
		}
	}
	_, ended, err := q.CreateSignIn(DefaultTeam, "cockpit", byRef(a.ID), "h-a-more", nil, now.Add(time.Hour))
	if err != nil || ended == nil || ended.ID != first.ID || ended.Why != SignInLimit {
		t.Fatalf("a's eleventh sign-in ended %+v, err %v; want a's first", ended, err)
	}
	for k, want := range map[string]int{a.ID: MaxSignIns, b.ID: MaxSignIns} {
		if ss, err := q.SignIns(DefaultTeam, k, nil); err != nil || len(ss) != want {
			t.Errorf("%s holds %d sign-ins (%v), want %d", k, len(ss), err, want)
		}
	}
	for i := 3; i < MaxKeys; i++ { // the root, a and b are three
		if _, err := q.CreateKey(DefaultTeam, "tool", policy.Spec{}, nil, fmt.Sprintf("h-tool-%d", i), now); err != nil {
			t.Fatalf("key %d: %v", i, err)
		}
	}
	if _, err := q.CreateKey(DefaultTeam, "tool", policy.Spec{}, nil, "h-tool-more", now); !errors.Is(err, ErrTooManyKeys) {
		t.Fatalf("one key past MaxKeys: %v, want ErrTooManyKeys", err)
	}
	if _, _, err := q.CreateSignIn(DefaultTeam, "cockpit", nil, "h-open", nil, now); err != nil {
		t.Errorf("a sign-in with MaxKeys keys: %v", err)
	}
}

// A sign-in used in the minute the others were made is not the one used
// longest ago: its use is kept to the minute, and so is their making. An
// eleventh sign-in ends one never used, not the one in use. (The case of
// StaysUp/agentbus#707, as #708 tests it for the sign-in keys before 0.7.7.)
func TestASignInLimitKeepsOneUsedInTheMinuteOthersWereMade(t *testing.T) {
	q := keysQueue(t)
	minute := time.Unix(1_800_000_000, 0) // on a minute
	var made []SignIn
	for i := 0; i < MaxSignIns; i++ {
		made = append(made, signInOf(t, q, nil, fmt.Sprintf("hash-%d", i), minute.Add(time.Duration(10+i)*time.Second)))
	}
	if err := q.SignInUsed(made[0].ID, minute.Add(40*time.Second)); err != nil {
		t.Fatal(err)
	}
	_, ended, err := q.CreateSignIn(DefaultTeam, "cockpit", nil, "hash-more", nil, minute.Add(50*time.Second))
	if err != nil || ended == nil {
		t.Fatalf("one sign-in past the bound ended %+v, err %v", ended, err)
	}
	if ended.ID != made[1].ID {
		t.Fatalf("the eleventh sign-in ended %s; want %s, the first of the nine never used, not %s, the one in use", ended.ID, made[1].ID, made[0].ID)
	}
	if _, _, err := q.SignInByHash("hash-0"); err != nil {
		t.Errorf("the sign-in in use ended: %v", err)
	}
}

// A sign-in's making counts as its first use: one made just now and not used
// yet stays, and the one used longest ago, in an earlier minute, goes.
func TestASignInLimitKeepsOneJustMade(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	var made []SignIn
	for i := 0; i < MaxSignIns-1; i++ {
		s := signInOf(t, q, nil, fmt.Sprintf("hash-%d", i), now.Add(-time.Hour+time.Duration(i)*time.Second))
		if err := q.SignInUsed(s.ID, now.Add(-30*time.Minute+time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
		made = append(made, s)
	}
	fresh := signInOf(t, q, nil, "hash-fresh", now.Add(5*time.Second))
	_, ended, err := q.CreateSignIn(DefaultTeam, "cockpit", nil, "hash-more", nil, now.Add(20*time.Second))
	if err != nil || ended == nil {
		t.Fatalf("one sign-in past the bound ended %+v, err %v", ended, err)
	}
	if ended.ID != made[0].ID {
		t.Fatalf("the eleventh sign-in ended %s; want %s, used longest ago, and never %s, made just now", ended.ID, made[0].ID, fresh.ID)
	}
}

// Who may list or end a key's sign-ins is who may end the key: the key itself
// or one above it, and a turn as its agent's key. A sign-in also ends itself. A
// key beside it, one below it, and an agent's turn whose key is below it may
// not; an agent's turn whose key is above it may.
func TestWhoMayEndASignIn(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	root := testRoot(t, q)
	person := madeKey(t, q, "person", root.ID, policy.Spec{})
	beside := madeKey(t, q, "beside", root.ID, policy.Spec{})
	below := madeKey(t, q, "below", person.ID, policy.Spec{})
	turnOf := func(agent, maker string) string {
		t.Helper()
		if _, err := q.AddAgent(agent, json.RawMessage(`{"id":"`+agent+`"}`), policy.Spec{}, agentrow.Change{Asker: byRef(maker), Keys: []string{agent}}); err != nil {
			t.Fatal(err)
		}
		j, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: ids.AgentID(agent), AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{})
		if err != nil {
			t.Fatal(err)
		}
		return j.Turn
	}
	lowTurn := turnOf("a_low", person.ID) // its key is below the person's
	highTurn := turnOf("a_high", root.ID) // its key is beside the person's
	n := 0
	fresh := func() SignIn {
		n++
		return signInOf(t, q, byRef(person.ID), fmt.Sprintf("h-%d", n), now)
	}
	for who, by := range map[string]*By{"a key beside": byRef(beside.ID), "a key below": byRef(below.ID), "an agent's turn below": byRef(lowTurn), "an agent's turn beside": byRef(highTurn)} {
		s := fresh()
		if _, err := q.EndSignIn(DefaultTeam, person.ID, s.ID, by, nil); !errors.Is(err, ErrNotAbove) {
			t.Errorf("%s ends the person's sign-in: %v, want ErrNotAbove", who, err)
		}
		if _, err := q.SignIns(DefaultTeam, person.ID, by); !errors.Is(err, ErrNotAbove) {
			t.Errorf("%s lists the person's sign-ins: %v, want ErrNotAbove", who, err)
		}
		if _, _, err := q.SignInByHash(fmt.Sprintf("h-%d", n)); err != nil {
			t.Errorf("after %s tried: %v, want the sign-in to work", who, err)
		}
	}
	other := fresh()
	for who, by := range map[string]*By{"itself": nil, "the key": byRef(person.ID), "the root": byRef(root.ID), "another sign-in of the key": through(other)} {
		s := fresh()
		if who == "itself" {
			by = through(s)
		}
		if _, err := q.SignIns(DefaultTeam, person.ID, by); err != nil {
			t.Errorf("%s lists the sign-ins: %v", who, err)
		}
		if _, err := q.EndSignIn(DefaultTeam, person.ID, s.ID, by, nil); err != nil {
			t.Errorf("%s ends the sign-in: %v", who, err)
		}
	}
	// An agent whose key is above the person's: the root's own agent key is
	// below the root, so make the person below that agent's key.
	upper := turnOf("a_upper", root.ID)
	upperKey, err := keyOfTurn(q.rd, DefaultTeam, upper)
	if err != nil {
		t.Fatal(err)
	}
	under := madeKey(t, q, "under the agent", upperKey, policy.Spec{})
	s := signInOf(t, q, byRef(under.ID), "h-under", now)
	if _, err := q.EndSignIn(DefaultTeam, under.ID, s.ID, byRef(upper), nil); err != nil {
		t.Errorf("an agent's turn whose key is above ends the sign-in: %v", err)
	}
	// A sign-in of one key names no sign-in of another.
	t2 := fresh()
	if _, err := q.EndSignIn(DefaultTeam, beside.ID, t2.ID, byRef(root.ID), nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("a sign-in asked of another key: %v, want ErrNotFound", err)
	}
}
