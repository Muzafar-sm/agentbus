package api

// B15: an app is a tool whose run is an Arazzo workflow — several AgentBus API
// operations in order, each step's outputs passed to the next (toolreg). This
// file is the app's two halves on control:
//
//   - checkApp validates a stored app against the route table at save, the part
//     toolreg cannot do on its own: the operationId exists, a turn token may
//     call it, and every step field and output names a real part of that
//     operation.
//   - runApp runs the workflow when the app is called: it gates the app by its
//     name (as any tool), then runs each step as a normal API call with the
//     caller's own token, deriving each write step's idempotency key from the
//     tool call so a retried app call is a no-op. A failed step stops the app
//     and says which. Nothing waits: these steps are quick, fire-and-return.
//
// An app reaches nothing the caller could not: each step is the HTTP request the
// caller could make by hand, authorized by its own route (allow), recorded
// like any call. Control holds no app-specific knowledge beyond this runner.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/toolreg"
)

// defaultApps are the apps AgentBus ships, expressed as data like any custom
// app (his call, 2026-11-19: core holds no app-specific code). ask_agent and
// review_turn were special core paths until B15; now they are two registry
// records with an Arazzo workflow. A person may remove or replace either, as any
// default. They are built in code, but checkApp validates them at New so an
// edit to a route they step through cannot leave a default app unservable.
func defaultApps() []toolreg.Tool {
	return []toolreg.Tool{askAgentApp(), startAgentApp(), reviewTurnApp(), runCommandApp(), updateFilesApp()}
}

// startAgentApp is start_agent: start an agent in a fresh copy of the
// asker's folder, and report its result back to the asker
// (plans/DESIGN_0_6_11_programs.md section 8). Three steps over the public
// API, as data, each the call the asker could make by hand:
//
//  1. createWorkspace with folders_of {} and the agent: a new workspace of
//     the asking turn's folders (the person's, never its copy), in the
//     agent's mode narrowed to the asker's policy, or the mode asked for,
//     which may only narrow. workspaceAuthority holds it within the asker.
//  2. createSession in that workspace, with report: the asker's turn opens
//     it, so the on that reports to the asker is registered inside this
//     call (reportToOpener), before the turn, and nothing can end unheard.
//  3. startTurn with the agent and the prompt.
//
// Unlike ask_agent the agent never shares the asker's workspace, so it
// holds no place in the asker's lane: the asker's next message runs at once.
func startAgentApp() toolreg.Tool {
	return toolreg.Tool{
		Name: "start_agent",
		Description: "Start a saved AgentBus agent (from GET /api/v0/agents, any vendor) on work of its own, in a new workspace of your folder. " +
			"Your folder is the person's folder your workspace works on: from a copy, the folder your copy came from, as it is now, without your unapplied changes. " +
			"The workspace's mode is the agent's own, narrowed to yours when the agent's is wider: from a Copy turn a Direct agent works in a copy, and from a Sandbox turn in a Sandbox copy. " +
			"mode asks for a narrower one; a mode wider than yours or the agent's is refused, saying why, and nothing is made. " +
			"Its work stays in that workspace until someone applies it, and it never holds up your own session: your next message runs at once. " +
			"The reply names the new turn, session, workspace and message (the id of your ask) at once. Its result comes back to your session as a later turn, once, when its work is done: end your turn, and do not wait or poll for it. " +
			"report every sends you each of its turns instead; report none sends nothing, and you read its session through call_api. " +
			"To follow up, use ask_agent with the session the reply gave you. " +
			"Use ask_agent instead for an agent that should see your unapplied work or answer a question about it.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":  map[string]any{"type": "string", "description": "The saved agent to start: its id (not its name or harness), from GET /api/v0/agents."},
				"prompt": map[string]any{"type": "string", "description": "What to ask it to do."},
				"report": map[string]any{"type": "string", "enum": []any{"done", "every", "none"},
					"description": "Optional. When you hear back: done (the default), once when its work is done; every, after each of its turns; none, never."},
				"mode": map[string]any{"type": "string", "enum": []any{"direct", "copy", "sandbox"},
					"description": "Optional. The new workspace's mode, only to narrow it: no wider than your own or the agent's. Absent: the agent's own mode, narrowed to yours."},
				"timeout_minutes": askedTimeout,
			},
			"required":             []any{"agent", "prompt"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run: toolreg.Run{Kind: toolreg.RunApp, App: &toolreg.App{
			Steps: []toolreg.Step{
				{StepID: "workspace", OperationID: "createWorkspace",
					RequestBody: map[string]any{"folders_of": map[string]any{}, "agent": "$inputs.agent", "mode": "$inputs.mode"},
					Outputs:     map[string]string{"workspace": "$response.body#/workspace"}},
				{StepID: "session", OperationID: "createSession",
					RequestBody: map[string]any{"workspace": "$steps.workspace.outputs.workspace", "agent": "$inputs.agent", "report": "$inputs.report"},
					Outputs:     map[string]string{"session": "$response.body#/session", "workspace": "$response.body#/workspace"}},
				{StepID: "start", OperationID: "startTurn",
					RequestBody: map[string]any{"session": "$steps.session.outputs.session", "agent": "$inputs.agent", "prompt": "$inputs.prompt",
						"timeout_minutes": "$inputs.timeout_minutes"},
					Outputs: map[string]string{"turn": "$response.body#/turn", "session": "$response.body#/session", "message": "$response.body#/message",
						"state": "$response.body#/state"}},
			},
			Outputs: map[string]string{"turn": "$steps.start.outputs.turn", "session": "$steps.start.outputs.session", "workspace": "$steps.session.outputs.workspace",
				"message": "$steps.start.outputs.message", "state": "$steps.start.outputs.state"},
		}},
	}
}

