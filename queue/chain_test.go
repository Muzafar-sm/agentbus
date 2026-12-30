package queue

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/policy"
)

// A key a turn asks for is made by the key that turn acts with, its agent's,
// and names the turn; made_by is always a key (DESIGN_policy.md, sections 2 and
// 7). Each key holds the lines it was made with.
func TestAKeyATurnMakesIsItsAgentsKeys(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	root, own := testRoot(t, q), agentKey(t, q, "claude")
	j := treeJob(t, q, Links{KeyID: root.ID, KeyName: root.Name})
	child, err := q.CreateKey(DefaultTeam, "made by a turn", policy.Spec{Allow: lines("read")}, byRef(j.Turn), "h-child", now)
	if err != nil {
		t.Fatal(err)
	}
	k, err := q.KeyByHash("h-child")
	if err != nil {
		t.Fatal(err)
	}
	if k.MadeBy != own || k.ByTurn != j.Turn {
		t.Fatalf("the child: %+v, want made by %s, asked for by %s", k, own, j.Turn)
	}
	if got := k.Chain; len(got) != 3 || got[0].Key != root.ID || got[1].Key != own || got[2].Key != child.ID || got[2].Spec == nil || got[2].Spec.Allow[0].Action != "read" {
		t.Errorf("the child's chain: %+v, want the root, the agent's key, then the child with its lines", got)
	}
	if d := policy.Decide(k.Chain, policy.Ask{Action: "startTurn", On: "Agent::x"}); d.Allow || !strings.Contains(d.Rule, child.ID) {
		t.Errorf("the read key starts a turn: %+v", d)
	}
	if _, err := q.RevokeKey(DefaultTeam, own); err != nil {
		t.Fatal(err)
	}
	var ended *KeyEnded
	if _, err := q.Chain(DefaultTeam, child.ID); !errors.As(err, &ended) || ended.ID != own {
		t.Errorf("the chain below an ended key: %v, want it to name %s", err, own)
	}
}

func mustChain(t *testing.T, q *Queue, ref string) []policy.Link {
	t.Helper()
	c, err := q.Chain(DefaultTeam, ref)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// A turn an on delivers carries the key of the on's maker, never that of the
// turn it watched. It is the name the record keeps of who asked.
func TestAnOnsDeliveryCarriesItsMakersKey(t *testing.T) {
	q := keysQueue(t)
	now := time.Unix(1_800_000_000, 0)
	wide, err := q.CreateKey(DefaultTeam, "wide", policy.Root(), nil, "h-wide", now)
	if err != nil {
		t.Fatal(err)
	}
	narrow, err := q.CreateKey(DefaultTeam, "narrow", policy.Spec{Allow: []policy.Rule{{Action: "read"}}}, byRef(wide.ID), "h-narrow", now)
	if err != nil {
		t.Fatal(err)
	}
	watched, _, err := q.Create(DefaultTeam, KindTurn, "", Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, Links{KeyID: wide.ID, KeyName: wide.Name})
	if err != nil {
		t.Fatal(err)
	}
	id, _, err := keyOf(q.rd, DefaultTeam, Links{ResultOf: &ResultOf{Job: watched.ID, Kind: KindTurn, Turn: watched.Turn}, MadeBy: narrow.ID})
	if err != nil || id != narrow.ID {
		t.Fatalf("the delivery carries %q %v, want the on's maker's key %s", id, err, narrow.ID)
	}
}

// The walk the door takes on every request reads each link by its primary or
// unique key, never a scan: the chain comes from the read that says the key
// is live, so it costs nothing beyond it.
func TestLiveWalkUsesItsIndexes(t *testing.T) {
	q := keysQueue(t)
	for _, c := range []struct{ sql, want string }{
		{liveKeySQL, "SEARCH api_keys USING INDEX sqlite_autoindex_api_keys_1 (id=?)"},
		{pinnedSQL, "SEARCH j USING INDEX jobs_turn (turn=?) | SEARCH a USING INDEX sqlite_autoindex_attempts_1 (id=?)"},
	} {
		rows, err := q.db.Query("EXPLAIN QUERY PLAN "+c.sql, DefaultTeam, "x")
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		all := strings.Join(plan, " | ")
		if !strings.Contains(all, c.want) || strings.Contains(all, "SCAN") {
			t.Errorf("%s: plan %q, want %q", c.sql, all, c.want)
		}
	}
}

// A key's chain and whether it is live are one walk (walkUp): eleven keys below
// the root are twelve links, the root first.
func TestChainIsTheWalksReads(t *testing.T) {
	q := keysQueue(t)
	top, last := tenLinks(t, q)
	chain := mustChain(t, q, last.ID)
	if len(chain) != 12 || chain[0].Key != testRoot(t, q).ID || chain[1].Key != top.ID || chain[11].Key != last.ID {
		t.Fatalf("the deep key's chain: %d links %+v, want 12, the root first", len(chain), chain)
	}
}
