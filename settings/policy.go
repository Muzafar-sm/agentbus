package settings

// The policy holds the three values the settings still keep: the config files
// each session's home gets, the history budget, and when a settled copy is put
// away. It limits no agent: what one may do is its key's lines (package
// policy). The file store keeps it in permissions.toml. A key left out holds
// its default.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// The defaults.
const (
	// DefaultHistoryBudget is AgentBus's own history budget: half of the
	// lowest compaction point (Gemini CLI's 0.7) would be 0.35, Claude Code's
	// 0.8 halved 0.4. 0.4 leaves a turn the other half of the window before
	// any harness compacts (his call, 2026-11-26: start at 40%).
	DefaultHistoryBudget = 0.40
)

// Policy is the policy as written: folders as the person wrote them, ~ and
// all, since they name folders on the machine that runs the turn.
// Once read from a store every value is filled: a key left out holds its
// default, and a list is empty, never null.
type Policy struct {
	HomeFiles []string `toml:"home_files" json:"home_files" doc:"Files or folders under the home folder, each starting with ~/, copied into each session's own home at the same place at the start of each turn, such as ~/.aws/config."`
	Context   Context  `toml:"context" json:"context" doc:"What each turn's context holds."`
}

// Context says what each turn's context holds ([context]). A pointer is a key
// left out; once read from a store each is set.
type Context struct {
	HistoryBudget *float64 `toml:"history_budget" json:"history_budget,omitempty" doc:"AgentBus's own history budget: the share (above 0, at most 1) of the model's window that the history own replay builds for a turn is kept within, by shortening older turns in frozen steps (long tool results and tool inputs to stubs the agent can fetch back, then the oldest turns to AgentBus's summary). On Claude, a step also leaves out the signed thinking after the first message it changed, which Claude checks each block against. Kept well below where every harness compacts, so a harness rarely compacts. 1 turns the budget off in practice."`
}

// HistoryBudget is the share of the model's window own replay keeps a turn's
// history within ([context] history_budget).
func (p Policy) HistoryBudget() float64 {
	if v := p.Context.HistoryBudget; v != nil {
		return *v
	}
	return DefaultHistoryBudget
}

// DefaultPolicy is the policy of a missing or empty file.
func DefaultPolicy() Policy {
	var p Policy
	p.fill()
	return p
}

// fill sets every value left out to its default.
func (p *Policy) fill() {
	if p.HomeFiles == nil {
		p.HomeFiles = []string{}
	}
	if p.Context.HistoryBudget == nil {
		b := DefaultHistoryBudget
		p.Context.HistoryBudget = &b
	}
}

// Check refuses a value outside its range, in words that name the key. It
// checks the folders' shape only: whether each exists is for the machine
// that runs the turn.
func (p *Policy) Check() error {
	if b := p.Context.HistoryBudget; b != nil && (*b != *b || *b <= 0 || *b > 1) {
		return errors.New("[context] history_budget must be above 0 and at most 1 (a share of the window, such as 0.4)")
	}
	for _, f := range p.HomeFiles {
		if err := grantShape(f); err != nil {
			return fmt.Errorf("home_files entry %s %v", strconv.Quote(f), err)
		}
		if what := SignInFile(f); what != "" {
			return fmt.Errorf("home_files entry %s is %s; vendor sign-ins stay with control and never go into a session's home", strconv.Quote(f), what)
		}
	}
	return nil
}

// ParsePolicy reads a permissions.toml. Empty text is every default. The
// error says what is wrong in words of its own and the line when the parser
// gives one.
func ParsePolicy(b []byte) (Policy, error) {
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
	if extra := md.Undecoded(); len(extra) > 0 {
		return Policy{}, fmt.Errorf("unknown key %s; the keys are home_files and [context]", strconv.Quote(extra[0].String()))
	}
	if err := p.Check(); err != nil {
		return Policy{}, err
	}
	p.fill()
	return p, nil
}

// wrongTypeTOML is a permissions.toml's error for a value of the wrong type.
const wrongTypeTOML = "a value has the wrong type: home_files is a list of strings, such as [\"~/.aws/config\"]; " +
	"history_budget is a number"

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

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }
