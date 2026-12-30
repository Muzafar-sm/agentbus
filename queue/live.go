package queue

// Whether a key is live: the one answer, here (his rule, 2026-12-10; keys only
// since 0.7.3, DESIGN_policy.md section 5).
//
// A key is live only while every key above it is: the key that made it
// (made_by), and so on up to the root. It is checked when the key is used, so
// a revoke marks one key, and that key and every key below it are refused from
// their next use.
//
// What a key makes belongs to it. So work belongs to the key it acts with, its agent's
// (Spec.AgentKey), or, for a command, its caller's (callerKey), and to every key that who
// asked for it belongs to, all the way up: each is written with the work as it is made
// (carries.go), and nothing walks up the chain later. A cockpit sign-in is a credential of
// its key, so what is asked through one is asked by that key (signins.go).
//
// Once one of them has ended, the work sends nothing more out through AgentBus (Live),
// makes, changes and ends nothing (runsFor, askerLive), and does not start when it waits
// (jobLive). That is all the end of a key means for it: a turn that runs is not told to
// stop. It may finish: it reads, writes events and takes its folder's changes into its
// files until it ends (jobs/tokens.go), and its runner hands in what it did.
//
// What it may do is its agent's key's lines and those of every key above it
// (Chain). Start pins them on the attempt, so a turn keeps the lines it started
// with, and a change of a key reaches its agent's next turn.
//
// Prior art: a macaroon, a Biscuit token and a UCAN hold only while every
// link of their delegation chain holds, checked at use.
//
// Cost: one point read by primary key per key up the chain, each read once.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/staysup/agentbus/policy"
)

// ErrTreeRevoked: the key, or one above it, is revoked. The error that says
// so holds the key: KeyEnded.
var ErrTreeRevoked = errors.New("queue: " + keyEnded)

// keyEnded is why work was refused, in words fit for the person. It names no key:
// it is stored, with a job or a delivery, for readers nobody checked.
const keyEnded = "a key this needs has ended"

// KeyEnded is ErrTreeRevoked with the key that ended: the revoked one, which
// may be above the key that was used, and of several the first that ended.
type KeyEnded struct {
	ID, Name string
	at       int64
}

func (e *KeyEnded) Error() string { return ErrTreeRevoked.Error() }

// Why names the key: only for an answer to a caller that may read it (the API's
// endedWhy), never for a text that is kept.
func (e *KeyEnded) Why() string {
	if e.Name == "" {
		return "the key " + e.ID + " has ended"
	}
	return "the key " + e.ID + " (" + e.Name + ") has ended"
}

// Is says a KeyEnded is ErrTreeRevoked.
func (e *KeyEnded) Is(target error) bool { return target == ErrTreeRevoked }

// rowReader is a *sql.DB or a *sql.Tx.
type rowReader interface {
	QueryRow(query string, args ...any) *sql.Row
}

// ErrTurnStopped: the turn was asked to stop. Its runner may not have heard yet.
var ErrTurnStopped = errors.New("queue: the turn was stopped")

// Live says whether caller ref may still send something out through AgentBus:
// ErrTreeRevoked (a KeyEnded) when key ref, or one turn ref belongs to, or one above
// it, is revoked, and ErrTurnStopped when turn ref was stopped, whoever started it and
// whoever stopped it, from the moment its job is marked. It is asked just before each
// request to an outside service (integration.Edge.Live) and each model call
// control relays (gateway.Relayed.Live). Such a turn still ends: its runner
// hands in its record and its changes with the runner's own token, and nothing
// asks this for them.
//
// It reads through the readers (readsOffTheWriter): a revoke or a stop is seen
// once it commits, and the check never waits in the writer's line.
func (q *Queue) Live(team, ref string) error {
	if ref == "" || isKey(ref) {
		return live(q.rd, team, []string{ref})
	}
	keys, stopped, err := jobKeys(q.rd, team, "turn", ref)
	switch {
	case err != nil:
		return err
	case stopped:
		return ErrTurnStopped
	}
	return live(q.rd, team, keys)
}

