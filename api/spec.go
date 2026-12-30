package api

// The OpenAPI 3.1 description, built once at startup from the route table
// (routes.go) and the Go types the handlers send and read. Schemas come from
// kin-openapi's openapi3gen. A field's description is its `doc` tag; a field
// is required unless its json tag says omitempty. A field added to a type
// appears here with no other edit.
//
// What the types cannot say is in constraints below: patterns and bounds,
// taken from the code's own values.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/staysup/agentbus/agents"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3gen"

	"github.com/staysup/agentbus/body"
	"github.com/staysup/agentbus/credentials"
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/settings"
)

const specIntro = "agentbus runs on your machine, between your coding agents and their vendors. " +
	"It stores each step of their work as an event. This API reads those events, starts agents, " +
	"and takes a program's own events.\n\n" +
	"This document is generated from the code at startup, and it is the contract. " +
	"A short guide for agents, inside a turn or outside with a key, is at `/docs/llms.txt`.\n\n" +
	"- `agentbus up` runs turns on this machine. `agentbus server` queues them for runners on other machines. " +
	"A runner's own service starts no turns (404).\n" +
	"- Three nouns: an agent is a saved setup, a session is a conversation, and a turn is one message, its reply and what it did. " +
	"Every action is on a turn: start, stop, its tool calls, its record and its model calls.\n" +
	"- Every request but this document sends `Authorization: Bearer <token>`: the file `token` in the data folder. Never put it in a URL. " +
	"The data folder is `$AGENTBUS_HOME`, else `$XDG_DATA_HOME/agentbus`, else `~/.local/share/agentbus`; `token` there is mode 0600.\n" +
	"- A turn exists from the moment it is asked for: `submitted`, then `working`, then `completed`, `failed` or `canceled`.\n" +
	"- Runners talk to this service through the runner protocol, under `/api/v0/runner/`. It is described on its own, at `/api/v0/runner/openapi.json`, and is not a public promise.\n" +
	"- A turn started by `POST /api/v0/turns` gets its own token, in its agent CLI's environment as `AGENTBUS_TOKEN`, the same for every agent, so a shell the agent starts can read it too; " +
	"beside it, `AGENTBUS_URL` is this service's address as the turn's runner reaches it (never plain http to a host off the runner's machine), to which a turn joins a path the API hands it, such as an integration's `remote`; " +
	"its harness's client of the tool server (`POST /api/v0/mcp`) sends it. An agent reaches AgentBus through tools only: `ask_agent` and the like, `read_api`, which makes one GET on this API with the turn's token, and `call_api`, which makes any one call. " +
	"What any token may do is decided by one function, for keys and turns alike: by the lines of the key it acts with and of every key above it (made_by), from the root key down. A key's allow list keeps only what it names (absent, it keeps everything above it; empty, nothing), a forbid takes away and wins. A turn acts with its agent's own key, whoever asked for it, with the lines that key had when the turn started, so a change reaches the agent's next turn. Its mode allows and refuses no action. A refusal is a 403 with the action, the object, the line that refused, whose act it was (side) and the keys that decided (chain), and one `action.refused` event says the same. " +
	"A line on a session holds for everything in it: its turns, their record, tool calls and stop, its events, the ons it watches or is delivered, and the workspace that holds it. All of them are decided on the session, once. Starting a turn is decided on its agent, in a session that goes on too. A list or the event stream leaves out what it may not read; a named one is refused. " +
	"The mode says only where a turn's edits land: in the person's folder as it is (direct). A session with no folder has no mode: its turns work in a scratch, put work only in that scratch and the workspaces their session made, and have none of a machine's folders. No call waits for a person: it is allowed or refused at once. " +
	"Every operation names its level in `x-agentbus-level`: read, write, delete, send or permissions, and in `x-agentbus-session` how it finds the session it is decided on: path (its {id} is the session), turn (its {id} is a turn, in its session), query (the session query; without one, each item), body (the body or the record names it), items (each item of a list), workspace (its {id} is a workspace: every session in it), or none. " +
	"An operation that carries calls of their own (the tool server, a machine action, an integration's paths) is at read and says `x-agentbus-level-per-call`: each call is decided by its own. " +
	"Any turn sends work only to its own session and the sessions that belong to its agent's key: those its agent's turns opened, in any session, and those opened by the work they asked for. Each operation says what a turn token may do there. " +
	"A result it asks for comes back to a session as a later turn. The token stops working when the turn's child exits. " +
	"An asked turn finds who asked it in its instructions and in its own turn's origin. " +
	"Its folder may not hold the asker's work: GET /api/v0/turns/{id}/tools says what that turn did.\n" +
	"- On loopback, the default, the `Host` must be `127.0.0.1`, `localhost` or `[::1]` with the service's port, or the answer is 403. " +
	"On another address, such as `0.0.0.0`, any `Host` is accepted and the token is the guard.\n" +
	"- A browser page from any origin may call the API: CORS answers `Access-Control-Allow-Origin: *` and allows `Authorization`. " +
	"No cookies are used, so the token is the guard. `agentbus up -origin <url>` locks it to that one origin. " +
	"A preflight (`OPTIONS`) under `/api/` gets 204 without a token and allows `Authorization`, `Content-Type` and `If-Match`; " +
	"replies expose `ETag` and the `X-Piece-*` headers. A preflight elsewhere gets 403.\n" +
	"- A path with a `.`, `..` or empty segment, or an encoded dot, slash or backslash, gets 400 before any route. " +
	"Everything under `/api` is answered here and never sent on to a vendor.\n" +
	"- Start up with `GET /api/v0/sessions`, then stream `GET /api/v0/events` from its `store` and `seq`. Nothing is lost or counted twice.\n" +
	"- A cursor is a `store` and a `seq`. A cursor of another store gets 409: start over from the snapshot.\n" +
	"- v0 may change without notice. Ignore kinds and fields you do not know."

