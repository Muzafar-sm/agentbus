package api

// API keys (0.6.15, his call 2026-12-09). Every key has a name and a policy:
// its own narrowing of the key above it (0.7.3, DESIGN_policy.md, section 6),
// changed with PATCH and the version it was read at. A key's value is shown
// once, in the reply that makes it; control keeps only its SHA-256
// (queue/keys.go). It works until revoked. Any key may be revoked, the first
// and the last included, so a leaked key can always be shut off: agentbus open
// on the machine is the way back in (signin.go, fromMachine), and no key is
// needed for it. The person's first key is made at setup, or on an upgrade is
// the token the data folder kept before (cmd/agentbus, firstKey); it is the
// root key. Where a person keeps a key is theirs; AgentBus never asks.
//
// One function makes every key a request asks for (makeKey): POST /api/v0/keys
// and a key a turn makes. A cockpit sign-in is no key: it is a credential of
// one (queue/signins.go, signin.go), and the door resolves it to its key. An agent's own key is made with
// the agent (POST /api/v0/agents) and never here. A new key starts with every line of the key that makes it, and its policy only narrows.
// made_by names that key, and every request is decided
// up the whole chain (policy.Decide), so nothing made from a key is wider than
// it. Making and changing a key also refuse a line the keys above do not
// cover (policy.Covered), so what a key shows is what it can do.
//
// Revoking a key marks it, and ends the timers and automations that belong to it or to
// a key below it. It and every key made below it are refused from their next use, and
// what belongs to one of them sends, makes and starts nothing more (queue/live.go).
// Turns that run may finish, with the lines they started with.
//
// The record names the person through the key on what it does, from
// control's table and never from the request: by on an apply, a discard, an
// update or a close; from on the turns it starts (control binds the key to
// the turn's events, jobs/record.go); key.created, key.updated and
// key.revoked, each due with its write (queue/due.go); and one
// service.log line per call (NoteCaller). A key's value and every header
// stay out of all of them.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/tokenshape"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/run"
)

// KeyStore keeps the person's API keys by hash. Control's is its queue
// (queue/keys.go).
type KeyStore interface {
	CreateKeyBy(team, name string, spec policy.Spec, by *queue.By, keyHash string, actor json.RawMessage, now time.Time) (queue.Key, error)
	// CreateSignIn keeps a cockpit sign-in of by's key (queue.CreateSignIn),
	// and the one the limit ended, if one.
	CreateSignIn(team, label string, by *queue.By, secretHash string, actor json.RawMessage, now time.Time) (queue.SignIn, *queue.SignIn, error)
	// SignInByHash is a sign-in not ended, with its key, live, as KeyByHash
	// gives one.
	SignInByHash(secretHash string) (queue.SignIn, queue.Key, error)
	// SignIns are a key's sign-ins not ended, for who may end the key
	// (queue.SignIns); CountSignIns counts those of keys.
	SignIns(team, key string, by *queue.By) ([]queue.SignIn, error)
	CountSignIns(team string, keys []string) (int, error)
	// EndSignIn ends a sign-in of key, asked by by (queue.EndSignIn).
	EndSignIn(team, key, id string, by *queue.By, actor json.RawMessage) (queue.SignIn, error)
	SignInUsed(id string, now time.Time) error
	// SettleDue gives what the store owes the record: each key's making,
	// change and end, marked in the write that did it (jobs.RecordDue).
	SettleDue(page int, write func(queue.Due) error, aside func(queue.Due)) (int, error)
	KeyByHash(keyHash string) (queue.Key, error)
	Keys(team string) ([]queue.Key, error)
	// Key is one live key by its id, with its chain.
	Key(team, id string) (queue.Key, error)
	// KeyName is a key's name, a revoked one's too.
	KeyName(team, id string) (string, error)
	// UpdateKey changes a key's policy, from the version it was read at,
	// asked by by (queue.UpdateKey).
	UpdateKey(team, id string, by *queue.By, version int, spec policy.Spec, actor json.RawMessage, now time.Time) (queue.Key, error)
	// MadeBelow is what a revoke of a key would end (queue.MadeBelow).
	MadeBelow(team, id string) ([]queue.Key, []queue.On, error)
	// OpenWork is a key's turns not over yet, and their ons, a revoked key's
	// too (queue.OpenWork).
	OpenWork(team, id string) (turns []queue.Job, ons []queue.On, found bool, err error)
	RevokeKey(team, id string) (queue.Key, error)
	RevokeKeyBy(team, id string, by *queue.By, actor json.RawMessage) (queue.Key, error)
	KeyUsed(id string, now time.Time) error
	// Live is the one answer to whether a key is live: every key above it is
	// (queue.Live). KeyByHash and CreateKeyBy ask it inside.
	Live(team, ref string) error
	// Chain is ref's policy chain, read by the same walk as Live, and its
	// error (queue.Chain): the door reads a turn's chain with it.
	Chain(team, ref string) ([]policy.Link, error)
	// WithLive runs fn while holding the key store's write lock, only if
	// by may still act (queue.WithLive), so a write outside the queue cannot
	// land after a revocation commits.
	WithLive(team string, by *queue.By, fn func() error) error
}

// HashOf is the hex SHA-256 of a key: all control keeps of it.
func HashOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// NewKey is a new API key: abp_ and 64 hex digits.
func NewKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", errors.New("the key could not be made")
	}
	return tokenshape.PersonTokenPrefix + hex.EncodeToString(b), nil
}

// Fixed wording.
const (
	noKeysHere = "this service keeps no keys: it is not control"
	// keyNotMade: the record could not be written, so the key was not made.
	keyNotMade = "the key was not made: the record could not be written"
	// keyRevokedNotRecorded: the key is revoked, its record is missing.
	keyRevokedNotRecorded = "the key is revoked, but the record could not be written"
	// keyChangedNotRecorded: the policy is changed, its record is missing.
	keyChangedNotRecorded = "the key's policy is changed, but the record could not be written"
	// badKeyBody: POST /api/v0/keys's body is not one of its shapes.
	badKeyBody = "the body must be {\"name\": \"...\"}, with optionally a policy {\"allow\": [...], \"forbid\": [...]}"
	// badKeyPatch: PATCH /api/v0/keys/{id}'s body is not its shape.
	badKeyPatch = "the body must be {\"version\": n, \"policy\": {...}}: the version the key was read at, and its whole new policy"
	noKey       = "no such key, or it is revoked"
)

