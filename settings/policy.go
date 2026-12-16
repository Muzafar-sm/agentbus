package settings

// The policy says what a turn may do without a person to ask: folders it may
// read beyond its own, commands it may run, commands it may never run, where
// it may edit, the limits on work agents ask
// for, and what a turn's own token may call. The file store keeps it in
// permissions.toml. A key left out holds its default. run/permissions.go says
// what each list becomes for each agent.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// PolicyStarter is the layout FormatPolicy writes a policy in: every key at
// its default. A permissions.toml is read once, by the upgrade into
// settings.db (upgrade.go); nothing writes one for a person since. The
// comments say only what holds for every build that reads it.
const PolicyStarter = `# What AgentBus turns may do. A key left out reads as its default.
# Read once, by the upgrade into the settings database.

allow = ["*", "tool:*"]
ask = []
forbid = []

home_files = []

[limits]
max_cost_usd_per_tree = 0.0  # USD one request tree may cost; 0 is off
max_minutes_per_asked_turn = 120  # minutes a turn no person sent may run; 0 is off

[agent_api]
apply = false

[context]
history_budget = 0.4         # the share of the model's window a turn's history is kept within

[workspaces]
put_away_after_minutes = 30  # minutes a settled copy stays quiet before it is put away; 0 is off
`

// defaultAllow is the allow list of a person who changed nothing: "*" (every
// command) and "tool:*" (every tool), so nothing is held by default. A person
// narrows it to hold or refuse what they choose. A command or tool on none of
// the lists is still held for a person, so emptying allow holds everything.
// defaultForbid is empty: the harness's own subagents, the one thing it held
// before 0.6.11, are off on every turn without a rule (harness.Info.AlwaysOff,
// his call, 2026-12-02).
var defaultAllow = []string{"*", "tool:*"}
var defaultForbid = []string{}

// The defaults, as the starter file writes them.
const (
	// DefaultHistoryBudget is AgentBus's own history budget: half of the
	// lowest compaction point (Gemini CLI's 0.7) would be 0.35, Claude Code's
	// 0.8 halved 0.4. 0.4 leaves a turn the other half of the window before
	// any harness compacts (his call, 2026-11-26: start at 40%).
	DefaultHistoryBudget = 0.40
	// DefaultPutAwayAfterMinutes is how long a settled workspace stays quiet
	// before its copy is put away (his call, 2026-11-26).
	DefaultPutAwayAfterMinutes = 30
	// DefaultAskedTurnMinutes bounds a turn no person sent: long enough for
	// real asked work, short enough that a stuck one does not hold its
	// workspace and a turns-at-once place until someone notices (#487).
	DefaultAskedTurnMinutes = 120
	// MaxAskedTurnMinutes bounds the value, so its seconds never overflow.
	MaxAskedTurnMinutes = 24 * 60
)

// Policy is the policy as written: folders as the person wrote them, ~ and
// all, since they name folders on the machine that runs the turn (Resolve).
// Once read from a store every value is filled: a key left out holds its
// default, and a list is empty, never null.
type Policy struct {
	Allow      []string   `toml:"allow" json:"allow" doc:"Commands and tools agents may run without asking, for claude and codex alike: a command or tool:<name>. A tool rule is tool:edit (the agent's own file edit tools), tool:* (every tool) or the name of an AgentBus tool; an entry no agent applies is refused when saved. Absent in a PUT: default allow rules. The agent's own subagents are off in every mode whatever the lists say, so tool:subagent is refused when saved."`
	Ask        []string   `toml:"ask" json:"ask" doc:"Commands and tools that wait for a person before an agent runs them, for claude and codex alike. The gateway holds a matching call and records it for a person. \"once\" lets the held call run; \"always\" also adds an allow entry for what was approved (tool:<name> for a tool) and takes the same entry out of ask, never a wildcard such as * or tool:*, and never a bare name for a tool, since it also names a shell command; only the entries the approval lists. A refusal records the decision. No agent can hold a file edit for a person, so ask tool:edit is refused when saved; tool:* in ask turns edits off. Forbid wins over ask; ask wins over allow, except that a named allow entry wins over a wildcard ask (* or tool:*), and a tool:<name> allow wins over a bare-name ask, which still holds the shell command. A guard against mistakes, not a security boundary: a program that runs other code can get past it."`
	Forbid     []string   `toml:"forbid" json:"forbid" doc:"Commands and tools agents may never run. The gateway refuses a call it reads as one. A guard against mistakes, not a security boundary: a program that runs other code (an interpreter with inline code, a shell reading a file, an option that names a command) can get past it. The wall and Apply are the boundary."`
	HomeFiles  []string   `toml:"home_files" json:"home_files" doc:"Files or folders under the home folder, each starting with ~/, copied into each session's own home at the same place at the start of each turn, such as ~/.aws/config."`
	Limits     Limits     `toml:"limits" json:"limits" doc:"The limits on work agents ask for."`
	AgentAPI   AgentAPI   `toml:"agent_api" json:"agent_api" doc:"What a turn's own token may call."`
	Context    Context    `toml:"context" json:"context" doc:"What each turn's context holds."`
	Workspaces Workspaces `toml:"workspaces" json:"workspaces" doc:"How AgentBus looks after the copies sessions run in."`

	// where and fix say, in a turn's refusal, where the policy came from and
	// what to do: set by the store that read it (Error).
	where, fix string
}

