package policy

// Decide: the one function that says whether an action may happen
// (DESIGN_policy.md, section 5). The API asks it at its door, in the
// handlers where the body names the object, and for each item of a list;
// the queue asks it for a turn AgentBus makes itself (a delivered reply, a
// retry). Nothing else decides what a key or a turn may do.

import (
	"slices"
	"strings"
)

// Link is one key of a chain: its id and the lines it holds. Spec nil is a
// key whose stored lines could not be read: it allows nothing. A key that holds no line of
// its own has an empty Spec, never nil.
type Link struct {
	Key  string `json:"key"`
	Spec *Spec  `json:"policy"`
}

// Ask is one question: may Action happen on On.
type Ask struct {
	// Action is an operation's name, such as startTurn, or use.
	Action string
	// Level is, for use, the level of the call, from its package. Any other
	// action's level is the vocabulary's (ActionLevel), and this is not read.
	Level Level
	// On is the object, Type::name (Named); Every(type) for a list, which
	// asks whether any item could pass; New(type) for a thing being made
	// that has no name yet; "" for an untyped action (the settings, a
	// runner, a secret), which only a line with no on matches.
	On string
	// Also is the object's other name, for a key: a line names one by its id
	// or its name. "" for none.
	Also string
}

// Decision is Decide's answer: yes or no; the line that decided, with the key
// that holds it, such as "key_ab12 forbid send"; and that key alone.
type Decision struct {
	Allow bool
	Rule  string
	Key   string
}

// Line is Rule without the key that holds it, for a text that is kept: who reads that
// may not read the key.
func (d Decision) Line() string { return strings.TrimLeft(strings.TrimPrefix(d.Rule, d.Key), ": ") }

// Root is the root key's lines: every level, on anything. Every action has a
// level, so it holds everything. up writes the person's first key with it.
func Root() Spec {
	s := Spec{}
	for _, l := range Levels() {
		s.Allow = append(s.Allow, Rule{Action: l.String()})
	}
	return s
}

// Every is the object that stands for every item of type typ, such as
// Session::*: what a list, or a route whose body names the item, is asked
// about before each item is. An allow that can match some item of typ matches
// it; a forbid matches it only when it covers every item.
func Every(typ string) string { return typ + "::*" }

// Named is the object of type typ named name, such as Session::s1.
func Named(typ, name string) string { return typ + "::" + name }

// New is an object of type typ that has no name yet, such as a session being
// made: a line on the whole type (Session::*) names it, one on another item
// does not.
func New(typ string) string { return typ + "::" }

// Everything says chain holds every action on any object: no key of it forbids
// anything, and each keeps every line above it or allows every level, on
// anything.
func Everything(chain []Link) bool {
	for _, k := range chain {
		if k.Spec == nil || len(k.Spec.Forbid) > 0 {
			return false
		}
		if k.Spec.Allow == nil {
			continue
		}
		for _, l := range Levels() {
			if !slices.ContainsFunc(k.Spec.Allow, func(r Rule) bool { return r.Action == l.String() && r.On == "" && len(r.Except) == 0 }) {
				return false
			}
		}
	}
	return len(chain) > 0
}

// Decide says whether ask may happen. chain is the keys from the root down to
// the acting key (made_by).
//
// For each key from the top: a matching forbid ends it with no, and so does
// an allow list, empty or not, of which no line matches. An absent allow
// keeps every line of the key above, so it stops nothing. If every key
// passes, the answer is yes, and the rule is the matching allow nearest the
// acting key. An empty chain is no.
func Decide(chain []Link, ask Ask) Decision {
	level := ask.Level
	if ask.Action == Use {
		if !level.Known() || level == Permissions {
			return Decision{Rule: "use names no level of its call: it is read, write, delete or send"}
		}
	} else {
		var ok bool
		if level, ok = ActionLevel(ask.Action); !ok {
			return Decision{Rule: ask.Action + " is no action of the vocabulary"}
		}
	}
	if len(chain) == 0 {
		return Decision{Rule: "no key: the request traces back to no key"}
	}
	var yes Decision
	for _, k := range chain {
		if k.Spec == nil {
			return Decision{Rule: k.Key + " holds no policy that can be read", Key: k.Key}
		}
		for _, r := range k.Spec.Forbid {
			if r.forbids(ask, level) {
				return Decision{Rule: k.Key + " forbid " + r.String(), Key: k.Key}
			}
		}
		if k.Spec.Allow == nil {
			continue
		}
		found := false
		for _, r := range k.Spec.Allow {
			if found = r.allows(ask, level); found {
				yes = Decision{Rule: k.Key + " allow " + r.String(), Key: k.Key}
				break
			}
		}
		if !found {
			return Decision{Rule: k.Key + ": no allow matches", Key: k.Key}
		}
	}
	if yes.Rule == "" {
		top := chain[0].Key
		yes = Decision{Rule: top + ": it forbids nothing that matches", Key: top}
	}
	yes.Allow = true
	return yes
}

