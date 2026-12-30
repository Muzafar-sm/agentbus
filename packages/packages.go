// Package packages holds the package record and its one check. A package is
// a named, versioned definition: a shortcut for the fields of one kind's
// create request. It runs nothing, holds no credential and grants nothing: the
// lines an agent package needs (needs.go) only narrow what its maker holds.
//
// The built-in packages live only in the public registry repository
// (StaysUp/agentbus-registry), one file per package in agents/,
// integrations/, tools/ and the like. dist holds them as they are at one
// commit of it (tools/pack-registry.sh), and this package embeds dist
// (Builtin), so every build carries them. They are changed there, never here.
//
// One check (Parse, and CheckFile for a file of the registry) serves the API's routes, the loader of the
// built-ins and the registry's CI (agentbus packages check). It knows the
// agent, integration, policy, tool and automation kinds. A tool's route, and the
// tools an automation's steps use, are checked by the API, which has them
// (api.CheckTool, api.CheckAutomation).
package packages

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/staysup/agentbus/redact"
)

// MaxSize bounds a package file, in bytes.
const MaxSize = 64 << 10

// MaxTitle bounds a package's title, in bytes.
const MaxTitle = 100

// MaxDescription bounds a package's own description, in bytes. An agent's
// role is its spec's description, bounded by agents.MaxDescription.
const MaxDescription = 16 << 10

// The kinds a package may be.
const (
	KindAgent       = "agent"
	KindIntegration = "integration"
	KindPolicy      = "policy"
	KindTool        = "tool"
	KindAutomation  = "automation"
)

// kinds are every kind a package names, in the order lists show them.
var kinds = []string{KindAgent, KindIntegration, KindPolicy, KindTool, KindAutomation}

// Folders maps each folder of the registry repository to the kind of the
// packages in it: agents/ holds agent packages.
var Folders = map[string]string{"agents": KindAgent, "integrations": KindIntegration, "policies": KindPolicy, "tools": KindTool, "automations": KindAutomation}

// FolderOf is the registry folder of kind's packages: agent is agents.
func FolderOf(kind string) string {
	for f, k := range Folders {
		if k == kind {
			return f
		}
	}
	return ""
}

// NameShape is the shape of a package's name and of an input's name.
var NameShape = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

// SourceBuiltin is the source of a package bundled into the release from
// the registry repository.
const SourceBuiltin = "builtin"

// Package is one package. Source is set by control, never by its writer.
type Package struct {
	Package     string            `json:"package" doc:"The package's name: a lowercase letter, then up to 63 lowercase letters, digits and underscores. Unique within its kind. The file name in the registry repository, such as agents/founder.yaml."`
	Kind        string            `json:"kind" doc:"What adding it creates: agent (POST /api/v0/agents) or integration (POST /api/v0/integrations); tool (POST /api/v0/tools); automation (POST /api/v0/automations); policy is a key's or an agent's rules, which nothing reads yet (a later release makes keys from it)."`
	Version     int               `json:"version" doc:"A whole number from 1, one up per change of the package."`
	Title       string            `json:"title" doc:"What a person calls it, such as Founder: 1 to 100 bytes on one line."`
	Description string            `json:"description" doc:"What the package is for: a first line, then optionally a blank line and more. At most 16 KiB. Lists show the first line."`
	Inputs      *Inputs           `json:"inputs,omitempty" doc:"What the caller may or must give when adding it, as with on the create call: a JSON Schema object of string properties. For a tool or an automation: its arguments, of any JSON type. Absent: it takes none."`
	Uses        []string          `json:"uses,omitempty" doc:"Other things it expects, each as kind/name, such as tool/ask_agent. Facts for the person: nothing is added or granted by them."`
	Needs       *Needs            `json:"needs,omitempty" doc:"For an agent, an integration or an automation: what it needs to work. secret (an integration's) and runner each say how a person meets them, and policy (an agent's) is the lines an agent made from the package gets on its key. agents and integrations (an automation's) name those its steps use. An unmet need stops no add. Another field is refused."`
	Spec        map[string]any    `json:"spec,omitempty" doc:"Every kind but a tool and an automation: the body of its kind's create request. For an agent: name, description (the agent's role), harness, access, model and mode, each a string or $inputs.<name>, which the input's value takes the place of. For an integration: name (the package's own), title, mcp (endpoint, headers, tools: each tool's name with its kind, tool:read, tool:send or tool:delete; repository; auth), http (endpoint, auth, user, paths) and git (endpoint, user), each value as it is: it takes no inputs, so its addresses are the package's. For a policy: allow, forbid and budget, each rule an action (a level, an operation's name or tool:<level>) with optionally on (a resource, Type::name) and except, where on and an except entry may be $inputs.<name>. No other expression, and no field that could hold a secret: key_env too is the caller's to send, and an integration's secret is set in control's store."`
	Call        *Call             `json:"call,omitempty" doc:"A tool's, in place of spec: the one call on this API it makes, with its caller's own key. The call's own answer is the tool's."`
	On          *AutomationStarts `json:"on,omitempty" doc:"An automation's: what starts it."`
	Steps       []AutomationStep  `json:"steps,omitempty" doc:"An automation's: 1 to 20 steps. Each starts once the steps it needs have ended completed: those its needs names, or the one written before it."`
	Outputs     map[string]any    `json:"outputs,omitempty" doc:"An automation's: its run's result, by name, each a text with references as a step's with has. Absent: result, the result of the step written last."`
	Source      string            `json:"source,omitempty" doc:"Where it comes from, set by control: builtin (from the registry repository, bundled into this build)."`
}

