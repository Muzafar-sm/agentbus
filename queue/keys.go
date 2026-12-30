package queue

// API keys (0.6.15, his call 2026-12-09). They are one tree: each key names
// the key that made it (made_by), up to the root, which names none. The root
// is the person's first key. A revoke marks one key, and every key below it is
// refused from its next use (live.go). An agent's key is one of them, with the
// agent's id and no value (agents.go). Every key has a name and a policy
// (policy.Spec): its own narrowing of the key above it, changed by UpdateKey
// with the version it was read at (DESIGN_policy.md, sections 6 and 7). It is
// shown once, kept only as its hash, and revocable. Any key may be revoked, the first and the last
// included, so a leaked key can always be shut off (his call, 2026-12-09):
// agentbus open on the machine is the way back in. A revoked key's row
// stays, with when it was revoked: the record names it on what it did.
//
// The person's first key is made at setup, or, on an upgrade, is the main
// token the data folder kept before (cmd/agentbus, firstKey). Where the person
// keeps a key is theirs: AgentBus keeps no key's value.

import (
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
)

// keysSchema makes the keys' table.
const keysSchema = `
-- A key (keys.go). Only its value's hash is kept. key_hash is NULL for a key
-- with no value: an agent's, or a root nobody holds. policy is the key's own
-- lines as JSON (policy.Spec, SpecColumn), never the worked-out result, and
-- version its version. made_by is the key that made it, NULL for a root only.
-- agent is the agent whose key it is. by_turn is the turn that asked for it,
-- when one did. made_actor and revoked_actor are who did it, as the record's
-- by; made_due and revoked_due mark an event the record is owed (due.go).
--
-- signin is retired (0.7.7): before it, a cockpit sign-in was a row here with
-- signin 1. A sign-in is now a credential of its key (signins.go), and nothing
-- writes the column. It stays only so that such a row of a data folder from
-- before is no key (isKeyRow): its token is refused, and it is never listed or
-- counted, while work that names it runs on. It goes at 1.0 (DESIGN_PRINCIPLES
-- #30: no migration code, and keys and tokens stay protected).
CREATE TABLE IF NOT EXISTS api_keys (
	id            TEXT PRIMARY KEY,
	team          TEXT NOT NULL REFERENCES teams(id),
	name          TEXT NOT NULL,
	signin        INTEGER NOT NULL DEFAULT 0,
	key_hash      TEXT UNIQUE,
	created       INTEGER NOT NULL,
	last_used     INTEGER,
	revoked       INTEGER,
	policy        TEXT NOT NULL,
	version       INTEGER NOT NULL DEFAULT 1,
	made_by       TEXT REFERENCES api_keys(id),
	by_turn       TEXT,
	agent         TEXT,
	made_actor    TEXT NOT NULL DEFAULT '',
	revoked_actor TEXT NOT NULL DEFAULT '',
	made_due      INTEGER,
	revoked_due   INTEGER,
	UNIQUE (id, agent),
	CHECK (agent IS NULL OR (key_hash IS NULL AND made_by IS NOT NULL))
);
-- One row per change of a key's policy: the key.updated event the record gets
-- (due.go). was is the policy it replaced, so the first change keeps the lines
-- the key was made with. due is its mark, cleared once the record holds it.
CREATE TABLE IF NOT EXISTS key_changes (
	seq     INTEGER PRIMARY KEY AUTOINCREMENT,
	id      TEXT NOT NULL UNIQUE,
	key     TEXT NOT NULL REFERENCES api_keys(id),
	time    INTEGER NOT NULL,
	version INTEGER NOT NULL,
	policy  TEXT NOT NULL,
	was     TEXT NOT NULL,
	actor   TEXT NOT NULL DEFAULT '',
	due     INTEGER
);
CREATE INDEX IF NOT EXISTS key_changes_key ON key_changes(key, seq);
`

// MaxKeyName bounds a key's name, in bytes.
const MaxKeyName = 64

// MaxKeys bounds the live keys at once (liveKeys). A key below a revoked one
// holds no place.
const MaxKeys = 200

