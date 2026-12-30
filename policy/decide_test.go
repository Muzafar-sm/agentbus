package policy

import (
	"strings"
	"testing"
)

func spec(allow, forbid []Rule) *Spec { return &Spec{Allow: allow, Forbid: forbid} }

func TestDecide(t *testing.T) {
	t.Parallel()
	root := Root()
	top := Link{"key_root", &root}
	readOnly := spec([]Rule{{Action: "read"}}, []Rule{{Action: "permissions"}})
	noPerm := spec(nil, []Rule{{Action: "permissions"}})
	organiser := spec(nil, []Rule{{Action: "permissions", Except: []string{"createAgent", "updateAgent", "removeAgent"}}})
	notS1 := []Link{{"key_f", spec([]Rule{{Action: "read"}}, []Rule{{Action: "read", On: "Session::s1"}})}}
	allBut := []Link{{"key_h", spec([]Rule{{Action: "read"}}, []Rule{{Action: "read", On: "Session::*", Except: []string{"Session::s2"}}})}}
	copyKey := []Link{top, {"key_c", spec(nil, []Rule{{Action: "permissions"}, {Action: "applyWorkspace"}})}}
	github := []Link{top, {"key_g", spec([]Rule{{Action: "use", On: "Integration::github"}}, []Rule{{Action: "send"}})}}
	one := func(allow ...Rule) []Link { return []Link{top, {"key_a", spec(allow, nil)}} }
	forbids := func(f ...Rule) []Link { return []Link{top, {"key_a", spec(nil, f)}} }
	for _, c := range []struct {
		name  string
		chain []Link
		ask   Ask
		allow bool
		rule  string // whole, or with a leading ~ a part of it
	}{
		{"root may do anything", []Link{top}, Ask{Action: "createKey", On: Every(KeyType)}, true, "key_root allow permissions"},
		{"an absent allow keeps the parent's lines", []Link{top, {"key_n", spec(nil, nil)}}, Ask{Action: "createKey", On: "Key::x"}, true, "key_root allow permissions"},
		{"an empty allow allows nothing", []Link{top, {"key_e", spec([]Rule{}, nil)}}, Ask{Action: "getSession", On: "Session::s1"}, false, "key_e: no allow matches"},
		{"an empty allow stops the keys below it", []Link{top, {"key_e", spec([]Rule{}, nil)}, {"key_b", &root}}, Ask{Action: "getSession", On: "Session::s1"}, false, "key_e: no allow matches"},
		{"no permissions", []Link{top, {"key_d", noPerm}}, Ask{Action: "createKey", On: Every(KeyType)}, false, "key_d forbid permissions"},
		{"no permissions still starts turns, by the root's line", []Link{top, {"key_d", noPerm}}, Ask{Action: "startTurn", On: "Agent::X"}, true, "key_root allow write"},
		{"a read key reads", []Link{top, {"key_r", readOnly}}, Ask{Action: "listTurns", On: Every(Session)}, true, "key_r allow read"},
		{"a read key starts no turn", []Link{top, {"key_r", readOnly}}, Ask{Action: "startTurn", On: "Agent::X"}, false, "key_r: no allow matches"},
		{"a maker without write caps a key that allows it", []Link{top, {"key_r", readOnly}, {"key_w", &root}}, Ask{Action: "startTurn", On: "Agent::X"}, false, "key_r: no allow matches"},
		{"the rule is the allow nearest the acting key", []Link{top, {"key_r", readOnly}, {"key_n", spec(nil, nil)}}, Ask{Action: "getSession", On: "Session::s1"}, true, "key_r allow read"},
		// The registry's reviewer: its commands run, and it asks no other agent.
		{"all agents but one: the one", forbids(Rule{Action: "startTurn", Except: []string{"Agent::shell"}}), Ask{Action: "startTurn", On: "Agent::shell"}, true, "key_root allow write"},
		{"all agents but one: another", forbids(Rule{Action: "startTurn", Except: []string{"Agent::shell"}}), Ask{Action: "startTurn", On: "Agent::Builder"}, false, "key_a forbid startTurn except Agent::shell"},
		{"all agents but one: some agent", forbids(Rule{Action: "startTurn", Except: []string{"Agent::shell"}}), Ask{Action: "startTurn", On: Every(Agent)}, true, "key_root allow write"},
		{"no chain is no", nil, Ask{Action: "getSession", On: "Session::s1"}, false, "~no key"},
		{"lines that cannot be read allow nothing", []Link{{"key_old", nil}}, Ask{Action: "getSession", On: "Session::s1"}, false, "~key_old holds no policy that can be read"},
		{"a root of forbids alone lets the rest", []Link{{"key_root", spec(nil, []Rule{{Action: "send"}})}}, Ask{Action: "getVersion"}, true, "~key_root"},
		{"the organiser creates an agent", []Link{top, {"key_o", organiser}}, Ask{Action: "createAgent", On: "Agent::drafter"}, true, "key_root allow permissions"},
		{"the organiser makes no key", []Link{top, {"key_o", organiser}}, Ask{Action: "createKey", On: "Key::x"}, false, "~key_o forbid permissions except"},
		{"unknown action", []Link{top}, Ask{Action: "nope"}, false, "~no action"},

		// Lists, creates and untyped actions.
		{"a forbid on one session leaves the list", notS1, Ask{Action: "listSessions", On: Every(Session)}, true, "~allow read"},
		{"a forbid of a whole type refuses its list", forbids(Rule{Action: "read", On: "Session::*"}), Ask{Action: "listSessions", On: Every(Session)}, false, "~forbid read on Session::*"},
		{"a forbid of every agent takes **, since a name may hold /", forbids(Rule{Action: "read", On: "Agent::**"}), Ask{Action: "listAgents", On: Every(Agent)}, false, "~forbid"},
		{"a forbid on Agent::* leaves an agent with a / in its name", forbids(Rule{Action: "read", On: "Agent::*"}), Ask{Action: "getAgent", On: "Agent::a/b"}, true, "~allow read"},
		{"a forbid with a hole leaves the list", allBut, Ask{Action: "listSessions", On: Every(Session)}, true, "~allow read"},
		{"the hole is let", allBut, Ask{Action: "getSession", On: "Session::s2"}, true, "~allow read"},
		{"what is not the hole is not", allBut, Ask{Action: "getSession", On: "Session::s1"}, false, "~forbid"},
		{"an allow on one agent may list agents", one(Rule{Action: "read", On: "Agent::x"}), Ask{Action: "listAgents", On: Every(Agent)}, true, "~key_a"},
		{"an allow on one agent lists no sessions", one(Rule{Action: "read", On: "Agent::x"}), Ask{Action: "listSessions", On: Every(Session)}, false, "key_a: no allow matches"},
		{"an allow on one session makes no session", one(Rule{Action: "write", On: "Session::s1"}), Ask{Action: "createSession", On: New(Session)}, false, "key_a: no allow matches"},
		{"an allow on every session makes one", one(Rule{Action: "write", On: "Session::*"}), Ask{Action: "createSession", On: New(Session)}, true, "~key_a allow"},
		{"a typed line never matches an untyped action", one(Rule{Action: "permissions", On: "Agent::**"}), Ask{Action: "setSecret"}, false, "key_a: no allow matches"},
		{"a typed forbid neither", forbids(Rule{Action: "permissions", On: "Agent::**"}), Ask{Action: "setSecret"}, true, "~allow permissions"},

		// A session is asked once, for everything in it.
		{"a forbid on a session refuses what is in it", notS1, Ask{Action: "getTurn", On: "Session::s1"}, false, "key_f forbid read on Session::s1"},
		{"and leaves another's", notS1, Ask{Action: "getTurn", On: "Session::s2"}, true, "~allow read"},

		// Patterns.
		{"* within a part", one(Rule{Action: "read", On: "Agent::dev-*-x"}), Ask{Action: "getAgent", On: "Agent::dev-eu-x"}, true, "~key_a"},
		{"* matches nothing at all too", one(Rule{Action: "read", On: "Agent::dev*"}), Ask{Action: "getAgent", On: "Agent::dev"}, true, "~key_a"},
		{"* stops at a /", one(Rule{Action: "read", On: "Folder::mac:~/Sites/*"}), Ask{Action: "read", On: "Folder::mac:~/Sites/a/b"}, false, "~no allow"},
		{"** crosses it", one(Rule{Action: "read", On: "Folder::mac:~/Sites/**"}), Ask{Action: "read", On: "Folder::mac:~/Sites/a/b"}, true, "~key_a"},
		{"a real name's * is no pattern", one(Rule{Action: "read", On: "Agent::ab"}), Ask{Action: "getAgent", On: "Agent::a*"}, false, "~no allow"},
		{"quotes are left out", one(Rule{Action: "read", On: `Agent::"Agy Reviewer"`}), Ask{Action: "getAgent", On: "Agent::Agy Reviewer"}, true, "~key_a"},
		{"case counts", one(Rule{Action: "read", On: "Agent::writer"}), Ask{Action: "getAgent", On: "Agent::Writer"}, false, "~no allow"},
		{"a key by its id", one(Rule{Action: "updateKey", On: "Key::key_1"}), Ask{Action: "updateKey", On: "Key::key_1", Also: "Key::ci"}, true, "~key_a"},
		{"a key by its name", one(Rule{Action: "updateKey", On: "Key::ci"}), Ask{Action: "updateKey", On: "Key::key_1", Also: "Key::ci"}, true, "~key_a"},
		{"a key skipped by its name", forbids(Rule{Action: "updateKey", Except: []string{"Key::ci"}}), Ask{Action: "updateKey", On: "Key::key_1", Also: "Key::ci"}, true, "~allow"},

		// What is unknown matches nothing.
		{"an unknown action allows nothing", one(Rule{Action: "launchTurn"}), Ask{Action: "startTurn", On: "Agent::X"}, false, "~no allow"},
		{"an unknown type forbids nothing", forbids(Rule{Action: "read", On: "Turn::t1"}), Ask{Action: "getTurn", On: "Session::s1"}, true, "~allow read"},
		{"an unknown action skipped skips nothing", forbids(Rule{Action: "permissions", Except: []string{"createKeys"}}), Ask{Action: "createKey", On: "Key::x"}, false, "~forbid"},

		// use is filed under the level of the call.
		{"use reads", github, Ask{Action: Use, Level: Read, On: "Integration::github"}, true, "key_g allow use on Integration::github"},
		{"use of a sending tool is cut by forbid send", github, Ask{Action: Use, Level: Send, On: "Integration::github"}, false, "key_g forbid send"},
		{"use of another integration", github, Ask{Action: Use, Level: Read, On: "Integration::web"}, false, "key_g: no allow matches"},
		{"a level lets use at that level", []Link{top, {"key_r", readOnly}}, Ask{Action: Use, Level: Read, On: "Integration::web"}, true, "key_r allow read"},
		{"and not above it", []Link{top, {"key_r", readOnly}}, Ask{Action: Use, Level: Write, On: "Integration::web"}, false, "key_r: no allow matches"},
		{"use with no level is no", []Link{top}, Ask{Action: Use, On: "Integration::web"}, false, "~names no level"},
		{"use at permissions is no level of a call", []Link{top}, Ask{Action: Use, Level: Permissions, On: "Integration::web"}, false, "~names no level"},
		{"a level handed in for another action is not read", []Link{top, {"key_r", readOnly}}, Ask{Action: "createKey", Level: Read, On: "Key::x"}, false, "key_r forbid permissions"},

		// What the key of an agent that works in a copy loses.
		{"a shipped agent's key has no permissions", copyKey, Ask{Action: "createKey", On: "Key::x"}, false, "key_c forbid permissions"},
		{"it asks for no turn with no box", copyKey, BoxAsk(), false, "key_c forbid permissions"},
		{"an action that is gone is nobody's", []Link{top}, Ask{Action: "applyWorkspace", On: "Session::s"}, false, "applyWorkspace is no action of the vocabulary"},
		{"a list of only such actions allows nothing", []Link{top, {"key_o", spec([]Rule{{Action: "applyWorkspace"}}, nil)}}, Ask{Action: "getSession", On: "Session::s"}, false, "key_o: no allow matches"},
		{"it starts turns", copyKey, Ask{Action: "startTurn", On: "Agent::X"}, true, "key_root allow write"},
		{"it stops another session's turn", copyKey, Ask{Action: "stopTurn", On: "Session::s"}, true, "key_root allow write"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := Decide(c.chain, c.ask)
			if d.Allow != c.allow {
				t.Fatalf("allow %v, want %v (rule %q)", d.Allow, c.allow, d.Rule)
			}
			if part, ok := strings.CutPrefix(c.rule, "~"); ok && !strings.Contains(d.Rule, part) || !ok && d.Rule != c.rule {
				t.Errorf("rule %q, want %q", d.Rule, c.rule)
			}
			if d.Key != "" && !strings.HasPrefix(d.Rule, d.Key) {
				t.Errorf("rule %q does not name its key %q", d.Rule, d.Key)
			}
		})
	}
}