// runnerTokenDoc is what an operation of the runner protocol adds to its
// description: it checks its own token.
const runnerTokenDoc = "Runner protocol: called by a runner, never by the cockpit. Takes the enrollment token (register, the built-in runner of agentbus up only) or the runner's own token (every other call), not an API key."

// The sentences, one per kind of place, shared by the operations that act
// there.
var (
	docSessionQuery = "A turn token may call this: without session, it is on every session, and holds what its key may read. " + turnReads
	docTurn         = "A turn token may call this for a turn of a session its key may read, by the turn id alone. " + turnReads
	docAsk          = "A turn token may call this to start a turn in its own session or one that belongs to its agent's key: a new one it opened (POST /api/v0/sessions), or one that already ran. " +
		"The result comes back only when asked for: an on over the session (POST /api/v0/ons), registered before the turn. " + askTimeLimit
	docStop         = "A turn token may stop a turn of any session, unless its key says no. " + turnReads
	docAnyRead      = "A turn token may call this too."
	docNewSession   = "A turn token may open a session (in its own workspace when workspace is absent). " + turnEdits
	docRename       = "A turn token may rename any session, and bring an archived one back with archived false, unless its key says no. It never archives one: archived true, or closed true, answers 403 and changes nothing, a title sent with it included. " + turnReads
	docWorkspace    = "A turn token may read a workspace whose sessions its key may read. " + turnReads
	docNewWorkspace = "A turn token that works in a folder may make any workspace on any machine, as an API key may. One in a scratch makes none. " +
		"Its session may then open sessions in the new workspace (POST /api/v0/sessions) and start their turns."
	docListSessions   = "A turn token may call this: it lists the sessions its key may read. " + turnReads
	docListCosts      = "A turn token may call this: it sums the sessions its key may read. " + turnReads
	docListWorkspaces = "A turn token may call this: it lists the workspaces whose sessions its key may read. " + turnReads
	docListFolders    = "A turn token may call this: a turn that works in the folder as it is lists every folder, as an API key does; one that works in no folder lists none."
	docHomeFiles      = "A turn token may call this only when its own workspace works in the folder as it is."
	docStream         = "A turn token may stream any session, or without session every one, and gets what its key may read. " + turnReads
	docWriteEvent     = "A turn token may write into any session, unless its key says no; the event's origin names its turn. "
	docReadBrakes     = "A turn token may read this too. Only the owner changes it."
	docTools          = "A turn token may call this: its list holds the tools its turn's key lets it call, " +
		"and each call is checked by the operation it names."
	// docIntegration: a call through an integration is its caller's key's to
	// decide (integrations.go, useOf).
	docIntegration = "A turn token may call this when its agent's key lets it use the integration at the call's level. An API key's call is decided the same way, by that key. "
	docSession     = "A turn token may call this for a session its key may read. " + turnReads
)

// turnTokenDoc is what an operation adds to its description for an agent
// turn's token, by operationId: what the agent's grant may do there. An
// operation an agent's grant cannot call adds nothing.
var turnTokenDoc = map[string]string{
	"addAutomation":      "A turn token checks a file with dry_run as its key's lines allow checkAutomation, and adds one as they allow addAutomation, at permissions.",
	"listAutomations":    "A turn token is shown the automations its key's lines let it list.",
	"getAutomation":      "A turn token reads one as its key's lines allow getAutomation on it.",
	"runAutomation":      "A turn token runs one as its key's lines allow runAutomation on it, and hears the result in its session.",
	"listRuns":           "A turn token is shown the runs of the automations its key's lines allow getRun on.",
	"getRun":             "A turn token reads a run as its key's lines allow getRun on its automation.",
	"stopRun":            "A turn token stops a run as its key's lines allow stopRun on its automation, its own step's run too.",
	"listTurns":          docSessionQuery,
	"getTurn":            docTurn,
	"turnCalls":          docTurn,
	"turnTools":          docTurn,
	"turnProcesses":      docTurn,
	"turnRecord":         docTurn,
	"turnContext":        docTurn,
	"callContext":        docTurn,
	"callPiece":          docTurn,
	"startTurn":          docAsk,
	"stopTurn":           docStop,
	"listAgents":         docAnyRead,
	"getAgent":           docAnyRead,
	"listPackages":       docAnyRead,
	"listIntegrations":   docAnyRead,
	"getIntegration":     docAnyRead,
	"integrationGet":     docIntegration,
	"integrationPost":    docIntegration,
	"integrationGitGet":  docIntegration,
	"integrationGitPost": docIntegration,
	"getPackage":         docAnyRead,
	"checkPackage":       docAnyRead,
	"listHarnesses":      docAnyRead,
	"listModels":         docAnyRead,
	"listSessions":       docListSessions,
	"listCosts":          docListCosts,
	"listWorkspaces":     docListWorkspaces,
	"listFolders":        docListFolders,
	"folderHomeFiles":    docHomeFiles,
	"streamEvents":       docStream,
	"writeEvent":         docWriteEvent,
	"listTools":          docReadBrakes,
	"getTool":            docReadBrakes,
	"listRunners":        docReadBrakes,
	"getRunner":          docReadBrakes,
	"getVersion":         docAnyRead,
	"getSettings":        docReadBrakes,
	"createSession":      docNewSession,
	"updateSession":      docRename,
	"getWorkspace":       docWorkspace,
	"createWorkspace":    docNewWorkspace,
	"mcp":                docTools,
	"getSession":         docSession,
	"getMessage":         docSession,
	"withdrawMessage":    docSession,
	"sessionEvents":      docSession,
	"searchSession":      docSession,
	"sessionContext":     docSession,
}

// turnReads is the one rule for what a turn token reads: its key's.
const turnReads = "The key its agent acts with decides, on the session, wherever the turn works. "

// turnEdits is the one rule for which workspaces a turn token puts work in
// (worksIn).
const turnEdits = "A turn that works in no folder opens sessions only in its own scratch and the workspaces its session made: any other is 403. " +
	"A turn that works in the folder as it is has no such limit. "