// KeyRequest is POST /api/v0/keys's body, for the description. The body is
// read as keyBody, its policy as a tree (policy.SpecOf), never decoded: a
// decoded empty on would read as any object.
type KeyRequest struct {
	Name   string       `json:"name" doc:"What the key is for, such as deploy script: 1 to 64 letters, digits, spaces, commas, dots, dashes or underscores. The record and the service log name it on everything done with it."`
	Policy *policy.Spec `json:"policy,omitempty" doc:"What the key narrows of the key that makes it: allow and forbid, such as {\"allow\": [{\"action\": \"read\"}]}. Absent: nothing, so it may do all its maker may."`
}

type keyBody struct {
	Name   string          `json:"name"`
	Policy json.RawMessage `json:"policy"`
}

// KeyPatch is PATCH /api/v0/keys/{id}'s body, for the description.
type KeyPatch struct {
	Version int         `json:"version" doc:"The version the key's policy was read at. Another one in force answers 409 with it."`
	Policy  policy.Spec `json:"policy" doc:"The key's whole new policy, in place of the one it holds."`
}

type keyPatchBody struct {
	Version *int            `json:"version"`
	Policy  json.RawMessage `json:"policy"`
}

// KeyView is a key as GET /api/v0/keys/{id} answers it.
type KeyView struct {
	queue.Key
	Inherits []string `json:"inherits" doc:"The keys above it, the nearest first, the root key last. Each must let a request pass."`
	Warnings []string `json:"warnings,omitempty" doc:"On the reply to a change: what in its policy matches nothing now, such as a line that names an agent that does not exist yet, or is not applied in this release. The policy is kept as sent."`
	// SignIn is the calling sign-in, on GET /api/v0/keys/me only.
	SignIn *queue.SignIn `json:"signin,omitempty" doc:"On GET /api/v0/keys/me, when the call came through a cockpit sign-in of the key: that sign-in. DELETE /api/v0/keys/{id}/signins/{signin} with its id signs this browser out."`
}

// SignInList is GET /api/v0/keys/{id}/signins's reply.
type SignInList struct {
	SignIns []queue.SignIn `json:"signins" doc:"The key's cockpit sign-ins not ended, oldest first. Never a secret or a hash."`
}

// MadeKey is POST /api/v0/keys's reply: the key, and its value this once.
type MadeKey struct {
	KeyView
	Key string `json:"key" doc:"The key, shown this once: send it as the bearer token. Control keeps only its hash, so it cannot be shown again. Keep it where you keep secrets: a password manager, the Keychain, an environment variable or a 0600 file."`
}

// KeyList is GET /api/v0/keys's reply.
type KeyList struct {
	Keys []KeyView `json:"keys" doc:"The keys not revoked, oldest first, those the caller's policy may read. Never a value or a hash."`
}

// KeyMade is GET /api/v0/keys/{id}/made's reply: two groups, kept apart.
type KeyMade struct {
	Ends   KeyEnds   `json:"ends" doc:"What a revoke of the key ends: each is refused from its next use. Empty for a key already revoked."`
	GoesOn KeyGoesOn `json:"goes_on" doc:"The work the record names this key on that is not over, which a revoke does not stop: turns that run, those asked for through its cockpit sign-ins among them. After it they send, start, make, change and end nothing more through AgentBus, but may finish: stop one yourself if it should not. A turn that waits is not here: it does not start. A key below it has its own: read it by that key's id."`
}

// KeyEnds is what a revoke of a key ends.
type KeyEnds struct {
	Keys   []KeyView  `json:"keys" doc:"The API keys below it, at any depth, oldest first."`
	Agents []KeyAgent `json:"agents" doc:"The agents whose own key is it or below it, oldest first: each takes no new turn, and its homes go."`
	// By name, as the cockpit counts them before it ends a key.
	Automations []string `json:"automations" doc:"The automations that belong to it or to a key below it, by name: nothing starts one again, and their open runs end and start no further step."`
	Ons         []OnView `json:"ons" doc:"The ons it or a key below it registered, and those a turn that belongs to one of them registered."`
	// SignIns counts the sign-ins that end with it.
	SignIns int `json:"signins" doc:"How many cockpit sign-ins of it, and of the keys and agents below it that the caller may read, end with it: each of those browsers is signed out."`
}

// KeyAgent is an agent a revoke of a key ends.
type KeyAgent struct {
	ID    ids.AgentID `json:"id" doc:"The agent's id."`
	Name  string      `json:"name" doc:"Its name."`
	KeyID string      `json:"key_id" doc:"Its own key."`
}

// KeyGoesOn is the work a revoke of a key does not stop, though it sends nothing more.
type KeyGoesOn struct {
	Turns []OpenTurn `json:"turns" doc:"The turns asked for with the key that run, oldest first. POST /api/v0/turns/{id}/stop stops one."`
	Ons   []OnView   `json:"ons" doc:"The ons those turns registered, but those in ends. Only an on made before 0.7.6 is here. DELETE /api/v0/ons/{id} removes one."`
}

// OpenTurn is a turn that is not over, in short.
type OpenTurn struct {
	ID      string      `json:"id" doc:"The turn's id."`
	Session string      `json:"session" doc:"Its session."`
	Agent   ids.AgentID `json:"agent,omitempty" doc:"The saved agent it runs on. Absent for a turn on none."`
	State   string      `json:"state" doc:"Its state, as GET /api/v0/turns/{id} says it: submitted while it waits, or working. Never completed, failed or canceled: those are over."`
	Asked   time.Time   `json:"asked" doc:"When it was asked for."`
}

// KeyStale is the 409 for a change that names a version no longer in force.
type KeyStale struct {
	Error   string `json:"error"`
	Version int    `json:"version" doc:"The version in force. Read the key again and send your change with this one."`
}

var noKeys = fail(http.StatusServiceUnavailable, "This service keeps no keys: it is not control.")