// Inputs is a package's inputs: a JSON Schema object whose properties are
// strings, or, for a tool or an automation, of any type.
type Inputs struct {
	Type       string                  `json:"type" doc:"object."`
	Properties map[string]PackageInput `json:"properties,omitempty" doc:"Each input by name."`
	Required   []string                `json:"required,omitempty" doc:"The inputs the caller must give, unless they have a default."`
}

// PackageInput is one input of a package: a string, or any type for a tool or
// an automation.
type PackageInput struct {
	Type        string   `json:"type" doc:"string. For a tool or an automation also integer, number, boolean, object or array."`
	Description string   `json:"description,omitempty" doc:"What the input is, for the person."`
	Enum        []string `json:"enum,omitempty" doc:"The values it may take. Absent: any string."`
	Default     any      `json:"default,omitempty" doc:"The value it takes when the caller gives none, of its type."`
	Minimum     *int     `json:"minimum,omitempty" doc:"For an integer or a number: the least it may be."`
	Maximum     *int     `json:"maximum,omitempty" doc:"For an integer or a number: the most it may be."`
}

// FirstLine is the first line of p's description.
func (p Package) FirstLine() string { return FirstLine(p.Description) }

// FirstLine is the first line of text, trimmed: what lists show of a
// description, like a commit message's subject.
func FirstLine(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.IndexAny(text, "\r\n"); i >= 0 {
		text = text[:i]
	}
	return strings.TrimSpace(text)
}

// Refusal is why a package, or an add from one, was refused: the field and
// what is wrong with it.
type Refusal struct {
	Field string // such as spec.harness, inputs.properties.model.type or with.harness
	Why   string
}

func (r *Refusal) Error() string {
	if r.Field == "" {
		return r.Why
	}
	return r.Field + ": " + r.Why
}

func refuse(field, why string, args ...any) *Refusal {
	if len(args) > 0 {
		why = fmt.Sprintf(why, args...)
	}
	return &Refusal{Field: field, Why: why}
}

// header are the fields a package's writer sets, in the order a file has
// them.
var header = []string{"package", "kind", "version", "title", "description", "inputs", "uses", "needs", "spec", "call", "on", "steps", "outputs"}

