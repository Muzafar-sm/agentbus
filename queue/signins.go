package queue

// Cockpit sign-ins (0.7.7). A key owns what is made with it; a sign-in is a
// credential of a key, so a browser can hold the key without its value. A
// key may have several, each made by the one-time sign-in link (POST
// /api/v0/signin) from a code the key made, or that agentbus open made for the
// root key. A sign-in has no policy and owns nothing: what it asks is asked by
// its key, and the record names the key, with the sign-in beside it (By.SignIn).
// Ending one ends that browser's access and nothing else. It works only while
// its key does: the door asks of its key the one question it asks of every key
// (KeyByHash, Key), so ending the key, or one above it, ends its sign-ins.
//
// Only the secret's hash is kept. A key holds at most MaxSignIns live ones:
// one more ends the one used longest ago, in the same transaction.
//
// Prior art: an OAuth refresh token or a session of a GitHub account is a
// credential of one principal, listed and revoked on its own, with no rights
// of its own.

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// signInsSchema makes the sign-ins' table. key is the key it is a credential
// of. token_hash is the hash of its token, never the token. ended is when
// it ended, and ended_why why: ended (asked for) or limit (one more sign-in of
// its key, past MaxSignIns). made_actor and ended_actor are who did it, as the
// record's by; made_due and ended_due mark an event the record is owed
// (due.go).
const signInsSchema = `
CREATE TABLE IF NOT EXISTS signins (
	id          TEXT PRIMARY KEY,
	team        TEXT NOT NULL REFERENCES teams(id),
	key         TEXT NOT NULL REFERENCES api_keys(id),
	label       TEXT NOT NULL,
	token_hash  TEXT NOT NULL UNIQUE,
	created     INTEGER NOT NULL,
	last_used   INTEGER,
	ended       INTEGER,
	ended_why   TEXT NOT NULL DEFAULT '',
	made_actor  TEXT NOT NULL DEFAULT '',
	ended_actor TEXT NOT NULL DEFAULT '',
	made_due    INTEGER,
	ended_due   INTEGER
);
CREATE INDEX IF NOT EXISTS signins_key ON signins(team, key) WHERE ended IS NULL;
`

// MaxSignIns bounds a key's live sign-ins: one more ends the one used longest
// ago, so sign-ins never pile up.
const MaxSignIns = 10

// Why a sign-in ended (signins.ended_why).
const (
	SignInEnded = "ended"
	SignInLimit = "limit"
)

// SignIn is a sign-in as it is listed: never its secret or its hash.
type SignIn struct {
	ID       string     `json:"id" doc:"The sign-in's id (si_ and 16 hex digits). DELETE /api/v0/keys/{id}/signins/{signin} ends it."`
	Key      string     `json:"key" doc:"The key (key_...) it is a sign-in of: what it asks is asked by that key."`
	Label    string     `json:"label" doc:"Its browser and the day it was made, such as cockpit, Chrome, Dec 9."`
	Created  time.Time  `json:"created" doc:"When it was made."`
	LastUsed *time.Time `json:"last_used,omitempty" doc:"When it was last used, to the minute. Absent if it was never used."`
	// Team is its key's team; Ended, Why and KeyName are read for the record.
	Team    string    `json:"-"`
	Ended   time.Time `json:"-"`
	Why     string    `json:"-"`
	KeyName string    `json:"-"`
}

// ErrSignInLabel: a sign-in's label is not one a key's name could be.
var ErrSignInLabel = errors.New("queue: a sign-in's label is not a valid name")

func newSignInID() (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("queue: sign-in id: %w", err)
	}
	return "si_" + hex.EncodeToString(b), nil
}

