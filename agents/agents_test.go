package agents

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

// The harnesses the tests save agents on.
const (
	Claude = "claude"
	Codex  = "codex"
)

func fixed() time.Time { return time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC) }

// noted is control's queue, keeping each change of an agent as it was asked.
type noted struct {
	*queue.Queue
	changes []agentrow.Change
}

func (n *noted) AddAgent(id string, data json.RawMessage, lines policy.Spec, c agentrow.Change) (string, error) {
	n.changes = append(n.changes, c)
	return n.Queue.AddAgent(id, data, lines, c)
}

func (n *noted) SetAgent(id string, data json.RawMessage, c agentrow.Change) error {
	n.changes = append(n.changes, c)
	return n.Queue.SetAgent(id, data, c)
}

func (n *noted) RemoveAgent(id string, c agentrow.Change) error {
	n.changes = append(n.changes, c)
	return n.Queue.RemoveAgent(id, c)
}

// openAt opens the agents of the queue in dir.
func openAt(t *testing.T, dir string) (*Store, *noted) {
	t.Helper()
	q, err := queue.Open(filepath.Join(dir, "jobs.db"), fixed, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	if has, err := q.HasKeys(queue.DefaultTeam); err != nil {
		t.Fatal(err)
	} else if !has {
		if _, err := q.CreateKey(queue.DefaultTeam, "root", policy.Spec{}, nil, "hash-of-the-test-root", fixed()); err != nil {
			t.Fatal(err)
		}
	}
	db := &noted{Queue: q}
	s, err := Open(db, testOwner, fixed)
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

func TestCreateUpdateRemove(t *testing.T) {
	dir := t.TempDir()
	s, db := openAt(t, dir)
	a, err := s.Create(Fields{Mode: settings.ModeDirect, Name: "  DeepSeek ", Harness: Claude, Access: OpenRouter, Model: "deepseek/deepseek-v4.1-flash"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(a.ID), "a_") || a.Name != "DeepSeek" || a.KeyEnv != DefaultKeyEnv || !a.Created.Equal(fixed()) {
		t.Fatalf("created %+v", a)
	}
	var bad *Invalid
	if _, err := s.Create(Fields{Mode: settings.ModeDirect, Name: "deepseek", Harness: Codex, Access: Subscription}); !errors.As(err, &bad) {
		t.Fatalf("a taken name, ignoring case: %v", err)
	}
	u, err := s.Update(a.ID, Fields{Name: "DeepSeek", Harness: Codex, Access: OpenRouter, Model: "deepseek/deepseek-v4.1-flash", KeyEnv: "MY_OR_KEY"})
	if err != nil || u.Harness != Codex || u.KeyEnv != "MY_OR_KEY" || u.ID != a.ID {
		t.Fatalf("update %+v %v", u, err)
	}
	if _, err := s.Update("a_none", Fields{Name: "x", Harness: Claude, Access: Subscription}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update of none: %v", err)
	}
	// Kept in the database.
	s2, db2 := openAt(t, dir)
	if g, err := s2.Get(a.ID); err != nil || g.KeyEnv != "MY_OR_KEY" {
		t.Fatalf("reopened %+v %v", g, err)
	}
	if err := s2.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if err := s2.Remove(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second remove: %v", err)
	}
	// Each change names the agent, and the fields an update changed, never a
	// value.
	cs := append(db.changes, db2.changes...)
	if len(cs) != 3 || cs[0].Keys[0] != string(a.ID) {
		t.Fatalf("changes %+v", cs)
	}
	if strings.Join(cs[1].Keys, ",") != string(a.ID)+".harness,"+string(a.ID)+".key_env" {
		t.Errorf("update: %+v", cs[1])
	}
	if strings.Join(cs[2].Keys, ",") != string(a.ID)+","+string(a.ID)+settings.RemovedKey {
		t.Errorf("remove: %+v", cs[2])
	}
	if b, _ := json.Marshal(cs); strings.Contains(string(b), "MY_OR_KEY") || strings.Contains(string(b), "deepseek") {
		t.Errorf("a change holds a value: %s", b)
	}
}

func TestCheckRefuses(t *testing.T) {
	for _, tc := range []struct {
		f    Fields
		want string
	}{
		{Fields{Harness: Claude, Access: Subscription}, "name must be"},
		{Fields{Name: "a\nb", Harness: Claude, Access: Subscription}, "name must be"},
		{Fields{Name: strings.Repeat("a", 101), Harness: Claude, Access: Subscription}, "name must be"},
		// opencode runs on an OpenRouter key only.
		{Fields{Name: "x", Harness: "opencode", Access: Subscription}, "cannot use access subscription"},
		{Fields{Name: "x", Harness: "opencode", Access: API}, "cannot use access api"},
		{Fields{Name: "x", Harness: "gemini", Access: Subscription}, "harness must be"},
		{Fields{Name: "x", Harness: "agy", Access: OpenRouter, Model: "m"}, "cannot use access openrouter"},
		{Fields{Name: "x", Harness: Claude, Access: API, KeyEnv: "ANTHROPIC_API_KEY"}, "for openrouter agents only"},
		{Fields{Name: "x", Harness: Claude, Access: "local"}, "access must be"},
		{Fields{Name: "x", Harness: Claude, Access: Subscription, Model: "--tools"}, "model must match"},
		{Fields{Name: "x", Harness: Claude, Access: Subscription, KeyEnv: "OPENROUTER_API_KEY"}, "for openrouter agents only"},
		{Fields{Name: "x", Harness: Claude, Access: OpenRouter}, "needs a model"},
		{Fields{Name: "x", Harness: Claude, Access: OpenRouter, Model: "m", KeyEnv: "HOME"}, "ending in _KEY"},
		{Fields{Name: "x", Harness: Claude, Access: OpenRouter, Model: "m", KeyEnv: "lower_KEY"}, "ending in _KEY"},
	} {
		if got := Check(&tc.f); !strings.Contains(got, tc.want) {
			t.Errorf("%+v: %q, want %q", tc.f, got, tc.want)
		}
	}
	oc := Fields{Name: "x", Harness: "opencode", Access: OpenRouter, Model: "z-ai/glm-5.3-flash"}
	if got := Check(&oc); got != "" {
		t.Errorf("an opencode agent on OpenRouter refused: %q", got)
	}
	ok := Fields{Name: "x", Harness: Codex, Access: OpenRouter, Model: "qwen/qwen3-coder:free"}
	if got := Check(&ok); got != "" || ok.KeyEnv != DefaultKeyEnv {
		t.Errorf("valid fields refused: %q %+v", got, ok)
	}
	// Every harness takes access api, with a model or without; the key is
	// the one set in Settings, so no variable is filled in.
	for _, h := range []string{Claude, Codex, "agy"} {
		for _, m := range []string{"", "some-model"} {
			f := Fields{Name: "x", Harness: h, Access: API, Model: m}
			if got := Check(&f); got != "" || f.KeyEnv != "" {
				t.Errorf("api on %s refused: %q %+v", h, got, f)
			}
		}
	}
}

// Each turn reads the agent it names, as it is now: a removed one is removed,
// on the next start too, and says which key ended with it.
func TestResolveRemoved(t *testing.T) {
	dir := t.TempDir()
	s, _ := openAt(t, dir)
	a, err := s.Create(Fields{Mode: settings.ModeDirect, Name: "Gone", Harness: Codex, Access: Subscription})
	if err != nil || a.KeyID == "" {
		t.Fatalf("created %+v %v, want it with a key", a, err)
	}
	if err := s.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	again, _ := openAt(t, dir)
	for _, s := range []*Store{s, again} {
		var gone *RemovedError
		if got, err := s.Resolve(a.ID); !errors.Is(err, ErrRemoved) || !errors.As(err, &gone) || gone.KeyID != a.KeyID {
			t.Fatalf("a removed agent: %+v %v, want its key %s named", got, err, a.KeyID)
		}
	}
	if _, err := s.Resolve("a_none"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown: %v", err)
	}
}

// A new data folder starts with no agents, and a harness's name is none: only
// one somebody saved runs. A command is there with nothing saved, and is no
// agent: none is saved on it or called by its name.
func TestAHarnessNameIsNoAgent(t *testing.T) {
	s, n := openAt(t, t.TempDir())
	if got := s.List(); len(got) != 0 {
		t.Fatalf("agents of a new folder: %+v, want none", got)
	}
	for _, h := range []string{Claude, Codex, "agy", "opencode"} {
		if a, err := s.Resolve(ids.AgentID(h)); !errors.Is(err, ErrNotFound) {
			t.Errorf("a turn naming %s: %+v %v, want ErrNotFound", h, a, err)
		}
	}
	if a, err := s.Resolve("shell"); err != nil || a != (Agent{Harness: "shell", Access: "none"}) {
		t.Errorf("a turn naming shell: %+v %v, want a command", a, err)
	}
	var bad *Invalid
	for _, access := range []string{Subscription, "none"} {
		if _, err := s.Create(Fields{Name: "Runs", Harness: "shell", Access: access, Mode: "direct"}); !errors.As(err, &bad) || !strings.Contains(bad.Why, "runs commands") {
			t.Errorf("an agent on the shell with access %s: %v, want it refused", access, err)
		}
	}
	for _, name := range []string{"shell", " Shell "} {
		if _, err := s.Create(Fields{Name: name, Harness: Claude, Access: Subscription, Mode: "direct"}); !errors.As(err, &bad) || !strings.Contains(bad.Why, "is a command's") {
			t.Errorf("an agent called %q: %v, want it refused", name, err)
		}
	}
	a, err := s.Create(Fields{Name: "Mine", Harness: Claude, Access: Subscription, Mode: "direct"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(a.ID, Fields{Name: "shell", Harness: Claude, Access: Subscription}); !errors.As(err, &bad) {
		t.Errorf("an agent renamed shell: %v, want it refused", err)
	}
	// A row that was never an agent, which the upgrade left as it ended: its
	// word is no agent that was removed.
	if _, err := n.AddAgent(Claude, nil, policy.Spec{}, agentrow.Change{Keys: []string{Claude}}); err != nil {
		t.Fatal(err)
	}
	if err := n.RemoveAgent(Claude, agentrow.Change{Keys: []string{Claude}}); err != nil {
		t.Fatal(err)
	}
	again, err := Open(n, event.Owner{Kind: event.OwnerPerson, ID: "own_0123456789abcdef"}, fixed)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := again.Resolve(Claude); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrRemoved) {
		t.Errorf("a row that was no agent: %v, want ErrNotFound", err)
	}
}

func TestLookup(t *testing.T) {
	saved := Agent{ID: "a1", Harness: Claude, Access: Subscription}
	resolve := func(id ids.AgentID) (Agent, error) {
		if id == saved.ID {
			return saved, nil
		}
		return Agent{}, ErrNotFound
	}
	yes := func() (bool, error) { return true, nil }
	no := func() (bool, error) { return false, nil }
	broken := errors.New("store")
	fails := func() (bool, error) { return false, broken }

	if ag, why, err := Lookup("a1", resolve, fails); ag != saved || why != nil || err != nil {
		t.Fatalf("saved agent: %+v %v %v", ag, why, err)
	}
	if ag, why, err := Lookup("gone", resolve, nil); ag != (Agent{}) || why != ErrNotFound || err != nil {
		t.Fatalf("no retry: %+v %v %v", ag, why, err)
	}
	if ag, why, err := Lookup("gone", resolve, no); ag != (Agent{}) || why != ErrNotFound || err != nil {
		t.Fatalf("new key: %+v %v %v", ag, why, err)
	}
	if ag, why, err := Lookup("gone", resolve, yes); ag != (Agent{ID: "gone", Harness: "gone"}) || why != nil || err != nil {
		t.Fatalf("retry: %+v %v %v", ag, why, err)
	}
	if ag, why, err := Lookup("gone", resolve, fails); ag != (Agent{}) || why != nil || err != broken {
		t.Fatalf("key check fails: %+v %v %v", ag, why, err)
	}
}

// testOwner owns the agents of a test's store.
var testOwner = event.Owner{Kind: event.OwnerPerson, ID: "own_0123456789abcdef"}

// Every agent has an owner, the store's. A description is kept
// by an update that leaves it out, cleared by an empty one, and bounded.
func TestOwnerAndDescription(t *testing.T) {
	dir := t.TempDir()
	s, _ := openAt(t, dir)
	what := "Reviews Go changes"
	a, err := s.Create(Fields{Mode: settings.ModeDirect, Name: "Reviewer", Harness: Codex, Access: Subscription, Description: &what})
	if err != nil || a.Owner != testOwner || a.Description != what {
		t.Fatalf("created %+v %v", a, err)
	}
	u, err := s.Update(a.ID, Fields{Name: "Reviewer", Harness: Codex, Access: Subscription, Model: "gpt-5"})
	if err != nil || u.Description != what || u.Owner != testOwner {
		t.Fatalf("an update without description: %+v %v", u, err)
	}
	empty := ""
	if u, err = s.Update(a.ID, Fields{Name: "Reviewer", Harness: Codex, Access: Subscription, Description: &empty}); err != nil || u.Description != "" {
		t.Fatalf("an empty description: %+v %v", u, err)
	}
	long := strings.Repeat("x", MaxDescription+1)
	var bad *Invalid
	if _, err := s.Create(Fields{Mode: settings.ModeDirect, Name: "Long", Harness: Codex, Access: Subscription, Description: &long}); !errors.As(err, &bad) {
		t.Fatalf("a description over %d bytes: %v", MaxDescription, err)
	}
	again, _ := openAt(t, dir)
	for _, ag := range again.List() {
		if ag.Owner != testOwner {
			t.Errorf("%s owner %+v", ag.ID, ag.Owner)
		}
	}
}

// An agent a release before 0.7.4 saved as sandbox is a Copy agent when it is
// read, by its id and in the list. Its stored row is left as it is.
func TestStoredSandboxAgentIsCopy(t *testing.T) {
	dir := t.TempDir()
	s, n := openAt(t, dir)
	a, err := s.Create(Fields{Name: "Boxed", Harness: Claude, Access: "subscription", Mode: policy.Direct})
	if err != nil {
		t.Fatal(err)
	}
	a.Mode = "sandbox"
	row, err := json.Marshal(a)
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Queue.SetAgent(string(a.ID), row, agentrow.Change{}); err != nil {
		t.Fatal(err)
	}
	n.Close()
	s, _ = openAt(t, dir)
	if got, err := s.Get(a.ID); err != nil || got.Mode != policy.Copy || s.List()[len(s.List())-1].Mode != policy.Copy {
		t.Fatalf("read back %+v %v, want mode copy", got, err)
	}
}