var (
	// ErrKeyName: a name is empty, too long, or holds a character other than
	// a letter, a digit, a space or , . _ -.
	ErrKeyName = errors.New("queue: a key's name needs 1 to 64 letters, digits, spaces, commas, dots, dashes or underscores")
	// ErrTooManyKeys: MaxKeys keys are live.
	ErrTooManyKeys = errors.New("queue: too many keys; revoke one first")
	// ErrMakerRevoked: the key a new key or sign-in is made through (directly,
	// or by the sign-in code it made) is revoked, or is no key.
	ErrMakerRevoked = errors.New("queue: the key this was asked through is revoked")
)

// isKeyRow is the one test, as SQL, that a row of api_keys is a key: every row
// but a sign-in kept there before 0.7.7 (the retired column signin). The hash
// lookup at the door, the list of keys and their count ask it, so such a row
// gives no access and is never shown as a key.
const isKeyRow = `signin = 0`

// Key is an API key as it is listed: never its value or its hash.
type Key struct {
	ID       string     `json:"id" doc:"The key's id (key_ and 16 hex digits). DELETE /api/v0/keys/{id} revokes it."`
	Name     string     `json:"name" doc:"The name it was made with. The record names it on everything done with it."`
	Created  time.Time  `json:"created" doc:"When it was made."`
	LastUsed *time.Time `json:"last_used,omitempty" doc:"When it was last used, to the minute. Absent if it was never used."`
	// Policy is the key's own lines, as they were written; nil when they
	// cannot be read.
	Policy *policy.Spec `json:"policy,omitempty" doc:"The key's own policy: what it narrows of the key above it. allow absent keeps every line of that key; allow [] allows nothing. A request passes only if this key and every key above it (inherits) let it. Absent only when what is stored cannot be read: such a key allows nothing."`
	// Version is the policy's version, from 1.
	Version int `json:"version" doc:"The policy's version, from 1. PATCH /api/v0/keys/{id} sends the one it read."`
	// MadeBy is the key that made it: empty for the root only.
	MadeBy string `json:"made_by,omitempty" doc:"The key (key_...) that made it. For a key a Direct agent's turn made, that agent's key; for one made in the cockpit, the key the cockpit is signed in with. Absent for the root key only, the person's first key. Revoking a key ends every key made below it."`
	// Agent is the agent whose key it is (agents.go).
	Agent ids.AgentID `json:"agent,omitempty" doc:"For an agent's own key: the agent's id. Such a key is made with its agent and has no value: only the agent's turns act with it, and the commands they ask for, and they may do what it may, less what their mode takes away. Absent for every other key."`
	// ByTurn is the turn that asked for it, "" for none.
	ByTurn string `json:"by_turn,omitempty" doc:"The agent's turn that asked for the key. Absent for a key a key made, and for an agent's own."`
	// Chain is the key's policy chain, the root first, read by the walk that
	// found it live (KeyByHash, Key). Never listed.
	Chain []policy.Link `json:"-"`
}

