package packages

// What a package needs, as its file declares it: the secret its service takes
// (an integration's), what a runner's machine must have, and the policy lines
// its role needs (an agent's), which go on the key of an agent made from it.
// Each need but policy says how a person meets it, in the package's own words:
// no code here or in control knows a package by its name. AgentBus installs
// none of them, and an unmet one stops no add. Whether one is met is control's
// to say (api/needs.go).

import (
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/staysup/agentbus/policy"
)

// The bounds of a need's texts: its how and its url in bytes, its short line in
// characters.
const (
	MaxHow   = 1024
	MaxShort = 80
	MaxURL   = 512
)

// Needs is what a package needs to do its job.
type Needs struct {
	Secret *SecretNeed  `json:"secret,omitempty" doc:"For an integration whose service takes a secret, always: how to get it. The secret is integration/<package>. Absent: the service takes none."`
	Runner []RunnerNeed `json:"runner,omitempty" doc:"What a runner's machine must have. AgentBus never installs it."`
	Policy *policy.Spec `json:"policy,omitempty" doc:"For an agent: the lines the role needs, in the shape a key's policy has: allow and forbid. An agent made from the package gets them on its own key, unless the create sends policy. They only take away: the key that makes the agent must hold each allow line. Absent: the agent keeps every line of the key that makes it."`
	// Agents and Integrations are an automation's.
	Agents       []string `json:"agents,omitempty" doc:"For an automation: the saved agents its steps ask, by name. They must exist when it runs; it makes, changes and removes none."`
	Integrations []string `json:"integrations,omitempty" doc:"For an automation: the integrations its steps and its agents use, by name; one whose tool a step uses must be here. A fact for the person: nothing is added or granted by it."`
}

// SecretNeed is the secret an integration's service takes.
type SecretNeed struct {
	How   string `json:"how" doc:"How a person gets the secret, such as which token to make, with which rights, and where. Plain text, at most 1024 bytes."`
	Short string `json:"short,omitempty" doc:"What the person does, in a few words, such as Create a fine-grained token: a screen shows it in place of how. Plain text, at most 80 characters. Absent: the package has none."`
	URL   string `json:"url,omitempty" doc:"The page where the person does it, https, in plain ASCII, at most 512 bytes, with no name or password in it. Absent: the package names none."`
}

// RunnerNeed is one thing a runner's machine must have.
type RunnerNeed struct {
	Name  string `json:"name" doc:"What it is: a harness, as a runner reports it, such as codex, or another name, such as browseros, which no runner can report yet."`
	How   string `json:"how" doc:"How a person installs it. Plain text, at most 1024 bytes."`
	Short string `json:"short,omitempty" doc:"What the person does, in a few words, such as Install Codex: a screen shows it in place of how. Plain text, at most 80 characters. Absent: the package has none."`
	URL   string `json:"url,omitempty" doc:"The page where the person does it, https, in plain ASCII, at most 512 bytes, with no name or password in it. Absent: the package names none."`
}

// Lines are the lines the key of an agent made from p gets, a copy. A package
// that lists none narrows nothing.
func (p Package) Lines() policy.Spec {
	if p.Needs == nil || p.Needs.Policy == nil {
		return policy.Spec{}
	}
	return p.Needs.Policy.Clone()
}

// HowOnRunner is how a person installs name on a runner's machine, in p's own
// words, or "" when p does not list it.
func (p Package) HowOnRunner(name string) string {
	if p.Needs != nil {
		for _, n := range p.Needs.Runner {
			if n.Name == name {
				return n.How
			}
		}
	}
	return ""
}

// needsOf reads m's needs, of a package of kind. An empty one is refused: it
// reads as "needs nothing", and would leave an agent every line of its maker.
func needsOf(m map[string]any, kind string) (*Needs, *Refusal) {
	v, present := m["needs"]
	if !present {
		return nil, nil
	}
	if kind != KindAgent && kind != KindIntegration && kind != KindAutomation {
		return nil, refuse("needs", "only an agent, an integration or an automation package has needs")
	}
	fields, ok := v.(map[string]any)
	if !ok {
		return nil, refuse("needs", "must be an object with secret, runner or policy, or for an automation agents and integrations")
	}
	var n Needs
	var r *Refusal
	for _, k := range sortedKeys(fields) {
		switch {
		case kind == KindAutomation && k == "agents":
			n.Agents, r = namesNeed(fields[k], "needs.agents", "agent")
		case kind == KindAutomation && k == "integrations":
			n.Integrations, r = namesNeed(fields[k], "needs.integrations", "integration")
		case kind == KindAutomation:
			r = refuse("needs."+k, "is not supported; an automation needs agents and integrations")
		case k == "policy" && kind == KindAgent:
			n.Policy, r = policyNeed(fields[k])
		case k == "policy":
			r = refuse("needs.policy", "only an agent package has policy lines")
		case k == "secret" && kind == KindIntegration:
			n.Secret, r = secretNeed(fields[k])
		case k == "secret":
			r = refuse("needs.secret", "only an integration package needs a secret")
		case k == "runner":
			n.Runner, r = runnerNeeds(fields[k])
		default:
			r = refuse("needs."+k, "is not supported; needs has secret, runner and policy")
		}
		if r != nil {
			return nil, r
		}
	}
	if len(fields) == 0 {
		return nil, refuse("needs", "holds nothing; leave it out")
	}
	return &n, nil
}