// Parse reads one package from data, YAML or JSON, and checks it (Check).
func Parse(data []byte) (Package, error) {
	if len(data) > MaxSize {
		return Package{}, refuse("", "a package is at most %d bytes (64 KiB)", MaxSize)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return Package{}, refuse("", "a package is UTF-8 text with no NUL")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return Package{}, refuse("", "the package is empty")
		}
		return Package{}, notYAML(err)
	}
	var more yaml.Node
	if err := dec.Decode(&more); !errors.Is(err, io.EOF) {
		return Package{}, refuse("", "a package file holds one document")
	}
	tree, r := plain(&doc, "")
	if r != nil {
		return Package{}, r
	}
	p, err := fromTree(tree)
	if err != nil {
		return Package{}, err
	}
	// The file as written, comments too: a release packs the file itself,
	// so nothing in it may look like a secret, read as a value or not.
	if line := secretLine(data); line > 0 {
		return Package{}, refuse("", "line %d looks like it holds a secret (a key, a token or a password); a package holds none, in a comment neither", line)
	}
	return p, nil
}

// secretLine is the first line of data that holds something shaped like a
// secret, from 1, or 0 for none.
func secretLine(data []byte) int {
	for i, line := range strings.Split(string(data), "\n") {
		// needs.secret with a brace, as JSON has it, reads as a secret's name
		// and its value. What its how says is checked as any text.
		line = secretHow.ReplaceAllString(line, "need: {how")
		if redact.String(line) != line {
			return i + 1
		}
	}
	return 0
}

// secretHow is the start of needs.secret written with a brace, its first text
// on the same line or the next.
var secretHow = regexp.MustCompile(`"?\bsecret"?\s*:\s*\{\s*(?:"?(?:how|short|url)\b|$)`)

// notYAML is the refusal of a file YAML cannot read, with its line when the
// parser named one. The parser's own words are never passed on.
func notYAML(err error) *Refusal {
	if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
		return refuse("", "the package is not valid YAML or JSON (line %s)", m[1])
	}
	return refuse("", "the package is not valid YAML or JSON")
}

var yamlLine = regexp.MustCompile(`line (\d+)`)

// plain turns a YAML node into maps of strings, lists, strings, whole and decimal
// numbers and booleans. field names the node, for a refusal.
func plain(n *yaml.Node, field string) (any, *Refusal) {
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) != 1 {
			return nil, refuse(field, "the package is empty")
		}
		return plain(n.Content[0], field)
	case yaml.AliasNode:
		return nil, refuse(field, "a package uses no YAML aliases")
	case yaml.MappingNode:
		out := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k := n.Content[i]
			if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
				return nil, refuse(field, "every key is a string")
			}
			name := join(field, k.Value)
			if k.Value == "<<" {
				return nil, refuse(name, "a package uses no YAML merge keys")
			}
			if _, dup := out[k.Value]; dup {
				return nil, refuse(name, "given twice; keep one")
			}
			v, r := plain(n.Content[i+1], name)
			if r != nil {
				return nil, r
			}
			out[k.Value] = v
		}
		return out, nil
	case yaml.SequenceNode:
		out := []any{}
		for i, c := range n.Content {
			v, r := plain(c, field+"["+strconv.Itoa(i)+"]")
			if r != nil {
				return nil, r
			}
			out = append(out, v)
		}
		return out, nil
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!str":
			return n.Value, nil
		case "!!int":
			i, err := strconv.Atoi(n.Value)
			if err != nil {
				return nil, refuse(field, "must be a whole number")
			}
			return i, nil
		case "!!float":
			// A decimal: no field takes one, and fromTree says which
			// held it (noDecimals).
			f, err := strconv.ParseFloat(n.Value, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				return nil, refuse(field, "must be a number")
			}
			return f, nil
		case "!!bool":
			var b bool
			if n.Decode(&b) != nil {
				return nil, refuse(field, "must be true or false")
			}
			return b, nil
		case "!!null":
			return nil, nil
		}
		return nil, refuse(field, "must be a string, a whole number or a list; quote it to make it a string")
	}
	return nil, refuse(field, "cannot be read")
}

func join(field, key string) string {
	if field == "" {
		return key
	}
	return field + "." + key
}

