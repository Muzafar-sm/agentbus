package jobs

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// The key and the policy on every turn, carried down the tree (his ruling,
// 2026-12-10, 0.6.16 recording). A person's turn asked with a key asks an
// agent, which asks a second; a result comes back to the person's session;
// that turn's vendor is away, so it is retried. All five turns name the
// person's key, and each its own policy. Before, only the person's own
// turn named the key (0 of 1,451 calls on asked or delivered turns did).
func TestKeyCarriedDownTheTreeEachWithItsPolicy(t *testing.T) {
	e := newRetryEnv(t)
	k, err := e.q.CreateKey(queue.DefaultTeam, "deploy", policy.Root(), nil, "h-deploy", e.now())
	if err != nil {
		t.Fatal(err)
	}
	mk := func(spec queue.Spec, l queue.Links) queue.Job {
		t.Helper()
		j, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", spec, l)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	person := mk(queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "plan it"}, queue.Links{KeyID: k.ID, KeyName: k.Name})
	person = e.run(t, queue.Finish{Status: queue.Finished}, nil)
	chain := func(by queue.Job, depth int) *queue.Chain {
		return &queue.Chain{Root: person.Session, Depth: depth, By: by.Turn, BySession: by.Session}
	}
	// Asked work: an agent, then another it asks.
	builder := mk(queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "build it"}, queue.Links{Chain: chain(person, 1)})
	checker := mk(queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "check it"}, queue.Links{Chain: chain(builder, 2)})
	// The checker's result, delivered back to the person's session, as an on
	// the person's turn registered delivers it.
	result := mk(queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "the result", Session: ids.SessionID(person.Session)},
		queue.Links{ResultOf: &queue.ResultOf{Job: checker.ID, Kind: queue.KindTurn, Turn: checker.Turn}, Chain: chain(person, 1), MadeBy: person.Turn})
	result = e.run(t, agentFailed, func(j queue.Job) {
		e.call(t, j, 1, 502, gateway.Unreached)
	})
	if result.Reason != queue.ReasonContinued {
		t.Fatalf("the result's turn ended %s (%s), want continued", result.State, result.Reason)
	}
	next := e.queued(t, result.Session)
	if len(next) != 1 {
		t.Fatalf("%d turns queued after the retry, want 1", len(next))
	}
	retry := next[0]
	want := map[string]struct {
		j      queue.Job
		policy string
	}{
		"the person's turn": {person, "direct"},
		"the builder":       {builder, "direct"},
		"the checker":       {checker, "direct"},
		"the result":        {result, "direct"},
		"the retry":         {retry, "direct"},
	}
	for name, w := range want {
		j, err := e.q.Get(queue.DefaultTeam, w.j.ID)
		if err != nil {
			t.Fatal(err)
		}
		if j.Links.KeyID != k.ID || j.Links.KeyName != "deploy" {
			t.Errorf("%s names key %q %q, want %s deploy", name, j.Links.KeyID, j.Links.KeyName, k.ID)
		}
		// The second key: the one its own agent acts with.
		if j.Spec.AgentKey == "" || j.Spec.AgentKey == k.ID {
			t.Errorf("%s acts with key %q, want its agent's own", name, j.Spec.AgentKey)
		}
		if got := modeOf(j); got != w.policy {
			t.Errorf("%s has policy %q, want %q", name, got, w.policy)
		}
	}
	// Control's own turn.ended names them too.
	for name, j := range map[string]queue.Job{"the person's turn": person, "the result": result} {
		ev, ok, err := e.st.EventByID("", j.Turn, endedID(j.ID))
		if err != nil || !ok {
			t.Fatalf("%s's turn.ended: %v %v", name, ok, err)
		}
		if ev.KeyID != k.ID || ev.KeyName != "deploy" || ev.AgentKeyID != j.Spec.AgentKey || ev.Policy != "direct" {
			t.Errorf("%s's turn.ended: key %q %q agent key %q policy %q", name, ev.KeyID, ev.KeyName, ev.AgentKeyID, ev.Policy)
		}
	}
	// The key does not change what a request matches: the same idempotency
	// key, sent again with the same body, finds the same job.
	again := queue.Links{Chain: chain(person, 1)}
	first, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "idem-1", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "once"}, again)
	if err != nil {
		t.Fatal(err)
	}
	second, created, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "idem-1", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "once"}, again)
	if err != nil || created || second.ID != first.ID {
		t.Fatalf("the same request again: %s created %v %v, want %s", second.ID, created, err, first.ID)
	}
}

// A runner never names a turn's key or policy: control binds both from the
// job to every event the runner sends (jobs/record.go), and the store gives
// them from the turn's start to an event control's relay stored, which
// names none. A runner's own values are overwritten, on a turn asked with a
// key and on one asked with none.
func TestRunnerCannotNameAKeyOrPolicy(t *testing.T) {
	e := newOutcomeEnv(t)
	k, err := e.q.CreateKey(queue.DefaultTeam, "deploy", policy.Root(), nil, "h-deploy", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name  string
		links queue.Links
		key   string
	}{
		{"asked with a key", queue.Links{KeyID: k.ID, KeyName: k.Name}, k.ID},
		{"asked with none", queue.Links{}, ""},
	} {
		if _, _, err := e.q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Prompt: "x"}, c.links); err != nil {
			t.Fatal(err)
		}
		j, base := e.take(t, queue.KindTurn)
		var batch []json.RawMessage
		for _, ev := range []event.Event{
			{ID: "e-start-" + j.Turn, Kind: event.TurnStarted, Session: j.Session, Turn: j.Turn},
			{ID: "e-call-" + j.Turn, Kind: event.ToolRequested, Session: j.Session, Turn: j.Turn},
		} {
			ev.KeyID, ev.KeyName, ev.AgentKeyID, ev.Policy = "key_00000000000000ff", "forged", "key_00000000000000fe", "direct"
			b, _ := json.Marshal(ev)
			batch = append(batch, b)
		}
		if code := send(t, e.srv, e.tok, "POST", base+"/record", RecordBatch{Number: 1, Events: batch}, nil); code != 200 {
			t.Fatalf("%s: the runner's batch: %d", c.name, code)
		}
		// A call control's relay kept: it names no key and no policy of its own.
		if _, err := e.st.AppendOnce(event.Event{ID: "e-relay-" + j.Turn, Kind: event.ModelResponded, Session: j.Session, Turn: j.Turn, Exchange: "x-" + j.Turn}); err != nil {
			t.Fatal(err)
		}
		recs, err := e.st.After(0, store.Filter{Turn: j.Turn}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) < 3 {
			t.Fatalf("%s: %d events stored", c.name, len(recs))
		}
		for _, r := range recs {
			var ev event.Event
			if err := json.Unmarshal(r.Data, &ev); err != nil {
				t.Fatal(err)
			}
			if ev.KeyID != c.key || ev.AgentKeyID == "" || ev.AgentKeyID != j.Spec.AgentKey || ev.Policy != "direct" {
				t.Errorf("%s: %s names keys %q and %q, policy %q, want %q, the agent's %q and direct", c.name, ev.Kind, ev.KeyID, ev.AgentKeyID, ev.Policy, c.key, j.Spec.AgentKey)
			}
		}
	}
}