// askTimeLimit says how long a turn no person started may run.
var askTimeLimit = "Each turn an agent or AgentBus starts has a time limit, " + strconv.Itoa(queue.AgentTurnMinutes) + " minutes unless the request names timeout_minutes: " +
	"past it the turn ends failed with reason timeout, and its asker hears so. " +
	"There is no cap on depth, on how many turns are asked for or on what they cost: GET /api/v0/costs says what work cost."

// spec is the description as served, built on first use. New builds it, so a
// table or type it cannot describe stops the service from starting.
// runnerSpec is the runner protocol's, served on its own.
var (
	spec       = sync.OnceValues(func() ([]byte, error) { return buildSpec(false) })
	runnerSpec = sync.OnceValues(func() ([]byte, error) { return buildSpec(true) })
)

// constraints hold what a Go type cannot say, keyed by "Type" for the schema
// of a type and "Type.field" for one of its fields.
var constraints = map[string]func(*openapi3.Schema){
	// A stored event always has its seq; event.Event omits it only before
	// it is stored.
	"EventFields":     func(s *openapi3.Schema) { s.Required = append([]string{"seq"}, s.Required...) },
	"EventFields.seq": minimum(1),
	"EventFields.data": func(s *openapi3.Schema) {
		s.Type = &openapi3.Types{"object"}
	},

	"TurnRequest": closed,
	// An agent's id, or its name (0.7.1): within an agent name's bounds.
	"TurnRequest.agent":      func(s *openapi3.Schema) { minLength(1)(s); maxLength(agents.MaxName)(s) },
	"TurnRequest.folder":     func(s *openapi3.Schema) { minLength(1)(s); maxLength(maxNamedFolder)(s) },
	"TurnRequest.folder_ref": pattern(queue.FolderRefShape.String()),
	"TurnRequest.on":         func(s *openapi3.Schema) { minLength(1)(s); maxLength(maxNamedMachine)(s) },
	"TurnRequest.prompt":     minLength(1),
	"TurnRequest.model":      pattern(runModel.String()),
	"TurnRequest.session":    pattern(sessionID.String()),

	// AgentRequest (PUT) and NewAgent (POST) share the same field rules
	// (registered once in init below); only mode differs.
	"SavedAgent.mode":    modeEnum,
	"SavedAgent.box":     func(s *openapi3.Schema) { s.Enum = []any{policy.BoxNone, policy.BoxAsker} },
	"SavedAgent.harness": nameAgentHarnesses,
	"AgentRequest":       closed,
	"AgentRequest.mode": func(s *openapi3.Schema) {
		s.Type = &openapi3.Types{"string", "null"}
		s.Enum = []any{"", settings.ModeDirect, settings.ModeCopy, nil}
	},
	// A new agent needs name, harness, access and mode, or from: a package
	// may give any of them, and the body's own fields lie over it.
	"NewAgent": func(s *openapi3.Schema) {
		closed(s)
		whole := slices.Clone(s.Required)
		if !slices.Contains(whole, "mode") {
			whole = append(whole, "mode")
		}
		s.Required = nil
		// with is read only with from.
		noWith := &openapi3.SchemaRef{Value: &openapi3.Schema{Required: []string{"with"}}}
		s.AnyOf = openapi3.SchemaRefs{{Value: &openapi3.Schema{Required: whole, Not: noWith}}, {Value: &openapi3.Schema{Required: []string{"from"}}}}
	},
	// A tool of one's own, whole, or from alone.
	"NewTool": func(s *openapi3.Schema) {
		closed(s)
		own := []string{"name", "description", "inputs", "run"}
		s.OneOf = openapi3.SchemaRefs{{Value: &openapi3.Schema{Required: own}}, {Value: &openapi3.Schema{Required: []string{"from"}}}}
	},
	"NewAgent.with": func(s *openapi3.Schema) {
		s.Type = &openapi3.Types{"object"}
		s.Format, s.Items = "", nil
		s.AdditionalProperties = openapi3.AdditionalProperties{Schema: &openapi3.SchemaRef{Value: openapi3.NewStringSchema()}}
	},
	"PackageFrom":         closed,
	"PackageFrom.package": pattern(packages.NameShape.String()),
	"NewAgent.mode":       directEnum,

	"EventRequest":         closed,
	"EventRequest.kind":    pattern(customKind.String()),
	"EventRequest.session": pattern(sessionID.String()),
	"EventRequest.turn":    maxLength(MaxEventTurn),
	"EventRequest.data":    func(s *openapi3.Schema) { s.Type = &openapi3.Types{"object"} },

	"CallContext.request": func(s *openapi3.Schema) { s.Type = &openapi3.Types{"object"} },
	"Piece.kind": func(s *openapi3.Schema) {
		s.Enum = []any{body.System, body.Tool, body.Message, body.Instructions, body.InputItem}
	},

	"Page.events": func(s *openapi3.Schema) { s.Items = openapi3.NewSchemaRef("#/components/schemas/Event", nil) },
}

// directEnum: the one mode a new agent or workspace has.
func directEnum(s *openapi3.Schema) { s.Enum = []any{settings.ModeDirect} }

func modeEnum(s *openapi3.Schema) {
	s.Enum = []any{settings.ModeDirect, settings.ModeCopy}
}

func init() {
	shared := map[string]func(*openapi3.Schema){
		"name":    func(s *openapi3.Schema) { minLength(1)(s); maxLength(agents.MaxName)(s) },
		"harness": func(s *openapi3.Schema) { s.Enum = harnessEnum(); nameAgentHarnesses(s) },
		"access":  func(s *openapi3.Schema) { s.Enum = accessEnum() },
		"model":   pattern(runModel.String()),
		"box": func(s *openapi3.Schema) {
			s.Type = &openapi3.Types{"string", "null"}
			s.Enum = []any{"", policy.BoxNone, policy.BoxAsker, nil}
		},
		"key_env": pattern(agents.KeyEnvShape()),
	}
	for _, typ := range []string{"AgentRequest", "NewAgent"} {
		for field, fn := range shared {
			constraints[typ+"."+field] = fn
		}
	}
}