// askedTimeout is the timeout_minutes input of the tools that start an agent's
// turn: POST /api/v0/turns checks it, and [limits] max_minutes_per_asked_turn
// caps it where the job is made (queue.Limits).
var askedTimeout = map[string]any{"type": "integer", "minimum": 1, "maximum": MaxCommandMinutes,
	"description": "Optional. The most minutes the turn it starts may run, 1 to 240; past it the turn is stopped and you hear it timed out. " +
		"Absent, or above the person's limit for asked turns (120 by default): that limit."}

// runCommandApp is run_command: hand a long shell command to AgentBus, so the
// turn ends when it answers and the command's end comes back as a new turn.
// It is ask_agent with the agent fixed to shell (harness/shell.go), in a
// workspace made from the asking turn's copy as it is at the call
// (plans/DESIGN_one_writer.md section 2): the asker's copy keeps one writer.
// Three steps over the public API, as data: the workspace (its checkpoint taken
// inside this call), a session in it whose agent is shell (a command session), which reports each of its turns' ends to
// the asker because the asker's turn opened it (reportToOpener, on.go), then
// the shell turn, which POST /api/v0/turns holds to what the asking turn may
// do. Its reply is the command's id (the shell turn's) and its
// state, as before.
func runCommandApp() toolreg.Tool {
	return toolreg.Tool{
		Name: "run_command",
		Description: "Hand a long shell command (such as a 10 to 15 minute make gate) to AgentBus, so your turn can end while it runs. " +
			"Nothing runs hidden in the background. A long-lived process, such as a server, belongs in your turn or in a run_command. " +
			"It lives as long as that turn, shows in Waiting on with Stop, and is stopped when the turn ends. AgentBus stops the processes the turn started, detached ones too, as best it can: a process that clears its own environment can slip past. " +
			"So do not use a background shell command or nohup: it is stopped when your turn ends. " +
			"It runs on a copy of your workspace's files as they are when you call (in a direct workspace, in the folder itself), on the runner that holds it, under your command rules; what it writes stays in that copy. " +
			"In a Copy session it runs in the same kind of wall as your turn. " +
			"It never gets more than your turn may do, so it is refused, saying why, when your turn may not edit or your harness runs your commands in its own sandbox (codex in a Direct folder). " +
			"The reply names the command at once; when it ends, its exit code and the end of its output come back to your session as a later turn: end your turn, and do not wait or poll for it. " +
			"Stop it with call_api POST /api/v0/turns/{id}/stop. It does not give the command your turn's token.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"command":         map[string]any{"type": "string", "description": "The shell command line, run by /bin/sh -c in your workspace's folder, such as make gate."},
				"timeout_minutes": map[string]any{"type": "integer", "description": "Optional. The most minutes it may run, 1 to 240; past it the command is stopped. Absent: 30.", "minimum": 1, "maximum": MaxCommandMinutes},
			},
			"required":             []any{"command"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run: toolreg.Run{Kind: toolreg.RunApp, App: &toolreg.App{
			Steps: []toolreg.Step{
				// from with no checkpoint: the asking turn's own copy, recorded now.
				{StepID: "workspace", OperationID: "createWorkspace",
					RequestBody: map[string]any{"from": map[string]any{}},
					Outputs:     map[string]string{"workspace": "$response.body#/workspace"}},
				{StepID: "session", OperationID: "createSession",
					RequestBody: map[string]any{"workspace": "$steps.workspace.outputs.workspace", "agent": "shell"},
					Outputs:     map[string]string{"session": "$response.body#/session"}},
				{StepID: "start", OperationID: "startTurn",
					RequestBody: map[string]any{"session": "$steps.session.outputs.session", "agent": "shell",
						"prompt": "$inputs.command", "timeout_minutes": "$inputs.timeout_minutes"},
					Outputs: map[string]string{"command": "$response.body#/turn", "state": "$response.body#/state"}},
			},
			Outputs: map[string]string{"command": "$steps.start.outputs.command", "state": "$steps.start.outputs.state"},
		}},
	}
}