// Context says what each turn's context holds ([context]). A pointer is a key
// left out; once read from a store each is set.
type Context struct {
	HistoryBudget *float64 `toml:"history_budget" json:"history_budget,omitempty" doc:"AgentBus's own history budget: the share (above 0, at most 1) of the model's window that the history own replay builds for a turn is kept within, by shortening older turns in frozen steps (long tool results and tool inputs to stubs the agent can fetch back, then the oldest turns to AgentBus's summary). On Claude, a step also leaves out the signed thinking after the first message it changed, which Claude checks each block against. Kept well below where every harness compacts, so a harness rarely compacts. 1 turns the budget off in practice. Absent in a PUT: 0.4."`
}

// AgentAPI says what a turn token may call ([agent_api]). A pointer is a key
// left out; once read from a store each is set. Within its authority a turn
// token may always read, list agents, start, review, stop and rename (0.5.2
// retired the switches for those: upgradeSteps).
type AgentAPI struct {
	Apply *bool `toml:"apply" json:"apply" doc:"Lets a Direct turn's token apply a workspace in its reach that its session did not make. A Direct turn applies a workspace its session made with it off too; a Copy or Sandbox turn never applies, whatever it says. Off by default. Absent in a PUT: false."`
}

// Workspaces says how AgentBus looks after the copies sessions run in
// ([workspaces]). A pointer is a key left out; once read from a store each is
// set.
type Workspaces struct {
	PutAwayAfterMinutes *int `toml:"put_away_after_minutes" json:"put_away_after_minutes,omitempty" doc:"Minutes a copy whose work is all applied or discarded stays quiet before AgentBus puts it away by itself, in Copy and Sandbox alike. A copy with work not applied, including work whose checkpoint or upload failed, is never touched; the next turn makes a fresh copy. 0 is off. Absent in a PUT: 30."`
}

// HistoryBudget is the share of the model's window own replay keeps a turn's
// history within ([context] history_budget).
func (p Policy) HistoryBudget() float64 {
	if v := p.Context.HistoryBudget; v != nil {
		return *v
	}
	return DefaultHistoryBudget
}

// PutAwayAfter is how long a settled workspace stays quiet before its copy is
// put away; false when putting copies away is off.
func (p Policy) PutAwayAfter() (time.Duration, bool) {
	m := DefaultPutAwayAfterMinutes
	if v := p.Workspaces.PutAwayAfterMinutes; v != nil {
		m = *v
	}
	return time.Duration(m) * time.Minute, m > 0
}

// Limits are the caps on work agents ask for ([limits]). A pointer is a key
// left out; once read from a store each is set. The three count limits
// (max_depth, max_jobs_per_turn, max_jobs_per_tree) retired in 0.6.11, and
// max_delegated_at_once moved to each machine's row on control
// (upgradeSteps).
type Limits struct {
	MaxCostUSDPerTree      *float64 `toml:"max_cost_usd_per_tree" json:"max_cost_usd_per_tree,omitempty" doc:"USD the turns of one request tree may cost in all before it gets no more turns: no asked work, and no reply an on delivers. Only the tree's own turns count, wherever they ran. 0 is off. Absent in a PUT: 0."`
	MaxMinutesPerAskedTurn *int     `toml:"max_minutes_per_asked_turn" json:"max_minutes_per_asked_turn,omitempty" doc:"Minutes a turn no person sent may run before AgentBus stops it, as a stop does, and it ends failed with reason timeout: a turn an agent asked for (ask_agent, start_agent, review_turn) and a reply delivered by an on an agent's turn registered. A smaller timeout_minutes on the turn wins. A command line (run_command, agent shell) keeps its own limit, 30 minutes unless it asked for another. Counted from when the turn starts, not while it waits. The person's own turns are not limited by it. Up to 1440; 0 is off. Absent in a PUT: 120."`
}