func minimum(n float64) func(*openapi3.Schema) { return func(s *openapi3.Schema) { s.Min = &n } }
func minLength(n uint64) func(*openapi3.Schema) {
	return func(s *openapi3.Schema) { s.MinLength = n }
}
func maxLength(n uint64) func(*openapi3.Schema) {
	return func(s *openapi3.Schema) { s.MaxLength = &n }
}
func pattern(p string) func(*openapi3.Schema) { return func(s *openapi3.Schema) { s.Pattern = p } }
func closed(s *openapi3.Schema) {
	no := false
	s.AdditionalProperties = openapi3.AdditionalProperties{Has: &no}
}
func defaultFalse(s *openapi3.Schema) { s.Default = false }

func anys[T any](xs []T) []any {
	out := make([]any, len(xs))
	for i, x := range xs {
		out[i] = x
	}
	return out
}

var (
	timeType    = reflect.TypeFor[time.Time]()
	kindType    = reflect.TypeFor[event.Kind]()
	outcomeType = reflect.TypeFor[event.Outcome]()
)

// typeName names a type's component. event.Event is EventFields: Event is
// the schema that adds what each kind always carries.
func typeName(t reflect.Type) string {
	if t == reflect.TypeFor[event.Event]() {
		return "EventFields"
	}
	return t.Name()
}

// omitempty says the field is left out when empty or zero, so it is not
// required.
func omitempty(tag reflect.StructTag) bool {
	_, opts, _ := strings.Cut(tag.Get("json"), ",")
	return strings.Contains(","+opts+",", ",omitempty,") || strings.Contains(","+opts+",", ",omitzero,")
}

func jsonName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
	return name
}

// customize runs on every schema openapi3gen makes. tag is the tag of the
// field the schema is for.
func customize(_ string, t reflect.Type, tag reflect.StructTag, s *openapi3.Schema) error {
	if t.Kind() == reflect.Struct && t != timeType {
		// A struct becomes a shared component: a field's description and
		// nullability belong to the field, so components.finish sets them.
		for _, f := range fieldsOf(t) {
			if n := jsonName(f); n != "" && n != "-" && !omitempty(f.Tag) {
				s.Required = append(s.Required, n)
			}
		}
		return nil
	}
	s.Description = tag.Get("doc")
	if s.Nullable {
		// openapi3gen marks a pointer nullable, the OpenAPI 3.0 way. In 3.1
		// null is a type, and a pointer with omitempty is never sent as null.
		s.Nullable = false
		if s.Type != nil && !omitempty(tag) {
			*s.Type = append(*s.Type, "null")
		}
	}
	switch t {
	case kindType:
		var kinds []any
		for _, k := range event.Kinds {
			kinds = append(kinds, string(k.Kind))
		}
		s.AnyOf = openapi3.SchemaRefs{
			{Value: &openapi3.Schema{Enum: kinds}},
			{Value: &openapi3.Schema{Pattern: customKind.String()}},
		}
	case outcomeType:
		s.Enum = anys(event.Outcomes)
	}
	return nil
}

// components collects the shared schemas and the Go type behind each.
type components struct {
	schemas openapi3.Schemas
	types   map[string]reflect.Type
	// clash is the first name two Go types share: their schemas would be
	// one, and one of them wrong.
	clash error
}

// ref returns the schema of v's type, adding the structs it uses to the
// components.
func (c *components) ref(v any) (*openapi3.SchemaRef, error) {
	c.collect(reflect.TypeOf(v))
	g := openapi3gen.NewGenerator(openapi3gen.SchemaCustomizer(customize),
		openapi3gen.CreateTypeNameGenerator(typeName),
		openapi3gen.CreateComponentSchemas(openapi3gen.ExportComponentSchemasOptions{
			ExportComponentSchemas: true, ExportTopLevelSchema: true}))
	return g.NewSchemaRefForValue(v, c.schemas)
}

func (c *components) collect(t reflect.Type) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Map {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == timeType {
		return
	}
	if have := c.types[typeName(t)]; have != nil {
		if have != t && c.clash == nil {
			c.clash = fmt.Errorf("api: two types are both named %s: %v and %v", typeName(t), have, t)
		}
		return
	}
	c.types[typeName(t)] = t
	for _, f := range fieldsOf(t) {
		c.collect(f.Type)
	}
}

// fieldsOf is t's fields, with an embedded struct's fields in its place, as
// encoding/json sends them: a field tagged json:"-" is never sent.
func fieldsOf(t reflect.Type) []reflect.StructField {
	var out []reflect.StructField
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Tag.Get("json") == "-" || !f.Anonymous && !f.IsExported() { // JSON has neither
			continue
		}
		if f.Anonymous && f.Tag.Get("json") == "" && f.Type.Kind() == reflect.Struct {
			out = append(out, fieldsOf(f.Type)...)
			continue
		}
		out = append(out, f)
	}
	return out
}

