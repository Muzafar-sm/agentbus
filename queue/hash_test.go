package queue

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/staysup/agentbus/policy"
)

// A turn's idempotency key is held to what was asked, never to which of the
// person's API keys asked: the key is who (Links.KeyID, hashLinks).
func TestIdempotencyHashLeavesOutTheAPIKey(t *testing.T) {
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}
	for _, c := range []struct {
		name     string
		firstKey string // "" for a turn made with no key
	}{
		{"a turn made with no key", ""},
		{"a retry sent with another of the person's keys", "laptop"},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, _ := open(t)
			var firstLinks Links
			if c.firstKey != "" {
				firstLinks = keyLinks(t, q, c.firstKey)
			}
			first, created, err := q.CreateTurnLinked(DefaultTeam, "k1", spec, firstLinks, nil)
			if err != nil || !created {
				t.Fatalf("first: created %v, %v", created, err)
			}
			retried(t, q, first, spec, keyLinks(t, q, "deploy script"))
		})
	}
}

// Requests that differ only in which of the person's API keys sent them are
// one request: their jobs store the same hash. This reads the stored hash
// itself.
func TestIdempotencyHashIsTheSameForEveryKey(t *testing.T) {
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}
	q, _ := open(t)
	hashes := map[string]string{}
	for _, c := range []struct {
		idem  string
		links Links
	}{
		{"k-none", Links{}},
		{"k-laptop", keyLinks(t, q, "laptop")},
		{"k-script", keyLinks(t, q, "deploy script")},
	} {
		j, created, err := q.CreateTurnLinked(DefaultTeam, c.idem, spec, c.links, nil)
		if err != nil || !created {
			t.Fatalf("%s: created %v, %v", c.idem, created, err)
		}
		var h string
		if err := q.db.QueryRow(`SELECT request_hash FROM jobs WHERE id = ?`, j.ID).Scan(&h); err != nil {
			t.Fatal(err)
		}
		hashes[c.idem] = h
	}
	if hashes["k-none"] != hashes["k-laptop"] || hashes["k-laptop"] != hashes["k-script"] {
		t.Fatalf("the same request sent with no key, laptop and deploy script hashes to %v; want one hash", hashes)
	}
}

// Leaving the API key out of the hash leaves who asked in it otherwise: the
// asking tree. An agent's turn token never finds a person's turn by its
// idempotency key.
func TestIdempotencyKeyOfAPersonsTurnIsNoAgents(t *testing.T) {
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}
	q, _ := open(t)
	first, created, err := q.CreateTurnLinked(DefaultTeam, "k1", spec, keyLinks(t, q, "laptop"), nil)
	if err != nil || !created {
		t.Fatalf("first: created %v, %v", created, err)
	}
	agent := Links{Chain: &Chain{Root: first.Session, Depth: 1, By: first.Turn, BySession: first.Session}}
	if _, _, err := q.CreateTurnLinked(DefaultTeam, "k1", spec, agent, nil); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("an agent's request under the person's idempotency key: %v, want ErrKeyConflict", err)
	}
}

// Work an agent asked for carries the person's API key in its links
// (keyof.go), but its hash names the asking tree: a person's request under
// the same idempotency key, through that key, another or none, is another
// request, and a later turn of the same tree still finds the work.
func TestIdempotencyKeyOfAskedWorkIsNoPersons(t *testing.T) {
	q, _ := open(t)
	laptop := keyLinks(t, q, "laptop")
	lead, _, err := q.CreateTurnLinked(DefaultTeam, "p", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "lead"}, laptop, nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "build it"}
	work, created, err := q.CreateTurnLinked(DefaultTeam, "a1", spec, Links{Chain: &Chain{Root: lead.Session, Depth: 1, By: lead.Turn, BySession: lead.Session}}, nil)
	if err != nil || !created || work.Links.KeyID != laptop.KeyID {
		t.Fatalf("asked work: created %v, key %q, %v; want laptop's key carried", created, work.Links.KeyID, err)
	}
	for _, l := range []Links{laptop, keyLinks(t, q, "deploy script"), {}} {
		if _, _, err := q.CreateTurnLinked(DefaultTeam, "a1", spec, l, nil); !errors.Is(err, ErrKeyConflict) {
			t.Fatalf("a person's request (key %q) under the asked work's idempotency key: %v, want ErrKeyConflict", l.KeyName, err)
		}
	}
	later := Links{Chain: &Chain{Root: lead.Session, Depth: 1, By: "t_later", BySession: lead.Session}}
	if again, created, err := q.CreateTurnLinked(DefaultTeam, "a1", spec, later, nil); err != nil || created || again.ID != work.ID {
		t.Fatalf("a later turn of the tree: %q, created %v, %v; want %s", again.ID, created, err, work.ID)
	}
}

// The same request sent through many of the person's keys at once makes one
// job, and every caller gets it.
func TestIdempotencyKeyMakesOneJobThroughManyKeysAtOnce(t *testing.T) {
	q, _ := open(t)
	spec := Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}
	const n = 8
	links := make([]Links, n)
	for i := range links {
		links[i] = keyLinks(t, q, fmt.Sprintf("key %d", i))
	}
	var wg sync.WaitGroup
	ids, made, errs := make([]string, n), make([]bool, n), make([]error, n)
	start := make(chan struct{})
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			j, c, err := q.CreateTurnLinked(DefaultTeam, "k1", spec, links[i], nil)
			ids[i], made[i], errs[i] = j.ID, c, err
		}()
	}
	close(start)
	wg.Wait()
	count := 0
	for i := range n {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("caller %d: job %s (caller 0's %s), %v", i, ids[i], ids[0], errs[i])
		}
		if made[i] {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("%d callers made a job, want 1", count)
	}
}

// keyLinks saves an API key named name in q and answers links that name it,
// as a turn the person asked for with that key carries them. A key the queue
// does not hold is no live key (live.go), so the tests use saved ones.
func keyLinks(t *testing.T, q *Queue, name string) Links {
	t.Helper()
	k, err := q.CreateKey(DefaultTeam, name, policy.Root(), nil, "hash-"+name, q.now())
	if err != nil {
		t.Fatal(err)
	}
	return Links{KeyID: k.ID, KeyName: k.Name}
}

// retried sends first's request again under its idempotency key, with links
// naming the key the retry came with. It wants first's job and nothing new,
// still named for the key that made it, and the same idempotency key with
// another prompt still refused.
func retried(t *testing.T, q *Queue, first Job, spec Spec, links Links) {
	t.Helper()
	again, created, err := q.CreateTurnLinked(DefaultTeam, first.IdempotencyKey, spec, links, nil)
	if err != nil || created || again.ID != first.ID {
		t.Fatalf("the retry: job %q created %v err %v; want the first job %s and nothing new", again.ID, created, err, first.ID)
	}
	if again.Links.KeyID != first.Links.KeyID || again.Links.KeyName != first.Links.KeyName {
		t.Fatalf("after the retry the job names key %q (%s); want the key that made it, %q (%s)",
			again.Links.KeyName, again.Links.KeyID, first.Links.KeyName, first.Links.KeyID)
	}
	other := spec
	other.Prompt = "something else"
	if _, _, err := q.CreateTurnLinked(DefaultTeam, first.IdempotencyKey, other, links, nil); !errors.Is(err, ErrKeyConflict) {
		t.Fatalf("the same idempotency key with another prompt: %v, want ErrKeyConflict", err)
	}
}