// ValidKeyName says name may name a key: what the service log and the record
// may hold as it is.
func ValidKeyName(name string) bool {
	if name == "" || len(name) > MaxKeyName || !utf8.ValidString(name) || strings.TrimSpace(name) != name {
		return false
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != ' ' && r != '.' && r != ',' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

// CreateKey keeps a new key of team by its hash.
//
// spec is its own lines, and each allow line must be covered by every key above
// it (*policy.Gap). by is who makes it: the key that sent POST /api/v0/keys, or
// the Direct turn whose token sent it; nil when the person does with no key.
// The key's made_by is that caller's key (actingKey). It must not be ended,
// checked in the same transaction as the insert: a revoke that lands while the
// request is in flight, after the door let it in, still wins (found in review,
// 2026-12-09).
//
// Its key.created is due with it (due.go), as every key's is.
func (q *Queue) CreateKey(team, name string, spec policy.Spec, by *By, keyHash string, now time.Time) (Key, error) {
	return q.CreateKeyBy(team, name, spec, by, keyHash, nil, now)
}

// CreateKeyBy is CreateKey with actor, who asks, as the record's by.
func (q *Queue) CreateKeyBy(team, name string, spec policy.Spec, by *By, keyHash string, actor json.RawMessage, now time.Time) (k Key, err error) {
	if !ValidKeyName(name) {
		return Key{}, ErrKeyName
	}
	id, err := newKeyID()
	if err != nil {
		return Key{}, err
	}
	k = Key{ID: id, Name: name, Created: now.UTC(), Version: 1}
	if by != nil {
		k.ByTurn = by.Turn
	}
	err = q.tx(func(tx *sql.Tx) error {
		maker, err := q.makerOf(tx, team, by)
		if err != nil {
			return err
		}
		k.MadeBy, k.Policy = maker, &spec
		col, err := policyUnder(tx, team, maker, spec)
		if err != nil {
			return err
		}
		// Only live keys count: a key below a revoked one works nowhere, so
		// it holds no place (found in review, 2026-12-12).
		others, err := liveKeys(tx, team)
		if err != nil {
			return err
		}
		if len(others) >= MaxKeys {
			return ErrTooManyKeys
		}
		if _, err := tx.Exec(`INSERT INTO api_keys (id, team, name, key_hash, created, policy, made_by, by_turn, made_actor, made_due) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, `+nextDue+`)`,
			k.ID, team, name, keyHash, nanos(now), col, nullable(maker), nullable(k.ByTurn), string(actor)); err != nil {
			return fmt.Errorf("queue: keep key: %w", err)
		}
		return nil
	})
	if err != nil {
		return Key{}, err
	}
	q.tell()
	return k, nil
}

// makerOf is the key what by makes is made by (actingKey), read in the write's
// own transaction: ErrMakerRevoked when by, or a key it belongs to, has ended,
// or a turn no job holds asks. "" for the person with no key when the root
// was revoked.
func (q *Queue) makerOf(tx *sql.Tx, team string, by *By) (string, error) {
	maker, err := actingKey(tx, team, by.ref())
	if err != nil {
		return "", err
	}
	if err := q.askerLive(tx, team, by); errors.Is(err, ErrTreeRevoked) {
		return "", fmt.Errorf("%w: %w", ErrMakerRevoked, err) // it holds the key that ended
	} else if err != nil {
		return "", err
	}
	if maker == "" && by.ref() != "" {
		return "", ErrMakerRevoked // a turn no job holds makes nothing
	}
	return maker, nil
}

// policyUnder is spec as the column of a key made below maker, or a *policy.Gap
// when a key up maker's chain does not cover a line of it: you hand down only
// what you have. It is read in the write's own transaction, so a narrowing that
// lands first wins.
func policyUnder(tx *sql.Tx, team, maker string, spec policy.Spec) (string, error) {
	chain, err := chainOf(tx, team, maker)
	if err != nil {
		return "", err
	}
	if gap := policy.Covered(chain, spec); gap != nil {
		return "", gap
	}
	return SpecColumn(spec)
}

// rootOf is team's live root key: the one key made by none. "" when there is
// none yet, or it was revoked.
func rootOf(db rowReader, team string) (string, error) {
	var id string
	err := db.QueryRow(`SELECT id FROM api_keys WHERE team = ? AND made_by IS NULL AND revoked IS NULL ORDER BY created, id LIMIT 1`, team).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("queue: read key: %w", err)
	}
	return id, nil
}

// newRootTx makes a root that has no value, in place of one that was
// revoked. The agents the old root took with it stay ended.
func newRootTx(tx *sql.Tx, now time.Time) (string, error) {
	return valuelessKeyTx(tx, "root key", "", "", policy.Root(), nil, now)
}

// liveKeys are team's keys that work: keys (isKeyRow), not revoked, and live
// through the one walk (live). An agent's key is not one: agents have a bound
// of their own.
func liveKeys(tx *sql.Tx, team string) ([]string, error) {
	ids, err := column(tx, `SELECT id FROM api_keys WHERE team = ? AND `+isKeyRow+` AND agent IS NULL AND revoked IS NULL`, team)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, id := range ids {
		switch err := live(tx, team, []string{id}); {
		case errors.Is(err, ErrTreeRevoked):
		case err != nil:
			return nil, err
		default:
			out = append(out, id)
		}
	}
	return out, nil
}

// HasKeys says team has ever had a key, revoked or not: false only before
// its first key is made.
func (q *Queue) HasKeys(team string) (bool, error) {
	var n int
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM api_keys WHERE team = ?`, team).Scan(&n); err != nil {
		return false, fmt.Errorf("queue: count keys: %w", err)
	}
	return n > 0, nil
}

// KeyHashes are the hashes of every key and sign-in team ever had, ended or
// not: a start pins them for redaction (cmd/agentbus, pinKeyHashes).
func (q *Queue) KeyHashes(team string) ([]string, error) {
	rows, err := q.db.Query(`SELECT key_hash FROM api_keys WHERE team = ?1 AND key_hash IS NOT NULL
		UNION ALL SELECT token_hash FROM signins WHERE team = ?1`, team)
	if err != nil {
		return nil, fmt.Errorf("queue: read keys: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("queue: read keys: %w", err)
		}
		out = append(out, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("queue: read keys: %w", err)
	}
	return out, nil
}

// KeyByHash is the key not revoked whose hash this is, or ErrNotFound.
func (q *Queue) KeyByHash(keyHash string) (Key, error) {
	k, err := q.key(`key_hash = ? AND revoked IS NULL AND `+isKeyRow, keyHash)
	if err != nil {
		return k, err
	}
	// Live only while every key above it is (live): a key below
	// a revoked one is refused here, at its use, however it was made.
	// The same walk gives its policy chain.
	return q.withChain(DefaultTeam, k)
}

// Key is team's key id with its chain, or ErrNotFound when no live key has it.
func (q *Queue) Key(team, id string) (Key, error) {
	k, err := q.key(`team = ? AND id = ? AND revoked IS NULL AND `+isKeyRow, team, id)
	if err != nil {
		return k, err
	}
	return q.withChain(team, k)
}

func (q *Queue) withChain(team string, k Key) (Key, error) {
	var err error
	if k.Chain, err = chainOf(q.rd, team, k.ID); errors.Is(err, ErrTreeRevoked) {
		return Key{}, ErrNotFound
	} else if err != nil {
		return Key{}, err
	}
	return k, nil
}

func scanKey(sc interface{ Scan(...any) error }) (Key, error) {
	var k Key
	var created int64
	var used sql.NullInt64
	var madeBy, agent, byTurn sql.NullString
	var col string
	if err := sc.Scan(&k.ID, &k.Name, &created, &used, &col, &madeBy, &agent, &k.Version, &byTurn); err != nil {
		return k, err
	}
	k.Policy = specOfColumn(col)
	k.MadeBy, k.Agent, k.ByTurn = madeBy.String, ids.AgentID(agent.String), byTurn.String
	k.Created = time.Unix(0, created).UTC()
	if used.Valid {
		u := time.Unix(0, used.Int64).UTC()
		k.LastUsed = &u
	}
	return k, nil
}

func (q *Queue) key(where string, args ...any) (Key, error) {
	k, err := scanKey(q.rd.QueryRow(`SELECT `+keyCols+` FROM api_keys WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	if err != nil {
		return k, fmt.Errorf("queue: read key: %w", err)
	}
	return k, nil
}

// Keys are team's keys not revoked, oldest first.
func (q *Queue) Keys(team string) ([]Key, error) {
	rows, err := q.db.Query(`SELECT `+keyCols+` FROM api_keys WHERE team = ? AND revoked IS NULL AND `+isKeyRow+` ORDER BY created, rowid`, team)
	if err != nil {
		return nil, fmt.Errorf("queue: list keys: %w", err)
	}
	defer rows.Close()
	var all []Key
	for rows.Next() {
		k, err := scanKey(rows)
		if err != nil {
			return nil, fmt.Errorf("queue: list keys: %w", err)
		}
		all = append(all, k)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("queue: list keys: %w", err)
	}
	// The keys that work: those that are live (live).
	out := []Key{}
	for _, k := range all {
		switch err := q.Live(team, k.ID); {
		case errors.Is(err, ErrTreeRevoked):
		case err != nil:
			return nil, err
		default:
			out = append(out, k)
		}
	}
	return out, nil
}

var (
	// ErrNotAbove: a key, and what belongs to one (an agent, an automation, an on), is
	// changed and ended by that key or by one above it.
	ErrNotAbove = errors.New("queue: only the key itself or a key above it changes or ends it")
	// ErrRootKey: the root key's policy is changed by the root key alone.
	ErrRootKey = errors.New("queue: only the root key changes its own policy")
)

// KeyVersionError: a change named a version that is not the one in force,
// Version.
type KeyVersionError struct{ Version int }

func (e *KeyVersionError) Error() string {
	return fmt.Sprintf("queue: the key's policy is at version %d", e.Version)
}

// KeyWidens: a key asked for more than it holds now, for itself.
type KeyWidens struct{ Why string }

func (e *KeyWidens) Error() string { return "queue: " + e.Why }

// KeyName is the name of team's key id, a revoked one's too: a line may name a
// key by it, and the record names keys that have ended. ErrNotFound for none.
func (q *Queue) KeyName(team, id string) (string, error) {
	var name string
	err := q.rd.QueryRow(`SELECT name FROM api_keys WHERE team = ? AND id = ?`, team, id).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("queue: read key: %w", err)
	}
	return name, nil
}