// finish gives each component's fields their descriptions and constraints.
func (c *components) finish() error {
	if c.clash != nil {
		return c.clash
	}
	for name, t := range c.types {
		sr := c.schemas[name]
		if (sr == nil || sr.Value == nil) && t.NumField() == 0 {
			// openapi3gen refers to an empty struct but makes no schema for it.
			c.schemas[name] = &openapi3.SchemaRef{Value: openapi3.NewObjectSchema()}
			continue
		}
		if sr == nil || sr.Value == nil {
			return fmt.Errorf("api: no schema for %s", name)
		}
		s := sr.Value
		for _, f := range fieldsOf(t) {
			n := jsonName(f)
			p := s.Properties[n]
			if p == nil {
				continue
			}
			if p.Ref != "" {
				// A field of a component type: openapi3gen gives a bare $ref,
				// which can carry neither a description nor null.
				doc := f.Tag.Get("doc")
				switch {
				case f.Type.Kind() == reflect.Pointer && !omitempty(f.Tag):
					p = &openapi3.SchemaRef{Value: &openapi3.Schema{Description: doc,
						AnyOf: openapi3.SchemaRefs{p, {Value: &openapi3.Schema{Type: &openapi3.Types{"null"}}}}}}
				case doc != "":
					p = &openapi3.SchemaRef{Value: &openapi3.Schema{Description: doc, AllOf: openapi3.SchemaRefs{p}}}
				}
			} else {
				// openapi3gen hands the field's tag to its items too.
				if it := p.Value.Items; it != nil && it.Value != nil {
					it.Value.Description = ""
				}
				if ap := p.Value.AdditionalProperties.Schema; ap != nil && ap.Value != nil {
					ap.Value.Description = ""
				}
			}
			if fix := constraints[name+"."+n]; fix != nil {
				fix(p.Value)
			}
			s.Properties[n] = p
		}
		if fix := constraints[name]; fix != nil {
			fix(s)
		}
	}
	return nil
}

// checkConstraints refuses a constraint that names no type or field, so a
// renamed field cannot leave its bound behind unnoticed.
func (c *components) checkConstraints() error {
	for key := range constraints {
		name, field, _ := strings.Cut(key, ".")
		t := c.types[name]
		if t == nil {
			return fmt.Errorf("api: a constraint names %s, which no route uses", name)
		}
		if field != "" && c.schemas[name].Value.Properties[field] == nil {
			return fmt.Errorf("api: a constraint names %s.%s, which %s does not have", name, field, name)
		}
	}
	return nil
}

// kindSchemas adds Event: every field, plus what each kind always carries.
func (c *components) kindSchemas() error {
	add := func(name string, schema *openapi3.Schema) error {
		if _, exists := c.schemas[name]; exists {
			return fmt.Errorf("api: event schema %s conflicts with an existing component", name)
		}
		c.schemas[name] = &openapi3.SchemaRef{Value: schema}
		return nil
	}
	var one openapi3.SchemaRefs
	for _, k := range event.Kinds {
		name := ""
		for _, part := range strings.Split(string(k.Kind), ".") {
			name += strings.ToUpper(part[:1]) + part[1:]
		}
		if err := add(name, &openapi3.Schema{
			Title: string(k.Kind), Description: k.Doc, Type: &openapi3.Types{"object"},
			Required:   append([]string{"kind"}, k.Needs...),
			Properties: openapi3.Schemas{"kind": {Value: &openapi3.Schema{Const: string(k.Kind)}}},
		}); err != nil {
			return err
		}
		one = append(one, openapi3.NewSchemaRef("#/components/schemas/"+name, nil))
	}
	if err := add("ProgramEvent", &openapi3.Schema{
		Title: "x.<program>.<name>", Description: "A program's own event, from POST /api/v0/events: text, data, turn.",
		Type: &openapi3.Types{"object"}, Required: []string{"kind", "vendor", "session"},
		Properties: openapi3.Schemas{
			"kind":   {Value: &openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: customKind.String()}},
			"vendor": {Value: &openapi3.Schema{Const: "program"}},
		},
	}); err != nil {
		return err
	}
	one = append(one, openapi3.NewSchemaRef("#/components/schemas/ProgramEvent", nil))
	return add("Event", &openapi3.Schema{
		Description: "One step of an agent's work. Ignore kinds and fields you do not know. " +
			"A built-in kind has two parts, such as turn.started; a program's has three and starts with x. " +
			"A runner's reports on its attempts stay in the queue and never reach this API.",
		AllOf: openapi3.SchemaRefs{openapi3.NewSchemaRef("#/components/schemas/EventFields", nil)},
		OneOf: one,
	})
}

// describe builds the description as a document.
// describe is the description of the client API, or with runner of the
// runner protocol: the routes that check their own token.
func describe(runner bool) (*openapi3.T, error) { return describeRoutes(routes, runner) }

