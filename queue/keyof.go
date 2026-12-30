package queue

// The key a turn names (his ruling, 2026-12-10, 0.6.16 recording: "the key
// and the policy on every turn, carried down the tree"). A turn the person
// asked for with an API key names that key (links.key_id, from control's
// table). Every turn below it names the same key: a turn it asked for, a
// result delivered back, a retry. So spend and audit can be read per key
// from the turn alone, with no walk of the tree at read time. It is a name for the
// record: what a key's end reaches is what the work carries (carries.go).
//
// The key is control's, set once when the job is made (createAt, retry.go),
// never by a caller and never by a runner. It does not change the request's
// identity: the hash is taken before it is filled in.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// keyOf is the API key work with links l carries: l's own, else the key of
// the first work up its maker chain that names one (the on's maker, the
// asking turn, the turn whose result it delivers, the turn it continues), or
// the maker key itself. "" when the chain reaches the person with no key,
// which is so for work under a turn made before 0.6.15. Each link is one
// indexed point read, as live's are; work made since 0.6.16 names its key,
// so the walk stops at the first link.
func keyOf(db rowReader, team string, l Links) (id, name string, err error) {
	if l.KeyID != "" {
		return l.KeyID, l.KeyName, nil
	}
	seen := map[string]bool{}
	todo := keyParents(l)
	for len(todo) > 0 {
		ref := todo[0]
		todo = todo[1:]
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		if strings.HasPrefix(ref, "key_") {
			err := db.QueryRow(`SELECT name FROM api_keys WHERE team = ? AND id = ?`, team, ref).Scan(&name)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				continue
			case err != nil:
				return "", "", fmt.Errorf("queue: read key: %w", err)
			}
			return ref, name, nil
		}
		var raw sql.NullString
		err := db.QueryRow(`SELECT links FROM jobs WHERE team = ? AND turn = ?`, team, ref).Scan(&raw)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			continue
		case err != nil:
			return "", "", fmt.Errorf("queue: read job: %w", err)
		}
		var up Links
		if raw.Valid && raw.String != "" {
			if err := json.Unmarshal([]byte(raw.String), &up); err != nil {
				return "", "", fmt.Errorf("queue: read job links: %w", err)
			}
		}
		if up.KeyID != "" {
			return up.KeyID, up.KeyName, nil
		}
		todo = append(todo, keyParents(up)...)
	}
	return "", "", nil
}

// keyParents are the links up a key is carried down: the on's maker first,
// then the asking turn, the turn whose result is delivered and the turn
// continued. A turn an on delivers carries the key of the on's maker, never
// that of the turn it watched: a narrow key's on over a wide key's session
// runs with the narrow key's authority and budget (DESIGN_policy.md,
// section 5).
func keyParents(l Links) []string {
	up := []string{l.MadeBy}
	if l.Chain != nil {
		up = append(up, l.Chain.By)
	}
	if l.ResultOf != nil {
		up = append(up, l.ResultOf.Turn)
	}
	if l.Retry != nil {
		up = append(up, l.Retry.Of)
	}
	return up
}
