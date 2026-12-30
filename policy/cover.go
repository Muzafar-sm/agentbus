package policy

// You hand down only what you have (DESIGN_policy.md, section 6). It is
// checked by the patterns of the lines alone, never by which objects exist.
// Decide still walks the whole chain at every use, so this check is what says
// no early, not what holds the limit.

import (
	"fmt"
	"strconv"
)

// Gap is an allow line a key's own lines do not cover: Line, the Field that
// holds it (allow[1]), and the Key.
type Gap struct {
	Key   string
	Field string
	Line  Rule
}

func (g *Gap) Error() string {
	return fmt.Sprintf("%s: %s does not cover %s, so it cannot be handed down", g.Field, g.Key, g.Line)
}

// Covered says whether every key of chain covers each allow line of spec, and
// the first gap when one does not. A key with no allow list keeps what is
// above it, and passes. Forbids need no check: they only take away.
func Covered(chain []Link, spec Spec) *Gap {
	for i, n := range spec.Allow {
		for _, k := range chain {
			if k.Spec == nil || k.Spec.Allow != nil && !covered(k.Spec.Allow, n) {
				return &Gap{Key: k.Key, Field: "allow[" + strconv.Itoa(i) + "]", Line: n}
			}
		}
	}
	return nil
}

// covered says lines hold everything n names: a line of the same action
// does, or, for each level the action can be asked at, a line of that level.
func covered(lines []Rule, n Rule) bool {
	has := func(action string) bool {
		for _, m := range lines {
			if m.Action == action && m.holds(n) {
				return true
			}
		}
		return false
	}
	if has(n.Action) {
		return true
	}
	for _, l := range levelsOf(n.Action) {
		if !has(l.String()) {
			return false
		}
	}
	return true
}

// holds says m, a line of n's action or of a level n's action is filed
// under, matches whatever n matches: its on is as wide, and what it skips, n
// skips too or cannot name.
func (m Rule) holds(n Rule) bool {
	if m.On != "" && (n.On == "" || !within(n.On, m.On)) {
		return false
	}
	for _, x := range m.Except {
		if !n.skips(x) {
			return false
		}
	}
	return true
}

// skips says n never matches x, an entry of another line's except: n skips
// it itself, or names another action or another object.
func (n Rule) skips(x string) bool {
	if !isObject(x) {
		if _, level := LevelOf(n.Action); !level {
			return n.Action != x
		}
	} else if n.On != "" && apart(n.On, x) {
		return true
	}
	for _, y := range n.Except {
		if y == x || isObject(x) && isObject(y) && within(x, y) {
			return true
		}
	}
	return false
}

// within says every object pattern a names, pattern b names.
func within(a, b string) bool {
	at, an := split(a)
	bt, bn := split(b)
	return at == bt && glob(parts(bn, true), parts(an, true))
}

// apart says no object is named by both a and b, as far as their text shows:
// another type, or a plain name the other does not name. Two plain names of a
// key are not apart: one may be its id and the other its name.
func apart(a, b string) bool {
	at, an := split(a)
	bt, bn := split(b)
	if at != bt {
		return true
	}
	if at == KeyType {
		return false
	}
	ap, bp := parts(an, true), parts(bn, true)
	switch {
	case !hasStar(ap):
		return !glob(bp, ap)
	case !hasStar(bp):
		return !glob(ap, bp)
	}
	return false
}

func hasStar(ps []part) bool {
	for _, p := range ps {
		if p.star > 0 {
			return true
		}
	}
	return false
}

// Narrows says why next is not the same as cur or narrower, or "": what a
// key that changes its own policy is held to. Every allow line of next must
// be covered by cur's, and every forbid of cur kept or made wider.
func Narrows(cur, next Spec) string {
	if cur.Allow != nil {
		if next.Allow == nil {
			return "allow: left out, the key would keep every line of its parent, which is more than it holds now"
		}
		for i, n := range next.Allow {
			if !covered(cur.Allow, n) {
				return "allow[" + strconv.Itoa(i) + "]: " + n.String() + " is more than the key holds now"
			}
		}
	}
	for _, f := range cur.Forbid {
		if !covered(next.Forbid, f) {
			return "forbid: " + f.String() + " is missing, and a key cannot take away its own forbid"
		}
	}
	return ""
}