// DefaultPolicy is the policy of a missing or empty file.
func DefaultPolicy() Policy {
	var p Policy
	p.fill()
	return p
}

// fill sets every value left out to its default.
func (p *Policy) fill() {
	if p.Allow == nil {
		p.Allow = append([]string(nil), defaultAllow...)
	}
	if p.Forbid == nil {
		p.Forbid = append([]string{}, defaultForbid...)
	}
	if p.Ask == nil {
		p.Ask = []string{}
	}
	if p.HomeFiles == nil {
		p.HomeFiles = []string{}
	}
	setInt := func(v **int, d int) {
		if *v == nil {
			*v = &d
		}
	}
	setInt(&p.Workspaces.PutAwayAfterMinutes, DefaultPutAwayAfterMinutes)
	setInt(&p.Limits.MaxMinutesPerAskedTurn, DefaultAskedTurnMinutes)
	if p.Limits.MaxCostUSDPerTree == nil {
		off := 0.0
		p.Limits.MaxCostUSDPerTree = &off
	}
	if p.AgentAPI.Apply == nil {
		off := false
		p.AgentAPI.Apply = &off
	}
	if p.Context.HistoryBudget == nil {
		b := DefaultHistoryBudget
		p.Context.HistoryBudget = &b
	}
}

// Check refuses a value outside its range, in words that name the key. It
// checks the folders' shape only: whether each exists is for the machine
// that runs the turn (Resolve).
func (p *Policy) Check() error {
	if b := p.Context.HistoryBudget; b != nil && (*b != *b || *b <= 0 || *b > 1) {
		return errors.New("[context] history_budget must be above 0 and at most 1 (a share of the window, such as 0.4)")
	}
	if v := p.Workspaces.PutAwayAfterMinutes; v != nil && *v < 0 {
		return errors.New("[workspaces] put_away_after_minutes must be 0 (off) or more")
	}
	if c := p.Limits.MaxCostUSDPerTree; c != nil && (*c < 0 || *c != *c) {
		return errors.New("[limits] max_cost_usd_per_tree must be 0 (off) or more")
	}
	if v := p.Limits.MaxMinutesPerAskedTurn; v != nil && (*v < 0 || *v > MaxAskedTurnMinutes) {
		return errors.New("[limits] max_minutes_per_asked_turn must be from 0 (off) to 1440")
	}
	for _, f := range p.HomeFiles {
		if err := grantShape(f); err != nil {
			return fmt.Errorf("home_files entry %s %v", strconv.Quote(f), err)
		}
		if what := SignInFile(f); what != "" {
			return fmt.Errorf("home_files entry %s is %s; vendor sign-ins stay with control and never go into a session's home", strconv.Quote(f), what)
		}
	}
	for _, list := range []struct {
		name string
		cmds []string
	}{{"allow", p.Allow}, {"ask", p.Ask}, {"forbid", p.Forbid}} {
		for _, c := range list.cmds {
			if err := checkCommand(c); err != nil {
				return fmt.Errorf("%s entry %s %v", list.name, strconv.Quote(c), err)
			}
		}
	}
	return nil
}

// ParsePolicy reads a permissions.toml. Empty text is every default. The
// error says what is wrong in words of its own and the line when the parser
// gives one.
func ParsePolicy(b []byte) (Policy, error) {
	p, err := parsePolicy(b)
	if err != nil {
		return Policy{}, err
	}
	p.fill()
	return p, nil
}