// keyReadDoc is what every read of a key says of the reply.
const keyReadDoc = "Its own policy, the version of it, the key above it (made_by) and every key above that (inherits): name, when made and when last used (to the minute). Never a value or a hash. "

var apiKeyRoutes = []route{
	{method: "POST", path: "/api/v0/keys", op: "createKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		tag:     "API keys",
		summary: "Create an API key",
		doc: "Make an API key. It starts with everything the key that makes it may do, and policy only takes away: allow absent keeps every line of its maker, allow present keeps only those, allow [] keeps none, and forbid takes away. made_by is the key this was sent with, through a cockpit sign-in of it too; for a key an agent's turn makes, that agent's own key (by_turn then names the turn). A key made by a turn keeps working after that turn ends. Every request with the new key must pass every key up that chain too, so narrowing a key above narrows it, and revoking one ends it. " +
			"A new allow line must be covered by the lines of every key above it that has an allow list, read as text: the same action or its level, and the same object or a pattern that takes it. One that is not is refused with 403, naming the key that does not cover it. A line may name an agent, a session or a key that does not exist yet: it is kept, warnings says so, and it matches nothing until there is one. " +
			"The reply holds the key's value this once; control keeps only its hash. Every call made with it is recorded under its name: by on what it changes, key_name in from on the turns it starts, a key.created event with its policy, and a line in the service log. Its value never is. " +
			"The caller's policy must allow createKey on Key::<name>. If the record cannot be written the key is not made: 500. An agent's own key is made with the agent (POST /api/v0/agents), never here.",
		body: KeyRequest{},
		replies: []reply{ok(201, MadeKey{}, "Made. key is its value, this once."), badRequest,
			fail(403, "The caller's policy refuses createKey, or a key above the new one does not cover a line of its policy: rule names it. Or the caller is a turn whose agent's key has ended: error names that key to a caller that may read it."),
			fail(409, "There are too many keys: 200 keys work. Revoke one first; a key below a revoked key counts for nothing."), noKeys, storeFailed},
		serve: plain((*API).createKey)},
	{method: "GET", path: "/api/v0/keys", op: "listKeys", level: policy.Permissions, in: inNone, res: policy.KeyType,
		tag:     "API keys",
		summary: "List API keys",
		doc: "The keys not revoked, those the caller's policy may read. " + keyReadDoc +
			"The cockpit's sign-ins are not keys and are not here: GET /api/v0/keys/{id}/signins lists those of a key. " +
			"So is each agent's own key: agent names the agent. It has no value, so nothing can be sent with it; the agent's turns act with it. " +
			"The caller's policy must allow listKeys, an action at permissions.",
		replies: []reply{ok(200, KeyList{}, "The keys."), fail(403, "The caller's policy refuses listKeys: rule names the line."), noKeys, storeFailed},
		serve:   plain((*API).listKeys)},
	{method: "GET", path: "/api/v0/keys/me", op: "getOwnKey", action: "getKey", always: true, level: policy.Permissions, in: inNone, res: policy.KeyType,
		tag:     "API keys",
		summary: "Get the calling key",
		doc:     "The key this was sent with, or a cockpit sign-in of, or, for an agent's turn, the key it acts with, as it is now; the turn itself keeps the lines it started with. " + keyReadDoc + "Sent through a sign-in, signin names it. Always allowed, whatever the caller's policy says.",
		replies: []reply{ok(200, KeyView{}, "The key."), fail(404, "The turn acts with no key."), noKeys, storeFailed},
		serve:   plain((*API).getOwnKey)},
	{method: "GET", path: "/api/v0/keys/{id}", op: "getKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "Get an API key",
		doc:     "One key. " + keyReadDoc + "Send its version with a change (PATCH /api/v0/keys/{id}).",
		replies: []reply{ok(200, KeyView{}, "The key."), fail(404, "No such key, or it is revoked."), noKeys, storeFailed},
		serve:   (*API).getKey},
	{method: "GET", path: "/api/v0/keys/{id}/made", op: "getKeyMade", action: "getKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "List what a key made",
		doc: "What a revoke of the key would end, and apart from it, what it would not. ends holds the keys and the agents below it, their automations, the ons that belong to one of them, and how many cockpit sign-ins of them end. goes_on holds the turns the record names this key on that run, which may finish but send nothing more through AgentBus: what to stop yourself if it should not go on. A turn that waits is in neither: it does not start. " +
			"Reading it stops nothing. It answers for a revoked key too. An item the caller's policy may not read is left out. Decided as getKey on the key.",
		replies: []reply{ok(200, KeyMade{}, "What it made, in two groups."), fail(404, "No such key."), noKeys, storeFailed},
		serve:   (*API).getKeyMade},
	{method: "PATCH", path: "/api/v0/keys/{id}", op: "updateKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "Change a key's policy",
		doc: "Replace a key's policy, whole, from the version it was read at. A key may only narrow itself: its forbids stay, and nothing new is allowed. A key above it may set any policy that the keys above the changed one cover, so it can give back what it took away. The root key alone changes its own, as it likes. No other key changes it. " +
			"It applies to the next request of the key and of every key below it, and to a turn when it next starts: a running turn keeps the lines it started with. " +
			"The caller's policy must allow updateKey on the key. A key.updated event keeps the new policy, its version and who changed it.",
		body: KeyPatch{},
		replies: []reply{ok(200, KeyView{}, "Changed: the key, with its new version."), badRequest,
			fail(403, "The caller's policy refuses updateKey, the key asks for more than it holds, the caller is not above the key, or a key above does not cover a line: rule says which."),
			fail(404, "No such key, or it is revoked."), ok(409, KeyStale{}, "The key's policy changed since: version is the one in force."), noKeys, storeFailed},
		serve: (*API).updateKey},
	{method: "DELETE", path: "/api/v0/keys/{id}", op: "revokeKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "Revoke an API key",
		doc: "Revoke a key: it is refused from its next use, with 401, and so is every key made below it, at any depth (made_by). A sign-in code it made trades for nothing. Revoking an agent's own key ends the agent: it takes no new turn, and its homes are removed from its machines once no turn of it is left. " +
			"No running turn is stopped by it: a turn that belongs to the key, or to one below it, may finish and hand in its work, and it still reads this API. But from the moment the key ends it sends nothing more out through AgentBus: a call of an integration, git or a model call control relays is refused, and says that a key it needs has ended. A model call on a tool's own login does not pass AgentBus and goes on. Stop such a turn with POST /api/v0/turns/{id}/stop. An event stream open with the key, or with one below it, or with a cockpit sign-in of one of them, closes before the next event it would send, or at its next ping. " +
			"What a key makes belongs to it. A turn acts with its agent's key alone, and belongs to that one and to every key of whoever asked for it: the API key, or all the keys the asking turn belongs to. So when A asks B and B asks C, the end of A's key reaches B's turn and C's, and the end of B's reaches C's alone. A command, a folder job, an on and a run that a turn makes belong to its keys in the same way. A run belongs to the key it acts with and to the one its automation belongs to as well, and all below it to the same. Work made before 0.7.6 belongs to the keys its job names: its agent's and the one it was asked for with. A command (agent shell) is no agent's: it acts with the key that asked for it. " +
			"A turn that belongs to an ended key makes, changes and ends nothing: a turn it asks for, a folder job such as a folder's check, an on, a run, a key or an agent, and a stop, a rename or a removal, is refused with 403, which names the ended key to a caller that may read it (getKey). So is a new turn on an agent whose key has ended. A turn or folder job that still waits is cancelled, with reason revoked, when a runner would take it. " +
			"Its cockpit sign-ins, and those of every key below it, end with it. A sign-in is a credential of its key: what is made or asked for through it belongs to the key, so ending a sign-in alone (DELETE /api/v0/keys/{id}/signins/{signin}) ends none of it. " +
			"The ons that belong to the key, or to one below it, end with it: timers, watches, and what starts an automation. So do the automations it or they added: nothing starts one again. An automation that a turn added belongs to that turn's agent's key; when only the key that asked for the turn ends, its schedule and event end, and it can still be called. A run that belongs to an ended key ends canceled and starts no further step; its turns that run are held as any other. " +
			"A key revokes itself and the keys below it; any other is refused with 403. What was done stays in the record under each key's name, and one key.revoked event says who revoked this key. " +
			"Any key may be revoked, the last one and the root key included, the root key by itself, so a leaked key can always be shut off. The root key is the first one, and made_by leads every other key to it: revoking it ends them all, the agents' too. What stays: the machines it approved, and what its turns did. After a leak, look for what the key did: the record names it on the turns it started and the keys it made, and the service log names it on every call it made. GET /api/v0/keys/{id}/made lists the turns that run on. With every key revoked, run agentbus open on the machine: its sign-in link needs no key. No body is read. " +
			"The caller's policy must allow revokeKey on the key, an action at permissions.",
		replies: []reply{{status: 204, doc: "Revoked.", empty: true}, fail(403, "The caller's policy refuses revokeKey, or the key is neither the caller's own nor below it: rule says which."), fail(404, "No such key, or it is already revoked."),
			noKeys, storeFailed},
		serve: (*API).revokeKey},
	{method: "GET", path: "/api/v0/keys/{id}/signins", op: "listSignIns", action: "getKey", level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "List a key's sign-ins",
		doc: "The key's cockpit sign-ins not ended, oldest first: each a browser that holds the key without its value, made by the one-time sign-in link (POST /api/v0/signin) from a code the key made, or, from a link agentbus up or agentbus open made, of the root key. A sign-in has no policy and owns nothing: what it asks is asked by its key, which the record names, with by.signin. " +
			"A key has at most 10: its eleventh ends the one used longest ago (a signin.ended with reason limit). The end of the key, or of one above it, ends them all. Never a secret or a hash. " +
			"The caller must be the key itself or a key above it, as for revoking it, else 403; a turn asks as its agent's key. Decided as getKey on the key.",
		replies: []reply{ok(200, SignInList{}, "The sign-ins."), fail(403, "The caller's policy refuses getKey, or the caller is neither the key nor above it: rule says which."), fail(404, "No such key, or it is revoked."), noKeys, storeFailed},
		serve:   (*API).listSignIns},
	{method: "DELETE", path: "/api/v0/keys/{id}/signins/{signin}", op: "endSignIn", action: "revokeKey", always: true, level: policy.Permissions, in: inNone, res: policy.KeyType,
		idDoc:   "An API key's id (key_ and 16 hex digits), from GET /api/v0/keys.",
		tag:     "API keys",
		summary: "End a sign-in",
		doc: "End a cockpit sign-in of the key: that browser's next call gets 401, and an event stream it holds open closes before its next event, or at its next ping. Only that sign-in ends: the key, its other sign-ins and everything the key made are untouched, turns asked for through it included. " +
			"A sign-in may end itself, whatever its key's policy says: that is signing out (GET /api/v0/keys/me names it). Any other caller must be the key itself or a key above it, and its policy must allow revokeKey on the key; a turn asks as its agent's key, so an agent's turn ends a person's sign-in only when its agent's key is above that key. " +
			"A signin.ended event says who ended it. No body is read.",
		replies: []reply{{status: 204, doc: "Ended.", empty: true}, fail(403, "The caller's policy refuses revokeKey, or the caller is neither the sign-in, nor the key, nor above it: rule says which."), fail(404, "No such sign-in of this key, or it has ended."),
			noKeys, storeFailed},
		serve: (*API).endSignIn},
}

