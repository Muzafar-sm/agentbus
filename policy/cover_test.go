package policy

import (
	"math/rand"
	"strings"
	"testing"
)

func TestCovered(t *testing.T) {
	t.Parallel()
	root := Root()
	r := func(action, on string, except ...string) Rule { return Rule{Action: action, On: on, Except: except} }
	for _, c := range []struct {
		name string
		has  []Rule // the maker's allow list
		n    Rule
		ok   bool
	}{
		{"the same line", []Rule{r("startTurn", "Agent::X")}, r("startTurn", "Agent::X"), true},
		{"the same, quoted", []Rule{r("startTurn", `Agent::"X"`)}, r("startTurn", "Agent::X"), true},
		{"the level it is filed under", []Rule{r("write", "")}, r("startTurn", "Agent::X"), true},
		{"another level", []Rule{r("read", "")}, r("startTurn", "Agent::X"), false},
		{"a level by one of its actions", []Rule{r("startTurn", "")}, r("write", ""), false},
		{"any object by one", []Rule{r("startTurn", "Agent::X")}, r("startTurn", ""), false},
		{"one object by a pattern", []Rule{r("startTurn", "Agent::dev-*")}, r("startTurn", "Agent::dev-a"), true},
		{"a pattern by a wider one", []Rule{r("startTurn", "Agent::dev-*")}, r("startTurn", "Agent::dev-a*"), true},
		{"a pattern by a narrower one", []Rule{r("startTurn", "Agent::dev-a*")}, r("startTurn", "Agent::dev-*"), false},
		{"a pattern by a name", []Rule{r("startTurn", "Agent::X")}, r("startTurn", "Agent::*"), false},
		{"** by *", []Rule{r("write", "Folder::*")}, r("write", "Folder::**"), false},
		{"** inside by *", []Rule{r("write", "Folder::a*")}, r("write", "Folder::a**"), false},
		{"* by **", []Rule{r("write", "Folder::**")}, r("write", "Folder::a/*"), true},
		{"a / by *", []Rule{r("write", "Folder::a*")}, r("write", "Folder::a/b"), false},
		{"another type", []Rule{r("read", "Agent::**")}, r("read", "Session::s1"), false},
		{"use by use", []Rule{r("use", "Integration::*")}, r("use", "Integration::github"), true},
		{"use by the four levels", []Rule{r("read", ""), r("write", ""), r("delete", ""), r("send", "")}, r("use", "Integration::github"), true},
		{"use by three of them", []Rule{r("read", ""), r("write", ""), r("delete", "")}, r("use", "Integration::github"), false},
		{"an unknown action by the root's lines", root.Allow, r("launchRocket", ""), true},
		{"an unknown action by less", []Rule{r("write", ""), r("read", "")}, r("launchRocket", ""), false},
		{"nothing by nothing", []Rule{}, r("read", ""), false},

		// What the maker's line skips.
		{"a skipped action", []Rule{r("write", "", "startTurn")}, r("startTurn", "Agent::X"), false},
		{"another action", []Rule{r("write", "", "startTurn")}, r("stopTurn", ""), true},
		{"the level with the same hole", []Rule{r("write", "", "startTurn")}, r("write", "", "startTurn"), true},
		{"the level without it", []Rule{r("write", "", "startTurn")}, r("write", ""), false},
		{"a skipped object", []Rule{r("startTurn", "", "Agent::X")}, r("startTurn", "Agent::X"), false},
		{"another object", []Rule{r("startTurn", "", "Agent::X")}, r("startTurn", "Agent::Y"), true},
		{"a pattern that takes it", []Rule{r("startTurn", "", "Agent::X")}, r("startTurn", "Agent::*"), false},
		{"a pattern that skips it too", []Rule{r("startTurn", "", "Agent::X")}, r("startTurn", "Agent::*", "Agent::X"), true},
		{"a pattern that skips more", []Rule{r("startTurn", "", "Agent::X")}, r("startTurn", "Agent::*", "Agent::X*"), true},
		{"a key's id may be the skipped name", []Rule{r("getKey", "", "Key::ci")}, r("getKey", "Key::key_1"), false},
	} {
		s := Spec{Allow: []Rule{c.n}}
		gap := Covered([]Link{{"key_m", &Spec{Allow: c.has}}}, s)
		if (gap == nil) != c.ok {
			t.Errorf("%s: %v, want covered %v", c.name, gap, c.ok)
		}
		if gap != nil && (gap.Key != "key_m" || gap.Field != "allow[0]" || !strings.Contains(gap.Error(), "key_m does not cover "+c.n.String())) {
			t.Errorf("%s: the gap reads %q", c.name, gap.Error())
		}
	}
	// It holds at every key above that has a list; one with none passes; one
	// that cannot be read does not.
	line := Spec{Allow: []Rule{r("write", "")}}
	narrow, open := &Spec{Allow: []Rule{r("read", "")}}, &Spec{}
	for _, c := range []struct {
		chain []Link
		by    string
	}{
		{[]Link{{"key_root", &root}, {"key_a", open}}, ""},
		{[]Link{{"key_root", &root}, {"key_a", narrow}, {"key_b", open}}, "key_a"},
		{[]Link{{"key_root", &root}, {"key_old", nil}}, "key_old"},
		{[]Link{{"key_root", &root}, {"key_e", &Spec{Allow: []Rule{}}}}, "key_e"},
	} {
		gap := Covered(c.chain, line)
		if (gap == nil) != (c.by == "") || gap != nil && gap.Key != c.by {
			t.Errorf("%v: %v, want a gap at %q", c.chain, gap, c.by)
		}
	}
	if gap := Covered([]Link{{"key_e", &Spec{Allow: []Rule{}}}}, Spec{Forbid: []Rule{r("send", "")}}); gap != nil {
		t.Errorf("forbids need no cover: %v", gap)
	}
}

