// Package agents keeps the saved agents: a harness, how it reaches its model,
// the model and a name. An agent says nothing about where it runs. They are
// kept in control's jobs.db, beside the keys (queue/agents.go): every agent has
// a key of its own, made and ended with it in one transaction. This package
// uses nothing of the queue: it reads and writes through Backend.
//
// An OpenRouter agent names the environment variable that holds its key,
// never the key. The runner reads the variable when a turn starts.
package agents

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/staysup/agentbus/agentrow"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/settings"
)

// Access kinds (harness.Subscription and the rest).
const (
	Subscription = harness.Subscription // the harness's own sign-in
	OpenRouter   = harness.OpenRouter   // an OpenRouter key, the secret model/openrouter
	API          = harness.API          // the vendor's API key, the secret model/<name>
)

// DefaultKeyEnv is the variable an OpenRouter agent reads when none is named.
const DefaultKeyEnv = "OPENROUTER_API_KEY"

// MaxName bounds an agent's name, in bytes.
const MaxName = 100

// MaxDescription bounds an agent's description, in bytes: 16 KiB. The
// description is the agent's role: a first line that says what it is for, a
// blank line, then the role text. A turn is told it whole (run's agentText);
// lists show its first line.
const MaxDescription = 16 << 10

// MaxAgents bounds how many agents are kept.
const MaxAgents = 200

// Agent is one saved agent.
type Agent struct {
	ID          ids.AgentID `json:"id" doc:"The agent's id. A turn names it in agent."`
	Name        string      `json:"name" doc:"What the person calls it, such as Claude Code · sonnet. Unique, ignoring case."`
	Description string      `json:"description,omitempty" doc:"The agent's role: a first line that says what it is for, then, after a blank line, the role text. A claude or codex turn is told it whole, in the instructions it gets; opencode and agy turns get no instructions."`
	// Owner is whose authority and subscription the agent uses.
	Owner   event.Owner `json:"owner"`
	Harness string      `json:"harness" doc:"The program that runs the agent's loop."`
	Access  string      `json:"access" doc:"How the harness reaches its model: subscription (the tool's own login on the machine that runs the turn), openrouter (the OpenRouter key, the secret model/openrouter), api (the vendor's API key, the secret model/<name>), or a provider: xai (the xAI API key, the secret model/xai). Each key is set with PUT /api/v0/secrets/model/<name>."`
	Model   string      `json:"model,omitempty" doc:"The model, passed as --model. Absent: the harness's own default. Required for openrouter, in OpenRouter's naming, such as deepseek/deepseek-v4.1-flash."`
	KeyEnv  string      `json:"key_env,omitempty" doc:"For openrouter: the name of the variable the agent's CLI reads its key from. It holds only a placeholder: control's relay adds the key, the secret model/openrouter. Control reads no key from its environment. Never the key."`
	// Mode is where the agent's edits land, and its sessions take it: never
	// whoever opens one. It decides no action.
	Mode string `json:"mode" doc:"Where the agent's edits land: direct (in your folder as it is when pointed there), or copy, which only an agent saved before 0.7.7 has. Set when the agent is created, and fixed after. What the agent may do is its key's to say. In a session with no folder it changes nothing. A copy agent is refused on a folder with 410."`
	// Box is policy.BoxNone for an agent that asks to run with no box,
	// policy.BoxAsker for one that runs in the box of whoever asks it; empty,
	// its turns run in the box. An ask, never a grant: its key decides it
	// (queue/box.go).
	Box string `json:"box,omitempty" doc:"none: the agent asks to run with no box where it works in the person's folder as it is, or in a session with no folder. asker: it asks for the box of whoever asks it. Absent: the box."`
	// Home is whose config the agent's harness reads: HomePerson or
	// HomeAgent. Set when the agent is created, never changed after (design
	// 16.11).
	Home string `json:"home,omitempty" doc:"Whose setup the agent's harness reads: person (the person's own config folder on the machine, as before) or agent (a config folder of the agent's own on each machine that runs it, kept across its sessions, which holds a login of its own: GET /api/v0/runners lists each home's sign-in line under logins: run it on that machine to sign the home in; until then the agent's turns there on access subscription end failed with that line, and never use your own login)."`
	// KeyID is the id of the agent's own key, from its row (Backend), never
	// from this JSON: the row is the one owner of it.
	KeyID string `json:"-"`
	// From is the package the agent was made from, kept as made. Nothing
	// reads it when a turn runs: the agent's own fields are the whole agent.
	From    *event.PackageRef `json:"from,omitempty"`
	Created time.Time         `json:"created"`
	Updated time.Time         `json:"updated"`
}