// makeKey makes an API key, keeps its hash and records it. by is who made it,
// nil when the person did with no key. spec is its own lines
// (queue.CreateKeyBy). The value is returned once and never kept.
func (a *API) makeKey(name string, by *queue.By, spec policy.Spec) (MadeKey, error) {
	key, err := NewKey()
	if err != nil {
		return MadeKey{}, err
	}
	// Who it is made by is checked with the insert, so a revoke
	// in flight wins (queue.ErrMakerRevoked).
	actor, _ := json.Marshal(jobs.EventBy(by))
	k, err := a.cfg.Keys.CreateKeyBy(queue.DefaultTeam, name, spec.Clone(), by, HashOf(key), actor, a.cfg.Now())
	if err != nil {
		return MadeKey{}, err
	}
	// An agent that made it gets the value in a tool result: the record
	// hides it there (its prefix, and this process knows it).
	redact.Known.Pin(key)
	a.logKey("key.created id=%s", k.ID)
	// A key is made only with its record: when the record cannot be written
	// now, the new key is revoked again before anyone has its value (found in
	// review, 2026-12-09). Its making and its end are both due, so the record
	// gets both once it can be written.
	err = a.recordKeys()
	if err != nil {
		if _, rerr := a.cfg.Keys.RevokeKey(queue.DefaultTeam, k.ID); rerr != nil && a.cfg.Logf != nil {
			a.cfg.Logf("key.unrecorded id=%s revoke=failed", k.ID)
		}
		return MadeKey{}, err
	}
	v, err := a.keyView(k)
	if err != nil {
		return MadeKey{}, err
	}
	return MadeKey{KeyView: v, Key: key}, nil
}