// CreateSignIn keeps a new sign-in of team, labelled label, by its secret's
// hash. Its key is the key of by, who made the code it was traded for
// (makerOf): the key itself, a Direct turn's agent's key, or the root for the
// person with no key. With the root revoked, the person with no key gets a
// new root to sign in with: agentbus open on the machine is the way back in.
// Past MaxSignIns live sign-ins of that key, the one used longest ago is
// ended in the same transaction, and ended is that one.
//
// Its signin.created is due with it (due.go). actor is who asks, as the
// record's by.
func (q *Queue) CreateSignIn(team, label string, by *By, tokenHash string, actor json.RawMessage, now time.Time) (s SignIn, ended *SignIn, err error) {
	if !ValidKeyName(label) {
		return SignIn{}, nil, ErrSignInLabel
	}
	id, err := newSignInID()
	if err != nil {
		return SignIn{}, nil, err
	}
	s = SignIn{ID: id, Team: team, Label: label, Created: now.UTC()}
	err = q.tx(func(tx *sql.Tx) error {
		key, err := q.makerOf(tx, team, by)
		if err != nil {
			return err
		}
		if key == "" {
			if key, err = newRootTx(tx, now); err != nil {
				return err
			}
		}
		s.Key = key
		live, err := liveSignIns(tx, team, key)
		if err != nil {
			return err
		}
		if len(live) >= MaxSignIns {
			old, err := endSignInTx(tx, team, live[0], SignInLimit, actor, now)
			if err != nil {
				return err
			}
			ended = &old
		}
		if _, err := tx.Exec(`INSERT INTO signins (id, team, key, label, token_hash, created, made_actor, made_due) VALUES (?, ?, ?, ?, ?, ?, ?, `+nextDue+`)`,
			id, team, key, label, tokenHash, nanos(now), string(actor)); err != nil {
			return fmt.Errorf("queue: keep sign-in: %w", err)
		}
		return nil
	})
	if err != nil {
		return SignIn{}, nil, err
	}
	q.tell()
	return s, ended, nil
}

// liveSignIns are key's sign-ins not ended, used longest ago first, the order
// the limit ends them in. A sign-in's making counts as its first use. Its last
// use is kept to the minute (SignInUsed), so its making is read to the minute
// too, and in a tie one never used comes first: one used in the minute the
// others were made was not used longer ago than they were made. Read at full
// time, its use sorted before them all, and an eleventh sign-in ended the one
// in use (StaysUp/agentbus#707, fixed by #708 for the sign-in keys before
// these).
func liveSignIns(tx *sql.Tx, team, key string) ([]string, error) {
	return column(tx, `SELECT id FROM signins WHERE team = ? AND key = ? AND ended IS NULL
		ORDER BY COALESCE(last_used, created - created % ?), last_used IS NOT NULL, created, id`, team, key, int64(time.Minute))
}

// signInCols are the columns scanSignIn reads, in its order.
const signInCols = `s.id, s.team, s.key, s.label, s.created, s.last_used, COALESCE(s.ended, 0), s.ended_why, COALESCE(k.name, '')`

const signInFrom = ` FROM signins s LEFT JOIN api_keys k ON k.id = s.key `

func scanSignIn(sc interface{ Scan(...any) error }) (SignIn, error) {
	var s SignIn
	var created, ended int64
	var used sql.NullInt64
	if err := sc.Scan(&s.ID, &s.Team, &s.Key, &s.Label, &created, &used, &ended, &s.Why, &s.KeyName); err != nil {
		return s, err
	}
	s.Created = time.Unix(0, created).UTC()
	if used.Valid {
		u := time.Unix(0, used.Int64).UTC()
		s.LastUsed = &u
	}
	if ended != 0 {
		s.Ended = time.Unix(0, ended).UTC()
	}
	return s, nil
}