func TestNarrows(t *testing.T) {
	t.Parallel()
	read, write := Rule{Action: "read"}, Rule{Action: "write"}
	send := Rule{Action: "send"}
	for _, c := range []struct {
		name      string
		cur, next Spec
		ok        bool
	}{
		{"nothing changes", Spec{Allow: []Rule{read}, Forbid: []Rule{send}}, Spec{Allow: []Rule{read}, Forbid: []Rule{send}}, true},
		{"a list where there was none", Spec{}, Spec{Allow: []Rule{read}}, true},
		{"to nothing", Spec{Allow: []Rule{read}}, Spec{Allow: []Rule{}}, true},
		{"the list left out", Spec{Allow: []Rule{read}}, Spec{}, false},
		{"from nothing to absent", Spec{Allow: []Rule{}}, Spec{}, false},
		{"a new line", Spec{Allow: []Rule{read}}, Spec{Allow: []Rule{read, write}}, false},
		{"one action of a level", Spec{Allow: []Rule{write}}, Spec{Allow: []Rule{{Action: "startTurn"}}}, true},
		{"a forbid more", Spec{}, Spec{Forbid: []Rule{send}}, true},
		{"a forbid less", Spec{Forbid: []Rule{send}}, Spec{}, false},
		{"a forbid made wider", Spec{Forbid: []Rule{{Action: "startTurn", On: "Agent::X"}}}, Spec{Forbid: []Rule{write}}, true},
		{"a forbid given a hole", Spec{Forbid: []Rule{{Action: "permissions"}}}, Spec{Forbid: []Rule{{Action: "permissions", Except: []string{"createKey"}}}}, false},
		{"a forbid's hole closed", Spec{Forbid: []Rule{{Action: "permissions", Except: []string{"createKey"}}}}, Spec{Forbid: []Rule{{Action: "permissions"}}}, true},
	} {
		if why := Narrows(c.cur, c.next); (why == "") != c.ok {
			t.Errorf("%s: %q, want ok %v", c.name, why, c.ok)
		}
	}
}

// The words the generated lines and asks are made of: few, so lines meet.
var (
	genActions = []string{"read", "write", "delete", "send", "permissions", "use", "startTurn", "stopTurn", "getSession", "getKey", "updateKey", "listSessions", "madeUp"}
	genNames   = []string{"a", "ab", "a/b", "b", "a*", "*b", "*", "**", "a**", "a*b", "a/*"}
	genTypes   = []string{Agent, Session, KeyType, Integration, "Turn"}
)

func pick(r *rand.Rand, of []string) string { return of[r.Intn(len(of))] }