// errKeyNotRecorded: a key change whose record could not be written.
var errKeyNotRecorded = errors.New("api: a key's record could not be written")

// recordKeys writes what the keys owe the record now, in the order it was done:
// a key change is never silent in the record. It says when it could not; what
// is left is still due, and control's tick writes it later.
func (a *API) recordKeys() error {
	if _, err := jobs.RecordDue(a.cfg.Keys, a.cfg.Store, a.cfg.Logf); err != nil {
		a.logKey("store.error what=%s", "key")
		return errKeyNotRecorded
	}
	return nil
}

func (a *API) logKey(format string, args ...any) {
	if a.cfg.Logf != nil {
		a.cfg.Logf(format, args...)
	}
}

func (a *API) createKey(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	data, err := io.ReadAll(r.Body)
	var body keyBody
	if err != nil || !decodeObjectBytes(data, &body) {
		writeError(w, http.StatusBadRequest, badKeyBody)
		return
	}
	if !queue.ValidKeyName(body.Name) {
		writeError(w, http.StatusBadRequest, "name needs 1 to 64 letters, digits, spaces, commas, dots, dashes or underscores")
		return
	}
	var spec policy.Spec // with none sent, it keeps every line of its maker
	if body.Policy != nil {
		var msg string
		if spec, msg = policyOf(body.Policy); msg != "" {
			writeError(w, http.StatusBadRequest, msg)
			return
		}
	}
	// The door decided createKey on some key; here it is on this one's name.
	c, ask := callerOf(r), policy.Ask{Action: "createKey", On: policy.Named(policy.KeyType, body.Name)}
	if !c.decideAsk(a, w, ask) {
		return
	}
	made, err := a.makeKey(body.Name, c.actor(), spec)
	var gap *policy.Gap
	switch {
	case errors.As(err, &gap):
		a.refuse(w, c, ask, policy.Decision{Rule: gap.Error(), Key: ""})
		return
	case errors.Is(err, queue.ErrTooManyKeys):
		writeError(w, http.StatusConflict, "there are too many keys: revoke one first")
		return
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, errKeyNotRecorded):
		writeError(w, http.StatusInternalServerError, keyNotMade)
		return
	case err != nil:
		a.internal(w)
		return
	}
	made.Warnings = spec.Warnings(a.existsFor(c))
	writeJSON(w, http.StatusCreated, made)
}

// policyOf reads raw, a request's policy, as a tree (policy.SpecOf), so an
// empty on or a null allow is refused rather than read as absent. msg says
// why it is refused, or "".
func policyOf(raw json.RawMessage) (spec policy.Spec, msg string) {
	var tree map[string]any
	if err := json.Unmarshal(raw, &tree); err != nil || tree == nil {
		return spec, "policy: must be an object with allow and forbid"
	}
	spec, r := policy.SpecOf(tree)
	if r != nil {
		return policy.Spec{}, "policy." + r.Error()
	}
	return spec, ""
}

// existsFor says whether an object a line names exists, for its warnings
// (policy.Exists), and only of what c may read: no warning, for the rest,
// tells it nothing.
func (a *API) existsFor(c *caller) policy.Exists {
	reads := func(action string, ask policy.Ask) bool {
		ask.Action = action
		return c.Decide(ask).Allow
	}
	return func(typ, name string) (exists, sure bool) {
		ask := policy.Ask{On: policy.Named(typ, name)}
		switch typ {
		case policy.Agent:
			if a.cfg.Agents == nil || !reads("getAgent", ask) {
				return false, false
			}
			return slices.ContainsFunc(a.cfg.Agents.List(), func(ag agents.Agent) bool { return ag.Name == name }), true
		case policy.Session:
			if !reads("getSession", ask) {
				return false, false
			}
			_, found, err := a.workspaceOf(name)
			return found, err == nil
		case policy.Integration:
			if a.cfg.Integrations == nil || !reads("getIntegration", policy.Ask{}) {
				return false, false
			}
			_, kept := a.cfg.Integrations.Get(name)
			return kept, true
		case policy.Automation:
			if a.cfg.Store == nil || !reads("getAutomation", ask) {
				return false, false
			}
			_, found, err := a.liveAutomation(name)
			return found, err == nil
		case policy.KeyType:
			if a.cfg.Keys == nil || !reads("getKey", ask) {
				return false, false
			}
			ks, err := a.cfg.Keys.Keys(queue.DefaultTeam)
			return slices.ContainsFunc(ks, func(k queue.Key) bool { return k.ID == name || k.Name == name }), err == nil
		}
		return false, false
	}
}

// readsKey says c's policy lets it read key k, for a list.
func (c *caller) readsKey(k queue.Key) bool {
	return c.Decide(policy.Ask{Action: "getKey", On: policy.Named(policy.KeyType, k.ID), Also: policy.Named(policy.KeyType, k.Name)}).Allow
}

// keyViews are ks as the API answers them, each with the keys above it.
func (a *API) keyViews(ks []queue.Key) ([]KeyView, error) {
	all, err := a.cfg.Keys.Keys(queue.DefaultTeam)
	if err != nil {
		return nil, err
	}
	above := make(map[string]string, len(all))
	for _, k := range all {
		above[k.ID] = k.MadeBy
	}
	out := make([]KeyView, 0, len(ks))
	for _, k := range ks {
		v := KeyView{Key: k, Inherits: []string{}}
		for up := k.MadeBy; up != "" && !slices.Contains(v.Inherits, up); up = above[up] {
			v.Inherits = append(v.Inherits, up)
		}
		out = append(out, v)
	}
	return out, nil
}