// reviewTurnApp is review_turn: ask another agent to review a turn, then deliver
// its reply (B15). Review is ask_agent with a review prompt; the verdict IS the
// delivered reply — core parses nothing. The reviewer runs as a normal asked
// turn and reads the reviewed turn and its diff through its call_api tool,
// rather than running in a copy of that turn's workspace: a review is a turn,
// not a second kind of turn.
func reviewTurnApp() toolreg.Tool {
	return toolreg.Tool{
		Name: "review_turn",
		Description: "Ask a saved AgentBus agent (any vendor) to review your changes. " +
			"With no turn it reviews your workspace's whole unapplied set (every change applying would write to the person's folder, across turns) — this is what you want for \"review my changes\". " +
			"With a turn (its id) it reviews that one turn's diff instead. " +
			"The reviewer reads the changes through its call_api tool and replies with its findings, so pick an agent whose harness takes AgentBus's tools (GET /api/v0/harnesses says which). " +
			"It may read that turn, or your unapplied set, and nothing else of yours beyond its own reach. A reviewer whose mode is narrower than your workspace's reviews from a workspace of its own mode, as ask_agent's asked agent does, and its writes stay there. " +
			"A turn you may not read yourself is refused. " +
			"The reply comes back to your session as a later turn: do not wait or poll for it. " +
			"Review with a different vendor than wrote the work, so a reviewer does not share the author's blind spots.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"turn":            map[string]any{"type": "string", "description": "Optional. One turn to review (its id). Omit to review your workspace's whole unapplied set."},
				"agent":           map[string]any{"type": "string", "description": "The saved agent to review it (from GET /api/v0/agents)."},
				"timeout_minutes": askedTimeout,
			},
			"required":             []any{"agent"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run: toolreg.Run{Kind: toolreg.RunApp, App: &toolreg.App{
			Steps: []toolreg.Step{
				// Two calls in sequence over the public API (his rules,
				// 2026-11-21 and 2026-11-27, no shortcuts): a session in the
				// reviewer's workspace (the asker's, by the grant), then a turn in
				// it. Opening the session registers the on that delivers each of
				// its turns' replies to the asker (reportToOpener, on.go), before
				// any turn, so no reply can be missed, and it stays: whoever
				// watches the asker's session hears the result in turn. The reviewer reads the changes through
				// its call_api tool, not a copy. The session step hands on its
				// workspace (the asker's own, by the grant) so the no-turn prompt
				// can name it.
				// It names the reviewer, so a reviewer whose mode is narrower
				// than the asker's workspace reviews from a workspace of its own
				// mode (askedWorkspace), and what it reviews, so its token may
				// read that turn, or the asker's unapplied set, and nothing more
				// of the asker's (reviewReads).
				{StepID: "session", OperationID: "createSession",
					RequestBody: map[string]any{"agent": "$inputs.agent",
						"reviews": map[string]any{"if_present": "$inputs.turn", "then": "$inputs.turn", "else": ReviewsChanges}},
					Outputs: map[string]string{"session": "$response.body#/session", "workspace": "$response.body#/workspace",
						"reviews_workspace": "$response.body#/reviews_workspace"}},
				{StepID: "start", OperationID: "startTurn",
					RequestBody: map[string]any{
						"session":         "$steps.session.outputs.session",
						"agent":           "$inputs.agent",
						"timeout_minutes": "$inputs.timeout_minutes",
						// A named turn reviews that turn's diff; no turn reviews the
						// workspace's whole unapplied set (the same GET the Apply panel
						// shows). The reviewer's token may read its own workspace's
						// changes (atWorkspace), and its workspace is the asker's.
						"prompt": map[string]any{
							"if_present": "$inputs.turn",
							"then": "Review a change another agent made in turn {$inputs.turn}. Read the turn at " +
								"GET /api/v0/turns/{$inputs.turn} and its diff at GET /api/v0/turns/{$inputs.turn}/diff with " +
								"your call_api tool (a large diff is cut: read its files one by one at GET /api/v0/turns/{$inputs.turn}/changes). " +
								"If the ended turn's diff has files null, it ran in a direct workspace: " + reviewDirect +
								"Reply with your findings, most serious first, and say plainly whether the change is safe to apply.",
							"else": "Review the changes another agent made in your workspace and has not applied yet — " +
								"the whole set applying would write to the person's folder. Read them at " +
								"GET /api/v0/workspaces/{$steps.session.outputs.reviews_workspace}/changes with " +
								"your call_api tool: " +
								"each changed file with its diff, across every unapplied turn. " +
								"If it answers isolated false, the workspace is direct: " + reviewDirect +
								"Reply with your findings, most serious first, and say plainly whether the changes are safe to apply.",
						},
					},
					Outputs: map[string]string{"turn": "$response.body#/turn", "session": "$response.body#/session", "message": "$response.body#/message",
						"state": "$response.body#/state", "steer": "$response.body#/steer"}},
			},
			Outputs: map[string]string{"turn": "$steps.start.outputs.turn", "session": "$steps.start.outputs.session", "workspace": "$steps.session.outputs.workspace", "message": "$steps.start.outputs.message"},
		}},
	}
}