// KeysLive says a KeyEnded when one of keys, or one above it, has ended: of several,
// the first that did. It may be asked in a hold of the queue's lock (WithLive, Stop),
// where no key ends.
func (q *Queue) KeysLive(team string, keys []string) error { return live(q.rd, team, keys) }

// WithLive runs fn while holding the queue's write transaction, only if by may
// still act (askerLive); nil is AgentBus itself, which always may. Because the queue's
// transactions take the immediate write lock on its one connection, no revoke
// can commit between the check and fn returning, so a write to another store
// inside fn is atomic against revocation. Keep fn short (it shares the queue's
// single writer connection with other calls) and never call back into the
// queue from fn.
func (q *Queue) WithLive(team string, by *By, fn func() error) error {
	return q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		return fn()
	})
}

// askerLive is runsFor of what by asks for, when only whether it may is asked: a
// KeyEnded when a key it belongs to has ended, and ErrRunEnded when a run it is below
// was stopped. Such a caller makes, changes and ends nothing. Every write a caller asks
// for asks this in its own transaction, or runsFor itself, of a By or a Maker and never
// of an id: an id is one key of the several a caller may belong to
// (TestNoWriteTakesItsCallerAsAnID).
func (q *Queue) askerLive(db reader, team string, by *By) error {
	_, err := q.runsFor(db, team, by.cause())
	return err
}

// live walks up from the keys in refs, and says KeyEnded when one is revoked: of
// several, the one that ended first, which is the cause. A key no row holds has
// ended too. A ref that is no key, a running turn's id, is passed over: what asks for
// the keys it belongs to asks keysOf first.
func live(db rowReader, team string, refs []string) error {
	seen, first := map[string]bool{}, error(nil)
	for _, ref := range refs {
		_, err := walkUp(db, team, ref, seen)
		if err != nil && !errors.Is(err, ErrTreeRevoked) {
			return err
		}
		first = endedFirst(first, err)
	}
	return first
}

// endedFirst is which of a and b, a KeyEnded or nil, ended first.
func endedFirst(a, b error) error {
	var x, y *KeyEnded
	if !errors.As(a, &x) || errors.As(b, &y) && y.at < x.at {
		return b
	}
	return a
}

// isKey says ref is a key's id, and not a turn's.
func isKey(ref string) bool { return strings.HasPrefix(ref, "key_") }

// walkUp is the one walk up a key's makers: live asks it, and chainOf reads
// each key's lines from it, so what says a key works and what says what it may
// do are the same read. It gives the links it read, key's own first, or the
// KeyEnded of the one that ended first, and stops at one in seen.
func walkUp(db rowReader, team, key string, seen map[string]bool) (up []policy.Link, err error) {
	var ended error
	for isKey(key) && !seen[key] {
		seen[key] = true
		var revoked sql.NullInt64
		var name, col string
		var madeBy sql.NullString
		err := db.QueryRow(liveKeySQL, team, key).Scan(&revoked, &name, &madeBy, &col)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, endedFirst(ended, &KeyEnded{ID: key, at: math.MaxInt64})
		case err != nil:
			return nil, fmt.Errorf("queue: read key: %w", err)
		case revoked.Valid:
			ended = endedFirst(ended, &KeyEnded{ID: key, Name: name, at: revoked.Int64})
		}
		up = append(up, policy.Link{Key: key, Spec: specOfColumn(col)})
		key = madeBy.String
	}
	if ended != nil {
		return nil, ended
	}
	return up, nil
}

const liveKeySQL = `SELECT revoked, name, made_by, policy FROM api_keys WHERE team = ? AND id = ?`

// chainOf is key's policy chain as it is now, the root first; a KeyEnded when
// it, or a key above it, is revoked. No key is no chain, which policy.Decide
// refuses.
func chainOf(db rowReader, team, key string) ([]policy.Link, error) {
	up, err := walkUp(db, team, key, map[string]bool{})
	slices.Reverse(up)
	return up, err
}