func (a *API) keyView(k queue.Key) (KeyView, error) {
	vs, err := a.keyViews([]queue.Key{k})
	if err != nil {
		return KeyView{}, err
	}
	return vs[0], nil
}

func (a *API) listKeys(w http.ResponseWriter, r *http.Request) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	ks, err := a.cfg.Keys.Keys(queue.DefaultTeam)
	if err != nil {
		a.internal(w)
		return
	}
	// One the caller's policy may not read is left out.
	c := callerOf(r)
	out, err := a.keyViews(slices.DeleteFunc(ks, func(k queue.Key) bool { return !c.readsKey(k) }))
	if err != nil {
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusOK, KeyList{Keys: out})
}

// answerKey writes key id, or 404.
func (a *API) answerKey(w http.ResponseWriter, id string) { a.answerKeyWith(w, id, nil) }

// answerKeyWith writes key id with the calling sign-in s, if one, or 404.
func (a *API) answerKeyWith(w http.ResponseWriter, id string, s *queue.SignIn) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	k, err := a.cfg.Keys.Key(queue.DefaultTeam, id)
	if errors.Is(err, queue.ErrNotFound) {
		writeError(w, http.StatusNotFound, noKey)
		return
	}
	var v KeyView
	if err == nil {
		v, err = a.keyView(k)
	}
	if err != nil {
		a.internal(w)
		return
	}
	v.SignIn = s
	writeJSON(w, http.StatusOK, v)
}

func (a *API) getKey(w http.ResponseWriter, r *http.Request, id string) { a.answerKey(w, id) }

// getOwnKey answers the key the request came with, with the sign-in of it that
// sent it, if one, or the key a turn acts with: the last key of its chain.
func (a *API) getOwnKey(w http.ResponseWriter, r *http.Request) {
	c := callerOf(r)
	id := c.KeyID
	for i := len(c.Chain) - 1; i >= 0 && id == ""; i-- {
		if k := c.Chain[i].Key; strings.HasPrefix(k, "key_") {
			id = k
		}
	}
	var own *queue.SignIn
	if c.SignIn != "" && a.cfg.Keys != nil {
		ss, err := a.cfg.Keys.SignIns(queue.DefaultTeam, id, c.actor())
		if err != nil && !errors.Is(err, queue.ErrNotFound) {
			a.internal(w)
			return
		}
		for i := range ss {
			if ss[i].ID == c.SignIn {
				own = &ss[i]
			}
		}
	}
	a.answerKeyWith(w, id, own)
}

func (a *API) listSignIns(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	ss, err := a.cfg.Keys.SignIns(queue.DefaultTeam, id, askedBy(r))
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, noKey)
		return
	case a.notAbove(w, r, policy.Ask{Action: "getKey", On: policy.Named(policy.KeyType, id)}, err):
		return
	case err != nil:
		a.internal(w)
		return
	}
	writeJSON(w, http.StatusOK, SignInList{SignIns: ss})
}

// endSignIn ends a sign-in of key id. The door let every caller in (always): a
// sign-in ends itself whatever its key's policy says, and any other caller is
// asked revokeKey on the key here.
func (a *API) endSignIn(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	c, signIn := callerOf(r), r.PathValue("signin")
	ask := policy.Ask{Action: "revokeKey"}
	var err error
	if ask.On, ask.Also, err = a.keyNames(id); err != nil { // a line may name the key by its name
		a.internal(w)
		return
	}
	if c.SignIn != signIn && !c.decideAsk(a, w, ask) {
		return
	}
	actor, _ := json.Marshal(jobs.EventBy(c.actor()))
	s, err := a.cfg.Keys.EndSignIn(queue.DefaultTeam, id, signIn, c.actor(), actor)
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such sign-in of this key, or it has ended")
		return
	case a.notAbove(w, r, ask, err):
		return
	case err != nil:
		a.internal(w)
		return
	}
	a.keyUse.forget(s.ID)
	a.logKey("signin.ended id=%s key=%s why=%s", s.ID, s.Key, s.Why)
	if a.recordKeys() != nil {
		writeError(w, http.StatusInternalServerError, "the sign-in has ended, but the record could not be written")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *API) getKeyMade(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	turns, turnOns, found, err := a.cfg.Keys.OpenWork(queue.DefaultTeam, id)
	if err != nil {
		a.internal(w)
		return
	}
	if !found {
		writeError(w, http.StatusNotFound, "no such key")
		return
	}
	ks, ons, err := a.cfg.Keys.MadeBelow(queue.DefaultTeam, id)
	if err != nil {
		a.internal(w)
		return
	}
	c := callerOf(r)
	see := a.seenBy(c)
	views := func(ons []queue.On) []OnView {
		out := []OnView{}
		for _, on := range ons {
			if v, seen := see.onSeen(on); seen {
				out = append(out, v)
			}
		}
		return out
	}
	// An on is in one group: what a revoke ends does not go on.
	turnOns = slices.DeleteFunc(turnOns, func(on queue.On) bool {
		return slices.ContainsFunc(ons, func(o queue.On) bool { return o.ID == on.ID })
	})
	var below []queue.Key
	agentsBelow := []KeyAgent{}
	named := map[ids.AgentID]string{}
	if a.cfg.Agents != nil {
		for _, ag := range a.cfg.Agents.List() {
			named[ag.ID] = ag.Name
		}
	}
	ending := []string{id} // the keys it ends that c may read, for their sign-ins
	for _, k := range ks {
		switch name := named[k.Agent]; {
		case k.Agent == "":
			if k.ID != id && c.readsKey(k) {
				below, ending = append(below, k), append(ending, k.ID)
			}
		default:
			if name == "" {
				name = string(k.Agent)
			}
			if c.Decide(policy.Ask{Action: "getAgent", On: policy.Named(policy.Agent, name)}).Allow {
				agentsBelow = append(agentsBelow, KeyAgent{ID: k.Agent, Name: name, KeyID: k.ID})
				if k.ID != id { // an agent's own key is among them (MadeBelow)
					ending = append(ending, k.ID)
				}
			}
		}
	}
	automations, err := a.automationsOf(c, id, ks)
	if err != nil {
		a.internal(w)
		return
	}
	out := KeyMade{Ends: KeyEnds{Agents: agentsBelow, Automations: automations, Ons: views(ons)}, GoesOn: KeyGoesOn{Turns: []OpenTurn{}, Ons: views(turnOns)}}
	if a.cfg.Keys.Live(queue.DefaultTeam, id) == nil {
		if out.Ends.SignIns, err = a.cfg.Keys.CountSignIns(queue.DefaultTeam, ending); err != nil {
			a.internal(w)
			return
		}
	}
	if out.Ends.Keys, err = a.keyViews(below); err != nil {
		a.internal(w)
		return
	}
	for _, j := range turns {
		// One that waits does not start, so it does not go on.
		if queue.TurnState(j.State) == queue.TurnWorking && c.keepsIn("listTurns", turnSession(j)) {
			out.GoesOn.Turns = append(out.GoesOn.Turns, OpenTurn{ID: j.Turn, Session: turnSession(j), Agent: j.Spec.AgentID, State: queue.TurnState(j.State), Asked: j.Created})
		}
	}
	a.writeShown(w, c, http.StatusOK, &out, "listOns")
}