// reviewDirect is the review prompt's word on a direct workspace (sandbox
// false): its turns change the person's folder in place and AgentBus keeps no
// record of those changes, so there is no diff to read from it.
const reviewDirect = "AgentBus keeps no record of its changes and gives you no diff. " +
	"The changes are already in the folder you run in, so find them there yourself. "

// askAgentApp is ask_agent: open a session, which reports its turns' ends to
// the asking session because the asking turn opened it (reportToOpener,
// on.go), then start a turn on another agent in it. Two steps over the public
// API, as data. With session it continues that session instead (his call,
// 2026-12-10): one message to it, the same path as the person's messages
// and steers, so the asked agent keeps its copy and its earlier work.
func askAgentApp() toolreg.Tool {
	return toolreg.Tool{
		Name: "ask_agent",
		Description: "Ask a saved AgentBus agent (from GET /api/v0/agents, any vendor) to do work. " +
			"It starts a new session on that agent, in your workspace (the same folder or copy your turn runs in). " +
			"When the agent's mode is narrower than your workspace's, it runs instead in a new workspace of its own mode, made for you: " +
			"a copy agent asked from a direct workspace gets a copy of the same folder, which holds your work; " +
			"a sandbox agent asked from a copy gets a copy made from yours as it is now, your unapplied changes included, and its own changes there are kept in the record and never applied. " +
			"Either way the agent sees your work as it was when you asked, and its writes stay in its own workspace. " +
			"The reply names that workspace; its copy is put away once a turn of it ends with nothing left to apply. " +
			"The reply names the new turn, session, workspace and message (the id of your ask) at once. Its result comes back to your session as a later turn, once, when the asked work is done: if the agent asks for a review or runs a command, you hear its last turn after it has read those, not each step. Do not wait or poll for it. " +
			"report every sends you each of its turns instead; report none sends nothing, and you read its session through call_api. " +
			"This is not your harness's own subagent: it is recorded, and can be another vendor. " +
			"Its result names your ask's message id in origin.reply_to, so you can tell which ask it answers. " +
			"To follow up, name the session the reply gave you (session): your message goes to that session, on the same agent, in the same workspace with its earlier work. " +
			"If its agent is idle the message is its next turn; if it is working, the message is offered to its running turn as a note (steer offered, state pending) and runs as no turn of its own, and you hear back as before. " +
			"The reply then names no workspace: the session keeps its own. " +
			"You may continue a session your session opened, or one below it; any other is refused. Without session, each ask is a new session.",
		Inputs: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent":  map[string]any{"type": "string", "description": "The saved agent to ask: its id (not its name or harness), from GET /api/v0/agents."},
				"prompt": map[string]any{"type": "string", "description": "What to ask it to do."},
				"report": map[string]any{"type": "string", "enum": []any{"done", "every", "none"},
					"description": "Optional. When you hear back: done (the default), once when its work is done; every, after each of its turns; none, never. Only for a new session: a session you continue reports as it was opened to."},
				"session":         map[string]any{"type": "string", "description": "Optional. A session to continue, from an earlier ask's reply: one your session opened, or one below it. Its agent must be the one named in agent. Omit for a new session."},
				"timeout_minutes": askedTimeout,
			},
			"required":             []any{"agent", "prompt"},
			"additionalProperties": false,
		},
		Where: toolreg.WhereControl,
		Run: toolreg.Run{Kind: toolreg.RunApp, App: &toolreg.App{
			Steps: []toolreg.Step{
				// Two calls in sequence over the public API (his rules,
				// 2026-11-21 and 2026-11-27, no shortcuts): create a session in
				// the asker's workspace, then run a turn in it. A turn token's
				// createSession takes the workspace from the grant, so the asked
				// session shares the asker's copy, and registers the on that
				// delivers each of its turns' replies to the asker, before the
				// turn, so no reply can be missed; a failed step stops the app
				// before the turn starts.
				// The session names the asked agent, so an agent whose mode is
				// narrower than the asker's workspace opens in a new workspace
				// of its own mode on the same folders (askedWorkspace).
				// With session, the ask continues that session: no new one is
				// opened (unless), and the message goes to it as any message
				// does, a next turn or a steer, held to the tree rule
				// (askChecks, inBranch).
				{StepID: "session", OperationID: "createSession", Unless: "$inputs.session",
					RequestBody: map[string]any{"report": "$inputs.report", "agent": "$inputs.agent"},
					Outputs:     map[string]string{"session": "$response.body#/session", "workspace": "$response.body#/workspace"}},
				{StepID: "start", OperationID: "startTurn",
					RequestBody: map[string]any{
						"session": map[string]any{"if_present": "$inputs.session", "then": "$inputs.session", "else": "$steps.session.outputs.session"},
						"agent":   "$inputs.agent", "prompt": "$inputs.prompt", "timeout_minutes": "$inputs.timeout_minutes"},
					Outputs: map[string]string{"turn": "$response.body#/turn", "session": "$response.body#/session", "message": "$response.body#/message",
						"state": "$response.body#/state", "steer": "$response.body#/steer"}},
			},
			Outputs: map[string]string{"turn": "$steps.start.outputs.turn", "session": "$steps.start.outputs.session", "workspace": "$steps.session.outputs.workspace",
				"message": "$steps.start.outputs.message", "state": "$steps.start.outputs.state", "steer": "$steps.start.outputs.steer"},
		}},
	}
}