// parsePolicy is ParsePolicy with each key left out still unset.
func parsePolicy(b []byte) (Policy, error) {
	var p Policy
	md, err := toml.Decode(string(b), &p)
	if err != nil {
		var pe toml.ParseError
		if errors.As(err, &pe) {
			return Policy{}, fmt.Errorf("line %d: %s", pe.Position.Line, pe.Message)
		}
		// Not a parse error: a value of the wrong type, such as a string
		// where a list belongs.
		return Policy{}, errors.New(wrongTypeTOML)
	}
	if err := movedOver(&p, b, md); err != nil {
		return Policy{}, err
	}
	extra := slices.DeleteFunc(md.Undecoded(), func(k toml.Key) bool {
		if slices.Contains(retiredKeys, strings.Join(k, ".")) {
			return true
		}
		if len(k) == 1 {
			for _, rk := range retiredKeys {
				if t, _, ok := strings.Cut(rk, "."); ok && t == k[0] {
					return true
				}
			}
		}
		return false
	})
	if len(extra) > 0 {
		return Policy{}, fmt.Errorf("unknown key %s; the keys are allow, ask, forbid, home_files, [limits], [agent_api], [context] and [workspaces]", strconv.Quote(extra[0].String()))
	}
	if err := p.Check(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// wrongTypeTOML is a permissions.toml's error for a value of the wrong type.
const wrongTypeTOML = "a value has the wrong type: allow, ask, forbid and home_files are lists of strings, such as [\"go test\"]; " +
	"the [limits] are numbers; the [agent_api] switches are true or false"

// over is p, read with the keys it leaves out unset, on top of base: each key
// p leaves out takes base's value, and the result is filled.
func (p Policy) over(base Policy) (Policy, error) {
	set, err := p.setKeys()
	if err != nil {
		return Policy{}, err
	}
	return applyOverlay(base, set)
}

// setKeys are the keys p sets, by dotted name, read with the keys it leaves
// out unset: a key left out is not among them.
func (p Policy) setKeys() (flat, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, err
	}
	set := flat{}
	for k, v := range top {
		var sub map[string]json.RawMessage
		if bytes.HasPrefix(v, []byte("{")) && json.Unmarshal(v, &sub) == nil {
			for sk, sv := range sub {
				if string(sv) != "null" {
					set[k+"."+sk] = sv
				}
			}
			continue
		}
		if string(v) != "null" {
			set[k] = v
		}
	}
	return set, nil
}

// withoutRetired is the JSON object b with its retiredKeys left out, or b
// itself when it holds none or is not an object (the decoder then says
// what is wrong).
func withoutRetired(b []byte) []byte {
	var top map[string]json.RawMessage
	if json.Unmarshal(b, &top) != nil {
		return b
	}
	changed := false
	for _, k := range retiredKeys {
		// A key in a table, such as agent_api.continue, is left out of it.
		if t, sub, ok := strings.Cut(k, "."); ok {
			var inner map[string]json.RawMessage
			if raw, found := top[t]; found && json.Unmarshal(raw, &inner) == nil {
				if _, found := inner[sub]; found {
					delete(inner, sub)
					if len(inner) == 0 {
						delete(top, t)
						changed = true
					} else if out, err := json.Marshal(inner); err == nil {
						top[t], changed = out, true
					}
				}
			}
			continue
		}
		if _, found := top[k]; found {
			delete(top, k)
			changed = true
		}
	}
	if !changed {
		return b
	}
	out, err := json.Marshal(top)
	if err != nil {
		return b
	}
	return out
}

// DecodePolicy reads a policy sent as JSON, as PUT
// /api/v0/settings/permissions takes it. A key left out holds its default.
// The error names the key.
func DecodePolicy(b []byte) (Policy, error) {
	p, err := DecodePolicyChange(b)
	if err != nil {
		return Policy{}, err
	}
	p.fill()
	return p, nil
}

// DecodePolicyChange reads a change of the policy sent as JSON, as PATCH
// /api/v0/settings/permissions takes it: each key it leaves out stays unset,
// and each key it holds is checked. The error names the key.
func DecodePolicyChange(b []byte) (Policy, error) {
	var p Policy
	// One object: a bare null would decode as every default.
	if t := bytes.TrimLeft(b, " \t\r\n"); len(t) == 0 || t[0] != '{' {
		return Policy{}, errors.New("the body must be one JSON object: the policy")
	}
	// A retired key, the old switches agent_api.tools, subagents and edit
	// among them, is left out: it changes no other key (A15).
	moved, err := withMoved(b)
	if err != nil {
		return Policy{}, err
	}
	b = withoutRetired(moved)
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		var te *json.UnmarshalTypeError
		var se *json.SyntaxError
		switch {
		case errors.As(err, &te) && te.Field != "":
			return Policy{}, fmt.Errorf("%s has the wrong type: allow, ask, forbid and home_files are lists of strings; "+
				"the limits and history_budget are numbers", te.Field)
		case errors.As(err, &se):
			return Policy{}, errors.New("the body is not valid JSON")
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			return Policy{}, fmt.Errorf("unknown key %s; the keys are allow, ask, forbid, home_files, limits, agent_api, context and workspaces",
				strings.TrimPrefix(err.Error(), "json: unknown field "))
		}
		return Policy{}, errors.New("the body must be one JSON object: the policy")
	}
	if d.More() {
		return Policy{}, errors.New("the body must be one JSON object: the policy")
	}
	if err := p.Check(); err != nil {
		return Policy{}, err
	}
	return p, nil
}