// String is the line as the record names it: its action, then on and except
// when it has them.
func (r Rule) String() string {
	s := r.Action
	if r.On != "" {
		s += " on " + r.On
	}
	if len(r.Except) > 0 {
		s += " except " + strings.Join(r.Except, ", ")
	}
	return s
}

// names says r's action names action, asked at level: the same name, or the
// level it is asked at. It does not when r skips the action by name.
func (r Rule) names(action string, level Level) bool {
	l, isLevel := LevelOf(r.Action)
	if !isLevel {
		return r.Action == action
	}
	if l != level {
		return false
	}
	for _, x := range r.Except {
		if x == action {
			return false
		}
	}
	return true
}

// allows says allow r matches: it names the action, its on matches the
// object (for Every(type), it can match some item), and it skips neither.
func (r Rule) allows(ask Ask, level Level) bool {
	if !r.names(ask.Action, level) {
		return false
	}
	if typ, every := everyOf(ask.On); every {
		return r.On == "" || typeOf(r.On) == typ
	}
	return r.onMatches(ask)
}

// forbids says forbid r matches: it names the action, its on matches the
// object (for Every(type), every item of it, none skipped), and it skips
// neither.
func (r Rule) forbids(ask Ask, level Level) bool {
	if !r.names(ask.Action, level) {
		return false
	}
	typ, every := everyOf(ask.On)
	if !every {
		return r.onMatches(ask)
	}
	if r.On != "" && !wholeType(r.On, typ) {
		return false
	}
	for _, x := range r.Except {
		if isObject(x) && typeOf(x) == typ {
			return false
		}
	}
	return true
}

// onMatches says r's on names ask's object, by either of its names, and no
// object r skips does.
func (r Rule) onMatches(ask Ask) bool {
	names := func(pattern string) bool {
		return matches(pattern, ask.On) || ask.Also != "" && matches(pattern, ask.Also)
	}
	if r.On != "" && !names(r.On) {
		return false
	}
	for _, x := range r.Except {
		if isObject(x) && names(x) {
			return false
		}
	}
	return true
}

// isObject says x, an entry of except, names an object and not an action.
func isObject(x string) bool { return strings.Contains(x, "::") }

// split is an object's type and name, the name's own quotes left out
// (Agent::"Writer" is Agent::Writer).
func split(object string) (typ, name string) {
	typ, name, _ = strings.Cut(object, "::")
	if len(name) >= 2 && name[0] == '"' && name[len(name)-1] == '"' {
		name = name[1 : len(name)-1]
	}
	return typ, name
}

func typeOf(object string) string { typ, _ := split(object); return typ }

// everyOf says object is Every(typ), and which type.
func everyOf(object string) (string, bool) {
	typ, name, ok := strings.Cut(object, "::")
	return typ, ok && name == "*"
}

// slashed are the types whose names can hold a /, which * does not match.
var slashed = map[string]bool{Agent: true, Model: true, Folder: true}

// wholeType says pattern on names every item of typ.
func wholeType(on, typ string) bool {
	t, name := split(on)
	return t == typ && (name == "**" || name == "*" && !slashed[typ])
}

// matches says pattern (a line's Type::name) names object (a real one). ""
// (no typed object) is named by no pattern.
func matches(pattern, object string) bool {
	if object == "" {
		return false
	}
	pt, pn := split(pattern)
	ot, on, _ := strings.Cut(object, "::") // a real name, taken as it is
	return pt == ot && glob(parts(pn, true), parts(on, false))
}

// part is one piece of a name: a character, a * or a **.
type part struct {
	r    rune
	star int // 1 for *, 2 for **, 0 for the character r
}

// parts are name's pieces. With pattern, a run of one * is a * and a longer
// one a **; without, a * is a character like any other.
func parts(name string, pattern bool) []part {
	var out []part
	for _, r := range name {
		if r != '*' || !pattern {
			out = append(out, part{r: r})
			continue
		}
		if n := len(out); n > 0 && out[n-1].star > 0 {
			out[n-1].star = 2
			continue
		}
		out = append(out, part{star: 1})
	}
	return out
}

// glob says pattern p takes the whole of s: * any run without a / or a **,
// ** any run at all. s is a real name, or another line's pattern read as
// plain text; then every name s can match, p matches too.
func glob(p, s []part) bool {
	// reach[j]: the pieces of p so far take s[:j].
	reach := make([]bool, len(s)+1)
	reach[0] = true
	for _, x := range p {
		next := make([]bool, len(s)+1)
		for j := range next {
			switch {
			case x.star == 0:
				next[j] = j > 0 && reach[j-1] && s[j-1] == x
			case reach[j]:
				next[j] = true
			case j > 0 && next[j-1]:
				next[j] = x.star == 2 || s[j-1].star < 2 && (s[j-1].star == 1 || s[j-1].r != '/')
			}
		}
		reach = next
	}
	return reach[len(s)]
}