func (q *Queue) signIn(db rowReader, where string, args ...any) (SignIn, error) {
	s, err := scanSignIn(db.QueryRow(`SELECT `+signInCols+signInFrom+`WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return s, ErrNotFound
	}
	if err != nil {
		return s, fmt.Errorf("queue: read sign-in: %w", err)
	}
	return s, nil
}

// SignInByHash is the sign-in not ended whose secret's hash this is, with its
// key as KeyByHash gives a key: live, with its chain. ErrNotFound when there
// is none, or its key, or one above it, has ended.
func (q *Queue) SignInByHash(tokenHash string) (SignIn, Key, error) {
	s, err := q.signIn(q.rd, `s.token_hash = ? AND s.ended IS NULL`, tokenHash)
	if err != nil {
		return SignIn{}, Key{}, err
	}
	k, err := q.Key(s.Team, s.Key)
	if err != nil {
		return SignIn{}, Key{}, err
	}
	return s, k, nil
}

// SignIns are key's sign-ins not ended, oldest first, asked by by: who may end
// key (Rules) may list them. ErrNotFound when key is no live key (Key).
func (q *Queue) SignIns(team, key string, by *By) ([]SignIn, error) {
	if _, err := q.Key(team, key); err != nil {
		return nil, err
	}
	if err := q.Rules(team, by, []string{key}); err != nil {
		return nil, err
	}
	rows, err := q.rd.Query(`SELECT `+signInCols+signInFrom+`WHERE s.team = ? AND s.key = ? AND s.ended IS NULL ORDER BY s.created, s.id`, team, key)
	if err != nil {
		return nil, fmt.Errorf("queue: list sign-ins: %w", err)
	}
	out := []SignIn{}
	for rows.Next() {
		s, err := scanSignIn(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("queue: list sign-ins: %w", err)
		}
		out = append(out, s)
	}
	if err := closeRows(rows); err != nil {
		return nil, fmt.Errorf("queue: list sign-ins: %w", err)
	}
	return out, nil
}

// CountSignIns is how many sign-ins of keys are not ended: those that end with
// them.
func (q *Queue) CountSignIns(team string, keys []string) (int, error) {
	n := 0
	for _, key := range keys {
		var c int
		if err := q.rd.QueryRow(`SELECT COUNT(*) FROM signins WHERE team = ? AND key = ? AND ended IS NULL`, team, key).Scan(&c); err != nil {
			return 0, fmt.Errorf("queue: count sign-ins: %w", err)
		}
		n += c
	}
	return n, nil
}

// EndSignIn ends team's sign-in id of key, asked by by, in one transaction: by
// itself (its own end), or a caller that may end key (Rules: key is the one
// it acts with, or below it); nil is AgentBus itself. ErrNotAbove for any
// other, ErrNotFound when key has no such sign-in not ended. Its signin.ended
// is due with it, with actor, who asks, as the record's by.
func (q *Queue) EndSignIn(team, key, id string, by *By, actor json.RawMessage) (SignIn, error) {
	var out SignIn
	err := q.tx(func(tx *sql.Tx) error {
		if err := q.askerLive(tx, team, by); err != nil {
			return err
		}
		if _, err := q.signIn(tx, `s.team = ? AND s.key = ? AND s.id = ? AND s.ended IS NULL`, team, key, id); err != nil {
			return err
		}
		if by == nil || by.SignIn != id {
			if err := rules(tx, team, by, []string{key}); err != nil {
				return err
			}
		}
		var err error
		out, err = endSignInTx(tx, team, id, SignInEnded, actor, q.now())
		return err
	})
	if err == nil {
		q.tell()
	}
	return out, err
}

// endSignInTx marks sign-in id ended, why, and its signin.ended due.
func endSignInTx(tx *sql.Tx, team, id, why string, actor json.RawMessage, now time.Time) (SignIn, error) {
	if _, err := tx.Exec(`UPDATE signins SET ended = ?, ended_why = ?, ended_actor = ?, ended_due = `+nextDue+` WHERE team = ? AND id = ? AND ended IS NULL`,
		nanos(now), why, string(actor), team, id); err != nil {
		return SignIn{}, fmt.Errorf("queue: end sign-in: %w", err)
	}
	return scanSignIn(tx.QueryRow(`SELECT `+signInCols+signInFrom+`WHERE s.id = ?`, id))
}

// SignInUsed notes that sign-in id was used at now, to the minute.
func (q *Queue) SignInUsed(id string, now time.Time) error {
	at := now.UTC().Truncate(time.Minute)
	_, err := q.db.Exec(`UPDATE signins SET last_used = ? WHERE id = ? AND ended IS NULL AND (last_used IS NULL OR last_used < ?)`,
		nanos(at), id, nanos(at))
	if err != nil {
		return fmt.Errorf("queue: note sign-in use: %w", err)
	}
	return nil
}

// dueSignIn fills d's sign-in, when it was made or ended, and who did it.
func (q *Queue) dueSignIn(d *Due) error {
	var err error
	if d.SignIn, err = scanSignIn(q.rd.QueryRow(`SELECT `+signInCols+signInFrom+`WHERE s.id = ?`, d.ID)); err != nil {
		return err
	}
	at, actor := "created", "made_actor"
	if d.What == DueSignInEnded {
		at, actor = "ended", "ended_actor"
	}
	var by string
	if err := q.rd.QueryRow(`SELECT `+at+`, `+actor+` FROM signins WHERE id = ?`, d.ID).Scan(&d.At, &by); err != nil {
		return err
	}
	d.Actor = json.RawMessage(by)
	return nil
}