// fromTree checks a package read as a plain tree, and makes it. Every
// refusal names its field.
func fromTree(tree any) (Package, error) {
	m, ok := tree.(map[string]any)
	if !ok {
		return Package{}, refuse("", "a package is one object with %s", strings.Join(header, ", "))
	}
	// No field, at any depth, may hold a secret: by its name, or by a value
	// shaped like one.
	if r := noSecrets(m, ""); r != nil {
		return Package{}, r
	}
	for _, k := range sortedKeys(m) {
		if k == "source" {
			return Package{}, refuse(k, "is set by control, never by the package's writer")
		}
		if !contains(header, k) {
			return Package{}, refuse(k, "is not a field of a package (%s)", strings.Join(header, ", "))
		}
	}
	var p Package
	var r *Refusal
	if p.Package, r = str(m, "package", true); r != nil {
		return Package{}, r
	}
	if !NameShape.MatchString(p.Package) {
		return Package{}, refuse("package", "must be a lowercase letter, then up to 63 lowercase letters, digits and underscores")
	}
	if p.Kind, r = str(m, "kind", true); r != nil {
		return Package{}, r
	}
	switch p.Kind {
	case KindAgent, KindIntegration, KindPolicy, KindTool, KindAutomation:
	default:
		return Package{}, refuse("kind", "must be %s", strings.Join(kinds, ", "))
	}
	if r := noDecimals(m, ""); r != nil {
		return Package{}, r
	}
	v, present := m["version"]
	n, isInt := v.(int)
	switch {
	case !present || v == nil:
		return Package{}, refuse("version", "is required: a whole number from 1")
	case !isInt || n < 1:
		return Package{}, refuse("version", "must be a whole number from 1")
	}
	p.Version = n
	if p.Title, r = str(m, "title", true); r != nil {
		return Package{}, r
	}
	if len(p.Title) > MaxTitle || strings.ContainsAny(p.Title, "\r\n") {
		return Package{}, refuse("title", "must be 1 to %d bytes on one line", MaxTitle)
	}
	if p.Description, r = str(m, "description", true); r != nil {
		return Package{}, r
	}
	if len(p.Description) > MaxDescription {
		return Package{}, refuse("description", "must be at most %d bytes (16 KiB)", MaxDescription)
	}
	if p.Inputs, r = inputsOf(m["inputs"], p.Kind); r != nil {
		return Package{}, r
	}
	if p.Uses, r = usesOf(m["uses"]); r != nil {
		return Package{}, r
	}
	if p.Needs, r = needsOf(m, p.Kind); r != nil {
		return Package{}, r
	}
	if p.Kind == KindAutomation {
		for _, k := range []string{"spec", "call"} {
			if _, there := m[k]; there {
				return Package{}, refuse(k, "an automation has on and steps in its place")
			}
		}
		if r := automationOf(&p, m); r != nil {
			return Package{}, r
		}
		return p, nil
	}
	for _, k := range []string{"on", "steps", "outputs"} {
		if _, there := m[k]; there {
			return Package{}, refuse(k, "only an automation has it")
		}
	}
	if p.Kind == KindTool {
		if _, there := m["spec"]; there {
			return Package{}, refuse("spec", "a tool has call in its place")
		}
		if p.Call, r = callOf(m); r != nil {
			return Package{}, r
		}
		if r := checkTool(p); r != nil {
			return Package{}, r
		}
		return p, nil
	}
	if _, there := m["call"]; there {
		return Package{}, refuse("call", "only a tool has one; %s has spec", p.Kind)
	}
	spec, present := m["spec"]
	sm, ok := spec.(map[string]any)
	switch {
	case !present || spec == nil:
		return Package{}, refuse("spec", "is required: the body of the %s's create request", p.Kind)
	case !ok:
		return Package{}, refuse("spec", "must be an object: the body of the %s's create request", p.Kind)
	}
	p.Spec = sm
	check := checkAgent
	switch p.Kind {
	case KindIntegration:
		check = checkIntegration
	case KindPolicy:
		check = checkPolicy
	}
	if r := check(p); r != nil {
		return Package{}, r
	}
	return p, nil
}

