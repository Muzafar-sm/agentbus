package queue

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// openingFor is an Opening whose Record notes that it ran, with the opener's
// on over session.
func openingFor(session string, ran *bool) Opening {
	return Opening{
		Ons: []WatchOnRequest{{Event: OnTurnCompleted, Filter: OnFilter{Session: session}, To: "s_opener", Report: OnReportDone,
			Key: "session/" + session, Maker: Maker{Session: "s_opener", Turn: "t_opener"}}},
		Record: func() error { *ran = true; return nil },
	}
}

// onsOver counts the ons over session.
func onsOver(t *testing.T, q *Queue, session string) int {
	t.Helper()
	ons, err := q.ListOns(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, o := range ons {
		if o.Filter.Session == session {
			n++
		}
	}
	return n
}

// A turn that opens its session writes its ons and its Record in its job's
// own write, after every refusal: a refused one writes neither, and leaves
// its key unused; one that is made writes both, once, and its session is
// AgentBus's own (Made) though the record held none before.
func TestCreateOpeningTurnWritesOnlyWhenMade(t *testing.T) {
	q, c := open(t)
	refused := func(name, key string, spec Spec, links Links, want func(error) bool) {
		t.Helper()
		ran := false
		_, created, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: key, Sent: "sent-1"}, spec, links, openingFor(string(spec.Session), &ran))
		if !want(err) || created {
			t.Fatalf("%s: created %v, %v", name, created, err)
		}
		if ran || onsOver(t, q, string(spec.Session)) != 0 {
			t.Fatalf("%s: a refused turn wrote its session (%v) or an on", name, ran)
		}
		if key != "" {
			if used, err := q.HasKey(DefaultTeam, key); err != nil || used {
				t.Fatalf("%s: the key is used: %v %v", name, used, err)
			}
		}
	}

	// A workspace whose copy's machine was removed.
	r, err := q.RegisterRunner(DefaultTeam, "studio mac", nil, HashToken(NewID("tok_")), &Capabilities{Wall: testWall(), Machine: conA})
	if err != nil {
		t.Fatal(err)
	}
	first := makeJob(t, q, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA})
	j, a, ok, err := q.Take(r.ID, lease, LaneInteractive)
	if err != nil || !ok || j.ID != first.ID {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := q.Start(r.ID, a.ID, 1, lease); err != nil {
		t.Fatal(err)
	}
	if _, err := q.End(r.ID, a.ID, 1, Finish{Status: Finished, Session: j.Session, Workspace: ranIn(j)}); err != nil {
		t.Fatal(err)
	}
	c.add(2 * RunnerFresh)
	if err := q.RemoveRunner(DefaultTeam, r.MachineID()); err != nil {
		t.Fatal(err)
	}
	refused("removed runner", "k-removed", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", FolderRef: refX, Machine: conA, Session: ids.SessionID(first.Session), Prompt: "hi"}, Links{},
		func(err error) bool { var re *RunnerRemovedError; return errors.As(err, &re) })

	// A key that already made another turn.
	if _, _, err := q.Create(DefaultTeam, KindTurn, "taken", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "first"}, Links{}); err != nil {
		t.Fatal(err)
	}
	ran := false
	if _, _, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "taken", Sent: "sent-1"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_key", Prompt: "other"}, Links{}, openingFor("s_key", &ran)); !errors.Is(err, ErrKeyConflict) || ran || onsOver(t, q, "s_key") != 0 {
		t.Fatalf("a key taken: %v, wrote %v", err, ran)
	}

	// A revoked key above the request.
	k, err := q.CreateKey(DefaultTeam, "gone", policy.Root(), nil, HashToken(NewID("tok_")), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	refused("revoked key", "k-revoked", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_revoked", Prompt: "hi"}, Links{KeyID: k.ID, KeyName: k.Name},
		func(err error) bool { return errors.Is(err, ErrTreeRevoked) })

	// One that is made writes both, once; a retry of its key writes nothing.
	ran = false
	made, created, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k-made", Sent: "sent-1"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_made", Prompt: "hi"}, Links{}, openingFor("s_made", &ran))
	if err != nil || !created || !ran || onsOver(t, q, "s_made") != 1 || !made.Spec.Made || made.Session != "s_made" {
		t.Fatalf("made: %v %v ran %v ons %d made %v", created, err, ran, onsOver(t, q, "s_made"), made.Spec.Made)
	}
	ran = false
	again, created, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k-made", Sent: "sent-1"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_made", Prompt: "hi"}, Links{}, openingFor("s_made", &ran))
	if err != nil || created || again.ID != made.ID || ran || onsOver(t, q, "s_made") != 1 {
		t.Fatalf("a retry: %v %v ran %v", created, err, ran)
	}

	// A Record that fails makes nothing: no job, no on, the key unused.
	failing := Opening{Ons: openingFor("s_fail", new(bool)).Ons, Record: func() error { return errors.New("record down") }}
	if _, _, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k-fail", Sent: "sent-1"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_fail", Prompt: "hi"}, Links{}, failing); err == nil {
		t.Fatal("a failing Record made its turn")
	}
	if used, _ := q.HasKey(DefaultTeam, "k-fail"); used || onsOver(t, q, "s_fail") != 0 {
		t.Fatalf("a failing Record left its key used (%v) or its on", used)
	}

	// A full queue, last: nothing else is made after it.
	for i := 0; ; i++ {
		_, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "fill"}, Links{})
		if errors.Is(err, ErrFull) {
			break
		}
		if err != nil || i > MaxQueued {
			t.Fatalf("filling the queue: %v after %d", err, i)
		}
	}
	refused("full queue", "k-full", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_full", Prompt: "hi"}, Links{},
		func(err error) bool { return errors.Is(err, ErrFull) })
}

