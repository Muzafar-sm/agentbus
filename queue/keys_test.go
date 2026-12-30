package queue

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
)

// keysQueue is a queue with its root key, as control has one once it started.
func keysQueue(t *testing.T) *Queue {
	t.Helper()
	q, err := openRooted(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	return q
}

// Any key may be revoked, the last one too: a leaked key can always be shut
// off. A queue that had keys still says so with all of them revoked, so no
// start makes a new first key behind the person's back.
func TestKeysKeepOnlyHashesAndAnyIsRevoked(t *testing.T) {
	q, err := Open(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	now := time.Unix(1_800_000_000, 0)
	if has, err := q.HasKeys(DefaultTeam); err != nil || has {
		t.Fatalf("a new queue has keys: %v %v", has, err)
	}
	root, err := q.CreateKey(DefaultTeam, "first key", policy.Spec{}, nil, "hash-root", now)
	if err != nil {
		t.Fatal(err)
	}
	one, err := q.CreateKey(DefaultTeam, "one", policy.Spec{}, nil, "hash-one", now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateKey(DefaultTeam, "bad\nname", policy.Spec{}, nil, "hash-x", now); !errors.Is(err, ErrKeyName) {
		t.Errorf("a name with a line break: %v", err)
	}
	if k, err := q.KeyByHash("hash-one"); err != nil || k.ID != one.ID {
		t.Fatalf("the key by its hash: %v", err)
	}
	two, err := q.CreateKey(DefaultTeam, "two", policy.Spec{}, nil, "hash-two", now.Add(2*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(DefaultTeam, one.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := q.KeyByHash("hash-one"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a revoked key is found: %v", err)
	}
	if err := q.KeyUsed(two.ID, now.Add(90*time.Second)); err != nil {
		t.Fatal(err)
	}
	ks := personKeys(t, q)
	if len(ks) != 2 || ks[0].ID != root.ID || ks[0].MadeBy != "" || ks[1].ID != two.ID || ks[1].MadeBy != root.ID || ks[1].LastUsed == nil || !ks[1].LastUsed.Equal(now.Add(time.Minute).UTC()) {
		t.Fatalf("list %+v", ks)
	}
	// The root goes too, and with it every key, the agents' among them.
	if _, err := q.RevokeKey(DefaultTeam, root.ID); err != nil {
		t.Fatalf("revoke the root: %v", err)
	}
	if _, err := q.KeyByHash("hash-two"); !errors.Is(err, ErrNotFound) {
		t.Errorf("a key below the revoked root is found: %v", err)
	}
	if ks, err := q.Keys(DefaultTeam); err != nil || len(ks) != 0 {
		t.Errorf("keys with every one revoked: %+v %v", ks, err)
	}
	if has, _ := q.HasKeys(DefaultTeam); !has {
		t.Error("a queue that had keys says it has none")
	}
}

// A key is made through a maker key only while that key is not revoked: the
// check is in the insert's transaction, so a revoke in flight wins. No
// maker (up, agentbus open's socket, a Direct turn) is never refused for
// it, and an unknown maker is (found in review, 2026-12-09).
func TestCreateKeyNeedsALiveMaker(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	maker, err := q.CreateKey(DefaultTeam, "maker", policy.Spec{}, nil, "h-maker", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.CreateKey(DefaultTeam, "child", policy.Spec{}, byRef(maker.ID), "h-child", now); err != nil {
		t.Fatalf("through a live maker: %v", err)
	}
	if _, err := q.RevokeKey(DefaultTeam, maker.ID); err != nil {
		t.Fatal(err)
	}
	for _, signIn := range []bool{false, true} {
		name := "late"
		if signIn {
			name = "cockpit, Dec 9"
		}
		var err error
		if signIn {
			_, _, err = q.CreateSignIn(DefaultTeam, name, byRef(maker.ID), "h-late-signin", nil, now)
		} else {
			_, err = q.CreateKey(DefaultTeam, name, policy.Spec{}, byRef(maker.ID), "h-late", now)
		}
		if !errors.Is(err, ErrMakerRevoked) {
			t.Errorf("sign-in %v through a revoked maker: %v, want ErrMakerRevoked", signIn, err)
		}
	}
	if _, err := q.CreateKey(DefaultTeam, "ghost", policy.Spec{}, byRef("key_0000000000000000"), "h-ghost", now); !errors.Is(err, ErrMakerRevoked) {
		t.Errorf("through no such key: %v, want ErrMakerRevoked", err)
	}
	if _, err := q.CreateKey(DefaultTeam, "nobody", policy.Spec{}, nil, "h-nobody", now); err != nil {
		t.Errorf("with no maker: %v", err)
	}
	ks, err := q.Keys(DefaultTeam)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range ks {
		if k.Name == "late" || k.Name == "ghost" {
			t.Errorf("a key made through a revoked or unknown maker: %+v", k)
		}
	}
}

// KeyHashes lists every key's hash, a revoked key's too.
func TestKeyHashesIncludeRevoked(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	k, err := q.CreateKey(DefaultTeam, "one", policy.Spec{}, nil, "hash-one", now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.RevokeKey(DefaultTeam, k.ID); err != nil {
		t.Fatal(err)
	}
	got, err := q.KeyHashes(DefaultTeam)
	if err != nil || len(got) != 2 || got[1] != "hash-one" { // the root's first; an agent's key has none
		t.Fatalf("hashes: %v %v", got, err)
	}
}