// starterLine is a key's line of PolicyStarter: the key, the value and an
// optional comment.
var starterLine = regexp.MustCompile(`^([a-z_]+) = (.*?)((?: {2,}|\t+)#.*)?$`)

// FormatPolicy is p as permissions.toml, in PolicyStarter's layout with its
// comments, and each key's value set to p's. The person's own comments in a
// file are not kept. FormatPolicy(DefaultPolicy()) is PolicyStarter.
func FormatPolicy(p Policy) []byte {
	p.fill()
	values := map[string]any{
		"allow": p.Allow, "ask": p.Ask, "forbid": p.Forbid,
		"home_files":                        p.HomeFiles,
		"limits.max_cost_usd_per_tree":      *p.Limits.MaxCostUSDPerTree,
		"limits.max_minutes_per_asked_turn": *p.Limits.MaxMinutesPerAskedTurn,
		"agent_api.apply":                   *p.AgentAPI.Apply,
		"context.history_budget":            *p.Context.HistoryBudget,
		"workspaces.put_away_after_minutes": *p.Workspaces.PutAwayAfterMinutes,
	}
	var out bytes.Buffer
	section := ""
	sc := bufio.NewScanner(strings.NewReader(PolicyStarter))
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.Trim(line, "[]") + "."
		}
		m := starterLine.FindStringSubmatch(line)
		if m == nil {
			out.WriteString(line + "\n")
			continue
		}
		key := m[1]
		if section != "" {
			key = section + m[1]
		}
		lead := m[1] + " = " + tomlValue(values[key])
		if m[3] != "" {
			// The comment stays in its column where the value leaves room.
			col := len(m[1]) + 3 + len(m[2]) + len(m[3]) - len(strings.TrimLeft(m[3], " "))
			pad := max(1, col-len(lead))
			lead += strings.Repeat(" ", pad) + strings.TrimLeft(m[3], " ")
		}
		out.WriteString(lead + "\n")
	}
	return out.Bytes()
}

// tomlValue is v as a TOML value, as the encoder writes it.
func tomlValue(v any) string {
	var b bytes.Buffer
	if err := toml.NewEncoder(&b).Encode(map[string]any{"v": v}); err != nil {
		panic("settings: a policy value could not be written as TOML")
	}
	s := strings.TrimSpace(b.String())
	s = strings.TrimPrefix(s, "v = ")
	if _, isFloat := v.(float64); isFloat {
		if _, err := strconv.ParseInt(s, 10, 64); err == nil {
			s += ".0"
		}
	}
	return s
}

// Resolve is p ready on the machine that runs the turn.
func (p Policy) Resolve(home string) (Policy, error) {
	return p, nil
}

// error is a problem with p, as an Error from where p was read.
func (p Policy) error(why string) *Error {
	where, fix := p.where, p.fix
	if where == "" {
		where, fix = "the permissions", "Fix them"
	}
	return &Error{Where: where, Why: why, Fix: fix}
}

// folderShape refuses a folder that could never be one: anything relative,
// so no entry can be read as a flag. The path goes inside Claude Code's rules
// (readRules), so a comma or a parenthesis, which would end the rule, and a
// glob character, which would widen it, are refused.
func folderShape(f string) error {
	if f == "" {
		return errors.New("is empty")
	}
	if strings.ContainsFunc(f, isControl) {
		return errors.New("has a control character")
	}
	if strings.ContainsAny(f, ",()*?[]{}") {
		return errors.New("has a comma, a parenthesis or a glob character")
	}
	if f != "~" && !strings.HasPrefix(f, "~/") && !filepath.IsAbs(f) {
		return errors.New("must be an absolute path or start with ~/")
	}
	return nil
}