// describeRoutes is describe over the route table table, which a test hands
// in to change a route without changing the package's.
func describeRoutes(table []route, runner bool) (*openapi3.T, error) {
	c := &components{schemas: openapi3.Schemas{}, types: map[string]reflect.Type{}}
	if !runner {
		if _, err := c.ref(event.Event{}); err != nil {
			return nil, err
		}
	}
	errRef, err := c.ref(Error{})
	if err != nil {
		return nil, err
	}
	doc := &openapi3.T{
		OpenAPI:           "3.1.0",
		JSONSchemaDialect: "https://spec.openapis.org/oas/3.1/dialect/base",
		Info: &openapi3.Info{Title: "agentbus client API", Version: "v0",
			Summary:     "What agents, cockpits and programs call on an agentbus service.",
			Description: specIntro, License: &openapi3.License{Name: "Functional Source License 1.1, ALv2 Future License", Identifier: "FSL-1.1-ALv2"}},
		Servers:  openapi3.Servers{{URL: "http://127.0.0.1:8787", Description: "The default address. Use your service's port."}},
		Security: openapi3.SecurityRequirements{{"bearerToken": {}}},
		Paths:    openapi3.NewPaths(),
		Components: &openapi3.Components{
			Schemas: c.schemas,
			SecuritySchemes: openapi3.SecuritySchemes{"bearerToken": {Value: &openapi3.SecurityScheme{
				Type: "http", Scheme: "bearer", Description: "The file `token` in the data folder."}}},
		},
	}
	errorReply := func(desc string) *openapi3.ResponseRef {
		return &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(desc).WithJSONSchemaRef(errRef)}
	}
	// An error reply that two or more operations give with the same words is
	// described once, in components.responses, and each operation points at
	// it: the 403 alone is on almost every route.
	uses := map[string]int{}
	for _, rt := range table {
		if rt.self != runner {
			continue
		}
		for _, r := range repliesOf(rt) {
			if r.errorOnly() {
				uses[replyKey(r.status, r.doc)]++
			}
		}
	}
	doc.Components.Responses = openapi3.ResponseBodies{}
	sharedName := map[string]string{}
	errorFor := func(status int, desc, name string) *openapi3.ResponseRef {
		key := replyKey(status, desc)
		if uses[key] < 2 {
			return errorReply(desc)
		}
		if sharedName[key] == "" {
			if name == "" {
				name = strings.ReplaceAll(http.StatusText(status), " ", "")
			}
			for n, base := 2, name; doc.Components.Responses[name] != nil; n++ {
				name = base + strconv.Itoa(n)
			}
			sharedName[key] = name
			doc.Components.Responses[name] = errorReply(desc)
		}
		name = sharedName[key]
		return &openapi3.ResponseRef{Ref: "#/components/responses/" + name, Value: doc.Components.Responses[name].Value}
	}
	// Each tag's routes, counted, so a route cannot name a tag that is not
	// listed and a listed tag cannot be empty.
	if runner {
		doc.Info.Title, doc.Info.Summary, doc.Info.Description = "agentbus runner protocol", "What runners call on control.", runnerIntro
	}
	tagged := map[string]int{}
	for _, t := range tags {
		if t.runner != runner {
			continue
		}
		doc.Tags = append(doc.Tags, &openapi3.Tag{Name: t.name, Description: t.doc})
		tagged[t.name] = 0
	}
	for _, rt := range table {
		if rt.self != runner {
			continue
		}
		if _, ok := tagged[rt.tag]; !ok {
			return nil, fmt.Errorf("api: %s %s names tag %q, which is not in tags", rt.method, rt.path, rt.tag)
		}
		tagged[rt.tag]++
		desc := rt.doc
		if d := turnTokenDoc[rt.op]; d != "" {
			desc = strings.TrimSpace(desc + "\n\n" + d)
		}
		if rt.self {
			desc = strings.TrimSpace(desc + "\n\n" + runnerTokenDoc)
		}
		op := &openapi3.Operation{OperationID: rt.op, Tags: []string{rt.tag}, Summary: rt.summary, Description: desc,
			Deprecated: rt.deprecated, Responses: openapi3.NewResponsesWithCapacity(len(rt.replies) + 2)}
		if !rt.self {
			// The route's level (policy.Level); a transport's calls are
			// each decided by their own.
			op.Extensions = map[string]any{"x-agentbus-level": rt.level.String(), "x-agentbus-session": rt.in.String()}
			if rt.perCall {
				op.Extensions["x-agentbus-level-per-call"] = true
			}
		}
		if len(rt.tools) > 0 {
			// The tools this operation is, for POST /api/v0/mcp (tools.go).
			var ts []map[string]string
			for _, t := range rt.tools {
				ts = append(ts, map[string]string{"name": t.name, "description": t.doc})
			}
			if op.Extensions == nil {
				op.Extensions = map[string]any{}
			}
			op.Extensions["x-agentbus-tools"] = ts
		}
		if strings.Contains(rt.path, "{id}") {
			idDoc := rt.idDoc
			if idDoc == "" {
				idDoc = "A session id. Another shape gets 404."
			}
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("id").
				WithDescription(idDoc).
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: sessionID.String()})})
		}
		// {kind} is a package's kind here, and a secret's first part below.
		if strings.HasPrefix(rt.path, "/api/v0/packages") && strings.Contains(rt.path, "{kind}") {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("kind").
				WithDescription("The package's kind, the singular word: agent. Its folder in the registry repository is the plural, agents/.").
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Enum: anys(packages.Kinds())})})
		}
		if strings.Contains(rt.path, "{call}") {
			doc := "A model call of the turn: the exchange field of its events, as GET /api/v0/turns/{id}/calls lists it."
			if strings.HasPrefix(rt.path, "/api/v0/runner/") {
				doc = "A local call's id (lc_ and 16 hex digits), as a heartbeat's answer named it in local_calls."
			}
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("call").
				WithDescription(doc).
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: sessionID.String()})})
		}
		if strings.Contains(rt.path, "{message}") {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("message").
				WithDescription("A message's id (m_ and 16 hex digits), as POST /api/v0/turns named it in message.").
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: sessionID.String()})})
		}
		if strings.Contains(rt.path, "{signin}") {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("signin").
				WithDescription("A cockpit sign-in's id (si_ and 16 hex digits), from GET /api/v0/keys/{id}/signins or GET /api/v0/keys/me.").
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: sessionID.String()})})
		}
		if strings.Contains(rt.path, "{path}") {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("path").
				WithDescription("A path of the integration's service, one or more parts with their slashes, such as octo/repo.git/info/refs. Only the paths the integration lists are passed.").
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}})})
		}
		if strings.Contains(rt.path, "{n}") {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter("n").
				WithDescription("The piece's index, from 0, or reply for the call's kept reply.").
				WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: pieceNumber.String()})})
		}
		for _, part := range []struct{ name, doc string }{
			{"kind", "The first part of the secret's name, such as model in model/anthropic."},
			{"name", "The second part of the secret's name, such as anthropic in model/anthropic."},
		} {
			if strings.HasPrefix(rt.path, "/api/v0/secrets") && strings.Contains(rt.path, "{"+part.name+"}") {
				op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewPathParameter(part.name).
					WithDescription(part.doc + " Another shape gets 404.").
					WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}, Pattern: credentials.NamePart})})
			}
		}
		for _, h := range rt.headers {
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewHeaderParameter(h.name).
				WithRequired(h.required).WithDescription(h.doc).WithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}})})
		}
		for _, q := range rt.query {
			s := &openapi3.Schema{Type: &openapi3.Types{"string"}}
			if q.integer {
				min := float64(q.min)
				s = &openapi3.Schema{Type: &openapi3.Types{"integer"}, Min: &min}
				if q.max != 0 {
					max := float64(q.max)
					s.Max = &max
				}
			}
			op.Parameters = append(op.Parameters, &openapi3.ParameterRef{Value: openapi3.NewQueryParameter(q.name).
				WithRequired(q.required).WithDescription(q.doc).WithSchema(s)})
		}
		if rt.body != nil {
			ref, err := c.ref(rt.body)
			if err != nil {
				return nil, err
			}
			op.RequestBody = &openapi3.RequestBodyRef{Value: openapi3.NewRequestBody().WithRequired(!rt.bodyOpt).WithJSONSchemaRef(ref)}
		}
		for _, r := range repliesOf(rt) {
			var resp *openapi3.ResponseRef
			switch {
			case r.stream:
				content := openapi3.NewContentWithSchema(&openapi3.Schema{Type: &openapi3.Types{"string"}}, []string{"text/event-stream"})
				content["text/event-stream"].Example = r.example
				resp = &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(r.doc).WithContent(content)}
			case r.raw:
				// Any JSON value: the bytes as stored, never re-encoded.
				resp = &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(r.doc).
					WithContent(openapi3.NewContentWithJSONSchema(&openapi3.Schema{}))}
			case r.empty:
				resp = &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(r.doc)}
			case r.body == nil:
				resp = errorFor(r.status, r.doc, r.name)
			default:
				ref, err := c.ref(r.body)
				if err != nil {
					return nil, err
				}
				resp = &openapi3.ResponseRef{Value: openapi3.NewResponse().WithDescription(r.doc).WithJSONSchemaRef(ref)}
			}
			if rt.versioned && r.status == http.StatusOK {
				resp.Value.Headers = openapi3.Headers{"ETag": &openapi3.HeaderRef{Value: &openapi3.Header{Parameter: openapi3.Parameter{
					Description: "The settings version, quoted.",
					Schema:      &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{"string"}}}}}}}
				min := float64(0)
				resp.Value.Headers[SettingsVersionHeader] = &openapi3.HeaderRef{Value: &openapi3.Header{Parameter: openapi3.Parameter{
					Description: settingsVersionDoc,
					Schema:      &openapi3.SchemaRef{Value: &openapi3.Schema{Type: &openapi3.Types{"integer"}, Format: "int64", Min: &min}}}}}
			}
			if op.Responses.Value(strconv.Itoa(r.status)) != nil {
				return nil, fmt.Errorf("api: %s %s lists %d twice", rt.method, rt.path, r.status)
			}
			op.Responses.Set(strconv.Itoa(r.status), resp)
		}
		if rt.public {
			op.Security = openapi3.NewSecurityRequirements()
		}
		item := doc.Paths.Value(rt.path)
		if item == nil {
			item = &openapi3.PathItem{}
			doc.Paths.Set(rt.path, item)
		}
		if item.GetOperation(rt.method) != nil {
			return nil, fmt.Errorf("api: %s %s is in the route table twice", rt.method, rt.path)
		}
		item.SetOperation(rt.method, op)
	}
	for _, t := range tags {
		if t.runner == runner && tagged[t.name] == 0 {
			return nil, fmt.Errorf("api: tag %q has no route", t.name)
		}
	}
	if !runner {
		// Each machine action kind's input and result, as components.
		for _, k := range machineKinds {
			if _, err := c.ref(k.input); err != nil {
				return nil, err
			}
			if _, err := c.ref(k.result); err != nil {
				return nil, err
			}
		}
	}
	if err := c.finish(); err != nil {
		return nil, err
	}
	if !runner {
		if err := c.checkConstraints(); err != nil {
			return nil, err
		}
		if err := c.kindSchemas(); err != nil {
			return nil, err
		}
		if err := c.machineKindSchemas(); err != nil {
			return nil, err
		}
	}
	return doc, nil
}