// noSecrets refuses a key that names a secret (an api_key, a token, a
// password), and a string that looks like one, anywhere in v.
func noSecrets(v any, field string) *Refusal {
	switch v := v.(type) {
	case map[string]any:
		for _, k := range sortedKeys(v) {
			name := join(field, k)
			// needs.secret says how to get one; its value is checked as any.
			if redact.SecretName(k) && name != "needs.secret" {
				return refuse(name, "a package holds no secret, and no field that could hold one; a key or token is set in AgentBus, never in a package")
			}
			if r := noSecrets(v[k], name); r != nil {
				return r
			}
		}
	case []any:
		for i, e := range v {
			if r := noSecrets(e, field+"["+strconv.Itoa(i)+"]"); r != nil {
				return r
			}
		}
	case string:
		if redact.String(v) != v {
			return refuse(field, "looks like it holds a secret (a key, a token or a password); a package holds none")
		}
	}
	return nil
}

// str is m[key] as a string. required refuses it absent or empty.
func str(m map[string]any, key string, required bool) (string, *Refusal) {
	v, present := m[key]
	if !present || v == nil {
		if required {
			return "", refuse(key, "is required")
		}
		return "", nil
	}
	s, ok := v.(string)
	if !ok {
		return "", refuse(key, "must be a string")
	}
	if required && strings.TrimSpace(s) == "" {
		return "", refuse(key, "is required")
	}
	return s, nil
}

func inputsOf(v any, kind string) (*Inputs, *Refusal) {
	if v == nil {
		return nil, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, refuse("inputs", "must be a JSON Schema object: type object, with properties and required")
	}
	for _, k := range sortedKeys(m) {
		if !contains([]string{"type", "properties", "required"}, k) {
			return nil, refuse("inputs."+k, "is not supported; inputs has type, properties and required")
		}
	}
	if t, _ := m["type"].(string); t != "object" {
		return nil, refuse("inputs.type", "must be object")
	}
	in := &Inputs{Type: "object"}
	if pv, present := m["properties"]; present && pv != nil {
		props, ok := pv.(map[string]any)
		if !ok {
			return nil, refuse("inputs.properties", "must be an object of inputs by name")
		}
		in.Properties = map[string]PackageInput{}
		for _, name := range sortedKeys(props) {
			field := "inputs.properties." + name
			if !NameShape.MatchString(name) {
				return nil, refuse(field, "an input's name is a lowercase letter, then up to 63 lowercase letters, digits and underscores")
			}
			pm, ok := props[name].(map[string]any)
			if !ok {
				return nil, refuse(field, "must be an object with a type")
			}
			var i PackageInput
			types := []string{"string"}
			anyType := kind == KindTool || kind == KindAutomation
			if anyType {
				types = inputTypes
			}
			for _, k := range sortedKeys(pm) {
				switch k {
				case "type":
					if i.Type, _ = pm[k].(string); !contains(types, i.Type) {
						return nil, refuse(field+".type", "must be %s", strings.Join(types, ", "))
					}
				case "description":
					d, ok := pm[k].(string)
					if !ok {
						return nil, refuse(field+".description", "must be a string")
					}
					i.Description = d
				case "enum":
					list, ok := pm[k].([]any)
					if !ok || len(list) == 0 {
						return nil, refuse(field+".enum", "must be a list of strings")
					}
					for _, e := range list {
						s, ok := e.(string)
						if !ok {
							return nil, refuse(field+".enum", "must be a list of strings")
						}
						i.Enum = append(i.Enum, s)
					}
				case "default":
					i.Default = pm[k]
				case "minimum", "maximum":
					n, ok := pm[k].(int)
					if !ok || !anyType {
						return nil, refuse(field+"."+k, "must be a whole number, on an integer or a number of a tool or an automation")
					}
					if k == "minimum" {
						i.Minimum = &n
					} else {
						i.Maximum = &n
					}
				default:
					return nil, refuse(field+"."+k, "is not supported; an input has type, description, enum and default, and a number of a tool or an automation also minimum and maximum")
				}
			}
			if i.Type == "" {
				return nil, refuse(field+".type", "is required: %s", strings.Join(types, ", "))
			}
			if i.Enum != nil && i.Type != "string" {
				return nil, refuse(field+".enum", "is a string's only")
			}
			if (i.Minimum != nil || i.Maximum != nil) && i.Type != "integer" && i.Type != "number" {
				return nil, refuse(field, "minimum and maximum are an integer's or a number's only")
			}
			if _, there := pm["default"]; there && !isOf(i.Default, i.Type) {
				return nil, refuse(field+".default", "must be a %s", i.Type)
			}
			if i.Default != nil && i.Enum != nil && !contains(i.Enum, i.Default.(string)) {
				return nil, refuse(field+".default", "must be one of its enum")
			}
			if n, ok := i.Default.(int); ok && (i.Minimum != nil && n < *i.Minimum || i.Maximum != nil && n > *i.Maximum) {
				return nil, refuse(field+".default", "must be within its minimum and maximum")
			}
			in.Properties[name] = i
		}
	}
	if rv, present := m["required"]; present && rv != nil {
		list, ok := rv.([]any)
		if !ok {
			return nil, refuse("inputs.required", "must be a list of input names")
		}
		for _, e := range list {
			s, ok := e.(string)
			if !ok {
				return nil, refuse("inputs.required", "must be a list of input names")
			}
			if _, ok := in.Properties[s]; !ok {
				return nil, refuse("inputs.required", "names %s, which is not one of its properties", strconv.Quote(s))
			}
			in.Required = append(in.Required, s)
		}
	}
	return in, nil
}