// Chain is the policy chain ref acts under, a key's id or a turn's, the root
// first. A key's is its own and that of every key above it. A turn's is its
// agent's key's: as it was when the turn started, while the turn runs, and
// before that as it is now.
func (q *Queue) Chain(team, ref string) ([]policy.Link, error) {
	if ref == "" || isKey(ref) {
		return chainOf(q.rd, team, ref)
	}
	if chain, err := pinned(q.rd, team, ref); err != nil || len(chain) > 0 {
		return chain, err
	}
	key, err := keyOfTurn(q.rd, team, ref)
	if err != nil {
		return nil, err
	}
	return chainOf(q.rd, team, key)
}

// pinned is the chain turn started with, while its attempt runs; none for a
// turn that is not running, or that pinned nothing.
func pinned(db rowReader, team, turn string) ([]policy.Link, error) {
	var raw sql.NullString
	err := db.QueryRow(pinnedSQL, team, turn).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("queue: read attempt: %w", err)
	case !raw.Valid || raw.String == "":
		return nil, nil
	}
	var chain []policy.Link
	if err := json.Unmarshal([]byte(raw.String), &chain); err != nil || len(chain) == 0 {
		// Lines that cannot be read allow nothing, as a key's (specOfColumn);
		// never the key's lines as they are now.
		return []policy.Link{{Key: "turn_start"}}, nil
	}
	return chain, nil
}

const pinnedSQL = `SELECT a.lines FROM jobs j JOIN attempts a ON a.id = j.attempt WHERE j.team = ? AND j.turn = ? AND a.state = 'running'`

// pinLines pins on attempt the lines the turn of job j starts with, in the
// transaction that starts it and found its keys live, and answers them.
func pinLines(tx *sql.Tx, j Job, attempt string) ([]policy.Link, error) {
	chain, err := chainOf(tx, j.Team, j.Spec.AgentKey)
	if err != nil {
		return nil, err
	}
	b, err := json.Marshal(chain)
	if err != nil {
		return nil, fmt.Errorf("queue: write attempt: %w", err)
	}
	if _, err := tx.Exec(`UPDATE attempts SET lines = ? WHERE id = ?`, string(b), attempt); err != nil {
		return nil, fmt.Errorf("queue: write attempt: %w", err)
	}
	return chain, nil
}

// onMayStart is why an on of maker may not start a turn on spec's agent, or
// "": the check POST /api/v0/turns makes for its caller, asked with the on's
// own key: the one that registered it, or its turn's agent's. An on of nobody
// has no lines to ask by.
func (q *Queue) onMayStart(team string, maker Maker, spec Spec) (string, error) {
	if maker.Ref() == "" {
		return "", nil
	}
	key, err := actingKey(q.rd, team, maker.Ref())
	if err != nil || key == "" {
		return "", err
	}
	chain, err := chainOf(q.rd, team, key)
	if errors.Is(err, ErrTreeRevoked) {
		return keyEnded + ", so the result was not delivered", nil
	}
	if err != nil {
		return "", err
	}
	name := spec.AgentName
	if name == "" {
		name = string(spec.AgentID)
	}
	if d := policy.Decide(chain, policy.Ask{Action: "startTurn", On: policy.Named(policy.Agent, name)}); !d.Allow {
		return "the policy refuses startTurn: " + d.Line(), nil
	}
	return "", nil
}

// specOfColumn is a key's own lines as its policy column holds them, written
// by SpecColumn. Text that is no policy is nil: lines that cannot be read,
// which allow nothing.
func specOfColumn(col string) *policy.Spec {
	var s policy.Spec
	if err := json.Unmarshal([]byte(col), &s); err != nil {
		return nil
	}
	return &s
}

// SpecColumn is spec as a key's policy column holds it, the one way a policy is
// kept.
func SpecColumn(spec policy.Spec) (string, error) {
	b, err := json.Marshal(spec)
	if err != nil {
		return "", fmt.Errorf("queue: key policy: %w", err)
	}
	return string(b), nil
}