// opIndex is the route table by operationId, built at New so an app's step
// resolves the operation it names without the route table referring to itself.
func opIndex() map[string]*route {
	out := make(map[string]*route, len(routes))
	for i := range routes {
		if routes[i].op != "" {
			out[routes[i].op] = &routes[i]
		}
	}
	return out
}

// structFields are the JSON field names of v's struct type (a pointer is
// followed), or nil when v is nil or not a struct. It reuses the spec's own
// field walk, so it sees exactly the fields the API describes.
func structFields(v any) map[string]bool {
	if v == nil {
		return nil
	}
	t := reflect.TypeOf(v)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	out := map[string]bool{}
	for _, f := range fieldsOf(t) {
		if n := jsonName(f); n != "" && n != "-" {
			out[n] = true
		}
	}
	return out
}

// successFields are the JSON fields of an operation's success reply (the first
// 2xx reply with a body), or nil when it has none to check against (a stream, a
// raw body, or an empty reply).
func successFields(rt *route) map[string]bool {
	for _, r := range rt.replies {
		if r.status >= 200 && r.status < 300 && r.body != nil {
			return structFields(r.body)
		}
	}
	return nil
}

// checkApp validates an app against the route table at save: the spec-aware
// half of validation (toolreg.Check does the structural half). It returns "" or
// why the app is refused, in words for the person.
func (a *API) checkApp(def toolreg.Tool) string {
	if def.Run.App == nil {
		return "an app needs run.app"
	}
	for _, s := range def.Run.App.Steps {
		rt := a.byOp[s.OperationID]
		if rt == nil {
			return "step " + strconv.Quote(s.StepID) + ": no API operation named " + s.OperationID
		}
		if rt.public || rt.self || rt.at == atControl || !everyTurn.Has(rt.action) {
			return "step " + strconv.Quote(s.StepID) + ": operation " + s.OperationID + " cannot be called with a turn's own token"
		}
		// App steps capture a complete response and cannot consume a stream.
		if streams(rt) {
			return "step " + strconv.Quote(s.StepID) + ": streaming operation " + s.OperationID + " cannot run as an app step"
		}
		// The app runtime fills only {id} in a path. An operation with another
		// path parameter ({call}, {n}) would 404 at run time, so it is refused
		// at save rather than accepted and always broken (found in review
		// 2026-11-19). checkTools refuses the same for a single-operation tool.
		if strings.Contains(rt.path, "{call}") || strings.Contains(rt.path, "{n}") {
			return "step " + strconv.Quote(s.StepID) + ": operation " + s.OperationID + " has a path an app cannot fill (only {id} is supported)"
		}
		bodyFields := structFields(rt.body)
		for f := range s.RequestBody {
			if !bodyFields[f] {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " has no body field " + strconv.Quote(f)
			}
		}
		hasID := strings.Contains(rt.path, "{id}")
		params := map[string]bool{}
		if hasID {
			params["id"] = true
		}
		for _, p := range rt.query {
			params[p.name] = true
		}
		for p := range s.Parameters {
			if !params[p] {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " has no parameter " + strconv.Quote(p)
			}
		}
		if hasID {
			if _, ok := s.Parameters["id"]; !ok {
				return "step " + strconv.Quote(s.StepID) + ": " + s.OperationID + " needs an id parameter"
			}
		}
		resp := successFields(rt)
		for name, ptr := range s.Outputs {
			ref, _ := toolreg.ParseRef(ptr)
			top := firstSegment(ref.A)
			if resp != nil && top != "" && !resp[top] {
				return "step " + strconv.Quote(s.StepID) + " output " + strconv.Quote(name) + ": the reply of " + s.OperationID + " has no field " + strconv.Quote(top)
			}
		}
	}
	return ""
}

