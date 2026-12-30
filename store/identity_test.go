package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
)

// A turn the person asked with an API key names the key on every event, and
// so does a retry of it: the retry repeats the person's message, asked with
// that key (found in review, 2026-12-09).
func TestRetryKeepsThePersonsKey(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	for _, kind := range []event.Kind{event.RunStarted, event.TurnStarted} {
		mustAppend(t, s, event.Event{ID: string(kind) + "p", Kind: kind, Session: "s", Turn: "p", AgentID: "a_w",
			KeyID: "key_0123456789abcdef", KeyName: "deploy script"})
		mustAppend(t, s, event.Event{ID: string(kind) + "r", Kind: kind, Session: "s", Turn: "r", AgentID: "a_w",
			Origin: &event.Origin{Kind: event.OriginRetry, Session: "s", Turn: "p"}})
	}
	want := &event.Caller{Kind: event.CallerPerson, ID: ids.CallerID(s.Owner()), KeyID: "key_0123456789abcdef", KeyName: "deploy script"}
	for _, turn := range []string{"p", "r"} {
		out := mustAppend(t, s, event.Event{ID: "done" + turn, Kind: event.TurnCompleted, Session: "s", Turn: turn})
		if !reflect.DeepEqual(out.From, want) {
			t.Errorf("turn %s: from %+v, want %+v", turn, out.From, want)
		}
	}
}

func TestTurnIdentityOnEveryEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s := open(t, path)
	person := &event.Caller{Kind: event.CallerPerson, ID: ids.CallerID(s.Owner())}
	owner := &event.Owner{Kind: event.OwnerPerson, ID: ids.OwnerID(s.Owner())}
	start := func(turn, agent string, origin *event.Origin) {
		t.Helper()
		for _, kind := range []event.Kind{event.RunStarted, event.TurnStarted} {
			mustAppend(t, s, event.Event{ID: string(kind) + turn, Kind: kind,
				Session: "s", Turn: turn, AgentID: ids.AgentID(agent), Origin: origin})
		}
	}
	start("person", "a_person", nil)
	start("asked", "a_worker", &event.Origin{Kind: event.OriginAsked, Session: "s", Turn: "person"})
	start("review", "a_reviewer", &event.Origin{Kind: event.OriginAsked, Session: "s", Turn: "asked"})
	start("retry", "a_worker", &event.Origin{Kind: event.OriginRetry, Session: "s", Turn: "asked"})
	start("result", "a_person", &event.Origin{Kind: event.OriginResult, Session: "s", Turn: "review"})
	start("harness", "", nil)
	// A restart must not need a live turn's state to identify later events.
	s.Close()
	s = open(t, path)
	for _, c := range []struct {
		turn, agent string
		from        *event.Caller
	}{
		{"person", "a_person", person},
		{"asked", "a_worker", &event.Caller{Kind: event.CallerAgent, ID: "a_person", Turn: "person"}},
		{"review", "a_reviewer", &event.Caller{Kind: event.CallerAgent, ID: "a_worker", Turn: "asked"}},
		{"retry", "a_worker", &event.Caller{Kind: event.CallerAgent, ID: "a_person", Turn: "person"}},
		{"result", "a_person", &event.Caller{Kind: event.CallerAgent, ID: "a_reviewer", Turn: "review"}},
		{"harness", "", person},
	} {
		t.Run(c.turn, func(t *testing.T) {
			for _, kind := range []event.Kind{event.ModelRequested, event.ModelResponded, event.ToolRequested,
				event.ToolCompleted, event.ContextAdded, event.TurnCompleted, event.TurnChanged,
				event.RunEnded, event.TurnEnded} {
				e := event.Event{ID: string(kind) + c.turn, Kind: kind, Session: "s", Turn: c.turn,
					From: &event.Caller{Kind: event.CallerPerson, ID: "sender"}, To: "sender", For: &event.Owner{ID: "sender"}}
				if kind == event.TurnEnded {
					e.Session = ""
				}
				out := mustAppend(t, s, e)
				if !reflect.DeepEqual(out.From, c.from) || out.To != ids.AgentID(c.agent) || !reflect.DeepEqual(out.For, owner) {
					t.Fatalf("%s: from=%+v to=%s for=%+v", kind, out.From, out.To, out.For)
				}
			}
		})
	}
	probe := mustAppend(t, s, event.Event{ID: "probe", Kind: event.ModelRequested, Session: "s", Run: "asked", Probe: true})
	if probe.From == nil || probe.From.ID != "a_person" || probe.To != "a_worker" || !reflect.DeepEqual(probe.For, owner) {
		t.Fatalf("probe: %+v", probe)
	}
	// A batch's next event sees the first event in the same transaction.
	_, err := s.AppendOnceAll([]event.Event{
		{ID: "batch-start", Kind: event.TurnStarted, Session: "s2", Turn: "batch", AgentID: "a_batch"},
		{ID: "batch-end", Kind: event.RunEnded, Session: "s2", Turn: "batch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	records, err := s.After(s.Last()-1, Filter{}, 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("batch: %v %v", records, err)
	}
	var out event.Event
	if err := json.Unmarshal(records[0].Data, &out); err != nil || out.To != "a_batch" || !reflect.DeepEqual(out.From, person) {
		t.Fatalf("batch identity: %+v %v", out, err)
	}
}

func TestIdentityWithoutATurnAndBeforeStart(t *testing.T) {
	s := newStore(t)
	for _, kind := range []event.Kind{event.SettingsChanged, event.RunnerEnrolled, event.RunnerGone} {
		e := mustAppend(t, s, event.Event{ID: string(kind), Kind: kind})
		if e.From != nil || e.To != "" || e.For == nil || e.For.ID != ids.OwnerID(s.Owner()) {
			t.Fatalf("%s: from=%+v to=%s for=%+v", kind, e.From, e.To, e.For)
		}
	}
	e := mustAppend(t, s, event.Event{ID: "refused", Kind: event.TurnEnded, Turn: "not-started", AgentID: "a_refused"})
	if e.From == nil || e.From.Kind != event.CallerPerson || e.To != "a_refused" || e.For == nil {
		t.Fatalf("before start: %+v", e)
	}
	// Origin can identify the caller of a session creation with no turn.
	mustAppend(t, s, event.Event{ID: "start", Kind: event.TurnStarted, Turn: "caller", AgentID: "a_caller"})
	e = mustAppend(t, s, event.Event{ID: "created", Kind: event.SessionCreated,
		Origin: &event.Origin{Kind: event.OriginAsked, Turn: "caller"}})
	if e.From == nil || e.From.ID != "a_caller" || e.From.Turn != "caller" || e.To != "" {
		t.Fatalf("without turn: %+v", e)
	}
}

func TestOldStoredEventIdentityStaysEmpty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	s := open(t, path)
	// Write the pre-0.6.14 shape directly, as an older binary did.
	_, err := s.w.Exec(`INSERT INTO events(seq, session, turn, kind, time, client, data)
		VALUES(1, 's', 't', 'turn.started', 0, '', ?)`,
		`{"id":"old","kind":"turn.started","session":"s","turn":"t","agent_id":"a_old","owner":"own_old"}`)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open(t, path)
	records, err := s.After(0, Filter{}, 10)
	if err != nil || len(records) != 1 {
		t.Fatalf("old event: %v %v", records, err)
	}
	var e event.Event
	if err := json.Unmarshal(records[0].Data, &e); err != nil {
		t.Fatal(err)
	}
	if e.From != nil || e.To != "" || e.For != nil || e.Owner != "own_old" || e.AgentID != "a_old" {
		t.Fatalf("old event changed: %+v", e)
	}
}