// askerTurn is the turn that asks for the work with links l, a folder job too, or
// made the on that delivers it; "" when none does. A retry is asked by no turn.
func askerTurn(l Links) string {
	turn := ""
	switch {
	case l.Retry != nil:
	case l.MadeBy != "":
		turn = l.MadeBy
	case l.ApplyBy != nil:
		turn = l.ApplyBy.Turn
	case l.Chain != nil:
		turn = l.Chain.By
	}
	if isKey(turn) {
		return ""
	}
	return turn
}

// actsForAgent says a job of kind runs with an agent's key: a turn, and a
// command a turn handed over.
func actsForAgent(kind string) bool { return kind == KindTurn || kind == KindExec }

// jobKeys are the keys the job of team whose column by, its id or its turn, is ref
// belongs to, none for no job, and whether it was stopped: one read by its index. It
// carries them all (carries.go). One made before jobs did carries none, or those of its
// run alone, so the two its job names always count: the key it acts with and the one it
// was asked with.
func jobKeys(db rowReader, team, by, ref string) (keys []string, stopped bool, err error) {
	var own, asked, carried string
	err = db.QueryRow(jobKeysSQL+by+` = ? AND team = ?`, ref, team).Scan(&stopped, &own, &asked, &carried)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err == nil {
		err = json.Unmarshal([]byte(carried), &keys)
	}
	if err != nil {
		return nil, false, fmt.Errorf("queue: read job: %w", err)
	}
	named, err := keysOf(db, team, asked)
	if err != nil {
		return nil, false, err
	}
	for _, k := range append(named, own) {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	return keys, stopped, nil
}

const jobKeysSQL = `SELECT cancel, COALESCE(json_extract(spec, '$.agent_key'), ''), COALESCE(json_extract(links, '$.key_id'), json_extract(links, '$.apply_by.key_id'), ''),
	(SELECT json_group_array(name) FROM carries WHERE id = jobs.id AND kind = 'key') FROM jobs WHERE `

// keysOf are the keys that what caller ref makes belongs to: a turn's (jobKeys), or a
// key itself. Work asked through a sign-in from before 0.7.7 names that sign-in's row,
// which is no key (isKeyRow): it belongs to the key the row was made by, so it goes on
// whether or not the browser was signed out since.
func keysOf(db rowReader, team, ref string) (keys []string, err error) {
	if ref == "" {
		return nil, nil
	}
	if !isKey(ref) {
		keys, _, err = jobKeys(db, team, "turn", ref)
		return keys, err
	}
	err = db.QueryRow(`SELECT made_by FROM api_keys WHERE team = ? AND id = ? AND made_by IS NOT NULL AND NOT (`+isKeyRow+`)`, team, ref).Scan(&ref)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("queue: read key: %w", err)
	}
	return []string{ref}, nil
}

// TurnKeys are the keys turn belongs to (jobKeys).
func (q *Queue) TurnKeys(team, turn string) ([]string, error) { return keysOf(q.rd, team, turn) }

// jobLive says why job id of team may not run now: a KeyEnded when a key it belongs
// to has ended (jobKeys), or nil.
func jobLive(tx *sql.Tx, team, id string) error {
	var kind, own string
	err := tx.QueryRow(`SELECT kind, COALESCE(json_extract(spec, '$.agent_key'), '') FROM jobs WHERE id = ? AND team = ?`, id, team).Scan(&kind, &own)
	if errors.Is(err, sql.ErrNoRows) || err == nil && own == "" && actsForAgent(kind) {
		return ErrTreeRevoked // no key to act with: it never runs
	}
	if err != nil {
		return fmt.Errorf("queue: read job: %w", err)
	}
	keys, _, err := jobKeys(tx, team, "id", id)
	if err != nil {
		return err
	}
	return live(tx, team, keys)
}