// UpdateKey gives team's key id the policy spec, if it is still at version,
// asked by by (DESIGN_policy.md, section 6), in one
// transaction. The key itself may only narrow (*KeyWidens). A key above it
// may set anything the keys above id cover (*policy.Gap), so it can give back
// what it took away. The root key changes its own as it likes. No other key
// changes it (ErrNotAbove, ErrRootKey).
//
// Its key.updated is due with it, one for each change (key_changes). actor is
// who asks, as the record's by.
func (q *Queue) UpdateKey(team, id string, by *By, version int, spec policy.Spec, actor json.RawMessage, now time.Time) (Key, error) {
	var out Key
	err := q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		acts, err := actingKey(tx, team, by.ref())
		if err != nil {
			return err
		}
		out, err = scanKey(tx.QueryRow(`SELECT `+keyCols+` FROM api_keys WHERE team = ? AND id = ? AND revoked IS NULL AND `+isKeyRow, team, id))
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("queue: read key: %w", err)
		}
		chain, err := chainOf(tx, team, id)
		if errors.Is(err, ErrTreeRevoked) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		above := chain[:len(chain)-1]
		self := acts == id
		switch {
		case out.MadeBy == "" && !self:
			return ErrRootKey
		case !self && !slices.ContainsFunc(above, func(l policy.Link) bool { return l.Key == acts }):
			return ErrNotAbove
		}
		if out.Version != version {
			return &KeyVersionError{Version: out.Version}
		}
		if self && out.MadeBy != "" {
			if out.Policy == nil {
				return &KeyWidens{Why: "the key's policy cannot be read; a key above it sets a new one"}
			}
			if why := policy.Narrows(*out.Policy, spec); why != "" {
				return &KeyWidens{Why: why}
			}
		}
		if gap := policy.Covered(above, spec); gap != nil {
			return gap
		}
		if err := setLinesTx(tx, team, id, spec, actor, now); err != nil {
			return err
		}
		out.Policy, out.Version = &spec, version+1
		out.Chain = append(slices.Clone(above), policy.Link{Key: id, Spec: &spec})
		return nil
	})
	if err != nil {
		return Key{}, err
	}
	q.tell()
	return out, nil
}