// Home values (Agent.Home).
const (
	// HomePerson: the harness reads the person's own config folder.
	HomePerson = "person"
	// HomeAgent: the harness reads a config folder of the agent's own, one
	// per agent on each machine that runs it (run.Request.AgentHome).
	HomeAgent = "agent"
)

// BadHome is why a home is refused: a word that names none.
const BadHome = "home must be person or agent"

// HomeFixed is why an update that changes an agent's home is refused.
const HomeFixed = "home is set when the agent is created and cannot be changed: create a new agent with the home you want"

// Fields are what a person sets on an agent: everything but its id and times.
type Fields struct {
	Name string `json:"name" doc:"1 to 100 bytes, unique among the agents, ignoring case."`
	// Description is a pointer so an update that leaves it out keeps it.
	Description *string `json:"description,omitempty" doc:"The agent's role, at most 16384 bytes (16 KiB) of text: a first line that says what it is for, a blank line, then the role text. A claude or codex turn is told it whole; lists show the first line. Optional. On an update, absent keeps the agent's description and an empty string clears it."`
	Harness     string  `json:"harness" doc:"The program that runs the agent's loop. A harness that is only planned is refused as not available yet."`
	Access      string  `json:"access" doc:"subscription, openrouter or api. api uses the vendor's API key, the secret model/<name> (claude: anthropic, codex: openai, agy: gemini). opencode runs on openrouter, or on a provider: xai (the secret model/xai)."`
	Model       string  `json:"model,omitempty" doc:"Optional for subscription and api. Required for openrouter and a provider."`
	KeyEnv      string  `json:"key_env,omitempty" doc:"For openrouter only: a variable name ending in _KEY, such as OPENROUTER_API_KEY, which is used when this is absent."`
	Mode        string  `json:"mode,omitempty" doc:"direct: where the agent's edits land on a folder, the folder itself. In a session with no folder it changes nothing. Required on a create: absent, or another word, is refused with 400 and nothing is saved. An agent's mode is never changed: an update that sends another than the agent's is refused with 400, and absent keeps it."`
	// Box is a pointer so an update that leaves it out keeps it.
	Box  *string `json:"box,omitempty" doc:"none asks to run the agent's turns with no box, the wall AgentBus builds around a turn's processes. It holds where the agent works in the folder as it is or in a session with no folder. Asking grants nothing: the agent's key must allow the action box on Box::none, as the root key does and every key not narrowed. When it does not, each such turn ends failed and names the line. Whoever asks makes no difference: a turn in the box that starts an agent of box none starts it with no box. What decides whether it may start it is startTurn on that agent, by the asking turn's own key. asker runs each turn in the box of whoever asks: in the box when the turn that asks is in it, and as none does when that turn, or the person, has none. Absent on a create, or an empty string: the box. On an update, absent keeps what the agent has."`
	Home string  `json:"home,omitempty" doc:"person or agent: whose setup the agent's harness reads. person, the default, is the person's own config folder (rules, MCP servers, plugins, skills). agent is a config folder of the agent's own on each machine that runs it, empty at first and kept across its sessions, which holds the tool's own login for that agent: GET /api/v0/runners lists each home's sign-in line under logins: run it on that machine to sign the home in with the vendor's own command, and the tool renews it there. On access subscription a turn runs on that login or ends failed, naming the machine and the line; it never runs on the person's login. Its first turn on a machine makes the home, and so ends that way. Set on a create only: an update that sends another value than the agent's is refused with 400, and absent keeps it."`
}