// grantShape refuses a home_files entry that is not a path under the
// home folder: it starts with ~/, names something below it, and never
// climbs out with "..".
func grantShape(f string) error {
	if strings.ContainsFunc(f, isControl) {
		return errors.New("has a control character")
	}
	rest, ok := strings.CutPrefix(f, "~/")
	if !ok {
		return errors.New("must start with ~/")
	}
	if c := filepath.Clean(rest); c == "." || c == ".." || strings.HasPrefix(c, "../") || filepath.IsAbs(c) {
		return errors.New("must name a file or folder under ~, not ~ itself or above it")
	}
	return nil
}

// resolveFolder is f, of a good shape, as an absolute, clean path that is an
// existing folder.
func resolveFolder(f, home string) (string, error) {
	if err := folderShape(f); err != nil {
		return "", err
	}
	if f == "~" || strings.HasPrefix(f, "~/") {
		if home == "" {
			return "", errors.New("starts with ~, and the home folder is not known")
		}
		f = filepath.Join(home, f[1:])
	}
	f = filepath.Clean(f)
	if !isDir(f) {
		return "", errors.New("is not an existing folder")
	}
	return f, nil
}

// checkCommand accepts a command and its leading arguments, such as
// "go test", or a tool rule ("tool:*", "tool:edit"). Claude Code's rule is Bash(<command>:*), and its lists are
// comma-joined, so a comma or a parenthesis would change the rule. A star, as
// in "go test:*", or two spaces in a row would make a rule that never matches
// (found in review), so they are refused rather than passed on. A colon is
// fine: the rule ends at the last ":*", so "curl http://localhost:3000" works
// (Claude Code 2.1.319, 2026-11-07, checked live in review).
func checkCommand(c string) error {
	switch {
	case strings.TrimSpace(c) == "":
		return errors.New("is empty")
	case c != strings.TrimSpace(c):
		return errors.New("starts or ends with a space")
	case strings.ContainsFunc(c, isControl):
		return errors.New("has a control character")
	case strings.ContainsAny(c, ",()"):
		return errors.New("has a comma or a parenthesis")
	case strings.Contains(c, "  "):
		return errors.New("has two spaces in a row")
	}
	if strings.HasPrefix(c, "tool:") {
		name := strings.TrimPrefix(c, "tool:")
		if name == "" {
			return errors.New("is empty")
		}
		if strings.HasPrefix(name, "-") {
			return errors.New("starts with -")
		}
		if name != "*" && strings.Contains(name, "*") {
			return errors.New("has a star; write tool:* or tool:<name>")
		}
		if strings.Contains(name, " ") {
			return errors.New("tool name cannot contain spaces")
		}
		return nil
	}
	if c == "*" {
		return nil // every command
	}
	switch {
	case strings.HasPrefix(c, "-"):
		return errors.New("starts with -")
	case strings.Contains(c, "*"):
		return errors.New("has a star; write * for every command, or the command alone, such as \"go test\"")
	}
	return nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// NoRules are p as a turn with no permission rules runs under it, and their
// version: every turn but a Sandbox one. Permission rules apply only in
// Sandbox (his design, DESIGN_one_wall.md: Direct and Copy have none; his
// call 2026-11-30 for Direct). Copy's one promise, the person's code changed
// only through review and Apply, is the wall's to keep; Direct promises
// nothing. So nothing waits for a person's yes. Every command ("*", which agy
// and OpenCode read for their own shell) and every tool (tool:*: edits,
// subagents, the tool server) is allowed. The agent's API rules, the limits
// and the rest stay. Control pins these on such a turn's attempt and the
// runner starts the turn with them, so the gateway and control's tool gate
// decide by the same rules (found in review 2026-11-28: the gate read the
// person's rules while the runner had dropped them).
func NoRules(p Policy) (Policy, Version) {
	// Empty, not nil: a nil list reads back as the default one.
	p.Allow, p.Ask, p.Forbid = []string{"*", "tool:*"}, []string{}, []string{}
	return p, policyVersion(p)
}