// automationsOf are the automations a revoke of key id, with the live keys below
// it, ends, by name, as c may read them.
func (a *API) automationsOf(c *caller, id string, below []queue.Key) ([]string, error) {
	names := []string{}
	if a.cfg.Store == nil || a.cfg.Queue == nil || a.keyEnded(id) {
		return names, nil
	}
	in := func(key string) bool {
		return key == id || slices.ContainsFunc(below, func(k queue.Key) bool { return k.ID == key })
	}
	all, err := a.liveAutomations()
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if in(m.KeyID) && c.keeps("getAutomation", policy.Named(policy.Automation, m.Name)) {
			names = append(names, m.Name)
		}
	}
	return names, nil
}

func (a *API) updateKey(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	data, err := io.ReadAll(r.Body)
	var body keyPatchBody
	if err != nil || !decodeObjectBytes(data, &body) || body.Version == nil || body.Policy == nil {
		writeError(w, http.StatusBadRequest, badKeyPatch)
		return
	}
	spec, msg := policyOf(body.Policy)
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return
	}
	c := callerOf(r)
	actor, _ := json.Marshal(jobs.EventBy(c.actor()))
	k, err := a.cfg.Keys.UpdateKey(queue.DefaultTeam, id, c.actor(), *body.Version, spec, actor, a.cfg.Now())
	refused := func(why string) {
		a.refuse(w, c, policy.Ask{Action: "updateKey", On: policy.Named(policy.KeyType, id)}, policy.Decision{Rule: why})
	}
	var stale *queue.KeyVersionError
	var widens *queue.KeyWidens
	var gap *policy.Gap
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, noKey)
		return
	case errors.As(err, &stale):
		writeJSON(w, http.StatusConflict, KeyStale{Error: "the key's policy changed since that version: read it again", Version: stale.Version})
		return
	case errors.As(err, &widens):
		refused("a key only narrows itself: " + widens.Why)
		return
	case errors.As(err, &gap):
		refused(gap.Error())
		return
	case errors.Is(err, queue.ErrNotAbove):
		refused("only the key itself, or a key above it, changes its policy")
		return
	case errors.Is(err, queue.ErrRootKey):
		refused("only the root key changes its own policy")
		return
	case err != nil:
		a.internal(w)
		return
	}
	a.logKey("key.updated id=%s version=%d", k.ID, k.Version)
	if a.recordKeys() != nil {
		writeError(w, http.StatusInternalServerError, keyChangedNotRecorded)
		return
	}
	v, err := a.keyView(k)
	if err != nil {
		a.internal(w)
		return
	}
	v.Warnings = spec.Warnings(a.existsFor(c))
	writeJSON(w, http.StatusOK, v)
}