func TestIdentityUsesTheOriginsSession(t *testing.T) {
	s := newStore(t)
	for _, session := range []string{"one", "two"} {
		mustAppend(t, s, event.Event{ID: "start-" + session, Kind: event.TurnStarted, Session: session, Turn: "same-hash", AgentID: ids.AgentID("a_" + session)})
	}
	out := mustAppend(t, s, event.Event{ID: "asked", Kind: event.TurnStarted, Session: "three", Turn: "asked", AgentID: "a_three",
		Origin: &event.Origin{Kind: event.OriginAsked, Session: "two", Turn: "same-hash"}})
	if out.From == nil || out.From.ID != "a_two" || out.To != "a_three" {
		t.Fatalf("origin session: from=%+v to=%s", out.From, out.To)
	}
	out = mustAppend(t, s, event.Event{ID: "later", Kind: event.RunEnded, Session: "two", Turn: "same-hash"})
	if out.To != "a_two" {
		t.Fatalf("turn session: to=%s", out.To)
	}
}

func TestIdentityOfCallerThatNeverStarted(t *testing.T) {
	s := newStore(t)
	mustAppend(t, s, event.Event{ID: "parent-start", Kind: event.TurnStarted,
		Session: "parent-session", Turn: "parent", AgentID: "a_parent"})
	mustAppend(t, s, event.Event{ID: "refused-end", Kind: event.TurnEnded, Turn: "refused",
		AgentID: "a_refused", Origin: &event.Origin{Kind: event.OriginAsked, Session: "parent-session", Turn: "parent"}})
	for _, c := range []struct {
		kind  string
		agent string
		turn  ids.TurnID
	}{
		{event.OriginResult, "a_refused", "refused"},
		{event.OriginAsked, "a_refused", "refused"},
		{event.OriginRetry, "a_parent", "parent"},
	} {
		t.Run(string(c.kind), func(t *testing.T) {
			e := mustAppend(t, s, event.Event{ID: string(c.kind), Kind: event.TurnStarted,
				Session: "delivery-session", Turn: string(c.kind), AgentID: "a_recipient",
				Origin: &event.Origin{Kind: c.kind, Session: "refused-session", Turn: "refused"}})
			if e.From == nil || e.From.Kind != event.CallerAgent || e.From.ID != ids.CallerID(c.agent) ||
				e.From.Turn != c.turn || e.To != "a_recipient" {
				t.Fatalf("caller without start: from=%+v to=%s", e.From, e.To)
			}
		})
	}
}

// Every event of a turn names the cockpit sign-in its start names, beside the key: a
// call control's relay stored too, which knows of neither, and none keeps a sender's own.
func TestATurnsEventsNameItsSignIn(t *testing.T) {
	s := open(t, filepath.Join(t.TempDir(), "events.db"))
	mustAppend(t, s, event.Event{ID: "started", Kind: event.TurnStarted, Session: "s", Turn: "t", AgentID: "a_w",
		KeyID: "key_0123456789abcdef", KeyName: "held", SignIn: &event.SignInRef{ID: "si_0123456789abcdef"}})
	for id, own := range map[string]*event.SignInRef{"relayed": nil, "claimed": {ID: "si_ffffffffffffffff"}} {
		out := mustAppend(t, s, event.Event{ID: id, Kind: event.TurnCompleted, Session: "s", Turn: "t", SignIn: own})
		if out.SignIn == nil || out.SignIn.ID != "si_0123456789abcdef" {
			t.Errorf("%s: sign-in %+v, want the turn's", id, out.SignIn)
		}
	}
}