// Every step of the design's three walks (section 11) that Decide answers, by
// the keys the walks name. The edges that ask use, and the folder's, come in
// later releases; the function is the same.
func TestTheWalks(t *testing.T) {
	t.Parallel()
	perm := Rule{Action: "permissions"}
	builder := []Rule{{Action: "read"}, {Action: "write"}, {Action: "delete"}, {Action: "use", On: "Integration::github"}}
	root := Root()
	specs := map[string]*Spec{
		"root": &root,
		"B":    spec(builder, []Rule{perm, {Action: "startTurn", Except: []string{"Agent::Coordinator"}}}),
		"C":    spec(append(builder[:len(builder):len(builder)], Rule{Action: "write", On: "Folder::mac:~/Sites/agentbus-notes"}), []Rule{perm}),
		"W": spec([]Rule{{Action: "read"}, {Action: "write"}, {Action: "use", On: "Integration::web"}, {Action: "use", On: "Integration::github"}},
			[]Rule{perm, {Action: "startTurn", Except: []string{"Agent::Reviewer"}}}),
		"R":    spec([]Rule{{Action: "read"}}, []Rule{perm}),
		"comp": spec([]Rule{{Action: "startTurn", On: "Agent::Writer"}}, nil),
		"rd":   spec([]Rule{{Action: "startTurn", On: "Agent::Drafter"}}, nil),
		"D":    spec([]Rule{{Action: "read"}, {Action: "write"}, {Action: "use", On: "Integration::browseros"}}, nil),
		"P":    spec([]Rule{{Action: "read"}, {Action: "write"}, {Action: "use", On: "Integration::browseros"}}, []Rule{perm}),
	}
	made := map[string]string{"B": "root", "C": "root", "asst": "root", "P": "root", "W": "asst", "R": "asst", "D": "asst", "comp": "asst", "rd": "asst"}
	asst := map[string]*Spec{"B": spec(nil, nil), "C": spec(nil, []Rule{{Action: "send"}, {Action: "startTurn", On: "Agent::Poster"}})}
	chain := func(walk, key string) []Link {
		var up []Link
		for k := key; k != ""; k = made[k] {
			s := specs[k]
			if k == "asst" {
				s = asst[walk]
			}
			up = append([]Link{{"key_" + k, s}}, up...)
		}
		return up
	}
	for _, c := range []struct {
		walk, step, key string
		ask             Ask
		allow           bool
		rule            string
	}{
		{"A", "make Builder and Coordinator", "root", Ask{Action: "createAgent", On: "Agent::Builder"}, true, "key_root allow permissions"},
		{"A", "ask the Builder", "root", Ask{Action: "startTurn", On: "Agent::Builder"}, true, "key_root allow write"},
		{"A", "clone", "B", Ask{Action: Use, Level: Read, On: "Integration::github"}, true, "key_B allow read"},
		{"A", "push, open the PR", "B", Ask{Action: Use, Level: Write, On: "Integration::github"}, true, "key_B allow write"},
		{"A", "ask the Coordinator", "B", Ask{Action: "startTurn", On: "Agent::Coordinator"}, true, "key_B allow write"},
		{"A", "ask anyone else", "B", Ask{Action: "startTurn", On: "Agent::Writer"}, false, "key_B forbid startTurn except Agent::Coordinator"},
		{"A", "run its tests", "B", Ask{Action: "runCommand", On: New(Session)}, true, "key_B allow write"},
		{"A", "edit the TODO", "C", Ask{Action: "write", On: "Folder::mac:~/Sites/agentbus-notes"}, true, "key_C allow write"},
		{"A", "merge", "C", Ask{Action: Use, Level: Write, On: "Integration::github"}, true, "key_C allow write"},

		{"B", "make Writer and Reviewer", "asst", Ask{Action: "createAgent", On: "Agent::Writer"}, true, "key_root allow permissions"},
		{"B", "make the key comp", "asst", Ask{Action: "createKey", On: "Key::comp"}, true, "key_root allow permissions"},
		{"B", "register the on", "asst", Ask{Action: "registerOn", On: "Session::s1"}, true, "key_root allow write"},
		{"B", "the on fires", "comp", Ask{Action: "startTurn", On: "Agent::Writer"}, true, "key_comp allow startTurn on Agent::Writer"},
		{"B", "read the web", "W", Ask{Action: Use, Level: Read, On: "Integration::web"}, true, "key_W allow read"},
		{"B", "ask the Reviewer", "W", Ask{Action: "startTurn", On: "Agent::Reviewer"}, true, "key_W allow write"},
		{"B", "the review comes back, asked with comp", "comp", Ask{Action: "startTurn", On: "Agent::Writer"}, true, "key_comp allow startTurn on Agent::Writer"},
		{"B", "the Reviewer reads the draft", "R", Ask{Action: "getTurn", On: "Session::s_draft"}, true, "key_R allow read"},
		{"B", "the Reviewer pushes", "R", Ask{Action: Use, Level: Write, On: "Integration::github"}, false, "key_R: no allow matches"},
		{"B", "the Writer opens the PR", "W", Ask{Action: Use, Level: Write, On: "Integration::github"}, true, "key_W allow write"},

		{"C", "the owner narrows asst", "root", Ask{Action: "updateKey", On: "Key::key_asst", Also: "Key::asst"}, true, "key_root allow permissions"},
		{"C", "make the Poster", "root", Ask{Action: "createAgent", On: "Agent::Poster"}, true, "key_root allow permissions"},
		{"C", "make the Drafter", "asst", Ask{Action: "createAgent", On: "Agent::Drafter"}, true, "key_root allow permissions"},
		{"C", "every 30 minutes", "rd", Ask{Action: "startTurn", On: "Agent::Drafter"}, true, "key_rd allow startTurn on Agent::Drafter"},
		{"C", "read Reddit", "D", Ask{Action: Use, Level: Read, On: "Integration::browseros"}, true, "key_D allow read"},
		{"C", "the Drafter posts", "D", Ask{Action: Use, Level: Send, On: "Integration::browseros"}, false, "key_asst forbid send"},
		{"C", "the Drafter asks the Poster", "D", Ask{Action: "startTurn", On: "Agent::Poster"}, false, "key_asst forbid startTurn on Agent::Poster"},
		// The design's table says "rd: no allow matches" here. Decide goes
		// from the root down, so asst's forbid is met first.
		{"C", "rd asks the Poster", "rd", Ask{Action: "startTurn", On: "Agent::Poster"}, false, "key_asst forbid startTurn on Agent::Poster"},
		{"C", "his yes", "root", Ask{Action: "startTurn", On: "Agent::Poster"}, true, "key_root allow write"},
		{"C", "the Poster posts", "P", Ask{Action: Use, Level: Send, On: "Integration::browseros"}, true, "key_P allow use on Integration::browseros"},
	} {
		if d := Decide(chain(c.walk, c.key), c.ask); d.Allow != c.allow || d.Rule != c.rule {
			t.Errorf("walk %s, %s: %v %q, want %v %q", c.walk, c.step, d.Allow, d.Rule, c.allow, c.rule)
		}
	}
	// The lines the walks hand down are covered where the design says 201.
	for walk, keys := range map[string][]string{"A": {"B", "C"}, "B": {"W", "R", "comp"}, "C": {"P", "D", "rd"}} {
		for _, k := range keys {
			up := chain(walk, k)
			if gap := Covered(up[:len(up)-1], *specs[k]); gap != nil {
				t.Errorf("walk %s: %s cannot be made: %v", walk, k, gap)
			}
		}
	}
}