// machineKindSchemas ties each machine action kind to its input and result
// types, from the table (machineKinds): kind lists every kind, the request
// is one of the kinds, each with its input, and an action's result is any
// of their results.
func (c *components) machineKindSchemas() error {
	req, act := c.schemas["MachineActionRequest"], c.schemas["MachineAction"]
	if req == nil || req.Value == nil || act == nil || act.Value == nil {
		return fmt.Errorf("api: no schema for a machine action")
	}
	var names []any
	var variants, results openapi3.SchemaRefs
	for _, k := range machineKinds {
		in, res := typeName(reflect.TypeOf(k.input)), typeName(reflect.TypeOf(k.result))
		names = append(names, k.name)
		variants = append(variants, &openapi3.SchemaRef{Value: &openapi3.Schema{Title: k.name, Description: k.doc,
			Properties: openapi3.Schemas{
				"kind":  {Value: &openapi3.Schema{Const: k.name}},
				"input": openapi3.NewSchemaRef("#/components/schemas/"+in, nil),
			}}})
		results = append(results, openapi3.NewSchemaRef("#/components/schemas/"+res, nil))
	}
	for _, s := range []*openapi3.Schema{req.Value, act.Value} {
		if p := s.Properties["kind"]; p != nil && p.Value != nil {
			p.Value.Enum = names
		}
	}
	req.Value.OneOf = variants
	if p := req.Value.Properties["input"]; p != nil && p.Value != nil {
		p.Value.Type, p.Value.Format, p.Value.Items = &openapi3.Types{"object"}, "", nil
	}
	if p := act.Value.Properties["result"]; p != nil && p.Value != nil {
		// anyOf: the result types may overlap, and the action's kind says
		// which one it is.
		act.Value.Properties["result"] = &openapi3.SchemaRef{Value: &openapi3.Schema{Description: p.Value.Description, AnyOf: results}}
	}
	return nil
}

// replyKey names an error reply by its status and words.
func replyKey(status int, doc string) string { return strconv.Itoa(status) + " " + doc }

// errorOnly says r is an error reply described by its words alone, which
// describe may share between operations.
func (r reply) errorOnly() bool { return r.body == nil && !r.stream && !r.raw && !r.empty }