func genRule(r *rand.Rand) Rule {
	x := Rule{Action: pick(r, genActions)}
	if r.Intn(3) > 0 {
		x.On = pick(r, genTypes) + "::" + pick(r, genNames)
	}
	for r.Intn(3) == 0 {
		if r.Intn(2) == 0 {
			x.Except = append(x.Except, pick(r, genActions))
		} else {
			x.Except = append(x.Except, pick(r, genTypes)+"::"+pick(r, genNames))
		}
	}
	return x
}

func genRules(r *rand.Rand, most int) []Rule {
	out := []Rule{}
	for i := r.Intn(most + 1); i > 0; i-- {
		out = append(out, genRule(r))
	}
	return out
}

func genSpec(r *rand.Rand) *Spec {
	s := &Spec{Forbid: genRules(r, 1)}
	if r.Intn(3) > 0 {
		s.Allow = genRules(r, 4)
	}
	return s
}

func genAsk(r *rand.Rand) Ask {
	a := Ask{Action: pick(r, genActions), Level: useLevels[r.Intn(len(useLevels))]}
	name := func() string { return pick(r, []string{"a", "ab", "a/b", "b", "axb", "c", "a*"}) }
	switch typ := pick(r, genTypes); r.Intn(6) {
	case 0:
	case 1:
		a.On = Every(typ)
	case 2:
		a.On = New(typ)
	default:
		a.On = Named(typ, name())
		if typ == KeyType {
			a.Also = Named(typ, name())
		}
	}
	return a
}

// A child never gets more than its parent, over many generated chains: what
// a chain allows, the chain without its last key allows too, whatever that
// key's lines say. And the containment check is sound: when a maker's list
// covers a line, whatever that line matches, some line of the maker's
// matches; so a covered policy, alone, allows nothing its maker's list does
// not.
func TestAChildNeverGetsMore(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(20261224))
	allowed, covers, used := 0, 0, 0
	for range 60000 {
		var chain []Link
		for i := 1 + r.Intn(4); i > 0; i-- {
			chain = append(chain, Link{"key_" + string(rune('a'+i)), genSpec(r)})
		}
		if r.Intn(2) == 0 {
			root := Root()
			chain[0].Spec = &root
		}
		for range 6 {
			ask := genAsk(r)
			if d := Decide(chain, ask); d.Allow {
				allowed++
				for i := 1; i < len(chain); i++ {
					if up := Decide(chain[:i], ask); !up.Allow {
						t.Fatalf("%+v: the chain allows it (%s) and its first %d keys do not (%s)", ask, d.Rule, i, up.Rule)
					}
				}
			}
		}
		maker, line := genRules(r, 5), genRule(r)
		if Covered([]Link{{"key_m", &Spec{Allow: maker}}}, Spec{Allow: []Rule{line}}) != nil {
			continue
		}
		covers++
		for range 12 {
			ask := genAsk(r)
			if ask.Action == "madeUp" || !Decide([]Link{{"key_n", &Spec{Allow: []Rule{line}}}}, ask).Allow {
				continue
			}
			used++
			if d := Decide([]Link{{"key_m", &Spec{Allow: maker}}}, ask); !d.Allow {
				t.Fatalf("%v covers %s, and only the line allows %+v", maker, line, ask)
			}
		}
	}
	// The generator reaches what it is for.
	if allowed < 5000 || covers < 1000 || used < 500 {
		t.Fatalf("too few cases met: %d allowed, %d covered, %d asks of a covered line", allowed, covers, used)
	}
}

// A key that narrows itself gets no ask it did not have: Narrows is sound
// too, forbids and all.
func TestNarrowingNeverWidens(t *testing.T) {
	t.Parallel()
	r := rand.New(rand.NewSource(7))
	met := 0
	for range 60000 {
		cur, next := genSpec(r), genSpec(r)
		if r.Intn(2) == 0 {
			next.Forbid = append(next.Forbid, cur.Forbid...)
		}
		if Narrows(*cur, *next) != "" {
			continue
		}
		for range 6 {
			ask := genAsk(r)
			if Decide([]Link{{"key_k", next}}, ask).Allow {
				met++
				if d := Decide([]Link{{"key_k", cur}}, ask); !d.Allow {
					t.Fatalf("%+v to %+v passes as narrower, and gains %+v (%s before)", *cur, *next, ask, d.Rule)
				}
			}
		}
	}
	if met < 500 {
		t.Fatalf("too few cases met: %d", met)
	}
}