// The root's lines allow every level, and so every action there is.
func TestRootAllowsEverything(t *testing.T) {
	t.Parallel()
	root := Root()
	chain := []Link{{"key_root", &root}}
	for action := range Actions() {
		if d := Decide(chain, Ask{Action: action}); !d.Allow {
			t.Errorf("root refuses %s: %s", action, d.Rule)
		}
	}
	for _, l := range useLevels {
		if d := Decide(chain, Ask{Action: Use, Level: l, On: "Integration::x"}); !d.Allow {
			t.Errorf("root refuses use at %s: %s", l, d.Rule)
		}
	}
	if r := root.Check(); r != nil {
		t.Fatal(r)
	}
}

// Everything is a chain that takes nothing away: one line that does, at any key,
// and it is not.
func TestEverything(t *testing.T) {
	root, open := Root(), Spec{}
	most := Spec{Allow: append([]Rule(nil), root.Allow[1:]...)}
	but := Root()
	but.Allow[0].Except = []string{"getKey"}
	on := Root()
	on.Allow[0].On = "Session::**"
	for name, c := range map[string]struct {
		last *Spec
		want bool
	}{
		"nothing of its own": {&open, true}, "every level": {&root, true}, "a level less": {&most, false}, "a level but one action": {&but, false},
		"a level on one type": {&on, false}, "a forbid": {&Spec{Forbid: []Rule{{Action: "fly"}}}, false}, "nothing": {&Spec{Allow: []Rule{}}, false}, "unreadable": {nil, false},
	} {
		if got := Everything([]Link{{Key: "root", Spec: &root}, {Key: "k", Spec: c.last}}); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if Everything(nil) {
		t.Error("no key holds everything")
	}
}
