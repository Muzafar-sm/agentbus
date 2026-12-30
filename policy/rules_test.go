package policy

import (
	"encoding/json"
	"strings"
	"testing"
)

// Each action is filed under one level: a level's word under itself, an op
// under the vocabulary's. use has the level of its call, so none of its own.
func TestActionLevel(t *testing.T) {
	t.Parallel()
	for action, want := range map[string]Level{"read": Read, "permissions": Permissions, "startTurn": Write, "listSecrets": Permissions,
		"removeOn": Delete, "runShell": Permissions, "getKey": Permissions, "updateKey": Permissions, "box": Permissions} {
		if l, ok := ActionLevel(action); !ok || l != want {
			t.Errorf("%s: %s %v, want %s", action, l, ok, want)
		}
	}
	for _, action := range []string{"", "admin", "use", "tool:send", "StartTurn"} {
		if l, ok := ActionLevel(action); ok {
			t.Errorf("%q is filed under %s", action, l)
		}
	}
}

func treeOf(t *testing.T, doc string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// allow absent, allow [] and allow with lines are three things, read from a
// request, written as JSON and read back, however often.
func TestAllowHasThreeStates(t *testing.T) {
	t.Parallel()
	root := Root()
	ask := Ask{Action: "getVersion"}
	for doc, want := range map[string]struct {
		nilList bool
		n       int
		allow   bool
	}{
		`{}`:                             {nilList: true, allow: true},
		`{"allow":[]}`:                   {},
		`{"allow":[{"action":"read"}]}`:  {n: 1, allow: true},
		`{"allow":[{"action":"write"}]}`: {n: 1},
	} {
		s, r := SpecOf(treeOf(t, doc))
		if r != nil {
			t.Fatal(r)
		}
		for range 3 {
			if (s.Allow == nil) != want.nilList || len(s.Allow) != want.n {
				t.Fatalf("%s reads as %#v", doc, s.Allow)
			}
			if got := Decide([]Link{{"key_root", &root}, {"key_a", &s}}, ask).Allow; got != want.allow {
				t.Fatalf("%s: allow %v, want %v", doc, got, want.allow)
			}
			b, err := json.Marshal(s.Clone())
			if err != nil || string(b) != doc {
				t.Fatalf("%s is written as %s (%v)", doc, b, err)
			}
			s = Spec{}
			if err := json.Unmarshal(b, &s); err != nil {
				t.Fatal(err)
			}
		}
	}
	// null is neither, wherever it is read.
	if _, r := SpecOf(treeOf(t, `{"allow":null}`)); r == nil || r.Field != "allow" {
		t.Errorf("a null allow in a request: %v", r)
	}
	var s Spec
	for _, bad := range []string{`{"allow":null}`, `null`, `[]`, `"read"`, `{"allow":"read"}`} {
		if err := json.Unmarshal([]byte(bad), &s); err == nil {
			t.Errorf("%s reads as a policy: %+v", bad, s)
		}
	}
}

// A shape that cannot be read is refused, by its field.
func TestSpecOfRefusals(t *testing.T) {
	t.Parallel()
	for doc, field := range map[string]string{
		`{"limits":{"turn_minutes":9}}`:            "limits",
		`{"budget":{"limit_usd":5,"per":"month"}}`: "budget",
		`{"alow":[]}`:                                      "alow",
		`{"allow":{}}`:                                     "allow",
		`{"allow":["read"]}`:                               "allow[0]",
		`{"allow":[{"on":"Agent::x"}]}`:                    "allow[0].action",
		`{"allow":[{"action":""}]}`:                        "allow[0].action",
		`{"allow":[{"action":"a\nb"}]}`:                    "allow[0].action",
		`{"allow":[{"action":"read","when":1}]}`:           "allow[0].when",
		`{"allow":[{"action":"read","on":""}]}`:            "allow[0].on",
		`{"allow":[{"action":"read","on":null}]}`:          "allow[0].on",
		`{"allow":[{"action":"read","on":"github"}]}`:      "allow[0].on",
		`{"allow":[{"action":"read","on":"Agent::"}]}`:     "allow[0].on",
		`{"allow":[{"action":"read","on":"Agent::\"\""}]}`: "allow[0].on",
		`{"forbid":[{"action":"read","except":"x"}]}`:      "forbid[0].except",
		`{"forbid":[{"action":"read","except":["::x"]}]}`:  "forbid[0].except[0]",
		`{"forbid":null}`:                                  "forbid",
	} {
		if _, r := SpecOf(treeOf(t, doc)); r == nil || r.Field != field {
			t.Errorf("%s: %v, want %s refused", doc, r, field)
		}
	}
}

// A line that names something unknown is kept, and warned of by its field; so
// is what this release does not apply yet. What exists, and a pattern, is not.
func TestWarnings(t *testing.T) {
	t.Parallel()
	exists := func(typ, name string) (bool, bool) { return name == "Here", typ != Session }
	warns := func(doc string, fields ...string) {
		t.Helper()
		s, r := SpecOf(treeOf(t, doc))
		if r != nil {
			t.Errorf("%s is refused: %v", doc, r)
			return
		}
		got := s.Warnings(exists)
		if len(got) != len(fields) {
			t.Errorf("%s: %q, want %q", doc, got, fields)
			return
		}
		for i, f := range fields {
			if !strings.HasPrefix(got[i], f+": ") {
				t.Errorf("%s: %q, want field %s", doc, got[i], f)
			}
		}
	}
	warns(`{"allow":[{"action":"read"},{"action":"startTurn","on":"Agent::Here"},{"action":"read","on":"Agent::Gone*"},{"action":"read","on":"Session::s1"}]}`)
	warns(`{"allow":[{"action":"tool:send","on":"Tool::github_*"}]}`, "allow[0].action", "allow[0].on")
	warns(`{"allow":[{"action":"startTurn","on":"Agent::Gone"}]}`, "allow[0].on")
	warns(`{"forbid":[{"action":"updateKey","on":"Key::gone"}]}`, "forbid[0].on")
	warns(`{"forbid":[{"action":"startTurn","except":["Agent::Gone"]}]}`, "forbid[0].except[0]")
	warns(`{"forbid":[{"action":"permissions","except":["createAgent"]}]}`)
	warns(`{"forbid":[{"action":"permissions","except":["startTurn","makeAgent"]}]}`, "forbid[0].except[0]", "forbid[0].except[1]")
	warns(`{"forbid":[{"action":"startTurn","except":["stopTurn"]}]}`, "forbid[0].except[0]")
	warns(`{"allow":[{"action":"use","on":"Integration::github"},{"action":"use"},{"action":"box","on":"Box::none"},{"action":"write","on":"Folder::mac:~/x"},{"action":"use","on":"Model::gpt"}]}`,
		"allow[0].on", "allow[3].on", "allow[4].on")
	warns(`{"forbid":[{"action":"box","on":"Box::srt"}]}`, "forbid[0].on")
	// Using, adding and removing an integration is decided; nothing else on one is.
	warns(`{"forbid":[{"action":"createIntegration","on":"Integration::x"},{"action":"removeIntegration","on":"Integration::*"},{"action":"permissions","on":"Integration::x"},{"action":"permissions","except":["Integration::x"]}]}`)
	warns(`{"forbid":[{"action":"write","on":"Integration::*"},{"action":"use","on":"Integration::*"},{"action":"getIntegration","on":"Integration::*"},{"action":"read","on":"Integration::x"},{"action":"send","except":["Integration::x"]}]}`,
		"forbid[2].on", "forbid[3].on", "forbid[4].except[0]")
}

func TestNaming(t *testing.T) {
	t.Parallel()
	s := Spec{Allow: []Rule{{Action: "startTurn", On: `Agent::"X"`}, {Action: "read", On: "Agent::X*"}}, Forbid: []Rule{{Action: "startTurn", Except: []string{"Agent::X"}}, {Action: "read", On: "Session::X"}}}
	got := strings.Join(s.Naming(Agent, "X"), "; ")
	if want := `allow startTurn on Agent::"X"; forbid startTurn except Agent::X`; got != want {
		t.Errorf("%s, want %s", got, want)
	}
}