// policyNeed reads needs.policy by the check a sent policy gets
// (policy.SpecOf).
func policyNeed(v any) (*policy.Spec, *Refusal) {
	tree, ok := v.(map[string]any)
	if !ok {
		return nil, refuse("needs.policy", "must be an object with allow and forbid")
	}
	if r := noInputs(tree, "needs.policy"); r != nil {
		return nil, r
	}
	s, bad := policy.SpecOf(tree)
	if bad != nil {
		return nil, refuse(join("needs.policy", bad.Field), "%s", bad.Why)
	}
	if s.Allow == nil && len(s.Forbid) == 0 {
		return nil, refuse("needs.policy", "takes nothing away; leave it out, and the agent keeps every line of the key that makes it")
	}
	return &s, nil
}

func secretNeed(v any) (*SecretNeed, *Refusal) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, refuse("needs.secret", "must be an object with how, and optionally short and url")
	}
	for _, k := range sortedKeys(m) {
		if k != "how" && k != "short" && k != "url" {
			return nil, refuse("needs.secret."+k, "is not supported; a secret need has how, and optionally short and url, and the secret is integration/<package>")
		}
	}
	how, short, link, r := textsOf(m, "needs.secret")
	if r != nil {
		return nil, r
	}
	return &SecretNeed{How: how, Short: short, URL: link}, nil
}

func runnerNeeds(v any) ([]RunnerNeed, *Refusal) {
	list, ok := v.([]any)
	if !ok || len(list) == 0 {
		return nil, refuse("needs.runner", "must be a list of objects with name and how, and optionally short and url")
	}
	var out []RunnerNeed
	seen := map[string]bool{}
	for i, e := range list {
		field := "needs.runner[" + strconv.Itoa(i) + "]"
		m, ok := e.(map[string]any)
		if !ok {
			return nil, refuse(field, "must be an object with name and how, and optionally short and url")
		}
		for _, k := range sortedKeys(m) {
			if k != "name" && k != "how" && k != "short" && k != "url" {
				return nil, refuse(field+"."+k, "is not supported; a runner need has name and how, and optionally short and url")
			}
		}
		name, _ := m["name"].(string)
		if !NameShape.MatchString(name) {
			return nil, refuse(field+".name", "is required: a lowercase letter, then up to 63 lowercase letters, digits and underscores")
		}
		if seen[name] {
			return nil, refuse(field+".name", "%s is listed twice", name)
		}
		seen[name] = true
		how, short, link, r := textsOf(m, field)
		if r != nil {
			return nil, r
		}
		out = append(out, RunnerNeed{Name: name, How: how, Short: short, URL: link})
	}
	return out, nil
}

// textsOf are the texts of the need m at field: its how, always, and its short
// line and its link, "" for one it has not.
func textsOf(m map[string]any, field string) (how, short, link string, r *Refusal) {
	if _, ok := m["how"]; !ok {
		return "", "", "", refuse(field+".how", "is required: how a person gets it, in plain text")
	}
	if how, r = needText(m, field, "how"); r != nil {
		return "", "", "", r
	}
	if len(how) > MaxHow {
		return "", "", "", refuse(field+".how", "must be at most %d bytes", MaxHow)
	}
	if _, ok := m["short"]; ok {
		if short, r = needText(m, field, "short"); r != nil {
			return "", "", "", r
		}
		if utf8.RuneCountInString(short) > MaxShort {
			return "", "", "", refuse(field+".short", "must be at most %d characters", MaxShort)
		}
	}
	if _, ok := m["url"]; ok {
		if link, r = needText(m, field, "url"); r != nil {
			return "", "", "", r
		}
		// A screen opens it as it is, so it is a web page and nothing else.
		u, err := url.Parse(link)
		if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsFunc(link, notInLink) || len(link) > MaxURL {
			return "", "", "", refuse(field+".url", "must be an https address in plain ASCII, with no quote, angle bracket or backslash and no name or password in it, at most %d bytes", MaxURL)
		}
	}
	return how, short, link, nil
}

// notInLink is any rune but the visible ASCII ones, which keeps out a host that
// only looks like another, and the quotes and brackets that could end the
// markup a link is written into.
func notInLink(r rune) bool { return r <= ' ' || r > '~' || strings.ContainsRune("\"'<>`\\", r) }

// needText is m's text k, of the need at field: a person reads it as it is.
func needText(m map[string]any, field, k string) (string, *Refusal) {
	field += "." + k
	s, ok := m[k].(string)
	if s = strings.TrimSpace(s); !ok || s == "" {
		return "", refuse(field, "must be plain text, not empty")
	}
	// Not printable: control characters, line breaks of any kind, and what is
	// invisible or turns the order of the text round.
	if strings.ContainsFunc(s, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", refuse(field, "must be plain text on one line, with no invisible character; a folded YAML text (>-) may take several lines in the file")
	}
	if r := noInputs(s, field); r != nil {
		return "", r
	}
	return s, nil
}

// noInputs refuses an expression anywhere in v: a role's lines are the
// package's, never filled by the caller, who sends policy to choose others.
func noInputs(v any, field string) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			if r := noInputs(v[k], field+"."+k); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := noInputs(e, field+"["+strconv.Itoa(i)+"]"); r != nil {
				return r
			}
		}
	case string:
		if strings.Contains(v, "$inputs") || strings.Contains(v, "${") {
			return refuse(field, "takes no input: what a package needs is its own to say")
		}
	}
	return nil
}

// Warnings says what of p's lines matches nothing now, a policy's
// (PolicyWarnings) or an agent's under needs. It looks up no object.
func Warnings(p Package) []string {
	out := PolicyWarnings(p)
	for _, w := range p.Lines().Warnings(nil) {
		out = append(out, "needs.policy."+w)
	}
	return out
}