// repliesOf are rt's replies as describe tells them: its own, then the 403 and,
// for a route with a token, the 401 that the service answers before the route.
// A route that lists one of those itself has both told in one text, its own
// first.
func repliesOf(rt route) []reply {
	out := slices.Clone(rt.replies)
	for _, r := range accessReplies(rt) {
		i := slices.IndexFunc(out, func(own reply) bool { return own.status == r.status })
		if i < 0 {
			out = append(out, r)
			continue
		}
		out[i].doc += " Or: " + r.doc
	}
	return out
}

// accessReplies are the 403 and, for a route with a token, the 401 that the
// service answers before rt.
func accessReplies(rt route) []reply {
	forbidden := fail(http.StatusForbidden, "The service is on loopback and the Host header does not name it on 127.0.0.1, localhost or [::1].")
	forbidden.name = "ForbiddenHost"
	if !rt.public && !rt.self {
		forbidden.doc += " Or a turn that works in no folder asked to put work outside its own scratch; or a policy refused the call: then action, on, rule, side and chain say what refused it."
		forbidden.name = "ForbiddenToken"
	}
	if rt.public {
		return []reply{forbidden}
	}
	missing := fail(http.StatusUnauthorized, "A missing or wrong token.")
	missing.name = "Unauthorized"
	return []reply{forbidden, missing}
}

// runnerIntro opens the runner protocol's description.
const runnerIntro = "How a runner, the one program of each machine, talks to control: register, take jobs, and report their attempts. " +
	"A job is the queue's word for work: a turn, a folder check, list or make, a probe of an agent's home, a read of a turn's processes, or a removal of files. A runner takes a job as an attempt, and every call after take names the attempt and its number. " +
	"A turn job names its turn id when it is made, and the runner starts the turn with that id, whichever attempt runs it. The client API never shows jobs or attempts. " +
	"This protocol is our own code's, between our own binaries. It is not a public promise and may change in any release. " +
	"The client API, for people, programs and agents, is at `/api/v0/openapi.json`.\n\n" +
	"**Auth.** All of it is under `/api/v0/runner/` and takes a runner's own token, never an API key. A machine joins only by `agentbus join` (`agentbus login` does the same): it asks, the person approves, and the runner token comes back once. " +
	"`register` is for the built-in runner of `agentbus up` alone, with an enrollment token that `up` makes at each start, keeps in memory and never writes. " +
	"A removed runner's token works no more; `agentbus join` on that machine asks to join again. The cockpit never calls these routes. " +
	"A runner pulls work and is never called, so it works behind NAT.\n\n" +
	"**Versions.** Register, login and every take carry `protocol`. A runner that speaks an older one than control takes is refused with 400 and gets no work until AgentBus is updated there; so is a newer one. " +
	"A runner also refuses a control older than itself. A route added without a version change is additive: an older runner never calls it (the decision read, 0.6.1). " +
	"Run the same agentbus release on both sides.\n\n" +
	"**Attempts and leases.** Every call after take names its attempt id and number. A call for an attempt that is not current gets 409 with `stale: true`, and the runner stops that turn. " +
	"Control counts the 30 s lease from each start or heartbeat it takes, and gives every running attempt a fresh lease when it starts, before it serves anything; a taken attempt no runner started is queued again then, and that runner's start is answered stale. While it runs, a gap of more than half a lease since its queue was last touched (its machine slept, or it stalled) is added to the lease of every taken or running attempt that still had one, before any call judges a lease, since no runner could be heard in it; a runner that is gone keeps only what its lease had left. " +
	"The runner keeps no clock over an attempt: it runs the turn until control answers that the attempt is no longer current (stale or 404), and only then stops its agent. While control does not answer, the turn goes on and its start, events, record and finish are tried again, a second at first and up to 5 s apart. " +
	"A runner keeps each turn's end in `finishes/` until control has answered it, and its record goes before its finish. " +
	"Control alone decides when a turn ended, and how: a finish it took, or an attempt its sweep found lost, is recorded once as the job's state and as the record's `turn.ended`. " +
	"A runner control does not hear for longer than the lease ends its turn `runner_lost`; the runner stops the agent when it next reaches control and sends nothing more for it. " +
	"Within a workspace every attempt waits for every earlier one, except that a turn passes an earlier command (`run_command`); a removal waits for everything earlier. " +
	"A session whose first turn ends without an accepted finish is ended: a turn already queued behind it ends, and a new one gets 409, `the session is ended; start a new session`.\n\n" +
	"**Errors.** Errors are JSON, `{\"error\": \"...\"}`, in fixed wording that never quotes the request. 400 a bad body or a protocol of another version; 401 a missing or wrong token; 403 a blob that is not of the runner's own jobs; " +
	"404 no such attempt for this runner; 409 a stale attempt, a second finish with another result, or an events gap (`next`); 429 too many sign-ins waiting; 503 the service could not answer yet (a finish being ended, settings that cannot be used)."

// buildSpec is describe, as the bytes served.
func buildSpec(runner bool) ([]byte, error) {
	doc, err := describe(runner)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	// Encoded again without Go's HTML escaping of <, > and &: this is not
	// HTML, and agents read it.
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// harnessEnum is the harnesses an agent can be saved on.
func harnessEnum() []any {
	var out []any
	for _, n := range harness.Names() {
		out = append(out, n)
	}
	return out
}

// nameAgentHarnesses ends a harness field's description with the harnesses
// an agent can be saved on, from the registry's list, so the text cannot fall
// behind it ("claude or codex" missed agy and opencode).
func nameAgentHarnesses(s *openapi3.Schema) {
	s.Description += " An agent can be saved on " + harness.AgentNameList() + "."
}

// accessEnum is every access an agent may name: subscription, openrouter,
// api and each provider (harness.Providers).
func accessEnum() []any {
	out := []any{agents.Subscription, agents.OpenRouter, agents.API}
	for _, p := range harness.Providers {
		out = append(out, p.Name)
	}
	return out
}