// setLinesTx gives key id the lines spec, under its next version, with its
// key.updated due.
func setLinesTx(tx *sql.Tx, team, id string, spec policy.Spec, actor json.RawMessage, now time.Time) error {
	col, err := SpecColumn(spec)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO key_changes(id, key, time, version, policy, was, actor, due) SELECT ?, id, ?, version + 1, ?, policy, ?, `+nextDue+` FROM api_keys WHERE team = ? AND id = ?`,
		NewID("evt_"), nanos(now), col, string(actor), team, id); err != nil {
		return fmt.Errorf("queue: write key change: %w", err)
	}
	if _, err := tx.Exec(`UPDATE api_keys SET policy = ?, version = version + 1 WHERE team = ? AND id = ?`, col, team, id); err != nil {
		return fmt.Errorf("queue: write key: %w", err)
	}
	return nil
}

// MadeBelow is what a revoke of team's key id would end: the live keys below
// it, the agents' own among them (id itself too when it is one), oldest first, and the
// ons that belong to it or to one of them.
func (q *Queue) MadeBelow(team, id string) (keys []Key, ons []On, err error) {
	all, err := q.Keys(team)
	if err != nil {
		return nil, nil, err
	}
	in := map[string]bool{id: true}
	for grew := true; grew; {
		grew = false
		for _, k := range all {
			if !in[k.ID] && in[k.MadeBy] {
				in[k.ID], grew = true, true
			}
		}
	}
	keys, ons = []Key{}, []On{}
	for _, k := range all {
		if in[k.ID] && (k.ID != id || k.Agent != "") {
			keys = append(keys, k)
		}
	}
	live, err := q.ListOns(team)
	if err != nil {
		return nil, nil, err
	}
	for _, on := range live {
		if !Listed(on.Event) {
			continue
		}
		of, err := q.onKeys(on)
		if err != nil {
			return nil, nil, err
		}
		if slices.ContainsFunc(of, func(key string) bool { return in[key] }) {
			ons = append(ons, on)
		}
	}
	return keys, ons, nil
}

// onKeys are the keys on belongs to.
func (q *Queue) onKeys(on On) ([]string, error) {
	of, err := column(q.rd, `SELECT name FROM carries WHERE id = ? AND kind = 'key'`, on.ID)
	if err != nil || len(of) > 0 {
		return of, err
	}
	// Made before ons carried their keys: what it names.
	return keysOf(q.rd, on.Team, cmp.Or(on.AsksWith(), on.Maker.Ref()))
}

// openOfKeySQL reads a key's turns not over yet by the index on the key their
// job names (addColumns), which it must use: never a scan of the jobs.
var openOfKeySQL = `SELECT ` + jobCols + ` FROM jobs INDEXED BY jobs_maker_key
	WHERE json_extract(links, '$.key_id') = ? AND turn IS NOT NULL AND team = ? AND kind = '` + KindTurn + `' AND ended IS NULL
	ORDER BY created, rowid`

// OpenWork is the work team's key id is named on that is not over: the turns
// that run or wait, oldest first, and the live ons those turns registered.
// Nothing is stopped by reading it. A revoked key's is read too, since that
// is when a person looks for what to stop; found is false for an id no key
// ever had.
func (q *Queue) OpenWork(team, id string) (turns []Job, ons []On, found bool, err error) {
	turns, ons = []Job{}, []On{}
	if err := q.rd.QueryRow(`SELECT EXISTS(SELECT 1 FROM api_keys WHERE id = ? AND team = ? AND `+isKeyRow+`)`, id, team).Scan(&found); err != nil {
		return nil, nil, false, fmt.Errorf("queue: read key: %w", err)
	}
	if !found {
		return turns, ons, false, nil
	}
	rows, err := q.rd.Query(openOfKeySQL, id, team)
	if err != nil {
		return nil, nil, false, fmt.Errorf("queue: read jobs: %w", err)
	}
	of := map[string]bool{}
	for rows.Next() {
		j, err := scanJob(rows)
		if err != nil {
			rows.Close()
			return nil, nil, false, fmt.Errorf("queue: read jobs: %w", err)
		}
		turns, of[j.Turn] = append(turns, j), true
	}
	if err := closeRows(rows); err != nil {
		return nil, nil, false, fmt.Errorf("queue: read jobs: %w", err)
	}
	if len(turns) == 0 {
		return turns, ons, true, nil
	}
	live, err := q.ListOns(team)
	if err != nil {
		return nil, nil, false, err
	}
	for _, on := range live {
		if Listed(on.Event) && of[on.Maker.Turn] {
			ons = append(ons, on)
		}
	}
	return turns, ons, true, nil
}

// RevokeKey stops team's key id from working, whichever key it is. Its row
// stays. A key already revoked, or none of that id, is ErrNotFound.
func (q *Queue) RevokeKey(team, id string) (Key, error) {
	return q.RevokeKeyBy(team, id, nil, nil)
}

// RevokeKeyBy is RevokeKey asked by by: checked in the
// same transaction before id is revoked, so a caller whose own key was revoked
// first gets ErrTreeRevoked and revokes nothing. Revoking one's own live key
// still succeeds, because by is checked first. A key ends itself and those below it,
// no other (ErrNotAbove); by nil is AgentBus itself. actor is who asks, as the
// record's by.
//
// A revoke marks the one key, and ends the ons that belong to it or to a key below it
// (endKeyOnsTx). It and every key below it are refused from their next use, because
// their chain reaches it, and so is what work of theirs sends, makes or would start
// (live.go). No running turn is stopped.
func (q *Queue) RevokeKeyBy(team, id string, by *By, actor json.RawMessage) (Key, error) {
	var k Key
	err := q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		rules := rules(tx, team, by, []string{id})
		var err error
		if k, err = q.revokeTx(tx, team, id, actor); err != nil {
			return err // a key that is not there, first of all
		}
		return rules
	})
	if err == nil {
		q.tell()
	}
	return k, err
}

// Rules is nil when by may change or end what belongs to
// keys: the key it acts with is one of them, or above one. ErrNotAbove when not. What
// belongs to no key is anyone's, and by nil is AgentBus itself. A KeyEnded when by may
// change nothing any more. Who made a key never changes, so it may be asked before the
// write, which asks again whether by is live.
func (q *Queue) Rules(team string, by *By, keys []string) error {
	if err := q.askerLive(q.rd, team, by); err != nil {
		return err
	}
	return rules(q.rd, team, by, keys)
}

func rules(db rowReader, team string, by *By, keys []string) error {
	if by.ref() == "" || len(keys) == 0 {
		return nil
	}
	acts, err := actingKey(db, team, by.ref())
	if err != nil {
		return err
	}
	for _, key := range keys {
		if ok, err := covers(db, team, acts, key); ok || err != nil {
			return err
		}
	}
	return ErrNotAbove
}

// covers says key above is key id, or one above it.
func covers(db rowReader, team, above, id string) (ok bool, err error) {
	if above == "" {
		return false, nil
	}
	if err = db.QueryRow(`WITH RECURSIVE up(id) AS (SELECT ?1 UNION SELECT k.made_by FROM up CROSS JOIN api_keys k ON k.id = up.id AND k.team = ?2)
		SELECT EXISTS (SELECT 1 FROM up WHERE id = ?3)`, id, team, above).Scan(&ok); err != nil {
		return false, fmt.Errorf("queue: read the keys above a key: %w", err)
	}
	return ok, nil
}

// revokeTx marks key id revoked, and its key.revoked due, and ends the ons that belong
// to it or to a key below it. Its time is read here, under the lock, so of
// two ends the first is never the later.
func (q *Queue) revokeTx(tx *sql.Tx, team, id string, actor json.RawMessage) (Key, error) {
	now := q.now()
	k, err := scanKey(tx.QueryRow(`SELECT `+keyCols+` FROM api_keys WHERE id = ? AND team = ? AND revoked IS NULL AND `+isKeyRow, id, team))
	if errors.Is(err, sql.ErrNoRows) {
		return k, ErrNotFound
	}
	if err != nil {
		return k, fmt.Errorf("queue: read key: %w", err)
	}
	if _, err := tx.Exec(`UPDATE api_keys SET revoked = ?, revoked_actor = ?, revoked_due = `+nextDue+` WHERE id = ?`, nanos(now), string(actor), id); err != nil {
		return k, fmt.Errorf("queue: revoke key: %w", err)
	}
	return k, endKeyOnsTx(tx, team, id, now)
}

// KeyUsed notes that key id was used at now, to the minute.
func (q *Queue) KeyUsed(id string, now time.Time) error {
	at := now.UTC().Truncate(time.Minute)
	_, err := q.db.Exec(`UPDATE api_keys SET last_used = ? WHERE id = ? AND revoked IS NULL AND (last_used IS NULL OR last_used < ?)`,
		nanos(at), id, nanos(at))
	if err != nil {
		return fmt.Errorf("queue: note key use: %w", err)
	}
	return nil
}

// keyCols are the columns scanKey reads, in its order.
const keyCols = `id, name, created, last_used, policy, made_by, agent, version, by_turn`

// nullable is s as a column value: NULL when empty.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// closeRows closes rows and says the iteration's own error too: Close can
// answer nil after a read that stopped early.
func closeRows(rows *sql.Rows) error {
	iterErr := rows.Err()
	return errors.Join(iterErr, rows.Close())
}