func (a *API) revokeKey(w http.ResponseWriter, r *http.Request, id string) {
	if a.cfg.Keys == nil {
		writeError(w, http.StatusServiceUnavailable, noKeysHere)
		return
	}
	actor, _ := json.Marshal(jobs.EventBy(callerOf(r).actor()))
	k, err := a.cfg.Keys.RevokeKeyBy(queue.DefaultTeam, id, askedBy(r), actor)
	switch {
	case a.writeKeyEnded(w, r, err):
		return
	case errors.Is(err, queue.ErrNotFound):
		writeError(w, http.StatusNotFound, "no such key, or it is already revoked")
		return
	case a.notAbove(w, r, policy.Ask{Action: "revokeKey", On: policy.Named(policy.KeyType, id)}, err):
		return
	case err != nil:
		a.internal(w)
		return
	}
	a.keyUse.forget(k.ID)
	a.logKey("key.revoked id=%s why=asked", k.ID)
	if a.recordKeys() != nil {
		writeError(w, http.StatusInternalServerError, keyRevokedNotRecorded)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// notAbove refuses ask when err is queue.ErrNotAbove, and says whether it did.
func (a *API) notAbove(w http.ResponseWriter, r *http.Request, ask policy.Ask, err error) bool {
	if !errors.Is(err, queue.ErrNotAbove) {
		return false
	}
	a.refuse(w, callerOf(r), ask, policy.Decision{Rule: "a key changes and ends what is its own or below it, nothing else"})
	return true
}

// live says why c may send nothing more out through AgentBus, or nil: a key it belongs
// to was revoked, or its turn stopped (queue.Live). A cockpit sign-in is asked as its
// key. A step of a run has no turn of its
// own: it is live while each key its run belongs to is, and its run is open.
func (c *caller) live(a *API) error {
	if c.step != nil {
		if err := c.step.Open(); err != nil {
			return err
		}
	}
	own := cmp.Or(c.Turn, c.Acts, c.KeyID)
	if c.step != nil {
		own = c.step.key // the turn that started the run may have ended
	}
	for _, ref := range append([]string{own}, c.from.Owners...) {
		if a.cfg.Keys == nil || ref == "" {
			continue
		}
		if err := a.cfg.Keys.Live(queue.DefaultTeam, ref); err != nil {
			return err
		}
	}
	return nil
}

// withLive runs write while holding the key store's write transaction, only if
// r's caller may still act: every key it belongs to is live, and no run it is below was
// stopped (queue.WithLive). Control wires Config.Keys and
// Config.Queue to the same queue so this check and the queue's own
// checks read one table under one lock. When the service has no key store
// write runs directly. write must not
// call back into the queue or key store.
func (a *API) withLive(r *http.Request, write func() error) error {
	if a.cfg.Keys == nil {
		return write()
	}
	return a.cfg.Keys.WithLive(queue.DefaultTeam, askedBy(r), write)
}

// whileRuns is withLive for what a turn may still do once a key it belongs to has ended,
// since it may finish: write an event, have a package checked, and have a call the edge
// refuses recorded. None of it makes, changes or ends anything of AgentBus's. A step of
// a run is no turn that finishes, and is held as any caller is.
func (a *API) whileRuns(r *http.Request, write func() error) error {
	if c := callerOf(r); c.Turn != "" && c.step == nil {
		return write()
	}
	return a.withLive(r, write)
}

// writeRevoked writes 401 when err is queue.ErrTreeRevoked, and 409 when it is
// queue.ErrRunEnded: the caller's run was stopped, and it makes nothing more. It
// reports whether it wrote.
func writeRevoked(w http.ResponseWriter, err error) bool {
	if errors.Is(err, queue.ErrRunEnded) {
		writeError(w, http.StatusConflict, runOver)
		return true
	}
	if !errors.Is(err, queue.ErrTreeRevoked) {
		return false
	}
	writeError(w, http.StatusUnauthorized, "a valid bearer token is required")
	return true
}

// writeKeyEnded answers work that was refused because a key it needs has ended,
// and reports whether err was that. It is the one place that says so, for a
// turn, a key and an agent alike: 401 when it is the caller's own API key,
// revoked while the request was in flight, else 403 with the key (endedWhy). That is
// the key of the agent asked for, or one that the turn that asks belongs to, which finishes
// and makes nothing that outlives it, or one the work would belong to.
func (a *API) writeKeyEnded(w http.ResponseWriter, r *http.Request, err error) bool {
	if !errors.Is(err, queue.ErrTreeRevoked) && !errors.Is(err, queue.ErrMakerRevoked) {
		return writeRevoked(w, err) // of a stopped run, or not at all
	}
	if id := callerOf(r).KeyID; id != "" && a.cfg.Keys != nil && errors.Is(a.cfg.Keys.Live(queue.DefaultTeam, id), queue.ErrTreeRevoked) {
		return writeRevoked(w, queue.ErrTreeRevoked)
	}
	writeError(w, http.StatusForbidden, a.endedWhy(callerOf(r), err)+", so nothing new is started or made with it or below it")
	return true
}

const keyEndedWhy = "a key this needs has ended"

// endedWhy says that a key has ended, as err has it, and which one to a caller that
// may read that key. The key that ended may be far above the one it knows. An answer
// that goes into the record names none: others read it there.
func (a *API) endedWhy(c *caller, err error) string {
	var ended *queue.KeyEnded
	if !c.saved && errors.As(err, &ended) && a.seenBy(c).names("key", ended.ID, "") {
		return ended.Why()
	}
	return keyEndedWhy
}

// keyOf is the live key whose SHA-256 is sum, or whose cockpit sign-in's it is,
// with that sign-in's id. Both are asked the one question of a live key
// (queue.Key): a sign-in of an ended key is no key.
func (a *API) keyOf(sum [32]byte) (k queue.Key, signIn string, ok bool) {
	if a.cfg.Keys == nil {
		return queue.Key{}, "", false
	}
	hash := hex.EncodeToString(sum[:])
	if k, err := a.cfg.Keys.KeyByHash(hash); err == nil {
		return k, "", true
	}
	s, k, err := a.cfg.Keys.SignInByHash(hash)
	if err != nil {
		return queue.Key{}, "", false
	}
	return k, s.ID, true
}

// noteKeyUse notes a use of key id, and of its sign-in signIn when there is
// one, at most once a minute each (their last_used), once the request has been
// admitted.
func (a *API) noteKeyUse(id, signIn string) {
	if a.cfg.Keys == nil {
		return
	}
	now := a.cfg.Now()
	if a.keyUse.due(id, now) {
		_ = a.cfg.Keys.KeyUsed(id, now)
	}
	if signIn != "" && a.keyUse.due(signIn, now) {
		_ = a.cfg.Keys.SignInUsed(signIn, now)
	}
}

// keyUses is when each key's use was last written, so a key in steady use
// writes its last_used once a minute, not on every call.
type keyUses struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (u *keyUses) due(id string, now time.Time) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.last == nil {
		u.last = map[string]time.Time{}
	}
	minute := now.Truncate(time.Minute)
	if u.last[id].Equal(minute) {
		return false
	}
	u.last[id] = minute
	return true
}

func (u *keyUses) forget(id string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	delete(u.last, id)
}

// CallerNote is who a request came from, as the door resolved it, for the
// service log's line of the request: never a key's value, only its name,
// which control keeps.
type CallerNote struct {
	// Kind is person (an API key), agent (a turn's token), or "" when no
	// token was taken.
	Kind string
	// KeyName is the API key's name, for person.
	KeyName string
}

type noteKey struct{}

// NoteCaller gives r a note the door fills in once it resolves r's token.
func NoteCaller(r *http.Request) (*http.Request, *CallerNote) {
	n := &CallerNote{}
	return r.WithContext(context.WithValue(r.Context(), noteKey{}, n)), n
}

// noteCaller fills r's note, if it has one, with g's caller.
func noteCaller(r *http.Request, g run.Grant) {
	n, ok := r.Context().Value(noteKey{}).(*CallerNote)
	if !ok {
		return
	}
	if g.Turn != "" {
		n.Kind = event.ByAgent
		return
	}
	n.Kind, n.KeyName = event.ByPerson, g.KeyName
}