// BadMode is why a mode is refused: absent on a create, or a word that names
// no mode.
const BadMode = "mode must be direct"

// ModeFixed is why an update that changes an agent's mode is refused.
const ModeFixed = "mode is set when the agent is created and cannot be changed: create a new agent"

// PackageNoMode is why an agent made from package names no mode: neither
// the package nor the body gave one. It starts with BadMode. A package's agent is never given a mode without a word:
// direct edits the person's folder at once.
func PackageNoMode(pkg string) string {
	return BadMode + ": package " + pkg + " names no mode, and none was sent, so nothing was saved. " +
		"Send mode direct with it, for an agent that works in the folder itself."
}

// BadBox is why a box is refused: a word that names none.
const BadBox = "box must be none or asker, or left out for the box"

// validMode says m names a mode.
func validMode(m string) bool {
	return m == settings.ModeDirect || m == settings.ModeCopy
}

// keyEnvShape is a variable name an OpenRouter agent may read. It must end in
// _KEY, so an agent cannot be pointed at any variable of the service.
var keyEnvShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,123}_KEY$`)

// KeyEnvShape is the shape of Fields.KeyEnv, for the API's description.
func KeyEnvShape() string { return keyEnvShape.String() }

// idShape is the shape of an agent id: the API's path id shape.
var idShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Errors.
var (
	ErrNotFound = errors.New("agents: no such agent")
	ErrFull     = errors.New("agents: too many agents")
)

// Invalid says why fields were refused, in words fit for the person.
type Invalid struct{ Why string }

func (e *Invalid) Error() string { return e.Why }

// Check says what is wrong with f, or "". It fills KeyEnv for openrouter and
// trims the name.
func Check(f *Fields) string {
	_, why := CheckField(f)
	return why
}

// CheckField is Check, with the field the refusal is about: name,
// description, harness, access, model, key_env, mode or box. Both "" when f is
// fine.
func CheckField(f *Fields) (field, why string) {
	f.Name = strings.TrimSpace(f.Name)
	switch {
	case f.Mode != "" && !validMode(f.Mode):
		return "mode", BadMode
	case f.Box != nil && *f.Box != "" && *f.Box != policy.BoxNone && *f.Box != policy.BoxAsker:
		return "box", BadBox
	case f.Home != "" && f.Home != HomePerson && f.Home != HomeAgent:
		return "home", BadHome
	case NameWhy(f.Name) != "":
		return "name", NameWhy(f.Name)
	case planned(f.Harness):
		return "harness", "harness " + f.Harness + " is not available yet (planned: " + harness.PlannedList() + "); use " + harness.NameList()
	case IsCommand(f.Harness):
		return "harness", "harness " + f.Harness + " runs commands, and no agent is saved on it; use " + harness.AgentNameList()
	case !known(f.Harness):
		return "harness", "harness must be " + harness.AgentNameList()
	case f.Access != Subscription && f.Access != OpenRouter && f.Access != API && !isProvider(f.Access):
		return "access", "access must be subscription, openrouter, api or a provider (xai)"
	case !offers(f.Harness, f.Access):
		return "access", "harness " + f.Harness + " cannot use access " + f.Access + " yet"
	case f.Model != "" && !run.ModelShape.MatchString(f.Model):
		return "model", "model must match " + run.ModelShape.String()
	case f.Description != nil && (len(*f.Description) > MaxDescription || !utf8.ValidString(*f.Description) || strings.ContainsRune(*f.Description, 0)):
		return "description", "description must be at most " + strconv.Itoa(MaxDescription) + " bytes (16 KiB) of text"
	}
	if isProvider(f.Access) && f.Model == "" {
		return "model", "an agent on a provider needs a model, such as " + firstModel(f.Access)
	}
	if f.Access == OpenRouter {
		if f.Model == "" {
			return "model", "an openrouter agent needs a model, such as deepseek/deepseek-v4.1-flash"
		}
		if f.KeyEnv == "" {
			f.KeyEnv = DefaultKeyEnv
		}
		if !keyEnvShape.MatchString(f.KeyEnv) {
			return "key_env", "key_env must be a variable name ending in _KEY, such as " + DefaultKeyEnv
		}
	} else if f.KeyEnv != "" {
		return "key_env", "key_env is for openrouter agents only"
	}
	return "", ""
}

// NameWhy says what is wrong with name as a saved agent's name, or "": 1
// to 100 bytes of text on one line. CheckField trims it first; a policy's
// resource Agent::<name> is held to it too (package policy).
func NameWhy(name string) string {
	if name == "" || len(name) > MaxName || !utf8.ValidString(name) || strings.ContainsAny(name, "\x00\r\n") {
		return "name must be 1 to 100 bytes of text on one line"
	}
	return ""
}

// Backend keeps the agents and their keys: control's queue (queue/agents.go).
// Each write is one transaction, and refuses a caller whose key has ended.
type Backend interface {
	Agents() ([]agentrow.Row, error)
	// AddAgent makes the agent and its key, with its own lines, and answers the
	// key's id.
	AddAgent(id string, data json.RawMessage, lines policy.Spec, c agentrow.Change) (key string, err error)
	// SetAgent replaces the agent's data. Its key stays as it is.
	SetAgent(id string, data json.RawMessage, c agentrow.Change) error
	// RemoveAgent removes the agent and ends its key.
	RemoveAgent(id string, c agentrow.Change) error
}

// Store keeps the saved agents. Its methods are safe to call at once from
// many goroutines of one process.
type Store struct {
	b     Backend
	owner event.Owner
	now   func() time.Time
	mu    sync.Mutex
	list  []Agent
	// removed are the agents that were removed, each with the id of its key,
	// so a turn that names one is told so (RemovedError).
	removed map[ids.AgentID]string
	// were are the names of the removed ones (Name).
	were map[ids.AgentID]string
}

// Editor writes the saved agents as one caller: a new agent's key is made by
// its key, and each change's event says who made it.
type Editor struct {
	s     *Store
	asker agentrow.Asker
	by    json.RawMessage
}

// As is s written by the caller asker, which the record names as by, its event.By
// as JSON.
func (s *Store) As(asker agentrow.Asker, by json.RawMessage) Editor {
	return Editor{s: s, asker: asker, by: by}
}

func (e Editor) change(keys ...string) agentrow.Change {
	return agentrow.Change{Asker: e.asker, By: e.by, Keys: keys}
}

// ErrRemoved is an agent that was removed: a turn that names it is refused,
// and names another. The error is a RemovedError.
var ErrRemoved = errors.New("agents: the agent was removed")

// RemovedError is ErrRemoved with the agent's key, which ended with it.
type RemovedError struct{ KeyID string }

func (e *RemovedError) Error() string { return ErrRemoved.Error() }

// Is says a RemovedError is ErrRemoved.
func (e *RemovedError) Is(target error) bool { return target == ErrRemoved }

// known says an agent can be saved on name.
func known(name string) bool {
	_, ok := harness.Get(name)
	return ok
}

// offers says the harness name can run on access.
func offers(name, access string) bool {
	h, ok := harness.Get(name)
	return ok && harness.Offers(h.Info(), access)
}

// planned says name is a harness listed as coming.
func planned(name string) bool {
	for _, p := range harness.Planned() {
		if p.Name == name {
			return true
		}
	}
	return false
}

// Open reads the agents from b. owner owns every agent made from now. now nil
// means time.Now.
func Open(b Backend, owner event.Owner, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	rows, err := b.Agents()
	if err != nil {
		return nil, err
	}
	s := &Store{b: b, owner: owner, now: now, removed: map[ids.AgentID]string{}, were: map[ids.AgentID]string{}}
	for _, r := range rows {
		switch {
		case r.State == agentrow.Removed && len(r.Data) == 0:
			// Never an agent, so none that was removed.
		case r.State == agentrow.Removed:
			s.removed[ids.AgentID(r.ID)] = r.Key
			var a Agent
			if json.Unmarshal(r.Data, &a) == nil {
				s.were[ids.AgentID(r.ID)] = a.Name
			}
		default:
			var a Agent
			if err := json.Unmarshal(r.Data, &a); err != nil || string(a.ID) != r.ID || !idShape.MatchString(r.ID) {
				return nil, fmt.Errorf("agents: the stored agent %s cannot be read", strconv.Quote(r.ID))
			}
			a.KeyID, a.Mode = r.Key, policy.StoredMode(a.Mode)
			s.list = append(s.list, a)
		}
	}
	return s, nil
}

// List is every agent, in the order they were made.
func (s *Store) List() []Agent {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Agent, len(s.list))
	copy(out, s.list)
	return out
}

// Get is one agent.
func (s *Store) Get(id ids.AgentID) (Agent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.list {
		if a.ID == id {
			return a, nil
		}
	}
	return Agent{}, ErrNotFound
}

// Name is agent id's name, a removed one's as it was: the record holds what was
// done to it by its id, and a policy's line names it by its name. "" for one
// that has none, or that is not known.
func (s *Store) Name(id ids.AgentID) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.list {
		if a.ID == id {
			return a.Name
		}
	}
	return s.were[id]
}

// Named is the agent called name, ignoring case, as names are unique
// (nameTaken). A removed agent is called nothing.
func (s *Store) Named(name string) (Agent, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.list {
		if strings.EqualFold(a.Name, name) {
			return a, true
		}
	}
	return Agent{}, false
}

// Create saves a new agent. Fields it refuses come back as *Invalid. Its
// mode is required: the mode is the room the agent gets, so whoever makes it
// says which, and no default stands in for it (his call, 2026-12-10).
func (s *Store) Create(f Fields) (Agent, error) { return Editor{s: s}.Create(f) }

// Create is Store.Create, its change made by e's caller.
func (e Editor) Create(f Fields) (Agent, error) { return e.CreateFrom(f, nil, policy.Spec{}) }

// CreateFrom is Create of an agent made from the package from: the agent
// keeps from, and the change's settings.changed event names it. f is the
// whole agent, filled from the package by the caller; nil from is one made
// without. lines are its key's own policy, held to the caller's key's
// (*policy.Gap); an empty one narrows nothing.
func (e Editor) CreateFrom(f Fields, from *event.PackageRef, lines policy.Spec) (Agent, error) {
	s := e.s
	if f.Mode != settings.ModeDirect {
		return Agent{}, &Invalid{BadMode}
	}
	if strings.Contains(strings.TrimSpace(f.Name), "*") {
		return Agent{}, &Invalid{NoPattern}
	}
	if why := commandName(f.Name); why != "" {
		return Agent{}, &Invalid{why}
	}
	if why := Check(&f); why != "" {
		return Agent{}, &Invalid{why}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.list) >= MaxAgents {
		return Agent{}, ErrFull
	}
	if why := s.nameTaken(f.Name, ""); why != "" {
		return Agent{}, &Invalid{why}
	}
	now := s.now().UTC()
	a := Agent{ID: ids.AgentID("a_" + randomHex(8)), Owner: s.owner, Home: f.Home, From: from, Created: now, Updated: now}
	if a.Home == "" {
		a.Home = HomePerson
	}
	a.set(f)
	data, err := json.Marshal(a)
	if err != nil {
		return Agent{}, err
	}
	// Only the create's event names the package: a later edit keeps from
	// in the agent, and its event names the fields it changed.
	c := e.change(string(a.ID))
	if from != nil {
		if c.Package, err = json.Marshal(from); err != nil {
			return Agent{}, err
		}
	}
	if a.KeyID, err = s.b.AddAgent(string(a.ID), data, lines, c); err != nil {
		return Agent{}, fmt.Errorf("agents: the agent could not be saved: %w", err)
	}
	s.list = append(append([]Agent(nil), s.list...), a)
	return a, nil
}

// Update replaces an agent's fields; a description left out stays. Its id,
// owner and Created stay. Every session of the agent runs its next turn on
// the agent as updated; the record keeps what each past turn ran on.
func (s *Store) Update(id ids.AgentID, f Fields) (Agent, error) {
	return Editor{s: s}.Update(id, f)
}

// Update is Store.Update, its change made by e's caller.
func (e Editor) Update(id ids.AgentID, f Fields) (Agent, error) {
	s := e.s
	if why := Check(&f); why != "" {
		return Agent{}, &Invalid{why}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return Agent{}, ErrNotFound
	}
	if why := s.nameTaken(f.Name, id); why != "" {
		return Agent{}, &Invalid{why}
	}
	if why := commandName(f.Name); why != "" && !strings.EqualFold(f.Name, s.list[i].Name) {
		return Agent{}, &Invalid{why}
	}
	if f.Home != "" && f.Home != s.list[i].Home {
		return Agent{}, &Invalid{HomeFixed}
	}
	if f.Mode != "" && f.Mode != s.list[i].Mode {
		return Agent{}, &Invalid{ModeFixed}
	}
	list := append([]Agent(nil), s.list...)
	list[i].set(f)
	list[i].Updated = s.now().UTC()
	data, err := json.Marshal(list[i])
	if err != nil {
		return Agent{}, err
	}
	if err := s.b.SetAgent(string(id), data, e.change(changedFields(s.list[i], list[i])...)); err != nil {
		return Agent{}, fmt.Errorf("agents: the agent could not be saved: %w", err)
	}
	s.list = list
	return list[i], nil
}

// Remove removes an agent and ends its key, with every key made below it. Its
// sessions keep their record, and take no more turns: a session's turns run on
// its agent (store.SessionAgent).
func (s *Store) Remove(id ids.AgentID) error { return Editor{s: s}.Remove(id) }

// Remove is Store.Remove, its change made by e's caller.
func (e Editor) Remove(id ids.AgentID) error {
	s := e.s
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(id)
	if i < 0 {
		return ErrNotFound
	}
	if err := s.b.RemoveAgent(string(id), e.change(string(id), string(id)+settings.RemovedKey)); err != nil {
		return fmt.Errorf("agents: the agent could not be removed: %w", err)
	}
	s.removed[id], s.were[id] = s.list[i].KeyID, s.list[i].Name
	s.list = append(append([]Agent(nil), s.list[:i]...), s.list[i+1:]...)
	return nil
}

// Resolve is what a turn names, as it is now: a saved agent by id, or a command
// (Command). An agent that was removed is a RemovedError. A harness's name is
// no agent: one with a model runs only as an agent somebody saved.
func (s *Store) Resolve(id ids.AgentID) (Agent, error) {
	a, err := s.Get(id)
	if err == nil {
		return a, nil
	}
	if c, ok := Command(id); ok {
		return c, nil
	}
	s.mu.Lock()
	key, gone := s.removed[id]
	s.mu.Unlock()
	if gone {
		return Agent{}, &RemovedError{KeyID: key}
	}
	return Agent{}, err
}

// Command is what a turn that names id runs when id is a harness with no model:
// a command line, on its one access. It is no agent (his decision, 2026-12-27),
// so it has no id, no name, no mode and no key: it runs in its caller's place
// and box, with its caller's key (queue/box.go).
func Command(id ids.AgentID) (Agent, bool) {
	if !IsCommand(string(id)) {
		return Agent{}, false
	}
	return Agent{Harness: string(id), Access: harness.None}, true
}

// IsCommand says the harness called name runs a command line and no model.
func IsCommand(name string) bool {
	h, ok := harness.Get(name)
	return ok && h.Info().NoModel
}

// commandName is why name cannot be an agent's, or "": a turn that names it runs
// a command.
func commandName(name string) string {
	if name = strings.ToLower(strings.TrimSpace(name)); !IsCommand(name) {
		return ""
	}
	return "name " + strconv.Quote(name) + " is a command's: a turn that names it runs a command line, never an agent. Pick another"
}

// Lookup is the agent a request names, found by resolve. When resolve finds
// none, a retry gets a stand-in, with id as both its id and its harness: the
// queue matches the idempotency key against the request as first asked and
// answers with the first job. retried says the request's key was used
// before; nil means the request is no retry. why is resolve's error when the
// request is no retry; err is retried's.
func Lookup(id ids.AgentID, resolve func(ids.AgentID) (Agent, error), retried func() (bool, error)) (ag Agent, why, err error) {
	ag, why = resolve(id)
	if why == nil {
		return ag, nil, nil
	}
	if retried == nil {
		return Agent{}, why, nil
	}
	known, err := retried()
	if err != nil {
		return Agent{}, nil, err
	}
	if !known {
		return Agent{}, why, nil
	}
	return Agent{ID: id, Harness: string(id)}, nil, nil
}

func (a *Agent) set(f Fields) {
	a.Name, a.Harness, a.Access, a.Model, a.KeyEnv = f.Name, f.Harness, f.Access, f.Model, f.KeyEnv
	if f.Description != nil {
		a.Description = *f.Description
	}
	if f.Mode != "" {
		a.Mode = f.Mode
	}
	if f.Box != nil {
		a.Box = *f.Box
	}
}

// NoPattern is why a new agent's name is refused when it holds *: a policy's
// line names an agent as Agent::<name>, where * is a pattern, so a name with
// one could never be named alone.
const NoPattern = "name must not hold *: a policy's line reads * as a pattern"

func (s *Store) index(id ids.AgentID) int {
	for i, a := range s.list {
		if a.ID == id {
			return i
		}
	}
	return -1
}

func (s *Store) nameTaken(name string, except ids.AgentID) string {
	for _, a := range s.list {
		if a.ID != except && strings.EqualFold(a.Name, name) {
			return "an agent named " + strconv.Quote(a.Name) + " already exists"
		}
	}
	return ""
}

// changedFields names what an update changed, as id.field, such as
// a_1234.model. Never a value.
func changedFields(old, now Agent) []string {
	var out []string
	for _, f := range []struct {
		name string
		a, b string
	}{{"name", old.Name, now.Name}, {"harness", old.Harness, now.Harness}, {"access", old.Access, now.Access},
		{"model", old.Model, now.Model}, {"key_env", old.KeyEnv, now.KeyEnv}, {"description", old.Description, now.Description},
		{"mode", old.Mode, now.Mode}, {"box", old.Box, now.Box}} {
		if f.a != f.b {
			out = append(out, string(now.ID)+"."+f.name)
		}
	}
	if out == nil {
		out = []string{string(now.ID)}
	}
	return out
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

// isProvider says access names a provider (harness.Providers).
func isProvider(access string) bool {
	_, ok := harness.ProviderOf(access)
	return ok
}

// firstModel is the first model the provider named access offers.
func firstModel(access string) string {
	if p, ok := harness.ProviderOf(access); ok && len(p.Models) > 0 {
		return p.Models[0]
	}
	return "its model's id"
}