// TurnOfKey is the one key lookup on a request named by what it sent: a key
// that made nothing is a miss, the same fingerprint is the key's turn, and
// another is ErrKeyConflict. The fingerprint is never stored but in the
// job's hash: not in its spec, nor its links.
func TestTurnOfKey(t *testing.T) {
	q, _ := open(t)
	if _, found, err := q.TurnOfKey(DefaultTeam, Asked{Key: "k", Sent: "sent-a"}); err != nil || found {
		t.Fatalf("a key that made nothing: found %v, %v", found, err)
	}
	ran := false
	made, created, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k", Sent: "sent-a"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_k", Prompt: "hi"}, Links{}, openingFor("s_k", &ran))
	if err != nil || !created {
		t.Fatalf("made: %v %v", created, err)
	}
	hit, found, err := q.TurnOfKey(DefaultTeam, Asked{Key: "k", Sent: "sent-a"})
	if err != nil || !found || hit.ID != made.ID || hit.Turn != made.Turn {
		t.Fatalf("the same fingerprint: %+v found %v, %v; want job %s", hit, found, err, made.ID)
	}
	if _, found, err := q.TurnOfKey(DefaultTeam, Asked{Key: "k", Sent: "sent-b"}); !errors.Is(err, ErrKeyConflict) || found {
		t.Fatalf("another fingerprint: found %v, %v; want ErrKeyConflict", found, err)
	}
	// The same fingerprint through the write is the key's turn too; another
	// is refused there as well, and the spec control filled in plays no part.
	if again, created, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k", Sent: "sent-a"}, Spec{Harness: "codex", AgentID: "codex", AgentBox: "asker", Folder: "/y", Session: "s_other", Prompt: "else"}, Links{}, openingFor("s_other", new(bool))); err != nil || created || again.ID != made.ID {
		t.Fatalf("the same fingerprint, other spec: %v %v", created, err)
	}
	if _, _, err := q.CreateOpeningTurn(DefaultTeam, Asked{Key: "k", Sent: "sent-b"}, Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_k", Prompt: "hi"}, Links{}, openingFor("s_k", new(bool))); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("another fingerprint through the write: %v, want ErrKeyConflict", err)
	}
	var spec, links string
	if err := q.db.QueryRow(`SELECT spec, links FROM jobs WHERE id = ?`, made.ID).Scan(&spec, &links); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(spec, "sent-a") || strings.Contains(links, "sent-a") {
		t.Fatalf("the fingerprint is stored: spec %s links %s", spec, links)
	}
}

// A key is kept as its caller sent it, and indexed in its caller's scope:
// the same key in two scopes is two keys, each job shows the key as sent,
// and the scope is in no reader's view of the job.
func TestAskedKeyIsKeptAsSentInItsScope(t *testing.T) {
	q, _ := open(t)
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_x", Prompt: "hi"}
	person := Asked{Key: "k", Sent: "sent-a"}
	token := Asked{Key: "k", Scope: "session/s_a", Sent: "sent-a"}
	a, created, err := q.CreateAskedTurn(DefaultTeam, person, spec, Links{})
	if err != nil || !created {
		t.Fatalf("the person's: %v %v", created, err)
	}
	b, created, err := q.CreateAskedTurn(DefaultTeam, token, spec, Links{})
	if err != nil || !created || b.ID == a.ID {
		t.Fatalf("the token's, with the same key: %v %v, want a job of its own", created, err)
	}
	for _, j := range []Job{a, b} {
		if j.IdempotencyKey != "k" {
			t.Errorf("job %s shows key %q, want k as sent", j.ID, j.IdempotencyKey)
		}
	}
	for _, c := range []struct {
		k    Asked
		want string
	}{{person, a.ID}, {token, b.ID}} {
		hit, found, err := q.TurnOfKey(DefaultTeam, c.k)
		if err != nil || !found || hit.ID != c.want {
			t.Errorf("TurnOfKey %+v: %s %v %v, want %s", c.k, hit.ID, found, err, c.want)
		}
		if has, err := q.HasAskedKey(DefaultTeam, c.k); err != nil || !has {
			t.Errorf("HasAskedKey %+v: %v %v", c.k, has, err)
		}
	}
	if _, found, _ := q.TurnOfKey(DefaultTeam, Asked{Key: "k", Scope: "session/s_b", Sent: "sent-a"}); found {
		t.Error("a third scope found another's job")
	}
}

// A job a key made before requests were named by what they sent was hashed
// from its spec, so the same key from the same caller, sent now, is another
// request: ErrKeyConflict, never a second job. No migration matches it.
func TestAskedKeyOfAJobMadeBeforeFingerprintsConflicts(t *testing.T) {
	q, _ := open(t)
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Session: "s_x", Prompt: "hi"}
	if _, created, err := q.CreateTurnLinked(DefaultTeam, "k", spec, Links{}, nil); err != nil || !created {
		t.Fatalf("the earlier job: %v %v", created, err)
	}
	k := Asked{Key: "k", Sent: "sent-a"}
	if _, found, err := q.TurnOfKey(DefaultTeam, k); !errors.Is(err, ErrKeyConflict) || found {
		t.Fatalf("TurnOfKey: found %v, %v; want ErrKeyConflict", found, err)
	}
	if _, _, err := q.CreateAskedTurn(DefaultTeam, k, spec, Links{}); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("the write: %v, want ErrKeyConflict", err)
	}
}