// runApp runs an app's workflow: gate by name, then each step with the caller's
// own token, outputs passed forward. It returns the app's outputs as the tool
// result, or a failure naming the step that stopped it.
func (a *API) runApp(r *http.Request, st servedTool, args map[string]any, callID string) toolResult {
	// Validate the call against the app's input schema before anything runs, as
	// the single-operation tool path does (tools_registry.go): an unknown input
	// or a missing required one is refused here, not carried into a step. This
	// runs before the gate, like the route tool's own check, so a malformed call
	// is never held.
	if why := validateArgs(st.def.Inputs, args); why != "" {
		return toolFail(why)
	}
	c := callerOf(r)
	g := &c.Grant
	// Apps are for agents only (his call, 2026-11-19): an app's steps need a
	// turn's folder and session, which only a turn token carries. A call that
	// names no turn (an API key) is refused here as well as hidden from
	// the list, so it cannot run one.
	if g.Turn == "" {
		return toolFail("this app runs only for an agent's turn; use the AgentBus API directly instead")
	}
	if ok, result := a.gateAppCall(r, c, st, args); !ok {
		return result
	}
	caller := g.Session
	stepOut := map[string]map[string]any{}
	ran := false
	failApp := func(msg string) toolResult {
		res := toolFail(msg)
		res.ran = ran
		return res
	}
	for _, s := range st.def.Run.App.Steps {
		rt := a.byOp[s.OperationID]
		if rt == nil {
			return failApp("app " + st.def.Name + ": step " + strconv.Quote(s.StepID) + " names no operation")
		}
		if s.Unless != nil {
			skip, why := resolveValue(s.Unless, args, caller, stepOut)
			if why != "" {
				return failApp("app " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": unless: " + why)
			}
			if v, ok := skip.(string); ok && v != "" {
				stepOut[s.StepID] = map[string]any{}
				continue
			}
		}
		body, params, why := a.resolveStep(s, args, caller, stepOut)
		if why != "" {
			return failApp("app " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		// Derive this write step's idempotency key from the tool call, so a
		// retried app call returns the same turn and the same on (his call,
		// 2026-11-19). Only when the operation takes one and the author set none.
		if structFields(rt.body)["idempotency_key"] {
			if _, set := body["idempotency_key"]; !set {
				body["idempotency_key"] = deriveKey(g, st.def.Name, callID, args, s.StepID)
			}
		}
		code, text, why := a.runStep(r, rt, body, params)
		if why != "" {
			return failApp("app " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		if code != http.StatusUnauthorized {
			ran = true
		}
		if code >= 400 {
			return failApp("app " + st.def.Name + " failed at step " + strconv.Quote(s.StepID) +
				" (" + s.OperationID + "): " + toolStatus(code) + ": " + strings.TrimSpace(text))
		}
		outs, why := stepOutputs(s, text)
		if why != "" {
			return failApp("app " + st.def.Name + " step " + strconv.Quote(s.StepID) + ": " + why)
		}
		stepOut[s.StepID] = outs
	}
	result := map[string]any{}
	for name, expr := range st.def.Run.App.Outputs {
		if ref, ok := toolreg.ParseRef(expr); ok && ref.Kind == toolreg.RefSteps {
			result[name] = stepOut[ref.A][ref.B]
		}
	}
	out, err := json.Marshal(result)
	if err != nil {
		return failApp("the app's result could not be built")
	}
	return toolResult{Content: []textContent{{"text", string(out)}}, ran: ran}
}

// validateArgs checks a tool call against the app's input schema: every
// argument must be a declared input, and every required input must be present.
// It is the structural check the serving path does for a route tool
// (toolRequestFrom), applied to an app before its steps run.
func validateArgs(inputs, args map[string]any) string {
	props, _ := inputs["properties"].(map[string]any)
	for name, v := range args {
		prop, ok := props[name]
		if !ok {
			return "this app takes no input of that name; tools/list gives its inputs"
		}
		// A value of another type than its input declares is refused before
		// any step runs: a step reads a wrong-typed value as absent, and
		// would start new work where the caller meant to continue.
		if want, _ := prop.(map[string]any)["type"].(string); v != nil && !jsonTypeIs(v, want) {
			return name + " must be a " + want
		}
		// A number past its input's bounds is refused here too: a later step
		// would refuse it only after the earlier ones made their workspace
		// and session.
		if f, ok := v.(float64); ok {
			p := prop.(map[string]any)
			lo, hasLo := schemaNumber(p["minimum"])
			hi, hasHi := schemaNumber(p["maximum"])
			switch {
			case hasLo && f < lo:
				return name + " must be at least " + strconv.FormatFloat(lo, 'f', -1, 64)
			case hasHi && f > hi:
				return name + " must be at most " + strconv.FormatFloat(hi, 'f', -1, 64)
			}
		}
	}
	for _, r := range schemaRequired(inputs) {
		if v, ok := args[r]; !ok || v == nil {
			return r + " is required"
		}
	}
	return ""
}

// schemaNumber is a JSON schema bound: an int as a built-in app writes it, or
// a float64 as a stored app decodes it.
func schemaNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case int:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// jsonTypeIs says whether v, as encoding/json decodes it, is of the JSON
// schema type want. An input that declares no type takes any value.
func jsonTypeIs(v any, want string) bool {
	switch want {
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == float64(int64(f))
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	}
	return true
}

// gateAppCall decides an app call by its name, as the tool gate decides any
// tool call (toolgate.go), and holds it if the rules say Ask. It does NOT run
// the per-route authorize the single-operation gate does: an app has no one
// route, and each step authorizes itself through its own route when it runs. A
// call that is not an agent's own (no turn token) is not gated here.
func (a *API) gateAppCall(r *http.Request, c *caller, st servedTool, args map[string]any) (bool, toolResult) {
	if !c.limits.gated() {
		return true, toolResult{}
	}
	g := &c.Grant
	rules := c.toolRules()
	switch dec, rule := gateway.DecideTool(rules, st.def.Name); dec {
	case gateway.Refuse:
		if res, ok := a.recordToolRefused(r, g, st.def.Name, args, rule); !ok {
			return false, res
		}
		return false, toolFail(refusedToolText(rule))
	case gateway.Ask:
		return a.holdToolCall(r, g, st.def.Name, args)
	default:
		return true, toolResult{}
	}
}

// resolveStep resolves a step's request body and parameters: each value is a
// literal, a full $... expression, or a string with {$...} embedded. It reads
// $inputs from args, $steps from earlier step outputs and $caller.session.
func (a *API) resolveStep(s toolreg.Step, args map[string]any, caller string, stepOut map[string]map[string]any) (body, params map[string]any, why string) {
	body = map[string]any{}
	for f, v := range s.RequestBody {
		rv, why := resolveValue(v, args, caller, stepOut)
		if why != "" {
			return nil, nil, "requestBody." + f + ": " + why
		}
		// An expression that resolves to nothing (an absent optional input)
		// omits the field, rather than sending JSON null, which a typed field
		// would refuse.
		if rv == nil {
			continue
		}
		body[f] = rv
	}
	params = map[string]any{}
	for p, v := range s.Parameters {
		rv, why := resolveValue(v, args, caller, stepOut)
		if why != "" {
			return nil, nil, "parameters." + p + ": " + why
		}
		if rv == nil {
			continue
		}
		params[p] = rv
	}
	return body, params, ""
}

// resolveValue resolves one request value. A non-string is a literal. A string
// that is one whole expression resolves to that expression's value (any type);
// a string with {$...} parts has each substituted as text.
func resolveValue(v any, args map[string]any, caller string, stepOut map[string]map[string]any) (any, string) {
	// A conditional value chooses "then" or "else" by whether "if_present"
	// resolves to a non-empty string (toolreg's grammar). review_turn uses it:
	// a named turn picks the turn's diff, an absent one the workspace's whole
	// unapplied set.
	if c, ok := toolreg.AsConditional(v); ok {
		cond, why := resolveValue(c["if_present"], args, caller, stepOut)
		if why != "" {
			return nil, why
		}
		if s, ok := cond.(string); ok && s != "" {
			return resolveValue(c["then"], args, caller, stepOut)
		}
		return resolveValue(c["else"], args, caller, stepOut)
	}
	// An object holds values: each field is resolved, and one that resolves
	// to nothing is left out, as a body field is (resolveStep).
	if m, ok := v.(map[string]any); ok {
		out := make(map[string]any, len(m))
		for k, part := range m {
			rv, why := resolveValue(part, args, caller, stepOut)
			if why != "" {
				return nil, k + ": " + why
			}
			if rv != nil {
				out[k] = rv
			}
		}
		return out, ""
	}
	s, ok := v.(string)
	if !ok {
		return v, ""
	}
	if toolreg.IsFullExpr(s) {
		return resolveRef(s, args, caller, stepOut)
	}
	// One pass over the original string, so a value holding a {$...} is not
	// re-scanned as another input's placeholder (found in review 2026-11-19).
	why := ""
	out := toolreg.Interpolate(s, func(expr string) string {
		if why != "" {
			return ""
		}
		rv, w := resolveRef(expr, args, caller, stepOut)
		if w != "" {
			why = w
			return ""
		}
		return asText(rv)
	})
	if why != "" {
		return nil, why
	}
	return out, ""
}

// resolveRef resolves one $... reference to its value.
func resolveRef(expr string, args map[string]any, caller string, stepOut map[string]map[string]any) (any, string) {
	ref, ok := toolreg.ParseRef(expr)
	if !ok {
		return nil, expr + " is not a valid expression"
	}
	switch ref.Kind {
	case toolreg.RefInputs:
		return args[ref.A], ""
	case toolreg.RefSteps:
		return stepOut[ref.A][ref.B], ""
	case toolreg.RefCaller:
		return caller, ""
	}
	return nil, expr + " cannot be used in a request value"
}

// runStep makes one step's HTTP call with the caller's own token. It builds the
// request through toolRequestFrom — the ONE hardened path the single-operation
// tool uses (tools_registry.go) — rather than a copy of the path, query and body
// shaping. His call, 2026-11-19: two review rounds found request-building gaps in
// this file (an unvalidated id turning a stop into an apply, among them), so the
// mechanism is unified, not patched again. The id-shape check is toolRequestFrom's
// own; checkApp has already validated the step's fields and operation at save.
func (a *API) runStep(r *http.Request, rt *route, body, params map[string]any) (code int, text, why string) {
	args := make(map[string]any, len(body)+len(params))
	for k, v := range body {
		args[k] = v
	}
	for k, v := range params {
		args[k] = v
	}
	method, target, raw, why := toolRequestFrom(stepTool(rt), args, "")
	if why != "" {
		return 0, "", why
	}
	code, text = a.serveStep(r, method, target, raw)
	return code, text, ""
}

// stepTool expresses a step's operation as a synthetic api tool, so a step runs
// through the same request-builder as a single-operation tool. Its inputs name
// the fields the operation accepts — the id (when the path has one), the query
// parameters and the body fields — so toolRequestFrom shapes the request, checks
// the id shape and refuses an unknown field, all in one place.
func stepTool(rt *route) toolreg.Tool {
	run := toolreg.Run{Kind: toolreg.RunAPI, Method: rt.method, Path: rt.path, Query: queryNames(rt), Body: rt.body != nil}
	props := map[string]any{}
	if strings.Contains(rt.path, "{id}") {
		run.IDInput = "id"
		props["id"] = map[string]any{"type": "string"}
	}
	for _, p := range rt.query {
		props[p.name] = map[string]any{"type": "string"}
	}
	for f := range structFields(rt.body) {
		props[f] = map[string]any{"type": "string"}
	}
	return toolreg.Tool{Inputs: map[string]any{"type": "object", "properties": props}, Run: run}
}

// serveStep sends one request back through the handler, as callTool does for a
// single-operation tool: the caller's Authorization, Host and address, so the
// token check, [agent_api] and the handler decide it as any HTTP call.
func (a *API) serveStep(r *http.Request, method, target string, body []byte) (int, string) {
	var rd io.Reader = http.NoBody
	if body != nil {
		rd = strings.NewReader(string(body))
	}
	inner, err := http.NewRequestWithContext(r.Context(), method, target, rd)
	if err != nil {
		return 0, ""
	}
	inner.Host, inner.RemoteAddr = r.Host, r.RemoteAddr
	inner.Header.Set("Authorization", r.Header.Get("Authorization"))
	if ua := r.Header.Get("User-Agent"); ua != "" {
		inner.Header.Set("User-Agent", ua)
	}
	if body != nil {
		inner.Header.Set("Content-Type", "application/json")
	}
	rec := &toolRecorder{header: http.Header{}}
	http.Handler(a).ServeHTTP(rec, inner)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.body.String()
}

// stepOutputs extracts a step's declared outputs from its reply body by their
// JSON Pointers. A pointer that finds nothing yields a null, as Arazzo does.
func stepOutputs(s toolreg.Step, text string) (map[string]any, string) {
	if len(s.Outputs) == 0 {
		return map[string]any{}, ""
	}
	var doc any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		return nil, "the reply is not JSON, so its outputs cannot be read"
	}
	out := map[string]any{}
	for name, ptr := range s.Outputs {
		ref, _ := toolreg.ParseRef(ptr)
		v, _ := jsonPointer(doc, ref.A)
		out[name] = v
	}
	return out, ""
}

// deriveKey is a write step's idempotency key, from the tool call: the caller's
// turn, the tool name, the MCP request id (callID), the call arguments and the
// step id. The callID is what tells a retry from a fresh call: a client resends
// a failed request with the SAME JSON-RPC id, so a retry reproduces the key and
// the write returns what it made the first time, while two separate calls (two
// different ids) get two keys and two turns — even when their arguments match
// (found in review 2026-11-19).
func deriveKey(g *run.Grant, tool, callID string, args map[string]any, stepID string) string {
	h := sha256.New()
	if g != nil {
		io.WriteString(h, g.Turn)
	}
	h.Write([]byte{0})
	io.WriteString(h, tool)
	h.Write([]byte{0})
	io.WriteString(h, callID)
	h.Write([]byte{0})
	// json.Marshal sorts a map's keys, so the same arguments hash the same.
	canon, _ := json.Marshal(args)
	h.Write(canon)
	h.Write([]byte{0})
	io.WriteString(h, stepID)
	return "app-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// jsonPointer reads an RFC 6901 pointer (such as /turn, /changes/count or
// /agents/0/id) from a decoded JSON value: an object field by name, or an array
// element by its index.
func jsonPointer(v any, ptr string) (any, bool) {
	if ptr == "" || ptr == "/" {
		return v, true
	}
	for _, seg := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		seg = strings.ReplaceAll(seg, "~1", "/")
		seg = strings.ReplaceAll(seg, "~0", "~")
		switch c := v.(type) {
		case map[string]any:
			e, ok := c[seg]
			if !ok {
				return nil, false
			}
			v = e
		case []any:
			// An unsigned decimal index with no leading zeros (RFC 6901).
			if seg == "" || (len(seg) > 1 && seg[0] == '0') {
				return nil, false
			}
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(c) {
				return nil, false
			}
			v = c[i]
		default:
			return nil, false
		}
	}
	return v, true
}

// firstSegment is a pointer's first field name (/turn -> turn), for validation.
func firstSegment(ptr string) string {
	seg, _, _ := strings.Cut(strings.TrimPrefix(ptr, "/"), "/")
	seg = strings.ReplaceAll(seg, "~1", "/")
	return strings.ReplaceAll(seg, "~0", "~")
}

// asText renders a resolved value for substitution into a string.
func asText(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		b, _ := json.Marshal(x)
		return strings.Trim(string(b), `"`)
	}
}
