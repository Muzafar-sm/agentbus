package run

import (
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// Grant is the authority a request carries. The API resolves every token it
// takes to one (api/api.go, authorized). What it may do is decided by one
// function, policy.Decide, over its Chain.
//
// An API key's chain is the key's own lines and those of every key above it
// (made_by). A turn's is that of the key it acts with, as it was when the
// turn started. A turn's grant names the turn the owner acts through: its
// session and turn, Root (the session the person's turn ran in) and Depth
// (how many agents asked in a row before it). One function reads it from the
// turn's job (jobs.TurnGrant); the chain is read at the door.
type Grant struct {
	// Owner is the owner whose authority this is: an API key's, or the
	// owner a turn's job records. The record names it beside the actor on
	// every event.
	Owner ids.OwnerID
	// Chain is the policy chain the grant acts under, the root key first
	// (queue.Chain). Empty decides nothing yes (policy.Decide).
	Chain []policy.Link

	// The API key the owner acts with (queue.Key): its id and name, from
	// control's table, never from the request. Both empty for a turn's job
	// key.
	KeyID, KeyName string
	// SignIn is the cockpit sign-in of KeyID the token is, "" for the key's
	// own value: who asked, for the record only. It decides nothing.
	SignIn string
	// Acts is the key the grant acts with: KeyID for an API key, its agent's
	// key for a turn.
	Acts string

	// The agent the owner acts through: the turn whose token this is. All
	// empty when the owner acts with their own token.
	Session, Turn string
	Root          string
	Depth         int
	// InFolder says the grant works in a folder of the person's, as they do: true
	// for a key, and for a turn whose workspace is that folder (queue.InFolder). A
	// turn in scratch says no, and so does a grant that says nothing: it puts work
	// only in its own line. It decides no action: that is its chain's (Decide).
	InFolder bool
	// Agent is the saved agent the turn runs as, from its job (the session's
	// agent when the turn was asked for); empty for a command line or a turn
	// named by harness alone. With Owner (for whom) it is the identity the
	// turn acts with, and what the record names on what the turn does.
	Agent ids.AgentID
	// Harness is the turn's harness, such as claude, when the job names it.
	Harness string
}

// Decide is policy.Decide over g's chain: whether g may do what ask says, and
// the line that decided.
func (g Grant) Decide(ask policy.Ask) policy.Decision { return policy.Decide(g.Chain, ask) }

// ForTurn is g, a turn's owner, whether it works in a folder and its place in its
// request tree as its job records them, as the grant the turn's token carries. Its chain
// is read from the record, so the API reads it at its door, once per request.
// Until then it may do nothing.
func ForTurn(g Grant) Grant {
	g.Chain = nil
	return g
}

// KeyGrant is an API key's grant: the owner's authority under the key's
// chain (its lines and those of every key above it), acted with through the
// key named name (id).
func KeyGrant(owner ids.OwnerID, id, name string, chain []policy.Link) Grant {
	return Grant{Owner: owner, InFolder: true, KeyID: id, KeyName: name, Acts: id, Chain: chain}
}