// inputTypes are the types a tool's or an automation's input may have, JSON
// Schema's.
var inputTypes = []string{"string", "integer", "number", "boolean", "object", "array"}

// isOf says v, as plain reads it, is of the JSON Schema type want.
func isOf(v any, want string) bool {
	switch v.(type) {
	case string:
		return want == "string"
	case int:
		return want == "integer" || want == "number"
	case bool:
		return want == "boolean"
	case map[string]any:
		return want == "object"
	case []any:
		return want == "array"
	}
	return false
}

// usesShape is a uses entry: kind/name.
var usesShape = regexp.MustCompile(`^(agent|integration|policy|tool|automation)/[a-z][a-z0-9_]{0,63}$`)

func usesOf(v any) ([]string, *Refusal) {
	if v == nil {
		return nil, nil
	}
	list, ok := v.([]any)
	if !ok {
		return nil, refuse("uses", "must be a list of kind/name, such as tool/ask_agent")
	}
	var out []string
	for i, e := range list {
		field := "uses[" + strconv.Itoa(i) + "]"
		s, ok := e.(string)
		if !ok || !usesShape.MatchString(s) {
			return nil, refuse(field, "must be kind/name, with kind %s, such as tool/ask_agent", strings.Join(kinds, ", "))
		}
		out = append(out, s)
	}
	return out, nil
}

// CheckFile checks the package file at name, a path ending in
// <folder>/<package>.yaml, such as agents/founder.yaml: Parse, then the
// folder must hold its kind and the file name must be its name. It is the
// check of the registry's CI and of the built-ins this binary carries.
func CheckFile(name string, data []byte) (Package, error) {
	name = path.Clean(strings.ReplaceAll(name, "\\", "/"))
	folder, file := path.Base(path.Dir(name)), path.Base(name)
	kind, ok := Folders[folder]
	if !ok {
		return Package{}, refuse("", "%s: a package file is in agents/, integrations/, policies/, tools/ or automations/", name)
	}
	if !strings.HasSuffix(file, ".yaml") {
		return Package{}, refuse("", "%s: a package file's name ends in .yaml", name)
	}
	p, err := Parse(data)
	if err != nil {
		return Package{}, fmt.Errorf("%s: %w", name, err)
	}
	if p.Kind != kind {
		return Package{}, fmt.Errorf("%s: %w", name, refuse("kind", "is %s, but %s/ holds %s packages", p.Kind, folder, kind))
	}
	if want := strings.TrimSuffix(file, ".yaml"); p.Package != want {
		return Package{}, fmt.Errorf("%s: %w", name, refuse("package", "is %s, but the file is named %s.yaml", p.Package, want))
	}
	return p, nil
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func contains(list []string, s string) bool {
	for _, e := range list {
		if e == s {
			return true
		}
	}
	return false
}
