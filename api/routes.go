package api

// The route table. The router dispatches from it and the OpenAPI description
// is built from it (spec.go), so a route cannot be served undocumented.
//
// The table is reached only after ServeHTTP's Host check, CORS and token
// check, which stay where they are. A public row is answered by public, before
// the token check; the router never serves one.

import (
	"net/http"
	"slices"
	"strings"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/packages"
	"github.com/staysup/agentbus/policy"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/store"
	"github.com/staysup/agentbus/toolreg"
)

// route is one operation: a method on a path.
type route struct {
	method string
	// path may hold {id}: a session, turn, agent or machine id, and {call}: a
	// model call, both matched by sessionID; {n}: a piece. Any other shape
	// gets 404. The handler reads {call} and {n} with r.PathValue.
	path  string
	idDoc string // what {id} names, for the description; empty means a session id
	op    string // the operationId
	// level is what the route's action can do (policy.Level): read, write,
	// delete, send or permissions, shown in the description as
	// x-agentbus-level. Every route names one, public ones too; New refuses
	// a table where one does not, or where it is not the level the
	// vocabulary files op under (policy.ActionLevel). The door decides op,
	// the route's action, by policy.Decide (authority.go).
	level policy.Level
	// action is the action Decide is asked, when it is not op: GET
	// /api/v0/keys/{id}/made is getKey, as reading the key is.
	action string
	// always marks the routes no line can refuse at the door: the calling key
	// read by itself, and a sign-in's end, which a sign-in may ask of itself
	// and whose handler decides any other caller (keys.go, endSignIn).
	always bool
	// res is the type of object the route acts on (policy.ResourceTypes),
	// such as Session, or "" for none of them (a setting, a runner, a tool, a
	// secret, a workspace), which only a line with no on matches. The door
	// asks Decide about the one its path names (a session's {id}, a turn's
	// session, a workspace's sessions, a key's or agent's {id}, the session
	// query), or about every item of the type (policy.Every) for a list, a
	// create, or a route whose body names the item, whose handler then asks
	// about the item itself.
	res string
	// fresh marks a create of a thing that has no name to ask about, now or
	// in the handler: the door asks policy.New(res), which a line on another
	// item of the type does not match.
	fresh bool
	// in is where the route's resource sits among sessions (inSession): a
	// rule on a session holds for everything in it, so a route that gives
	// or changes a session's content by another name asks its session too
	// (caller.decideIn), and that alone. Every route names it; the table's check and
	// TestEveryRouteAsksItsSession refuse one that does not, or that names a
	// way its handler does not take.
	in inSession
	// perCall marks a transport: a route that carries calls of their own,
	// such as the tool server's tools or a machine action's kinds. Its level
	// is the least, read, what the door asks; the handler decides each call
	// by that call's own action, where it checks today (x-agentbus-level-per-call).
	perCall bool
	tag     string // the section of the docs it is listed in: one of tags
	// summary names the action in a few words, such as "List turns". It is
	// the heading on /docs and its entry in the side menu.
	summary string
	// doc is the description. Its first sentence says what the route does.
	doc   string
	query []param
	// headers are the request headers the route reads, such as If-Match on
	// a secret's write (secrets.go).
	headers []param
	body    any  // a zero value of the request body's type; nil for none
	bodyOpt bool // the body is optional (an empty request is valid)
	replies []reply
	// public routes need no token. The router skips them: public answers
	// them before the token check.
	public bool
	// at says where the door finds the session the route acts in
	// (authority.go): the path's session, turn or workspace, or the session
	// query. The zero value, atNone, is a route of no session, or one whose
	// handler finds it.
	at int
	// self routes check their own token: the runner protocol, which takes
	// the enrollment token or a runner's own token (package jobs). ServeHTTP
	// hands them to Config.Jobs before its own token check.
	self bool
	// versioned routes send the settings version in ETag and in
	// Settings-Version (settings.go).
	versioned bool
	// deprecated marks the route deprecated in the spec: it still answers,
	// and leaves the spec in a later release.
	deprecated bool
	// tools are the default tools this route ships, for POST /api/v0/mcp
	// (tools.go). None: the route ships no default tool.
	tools []tool
	// wrappable marks a route a person may build a CUSTOM tool on, though it
	// ships no default tool of its own. The read routes set it: read-only turns
	// and the default read-tool copies retired in 0.6 (B12, reading is done
	// through call_api), but a route safe to serve as a tool stays open to a
	// custom tool. A route that ships a default tool is wrappable regardless.
	wrappable bool
	serve     func(a *API, w http.ResponseWriter, r *http.Request, id string)
}

// param is one query parameter.
type param struct {
	name, doc string
	required  bool
	integer   bool
	min, max  int // for an integer; max 0 means none
}

// reply is one status a route answers with. Every route also answers 403 for
// a wrong Host, and every route with a token 401; spec.go adds those.
type reply struct {
	status  int
	doc     string
	name    string // for a shared error reply: its name in components.responses
	body    any    // a zero value of the JSON type; nil means Error
	stream  bool   // text/event-stream
	raw     bool   // application/json of any shape, sent as stored
	empty   bool   // no body, such as a 204
	example string // for a stream: what it sends, so the docs show a sample
}

func ok(status int, body any, doc string) reply { return reply{status: status, doc: doc, body: body} }
func fail(status int, doc string) reply         { return reply{status: status, doc: doc} }
func streamReply(doc, example string) reply {
	return reply{status: http.StatusOK, doc: doc, stream: true, example: example}
}

// eventsExample is what GET /api/v0/events sends: one message per event.
const eventsExample = "id: st_9f2c/1042\nevent: tool.requested\ndata: {\"seq\":1042,\"id\":\"evt_7a1b\",\"kind\":\"tool.requested\",\"session\":\"abc\",\"tool_name\":\"Read\"}\n\n" +
	"id: st_9f2c/1043\nevent: tool.completed\ndata: {\"seq\":1043,\"id\":\"evt_7a1c\",\"kind\":\"tool.completed\",\"session\":\"abc\"}\n\n" +
	": ping\n\n"

// plain adapts a handler that takes no session id.
func plain(f func(*API, http.ResponseWriter, *http.Request)) func(*API, http.ResponseWriter, *http.Request, string) {
	return func(a *API, w http.ResponseWriter, r *http.Request, _ string) { f(a, w, r) }
}

var (
	qStore = param{name: "store", doc: "The store id of your cursor. Sent with after, or neither is sent."}
	qAfter = param{name: "after", doc: "The seq of your cursor: events after it are sent.", integer: true}

	storeFailed = fail(http.StatusInternalServerError, "The store could not be read or written.")
	tooMany     = fail(http.StatusTooManyRequests, "Too many at once; close one, or wait, and retry.")
	stopping    = fail(http.StatusServiceUnavailable, "The service is stopping.")
	badRequest  = fail(http.StatusBadRequest, "The request is refused; error says why.")
	// A folder job a turn asks for (writeJobKeyEnded).
	jobKeyEnded = fail(http.StatusForbidden, "The key of the agent whose turn asks, or one above it, has ended: error names that key to a caller that may read it (getKey). Nothing was done.")
	noSession   = fail(http.StatusNotFound, "No such session.")
	mismatch    = ok(http.StatusConflict, StoreMismatch{}, "The cursor belongs to another store. Start over from the snapshot.")

	// idempotentConflictReply is the 409 every store-backed create POST can
	// give when an idempotency_key is reused with other fields.
	idempotentConflictReply = fail(http.StatusConflict, "idempotency_key already made this with other fields; send a new key.")
)

// createReplies are the responses every store-backed create POST can give: its
// success, plus the ones the shared idempotency guard returns (400, 409, 500).
// A route that resolves a typed folder adds its own (404, 429, 503) as extra.
// Deriving them from one place keeps a returnable status from going
// undocumented (his rule, 2026-11-21: one shared pipeline, not per-handler).
func createReplies(success reply, extra ...reply) []reply {
	return slices.Concat([]reply{success, badRequest, idempotentConflictReply, storeFailed}, extra)
}

// startTurn's 400 and 500, saying what each means for a turn.
var (
	turnRefused = fail(http.StatusBadRequest, "The request is refused; error says why, and nothing is stored. "+
		"A retry of a turn that ended before it started gets the refusal it ended with instead (idempotency_key), "+
		"such as an agent whose program is not on the service's PATH: error names the agent and how to install it. "+
		"GET /api/v0/harnesses shows which harnesses the service finds.")
	turnFailed = fail(http.StatusInternalServerError, "The store could not be written, or the agent's program would not start.")
)

// streamDoc is the one description of the event stream's framing.
const byDoc = "by is absent from an on's or an automation's event when nobody is recorded, and when the reader may not read who it was. Its error, when AgentBus wrote it (error_of), is whole for a reader who may read the automation and the key it acted with, and a fixed sentence for any other. "

const streamDoc = "Server-sent events. Every stored event after the cursor, in order, then new ones as they land. " +
	"Without store and after it starts with new events only. Each message is `id: <store>/<seq>`, " +
	"`event: <kind>`, `data: <one Event as JSON on one line>`, then a blank line. " +
	"A `: ping` comment comes every 15 seconds. To resume, reconnect with the last store and seq you saw. " +
	"New events add from (the message's caller), to (the saved agent answering), and for (its owner, with a kind). " +
	"Old events keep these fields absent. Events without a turn carry for, and from only when their origin identifies a caller."

// tags are the sections of the docs, in the order they are read: a new
// user starts a turn first. Every route names one. A runner tag is in the
// runner protocol's description, never the client API's.
var tags = []struct {
	name, doc string
	runner    bool
}{
	{name: "Turns", doc: "A turn is one message to an agent, its reply and its changes. An agent and a prompt are enough to start one; a folder is optional. Start it, wait for it, read its reply, its changes and its model calls, and stop it."},
	{name: "Commands", doc: "A command is a long shell command, such as a 10 to 15 minute gate, that an agent's turn hands to AgentBus (the run_command tool) so the turn can end while it runs. It is a turn with no model, POST /api/v0/turns with command. It runs where the turn works, on the same files, once that turn has ended. Turns of that workspace do not wait for it, but in a session with no folder. Its end comes back to the turn's session as a new turn with its exit code and the end of its output. The routes here are removed and answer 410: read a command at GET /api/v0/turns/{id} and stop it with POST /api/v0/turns/{id}/stop."},
	{name: "Sessions", doc: "A session is one line of work with one agent: its turns, in order. The first turn opens one by itself (POST /api/v0/turns). Read its history, search it, name it, or archive it, which archives the sessions it opened too."},
	{name: "Workspaces", doc: "A workspace is where the turns of a session on a folder run: it holds the folder, the machine and the mode (direct: the folder as it is; copy, only on one from before 0.7.7). A session with no folder has none. You rarely make one: a first turn that names a folder gets one from its agent's mode."},
	{name: "Agents", doc: "A saved agent is who does the work: a name, a role, a harness, how it reaches its model, the model, and a key of its own that says what it may do. A turn names one, by its id or its name. GET /api/v0/packages?kind=agent lists ready-made ones."},
	{name: "Machines", doc: "The machines turns run on. Each machine's runner reports what it has in one report, read at GET /api/v0/runners/{id} and in each row of GET /api/v0/runners: its harnesses, its wall, its storage, its inventory, its folders and its traits. GET /api/v0/harnesses and GET /api/v0/folders are views of the same report. A machine is asked to act through one route, POST /api/v0/machine-actions, with the kind of action as data."},
	{name: "Packages", doc: "A package is a named, versioned definition: a shortcut for the fields of one kind's create request. It runs nothing, holds no credential and grants nothing: the lines an agent package needs only narrow what its maker holds. Adding one is that kind's own create call with from, such as POST /api/v0/agents with from and with, under that call's own rules. The built-in packages come from the public registry repository, StaysUp/agentbus-registry, bundled into each release."},
	{name: "Tools", doc: "The tools control serves to agents: the built-in ones and the person's own, in one stored format. List, add and remove them. Adding or removing one is at permissions."},
	{name: "Automations", doc: "An automation is a file of steps, each one call of one tool: a tool package, an integration's tool or call_api. Each starts once the steps it needs have ended, by default the one written before it. Add one from its file, run it with its inputs or let a schedule or an event start it, and read each step of a run. It belongs to the key that added it, and ends with that key."},
	{name: "Reactions", doc: "An on is a standing instruction: when an event happens, do something. The on you register watches an event kind on the record with a filter: every turn.completed in one session, delivered to another session as its next turn. Register one, list it and remove it here. The other on is a timer: when a time comes, control starts a turn. A session a turn opens (POST /api/v0/sessions with a turn token) gets one at its opening, delivering to the opening turn's session: that is how ask_agent and run_command hear back. It is a row on control; nothing waits."},
	{name: "Settings", doc: "The settings' state, and the subscriptions control holds for runners. Changing or reading a subscription is at permissions; the rest, and each subscription's plan usage (GET /api/v0/plan-usage), is a read."},
	{name: "API keys", doc: "The person's API keys. The first one is the root key, which holds everything. A key is made from another and starts with all that one may do; its policy only takes away, so no key is wider than the key above it. Every agent has a key of its own, made with it, that has no value: its turns act with it. A key's policy has a version and changes with PATCH. A key is shown once, only its hash is kept, and it works until revoked. Any key may be revoked, the last one too, and its revoke ends every key and code below it, each refused at its next use; a turn that belongs to it may finish, and sends nothing more through AgentBus; agentbus open on the machine signs the person in again with no key. Every call made with one is recorded under its name. Where the person keeps a key is theirs: a password manager, the Keychain, an environment variable or a 0600 file."},
	{name: "Events", doc: "The record as a live stream, for a cockpit, an export or a program, and a program's own events."},
	{name: "Service", doc: "Which build this is, this description, the sign-in, and the API as tools for an assistant (POST /api/v0/mcp)."},
	{name: "Runners", doc: "Register a runner, and take work.", runner: true},
	{name: "Attempts", doc: "Report an attempt: its start, lease, events, record, model calls and end.", runner: true},
}

const (
	turnIDDoc = "A turn id (such as t_cf58baf9ca42cb1d), as POST /api/v0/turns named it, never the turn's number in its session. Another shape gets 404."
	// turnSessionQuery is the session query of a route on one turn.
	turnSessionDoc = "Only this session's turn of that id. The same turn id can be in two sessions; without session the newest is used."
)

var routes = slices.Concat([]route{
	{method: "POST", path: "/api/v0/turns", op: "startTurn", level: policy.Write, in: inNone, res: policy.Agent,
		tag:     "Turns",
		summary: "Start a turn",
		doc: "Start a turn: send agent and prompt. That opens a new session, and the reply names the session and the turn at once. Every event of the turn carries its id. A folder is optional. To go on in a session, send session and prompt: the turn runs where the session works, on the session's agent.\n\n" +
			"A session with no folder runs in scratch, a folder of its own that its runner makes: the first free runner that has the agent's harness takes its first turn, and the session stays on that runner. The turn runs in the box, unless its agent has box none and its key allows that. The scratch goes once every session that works in it is archived. " +
			"A turn token's first turn that names no folder opens its session where POST /api/v0/sessions from that turn would, and so its key must allow createSession too. From a turn that works in a folder or in a scratch, it opens in a new, empty scratch of its own on the asking turn's machine, as with scratch own: the asked agent sees none of the asker's files, and none it has not pushed. To share them, name the folder (folder), share the asker's scratch (scratch asker), or push a branch first. A command, and a step of an automation's run, open where the asking turn works, as before. The asking session hears its result, as report says.\n\n" +
			"scratch chooses that place for a new session with no folder. own: a new, empty scratch of its own, for a turn token too; opened by a turn, it is on the asking turn's machine (or the machine on names: a turn that works in no folder may name only its own, 403), recorded on session.created as the session is made, so only that machine runs its turns: they wait while it is offline or busy, and end failed with what is missing when it cannot run the agent (its tool not installed or not signed in, or no wall). An API key's own with no on is the scratch it gets without scratch. asker: the asking turn's own scratch, refused when it works in a folder (409) and for an API key (400). It goes with no session, folder or folder_ref (400). Left out: a scratch of its own, for a turn token and an API key.\n\n" +
			"To work on a folder, a first turn names it too (folder, its name, or folder_ref): that opens the new session as POST /api/v0/sessions with the agent and the folder would, where the agent's mode picks the workspace: the folder itself for a direct agent; Copy is retired (0.7.7), so an agent saved in Copy mode is refused on a folder with 410. A command that names a folder is refused with 400: send the session it runs in. Nothing is made. Those calls can also be made one by one: POST /api/v0/sessions, then this one, or first a workspace with POST /api/v0/workspaces.\n\n" +
			"Nothing is made unless the turn is queued, so a refused one leaves no workspace, session or on and its idempotency_key unused; only a fault (a store or disk error, answered 500) can leave the session, with no turn and nothing queued or watching it, which the same request sent again with its key then uses. " +
			"The caller's policy decides startTurn on the agent, as Agent::<name>, in a session that goes on too (a command is runShell for a key and runCommand on its session for a turn). What the turn then does is decided by its agent's own key, whoever asked. " +
			"agent is a saved agent's id or its name, and folder a folder's name as GET /api/v0/folders lists it; both are read from the record, never from a disk, so a name resolves at once and never waits for a runner, and the turn and its session record the ids it names. " +
			"Two folders of one name are 409, naming each folder_ref and its machine, until on names the machine (its name or id, as GET /api/v0/runners lists it). An agent, a folder or a machine no name or id matches is 400, naming what was not found. " +
			"A turn token may send a turn to its own session and to the sessions that belong to its agent's key: those its agent's turns opened, in any session, and those opened by the work they asked for (owners, on session.created), but none that works in a folder from a turn that works in none; any other is 403, even one its key may read, and one opened before 0.7.6 (ask_agent with session sends one this way). The 403 says the one rule that refused it; a session opened before 0.7.6 has no owner, so no agent may send it work, and the 403 says to open a new session. Whoever sends it, a turn to a session whose turn is running is a message to that turn first: when that turn runs on the same agent and its harness takes notes, it is offered to it as a note (steer offered) and runs as no turn of its own; otherwise, or if that turn ends first, it is queued and runs as the next turn, in the same workspace with the earlier work (steer, below, says which). In an idle session it is the next turn at once. " +
			"The turn is queued before the reply; its turn.started, with the prompt, is stored once a runner starts it. " +
			"In a session whose workspace is still being made (its typed folder is being checked), the turn waits until the workspace is made, and no runner takes it before; if the check is refused, the turn ends failed with the check's reason.\n\n" +
			"A session on a folder runs on its workspace's machine for its whole life, and only that machine's runner takes its work: " +
			"the machine is picked, and the folder typed or named, when the workspace is made. One with no folder stays on the machine whose runner started its first turn, or on the machine its scratch own was put on as it was made. A runner of a release before 0.7.5 takes no turn of such a session, which waits for one that does.\n\n" +
			"The reply comes at once, once the turn is recorded; it never waits for a runner. It answers 202 with state submitted, even when a runner takes the turn at once: " +
			"the turn runs once no job is ahead of it in its workspace's lane (a workspace runs one turn at a time, but a turn does not wait for a command another session runs there; a turn still holds that lane after its process exits, until its job ends on control) and a runner can take it, and GET /api/v0/turns/{id} follows it. A retry of a turn already running answers working; one of a turn that has ended answers how it ended.\n\n" +
			"A turn an API key sends is the person's: it is not counted against any limit, and it goes ahead of delegated turns of its workspace that are still queued in the scheduler, except one whose session has a queued person turn after it. A delegated turn a runner has taken stays ahead. No job passes an archive's removal in the workspace. A turn a turn token sends is delegated work: " +
			"one machine runs at most its turns at once of those at once (capacity in GET /api/v0/runners, which says how many are busy and waiting; by default what its runner reports), and the rest wait, oldest first.\n\n" +
			"A turn a turn token sends, and a result an on delivers, runs under a time limit, since nobody may be watching it: timeout_minutes when the body names it, else 180 minutes. Its time counts from its start. Past it the turn is stopped and ends failed with reason timeout, its error says it ran past its time limit, and its asker hears so as from any turn that ended. A turn an API key sends (the cockpit, the command line) has no limit unless it names timeout_minutes.\n\n" +
			"A session whose turn runs, or has turns waiting, is never refused: the new turn queues and runs once the workspace lane lets it. " +
			"ahead says how many jobs are ahead of this turn in that lane. A turn counts until its job ends on control, including after its process exits, and another session's turn counts when it is ahead. A command another session runs does not count for a turn, but in scratch: the turn runs beside it. An archive's removal the lane is waiting on counts too, running or queued. A delegated turn a runner has taken is in ahead even though its turn has not started. One still queued in the scheduler is in a person's turn's ahead only when it was queued before that turn and either a workspace action the lane is waiting on is queued between them, or its session has a queued person turn after it, which keeps its queue position against person turns queued later. Otherwise a person's turn goes ahead of it, so it is not in ahead. Zero ahead does not promise a start: a runner must also be free to take it, and delegated work also waits for a place.\n\n" +
			"A session made by POST /api/v0/sessions can take its next turn whatever its turns ran (a shell turn alone too), unless it is closed: AgentBus builds each turn's context from its own record, by own replay or with the earlier turns as text before the prompt, never only from a vendor's resume id. The session's resumable says so. Its next turn can still end failed, with the reason: for one, when own replay waits for a model call of an earlier turn whose request or reply is not stored yet. " +
			"A session first seen from a terminal (no POST /api/v0/sessions made it) continues only by the vendor's resume, once a run gave it a resume id, and not by a Claude Code or OpenCode turn in the box, which cannot add to the vendor's session. Otherwise its turn is still queued, and ends failed with the reason (this session cannot be continued from here), so the record says what was tried. A delivered result (an on) into such a session ends the same way.\n\n" +
			"A session a turn token opened reports to the opening turn's session, whoever starts the turn: by default once, when the session has nothing of its own in flight, with its latest turn's reply (POST /api/v0/sessions, report); the opener's own later turns here add no second delivery. " +
			"Whoever asks hears: a turn token's turn into a session its own session did not open also reports to the asking session, as report done would, once per asking session however many turns it sends there; once removed, that on is not made again (an on the asker registered itself, reporting every, stands in for it while live). To have the reply delivered to another session too, register an on over its session first (POST /api/v0/ons, event turn.completed, filter.session). The delivery field was removed in 0.6.8: a body that sends it is 410.\n\n" +
			"Send command in place of agent and prompt to run a command: a turn with no model, which names no agent. (Its harness is shell, there on every install; no agent can be saved on it or called shell, and a turn that names agent shell with a prompt is the same command.) It runs the line, and nothing else, as one shell command line (/bin/sh -c), from 1 byte to 16 KiB, in the session's workspace, with the runner's environment and home and no AgentBus variables, so no turn token. In a workspace it runs in the folder as it is, and in a session with no folder in its scratch: there it is in the box unless the turn that asked runs with none, and a line an API key sends runs with no box, when that key allows the action box on Box::none, and in the box when it does not. A command acts with its caller's key, the asking turn's agent's or the API key, and has none of its own, so it can do nothing its caller could not. When it exits, whatever it left running is ended too. The turn's output is the end of what it wrote (16 KiB) and the turn's exit_code how it ended; a non-zero exit ends it failed with reason exit. " +
			"It gets no earlier turn (its turn.started says continuity none), and the session's agent stays the one its model turns ran on. It is still one of the session's turns: the session's next model turn is shown the line, its exit code and the end of its output (at most 4 KiB, with a note naming GET /api/v0/turns/{id} when that was cut), whatever its continuity: in its replayed history, or as text before its prompt when it is the agent's first turn or would resume a vendor conversation that lacks the line. Its time limit is 30 minutes unless timeout_minutes says otherwise.\n\n" +
			"Two callers may send one. An API key, in any session: the person's own line (a \"!\" in a chat), queued in its workspace's lane like any turn: the workspace's next turn waits for it, and the session's is shown it; no command rule decides it, since the person typed it. " +
			"An agent's turn token, with no session, folder, folder_ref or on (400), as the tool run_command sends it: no workspace is made. It runs in a new session where the asking turn works, its folder or its scratch, on the same files. It takes its place in that workspace's lane as any turn does: it starts once the asking turn has ended, on the files as they are then, and never beside another command there. A later turn of that workspace, the asking session's too, does not wait for it and may edit the files under it; in scratch it waits. An archive's removal waits for it. Its result, delivered by an on, is the command, how it ended, its exit code and the end of its output. It never gets more than its asking turn may do (403, saying why). Its key decides it by runCommand; no rule reads the line. " +
			"No other token may send one.",
		body: TurnRequest{},
		// ask_agent is a tool package whose one call is this route
		// (packages/dist/tools/ask_agent.yaml), so the route ships no tool of
		// its own. "A turn is a turn." It stays wrappable, so a person
		// may still build a custom tool (or app step) on it. Its delivery field
		// was removed in 0.6.8 (410): no shortcuts in the API.
		wrappable: true,
		replies: []reply{ok(202, Started{}, "The turn: working, or submitted and waiting behind jobs in its workspace's lane (ahead says how many), or, for delegated work, for a place."), turnRefused,
			fail(403, "A turn token's request is refused: error says why, such as a cap on asked work. Or a key the turn needs has ended: the agent's own, one above it, or the asking turn's; error names that key to a caller that may read it (getKey). Or the agent was removed."),
			fail(404, "This service keeps no queue, or the session sent has no events."),
			fail(409, "A folder name names two or more folders, or with folder_ref or scratch own a machine name names two or more machines: error names each, and nothing is made. Or a scratch of its own (scratch own, or a turn's ask that names no place) from a turn no runner has taken, whose machine is not known, or scratch asker from a turn that works in a folder. Or the session sent is closed, it already has turns and an agent's turn token sent a command, its machine was removed, or the idempotency key names another turn; or the turn names another agent than the session's. A session whose turn is working is not refused: the new turn waits in the workspace lane (submitted)."),
			fail(http.StatusGone, "The session worked in a copy, or the agent was saved in Copy mode and the turn is on a folder: Copy is retired (0.7.7), and nothing is made. Or the body sent delivery, removed in 0.6.8: register an on over the session (POST /api/v0/ons) instead."),
			fail(http.StatusTooManyRequests, "Too many turns are waiting; wait for some to end."), turnFailed, stopping},
		serve: plain((*API).run)},
	{method: "GET", path: "/api/v0/turns", op: "listTurns", level: policy.Read, in: inQuery, res: policy.Session,
		tag:     "Turns",
		summary: "List turns",
		doc: "The turns, newest first, and the seq they were computed at.\n\n" +
			"The first page starts with the turns still queued, then the turns that started, newest first. " +
			"A turn that ended before it started, such as one stopped while queued, is listed among them where it was asked for, on one page only. " +
			"Page older turns with before set to the next_before of the page before. Stream from the list's store and seq to follow new events.",
		query: []param{
			{name: "session", doc: "Only this session's turns. Sent twice, empty or not a session id, it is refused (400), whoever asks."},
			{name: "before", doc: "Only turns whose started_seq is below it: the next_before of the previous page.", integer: true, min: 1},
			{name: "limit", doc: "Turns per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit}},
		replies:   []reply{ok(200, TurnList{}, "A page of turns."), badRequest, storeFailed},
		at:        atSessionQuery,
		wrappable: true,
		serve:     plain((*API).turns)},
	{method: "GET", path: "/api/v0/turns/{id}", op: "getTurn", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Get a turn",
		doc: "One turn, from the moment it is asked for: its state, its agent, prompt and reply, its cost, and why its model calls failed (failed_calls). A review is a normal turn, asked with ask_agent: what it found is its reply.\n\n" +
			"A turn's state is A2A's task state (0.6.14 renamed them): submitted (asked for, no runner has started it; was queued), working (its agent runs; was running), completed (was finished), failed, or canceled (someone stopped it; was stopped). AgentBus sets every one itself, from its queue and the record; no agent sets a state, and an agent with a question asks it in its reply. A record from a 0.6.14 development build may hold an agent's input-required mark: it is not read, and the turn reads its job's state (completed once it ended well). A session has no state of its own: it shows its latest turn's.\n\n" +
			"A turn can answer more than once (Claude Code resumes after its own background command ends): replies holds every answer, oldest first, with its text and time, and reply is the text of the last. " +
			"To wait for a turn to end, send wait=25 and call again while its state is submitted or working, with no sleep between: each call answers as soon as the turn ends, or after that many seconds with the turn as it stands. " +
			"A turn that has ended answers at once. " +
			"A turn just sent is submitted, and is waited for like any other. A message offered to a working turn as a note (state pending when it was sent) is no turn, so it is 404 at once, with or without wait: GET /api/v0/sessions/{id}/messages/{message} says where it is. " +
			"A turn stopped before it started, or whose runner was lost, can take some seconds more to end a wait. One key may have 64 waits open at once (a turn's own token counts as a key), and the service 512: past either, a read that would wait is 429, and its error says which limit it was. A wait that runs out can answer a second late, and a service that stops answers its waits early. The caller is checked again before the answer. Or stream from the turn's store and seq.\n\n" +
			"Once its agent exits, resources holds what the turn's own processes used, beside its cost and times: CPU time in user and kernel mode (cpu_user_ms, cpu_system_ms) and the peak memory of its largest single process (peak_memory_bytes), as its runner's OS reported them for the agent's process and the processes under it that ended and were waited for. Commands run with run_command are not in it, nor is a process still running when the agent exited. Its run.ended carries the same numbers. A turn whose runner was lost has no resources: unknown, never zero. AgentBus only records these numbers; no limit, scheduling or placement reads them.",
		query: []param{{name: "session", doc: turnSessionDoc},
			{name: "wait", doc: "Seconds to wait for the turn to end, at most 25; more is refused (400). 0 or absent answers at once.", integer: true, max: MaxTurnWait}},
		replies: []reply{ok(200, OneTurn{}, "The turn."), badRequest, fail(404, "No such turn."),
			fail(http.StatusTooManyRequests, "Too many reads are waiting for a turn to end: 64 with this key, or 512 on this service. error says which. Read the turn without wait, or retry once one has answered."), storeFailed},
		at:        atTurn,
		wrappable: true,
		serve:     (*API).getTurn},
	{method: "POST", path: "/api/v0/turns/{id}/stop", op: "stopTurn", level: policy.Write, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Stop a turn",
		doc: "Stop a queued or running turn. A queued turn never starts. A running turn's agent and every process it started end, as when the service stops. " +
			"A stop ends this turn's own work only: what it asked for keeps running and reports back to its session, and keys and codes it made keep working until a key above them is revoked.\n\n" +
			"Its runner hears the stop within 2 seconds, sends SIGTERM to the turn's whole process tree, then SIGKILL after 5 seconds to what still runs. " +
			"The reply comes at once; the turn reads canceled once the tree has ended. " +
			"From the stop on, nothing the turn sends out through AgentBus leaves: a call of an integration in any form, its git included, and a model call control relays are refused, also in the middle of a call. What had left before may have been done. A model call on the tool's own login goes from the runner, and ends with the agent. " +
			"The session's next turn continues after it, and the model is told that the person stopped it. " +
			"A second stop while it is stopping gets 202 again and sends nothing more. " +
			"A stop of a turn that failed because its model's vendor could not be reached stops the retry that goes on with it, and the reply names that retry; 409 when none is left. A stop sent after such a turn's agent exited, while its runner still reports, gets 202 and no retry follows; the turn still reads failed. " +
			"The turn id of a message offered as a note (steer offered, state pending) withdraws the message: it is never given and never runs, as DELETE /api/v0/sessions/{id}/messages/{message} does; 409 while the working turn is giving it to its model. No body is read.",
		replies: []reply{ok(202, Stopping{}, "The turn is stopping."),
			fail(404, "This service keeps no queue, or no turn has this id."),
			fail(409, "The turn has ended, or it is not a turn of this service."),
			storeFailed},
		at:    atJob,
		serve: (*API).stopTurn},
	{method: "POST", path: "/api/v0/ons", op: "registerOn", level: policy.Write, in: inBody, res: policy.Session,
		tag:     "Reactions",
		summary: "Register an on",
		doc: "Register a standing instruction over an event kind on the record: turn.completed in the session filter.session names, from now on, has its reply delivered to a session as that session's next turn. Or over the clock: a timer (below). " +
			"For example, a coordinator watches a builder's session and hears when the builder's work is done.\n\n" +
			"report says when. done, the default: a turn of the watched session that ends while that session still has something of its own in flight (a turn queued or running, a result delivered into it and not yet read, an ask, review or command it started that has not come back) is held, not delivered; once nothing is in flight, the latest such turn's reply is delivered, once, however it ended, failed and stopped too. " +
			"every: each turn of the watched session that ends after it is registered is delivered, however it ended. " +
			"A message offered to a working turn as a note (steer offered) ends no turn when that turn is given it, or when it is withdrawn: only a message that runs as a turn of its own is a turn here, and an on over its turn id fires only then. " +
			"Either way it stays until DELETE /api/v0/ons/{id} removes it. " +
			"A turn token may watch any session its key lets it, its own too, and the replies go to its own session when it leaves session out. Each reply starts a turn where it goes, so a turn that works in no folder names only a session of its own scratch or of a workspace its session made. " +
			"An API key may watch any session and names the session to deliver to. " +
			"Registering an on costs nothing. Each turn it delivers is a turn the registering turn asked for, in its request tree. It stays at the registering turn's level (level 1 for the person's own turn), since depth counts asking, not hearing back. One delivery is free: the person's own turn hearing back in the session it started. A delivery that cannot be made is recorded: delivery.refused in the session it was for says why. " +
			"An on may not deliver in a circle: the session it delivers to may not be the one it watches, nor one whose replies already reach the watched session through other ons (409). " +
			"A second on with the same event, filter, session and report returns the first, so a reply is delivered once, and an idempotency_key sent with it is bound to that first on; one with another report is 409. " +
			"The same key with the same fields always returns the on it names, removed or not, so a retry never makes a second; with other fields it is 409. A session a turn opens already has one, delivering to that turn's session (POST /api/v0/sessions), so an on registered the same way returns it.\n\n" +
			"The on over one turn (a body with turn, a turn's id) was removed in 0.6.8 and answers 410.\n\n" +
			"A timer is the other on: send every, cron with timezone, or at, in place of event, with key and turn. Each time it is due, control starts turn, asked for with key, as POST /api/v0/turns sent with that key would: a new session each time, or the session turn names. " +
			"Such as {\"cron\":\"0 9 * * 1\",\"timezone\":\"Europe/Belgrade\",\"key\":\"key_...\",\"turn\":{\"agent\":\"Writer\",\"prompt\":\"...\"}} (Mondays at nine), or {\"at\":\"2027-01-04T10:19:00Z\",\"key\":\"key_...\",\"turn\":{\"session\":\"s_...\",\"prompt\":\"...\"}} (once, at that time). filter, report and session do not go with it, and a field of turn it does not take is refused by name. " +
			"The turn is checked against key now, and again each time it is due. A timer a turn registers starts only what that turn could: in a session it may send to, and on a folder only from a turn that works in one. No result comes back to that turn. " +
			"Each turn's origin is on, with the timer (on) and the due time (due), and it may run 180 minutes unless turn says otherwise. " +
			"On a day the clock goes forward, a time it skips is due once, at the next minute there is; on a day it goes back, a time it shows twice is due once, the first time, so in that hour a cron that is due every few minutes rests once: every does not. " +
			"A due time of a repeating timer (every or cron) is skipped, never made up for, when control was away for a minute or more after it (missed), when the turn started before has not ended (overlap), or when the turn may not be asked for, such as its agent was removed (refused). The record says on.skipped, once for the same cause in a row but for missed, the timer shows its last one (skipped), and it goes on. " +
			"A one-time timer (at) takes an RFC 3339 time with its offset and no timezone; a time that has passed is refused when it is made. At that time, or when AgentBus is back if it was away, it starts its turn once and is over (on.removed with reason fired); if refused, on.skipped says why and it is over. " +
			"A repeating timer stays until it is removed, or until its key, or a key above it, is revoked; a one-time timer ends with its key or on removal before it is due too.",
		body: OnRequest{},
		replies: []reply{ok(201, OnView{}, "The on, new or the one already registered."), turnRefused,
			fail(403, "A turn token named a session it may not read, or the timer's key, or the turn that registers it, may not start that turn."),
			fail(404, "This service keeps no queue, or a session named does not exist."),
			fail(409, "The on would deliver in a circle, an on with the same event, filter and session reports otherwise, or the idempotency_key was already used for an on with other fields (the message says which)."),
			fail(http.StatusGone, "The body named one turn (turn), a form removed in 0.6.8: watch the turn's session instead.")},
		serve: plain((*API).registerOn)},
	costsRoute,
	{method: "GET", path: "/api/v0/ons", op: "listOns", level: policy.Read, in: inItems, res: policy.Session,
		tag:     "Reactions",
		summary: "List ons",
		doc: "The ons still waiting to react, oldest first: each one's id, its event, what it watches (filter.session for an on over a session; turn for an on over one turn or command, which control registers for a command, or was made before 0.6.8), the session it delivers to, and the turn that registered it. An on over one turn is gone once it has fired; any on is gone once removed. A timer (event timer) is listed with its schedule, its key, the turn it starts (starts), when it is next due (due) and the last due time it skipped (skipped); a one-time timer (at) is gone once it has fired, and any timer is gone once its key is revoked.\n\n" +
			"An on is listed to a caller whose key may read the ons of the session it delivers to and of the one it watches, for an API key and a turn token alike; a timer whose turns open new sessions, to one whose key may list ons with no session named. One that starts an automation is listed to a caller that may also read that automation, and the agent or the automation whose turns it watches. " +
			"With session, only the ons that deliver to that session. No body is read.",
		query:   []param{{name: "session", doc: "Only the ons that deliver to this session. Sent twice, empty or not a session id, it is refused (400)."}},
		replies: []reply{ok(200, OnList{}, "The ons."), badRequest, storeFailed},
		serve:   plain((*API).listOns)},
	{method: "DELETE", path: "/api/v0/ons/{id}", op: "removeOn", level: policy.Delete, in: inBody, res: policy.Session,
		idDoc:   "An on's id (on_...), as POST /api/v0/ons named it.",
		tag:     "Reactions",
		summary: "Remove an on",
		doc:     "Remove an on, a timer too: it stops reacting. Removing one already removed, or one that has fired, is accepted. The caller's key decides, on the session it delivers to and the one it watches, for an API key and a turn token alike. It must also be, or be above, a key the on belongs to. One that starts an automation your key may not read is 404. No body is read.",
		replies: []reply{{status: 204, doc: "Removed.", empty: true}, turnRefused,
			fail(403, "The caller's key does not let it remove an on of that session, or the on belongs to no key of the caller's or below it: error says which."),
			fail(404, "This service keeps no queue, or no on has this id.")},
		serve: (*API).removeOn},
	{method: "GET", path: "/api/v0/turns/{id}/calls", op: "turnCalls", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "List a turn's model calls",
		doc: "A page of the turn's model calls, oldest first. Each call has its exchange (GET /api/v0/turns/{id}/calls/{exchange} shows what it sent), model, status, usage, cost and latency.\n\n" +
			"This one read says why calls failed and what changed between them. A failed call has error, in the vendor's words, with the vendor's error_type and request_id when it gave them. " +
			"changed says how a call's model or tools differ from the main call before it, so a harness that went on another way after an error shows it on its next call. " +
			"replay_changed counts what AgentBus left out of the request itself. The harness never says why it changed its model.\n\n" +
			"Page older calls with before set to the next_before of the page before.",
		query: []param{
			{name: "session", doc: turnSessionDoc},
			{name: "before", doc: "Only calls before this position: the next_before of the previous page.", integer: true, min: 1},
			{name: "limit", doc: "Calls per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit}},
		replies:   []reply{ok(200, TurnCallsPage{}, "A page of the turn's model calls."), badRequest, fail(404, "No such turn."), storeFailed},
		at:        atTurn,
		wrappable: true,
		serve:     (*API).turnCalls},
	{method: "GET", path: "/api/v0/turns/{id}/tools", op: "turnTools", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "List a turn's tool calls",
		doc: "A page of the turn's tool calls, oldest first. Each tool call has its name, its input when small, whether it errored, the forbid rule that refused it, and the shell commands it ran.\n\n" +
			"Page older tool calls with before set to the next_before of the page before.",
		query: []param{
			{name: "session", doc: turnSessionDoc},
			{name: "before", doc: "Only tool calls before this position: the next_before of the previous page.", integer: true, min: 1},
			{name: "limit", doc: "Tool calls per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit}},
		replies:   []reply{ok(200, TurnToolsPage{}, "A page of the turn's tool calls."), badRequest, fail(404, "No such turn."), storeFailed},
		at:        atTurn,
		wrappable: true,
		serve:     (*API).turnTools},
	{method: "GET", path: "/api/v0/turns/{id}/processes", op: "turnProcesses", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "List a turn's processes",
		doc: "The processes running now that the turn started: its agent and every process it started, detached ones too. Each has its pid, command line, start time and how long it has run.\n\n" +
			"Control never reads a machine: the runner of the machine that ran the turn answers, from what its process sweep reads. Every process a turn starts carries the turn's id in its environment, and the turn's end stops every process that still carries it; the runner sweeps again every minute. When the turn starts AgentBus itself (a scratch agentbus up), the turns and commands that AgentBus runs carry the turn's id as AGENTBUS_WITHIN, and they are the turn's processes too. A process is listed only while it runs and still carries that id, so a pid another process took since is never listed. A process that cleared its own environment is not found. A command handed to run_command is a turn of its own and carries that turn's id, so it is not listed.\n\n" +
			"A turn still running lists what runs now. For a turn that has ended (ended true), every process listed outlived it: the sweep stops it within a minute, and one still listed after that is one the sweep could not stop. A process that ended, or that was stopped, is not listed: nothing is kept of it. A turn no runner has taken, or that this service did not run, lists none.\n\n" +
			"The reply waits up to 15 seconds for that machine. The answer is kept nowhere: each request asks the machine again.",
		query: []param{{name: "session", doc: turnSessionDoc}},
		replies: []reply{ok(200, TurnProcesses{}, "The processes the turn started that run now."), badRequest,
			fail(403, "The caller's key may not read this turn's session. Or the asking turn's agent's key, or one above it, has ended: error names that key to a caller that may read it (getKey)."),
			fail(404, "No such turn."),
			fail(409, "The machine's runner could not list its processes, or it runs a build of AgentBus before this route; error says why."),
			tooMany, fail(503, "The machine that ran the turn is offline: its runner has not been seen for a minute."),
			fail(504, "The machine that ran the turn did not answer within 15 seconds."), storeFailed},
		at:    atTurn,
		serve: (*API).turnProcesses},
	{method: "GET", path: "/api/v0/turns/{id}/record", op: "turnRecord", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Read a turn's record",
		doc: "One turn's two halves in a single read, from the one event log: its machine half and its agent half, joined by the turn id.\n\n" +
			"The machine half leads, commands is each shell command the turn ran, as its tool calls reported it (a refused call is left out: it never ran), oldest first, with its output (the start inline up to a cap, the whole output on the tool call's tool.completed in the turn's events); network is each host it was refused when closed off. Then the agent half: model_calls, the turn's model calls in summary with their cost, paging at GET /api/v0/turns/{id}/calls.\n\n" +
			"Each command's output is capped, so the read stays small; stream more from the store and seq. This reads the record, so it needs no runner and works after the turn's session is gone.",
		query:     []param{{name: "session", doc: turnSessionDoc}},
		replies:   []reply{ok(200, TurnRecord{}, "The turn's record."), badRequest, fail(404, "No such turn."), storeFailed},
		at:        atTurn,
		wrappable: true,
		serve:     (*API).turnRecord},
	{method: "GET", path: "/api/v0/turns/{id}/context", op: "turnContext", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Read a turn's context",
		doc: "How big the turn's context got, how much of it came from the prompt cache, and what its largest prompt was made of. Nothing is stored: the turn's model.responded events and that call's stored request pieces are read now.\n\n" +
			"context_tokens is the largest prompt the turn sent, the most one of its calls read: input + cache_read + cache_write, the vendor's own count. cache_read_tokens and fresh_tokens (input + cache_write) are summed over the turn's calls: how much was re-read from the cache against processed afresh, which drives the cost. made_of breaks that largest prompt into its parts from the request's own pieces (system, tools, messages), largest first; its note says what a vendor's request does not separate, such as a file read inside a tool result. made_of is null when no call carried usage or no request body is kept.\n\n" +
			"window puts that largest prompt against the model's window, with two marks: where the turn's harness compacts (compaction_pct), and AgentBus's own history budget the turn ran under (history_budget_pct), the share of the window own replay keeps the turn's history within. The budget is the one the turn recorded on its turn.started, so a later change of the setting never moves an earlier turn's mark. A turn that recorded none, from before 0.6.14 or one whose history own replay does not build, has no history_budget: never today's setting in its place.",
		query:     []param{{name: "session", doc: turnSessionDoc}},
		replies:   []reply{ok(200, TurnContext{}, "The turn's context."), badRequest, fail(404, "No such turn."), storeFailed},
		at:        atTurn,
		wrappable: true,
		serve:     (*API).turnContext},
	// B15: the review route is removed, and review_turn after it (12-28): a
	// review is ask_agent with a prompt that names what to review, so core
	// holds no review route, tool, kind, verdict or recipe. A review is a
	// normal turn.
	{method: "GET", path: "/api/v0/turns/{id}/calls/{call}", op: "callContext", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Read a model call",
		doc:     "Everything one model call of the turn sent, piece by piece, with sizes, and its reply.\n\n" + callContextDoc,
		query:   []param{{name: "full", doc: "false leaves out each piece's json, for sizes and labels only. true when absent."}},
		replies: []reply{ok(200, store.CallContext{}, "The call's request."), badRequest,
			fail(404, "The turn has no such call, or no request body is stored for it."), storeFailed},
		at:    atTurn,
		serve: callOfTurn((*API).callContext)},
	{method: "GET", path: "/api/v0/turns/{id}/calls/{call}/pieces/{n}", op: "callPiece", level: policy.Read, in: inTurn, res: policy.Session,
		idDoc:   turnIDDoc,
		tag:     "Turns",
		summary: "Read a call's piece",
		doc:     "One piece of a model call's request, or its reply, byte for byte.\n\n" + callPieceDoc,
		replies: []reply{{status: 200, doc: "The piece's bytes, exactly as stored.", raw: true},
			fail(404, "The turn has no such call, no request body is stored for it, it has no piece n, or no reply is kept."), storeFailed},
		at:    atTurn,
		serve: callOfTurn((*API).callPiece)},

	{method: "POST", path: "/api/v0/workspaces", op: "createWorkspace", level: policy.Write, in: inBody,
		tag:     "Workspaces",
		summary: "Create a workspace",
		doc: "Create a workspace: where turns run. Send folder (an absolute path, or ~/... on the folder's machine) or folder_ref, optionally machine, and mode direct (turns run in the folder as it is). The reply names the workspace; create a session in it (POST /api/v0/sessions), then run the session's turns.\n\n" +
			"A typed folder (folder) is checked on its machine first: the request answers 202 at once with the check, a folder.check machine action (GET /api/v0/machine-actions/{id} reads it, and its result names the workspace from the start), and the workspace it names is made once its machine's runner has registered the folder, keeping only its reference. The machine is the one named, or else the only machine online; 503 when that machine, or every machine, is offline, and 400 with no machine named while several are online, naming each (name and id) so the caller can pass machine. agentbus up and server answer alike: up's own runner is one machine among them. A folder_ref with no machine is on the one machine whose report lists it. " +
			"With idempotency_key a retry returns the same workspace (201) once made, the same check (202) while it runs, or its refusal (400), and makes nothing new.\n\n" +
			"Send folders_of instead of a folder to make a new workspace of another workspace's folder (your own turn's by default). With agent, the workspace takes that saved agent's mode; start_agent sends both. An agent saved in Copy mode, and a command, are refused with 410.",
		body: WorkspaceRequest{},
		replies: createReplies(ok(201, store.Workspace{}, "The workspace."), ok(202, MachineAction{}, "The check of the typed folder (kind folder.check), queued: the workspace is made once it registers it."),
			jobKeyEnded, fail(404, "This service keeps no queue, or no such machine."), tooMany,
			fail(503, "The service is stopping, or a typed folder's machine (the one named, or every machine) is offline: error says which. Send it again once the machine's runner runs.")),
		serve: plain((*API).createWorkspace)},
	{method: "GET", path: "/api/v0/workspaces", op: "listWorkspaces", level: policy.Read, in: inItems, res: policy.Session,
		tag:     "Workspaces",
		summary: "List workspaces",
		doc:     "Every workspace, newest first, each with its folder, machine and mode.",
		replies: []reply{ok(200, WorkspacesPage{}, "The workspaces."), storeFailed},
		serve:   plain((*API).listWorkspaces)},
	{method: "GET", path: "/api/v0/workspaces/{id}", op: "getWorkspace", level: policy.Read, in: inWorkspace, res: policy.Session,
		tag:     "Workspaces",
		summary: "Get a workspace",
		idDoc:   "A workspace id (ws_ and 16 hex digits), as POST /api/v0/workspaces named it. Another shape gets 404.",
		doc: "One workspace: its folder, folder reference, machine, mode and when it was created. What was applied or discarded of one that was a copy, made before 0.7.7, is in its sessions' events. " +
			"A workspace POST /api/v0/workspaces named while its typed folder is checked is 404 until the check makes it, and the 404 says it is still being made and names that check, the folder.check machine action to wait on; if the check is refused, the 404 says why.",
		replies: []reply{ok(200, store.Workspace{}, "The workspace."), fail(404, "No such workspace. One still being made says so and names its folder check (GET /api/v0/machine-actions/{id}); one whose check was refused says why."), storeFailed},
		at:      atWorkspace,
		serve:   (*API).getWorkspace},
	{method: "POST", path: "/api/v0/sessions", op: "createSession", level: policy.Write, in: inBody, fresh: true, res: policy.Session,
		tag:     "Sessions",
		summary: "Create a session",
		doc: "Create a session on a folder, with no turn yet. To start work, POST /api/v0/turns alone is enough: it opens the session with its first turn, by the same rules as here.\n\nSend agent and the folder (folder_ref, or folder with idempotency_key), and optionally title. With agent and no folder, an API key's session works in a scratch of its own, and so does a turn's. scratch says which: own, a new empty scratch of the session's own, which a turn token's opens on the asking turn's machine (or on machine), recorded as the session is made, so only that machine runs its turns; asker, the asking turn's scratch. It goes with no workspace or folder (POST /api/v0/turns, scratch). AgentBus picks the workspace from the agent's mode: a direct agent gets the folder itself, and an agent saved in Copy mode, or a command, is refused with 410 (Copy is retired, 0.7.7). A direct agent works in the folder's direct workspace (the oldest, or one made the first time). The reply names the session and its workspace; run its turns with POST /api/v0/turns. " +
			"A typed folder is checked by its machine's runner first: the answer is 202 with the folder check, a folder.check machine action, until it is registered, and the same request sent again then makes the session.\n\n" +
			"Or name the workspace yourself (workspace, from POST /api/v0/workspaces). A workspace that answer named while its typed folder is still being checked (202) takes the session at once: its turns wait for the workspace, then run there, or end failed with the check's own reason. Once the check was refused, the session is refused with that reason (400). With agent too, an agent saved in Copy mode is refused there with 410, and nothing is recorded.\n\n" +
			"A session owns only its title and its archived view; its folder and mode are its workspace's. With idempotency_key a retry returns the same session and makes nothing new.\n\n" +
			"A session a turn token opens reports to that turn, whoever starts its turns (an ask, a follow-up POST /api/v0/turns, a result AgentBus delivers into it): a reply is delivered to the opening turn's session as its next turn. report chooses when. done, the default: once the session's work is done, the reply of its latest turn; a turn that ends while the session still has something of its own in flight (a turn queued or running, a result delivered into it and not yet read, an ask, review or command it started that has not come back) sends nothing, and a turn that fails or is stopped with nothing in flight is delivered too. every: each turn's reply as it ends. none: nothing; read the record or register an on yourself. An agent that wants to say something midway sends it itself. " +
			"It is an on over the session (GET /api/v0/ons lists it, by the opening turn), as POST /api/v0/ons would make it, and that turn may remove it with DELETE /api/v0/ons/{id}. A retry with idempotency_key makes no second one. A session an API key opens reports to no session.",
		body: SessionRequest{},
		// Its 409 says more than createReplies' does.
		replies: []reply{ok(201, CreateSessionResponse{}, "The session."), badRequest,
			fail(409, "idempotency_key already made this with other fields; send a new key. Or a scratch of its own (scratch own, or a turn's session that names no place) from a turn no runner has taken, whose machine is not known, or scratch asker from a turn that works in a folder."),
			storeFailed, ok(202, MachineAction{}, "A session made from a typed folder: its check (kind folder.check) is queued, and its machine's runner has not registered the folder yet. Send the same request again."), fail(404, "No such workspace (none made, and no folder check of this service makes it), or this service keeps no queue."),
			fail(403, "A turn token with no workspace to create a session in, or, for a turn that works in no folder, a workspace its session did not make, a folder, or a scratch own on a machine not its own. Or, from under a copy, a session in scratch for an agent with no box. Or the asking turn's agent's key, or one above it, has ended: error names that key to a caller that may read it (getKey)."), tooMany,
			fail(503, "A typed folder's machine (the one named, or every machine) is offline: error says which. Send it again once the machine's runner runs.")},
		// The handler checks the named workspace exists (404).
		serve: plain((*API).createSession)},
	{method: "GET", path: "/api/v0/sessions", op: "listSessions", level: policy.Read, in: inItems, res: policy.Session,
		tag:     "Sessions",
		summary: "List sessions",
		doc: "A page of sessions, newest activity first, and the seq they were computed at.\n\n" +
			"Page older sessions with before set to the next_before of the page before, and store and after set to the first page's store and seq: those pin the snapshot, so a session that gains activity meanwhile keeps its place and no page skips it. Stream from the list's store and seq to follow new events.\n\n" +
			"Each session's state is its latest turn's state (the turn asked for last), read when the page is read: a session stores no state of its own. One read of the queue serves the whole page, never one per row, and store and after do not pin it. Follow a turn's events, or read the list again, to see it change.\n\n" +
			"Each session's last is the time of its last activity, so a screen can show which sessions are old. AgentBus itself calls none old, and archives none by itself.",
		query: []param{
			{name: "before", doc: "The previous page's next_before: it names that page's last session, and this page is the sessions after it.", integer: true, min: 1},
			{name: "limit", doc: "Sessions per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit},
			{name: "store", doc: "The first page's store, to pin later pages to the same snapshot. With after."},
			{name: "after", doc: "The first page's seq, to pin later pages to the same snapshot. With store.", integer: true, min: 0},
			{name: "archived", doc: "archived=true also lists archived sessions (hidden by default). Any other value, or absent, leaves them out. A page may then hold fewer than limit, and next_before still steps to the next page."}},
		replies: []reply{ok(200, Snapshot{}, "A page of sessions."), badRequest, mismatch, storeFailed},
		serve:   plain((*API).sessions)},
	{method: "GET", path: "/api/v0/sessions/{id}", op: "getSession", level: policy.Read, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Get a session",
		doc: "One session, as GET /api/v0/sessions lists it, and whether it is archived. One with no folder has no workspace and no mode: runner names the runner that holds its scratch, once its first turn has started. " +
			"Its state is its latest turn's, read now, as on the list.",
		replies: []reply{ok(200, OneSession{}, "The session."), noSession, storeFailed},
		at:      atSession,
		serve:   (*API).getSession},
	{method: "GET", path: "/api/v0/sessions/{id}/messages/{message}", op: "getMessage", level: policy.Read, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Get a message",
		doc: "Where a message sent to this session is (the message POST /api/v0/turns named). state turn: it is, or was, a turn of its own, turn. " +
			"state delivered: a turn of the session was working when it came, on the same agent, and was given it as a note at its next model call; delivered_to names that turn, whose record holds the note as a context.added piece with this message's id. " +
			"No turn of the message's own ever runs or shows then. state pending: it was offered to the working turn as a note, which has not taken it yet; " +
			"if that turn ends first, the message runs as the session's next turn and its state becomes turn. " +
			"A message sent after an archive's removal in the workspace was asked for is pending too, but never given to the turn working before that: it runs after it, as a turn of its own. state withdrawn: it ended neither given nor run (DELETE on it, a stop of its turn id, or its session ended first). " +
			"An on watching the turn id POST /api/v0/turns answered for it fires only if the message runs as a turn: a delivered or withdrawn message ends no turn.",
		replies: []reply{ok(200, Message{}, "The message."), badRequest, fail(404, "No such message in this session.")},
		at:      atSession,
		serve:   (*API).getMessage},
	{method: "DELETE", path: "/api/v0/sessions/{id}/messages/{message}", op: "withdrawMessage", level: policy.Delete, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Withdraw a pending message",
		doc: "Withdraw a message whose state is pending: it is never given to the working turn and never runs. Its state becomes withdrawn, and no turn of it shows. " +
			"A stop of its turn id (POST /api/v0/turns/{id}/stop) does the same. " +
			"409 when it is not pending (delivered, withdrawn, or a turn of its own: stop that turn), and when the working turn is giving it to its model at that moment: read it again, it becomes delivered or runs as a turn. No body is read.",
		replies: []reply{ok(200, Message{}, "Withdrawn."), badRequest, fail(404, "No such message in this session."), fail(409, "Not pending, or being given to the working turn.")},
		at:      atSession,
		serve:   (*API).withdrawMessage},
	{method: "PATCH", path: "/api/v0/sessions/{id}", op: "updateSession", level: policy.Write, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Rename or archive a session",
		doc: "Give a session a name, or archive it. Send title, archived, closed, or a mix.\n\n" +
			"title stores a session.renamed with the new name and the old one. GET /api/v0/sessions then names the session by its latest rename; without one, by its first message. " +
			"Earlier names stay in the record, as the session's events. A rename does not change the session's last activity.\n\n" +
			"archived true archives the session: it leaves the default list (archived=true shows it), and its own home is removed from every machine that holds it. The person's folder is never touched. What happened in the session stays in the record, and so do its history and its name. The scratch of a session with no folder goes too, once no open session works in it.\n\n" +
			"The sessions below it are archived with it: those it opened by asking for work whose result comes back, and those they opened, at any depth. A command handed over with run_command is one. A session a turn opened with report none is below none, and neither is one a step of an automation's run opened: archive each by itself. The same rules hold for each. All the session.archived events are one write, and the event of a session below names, in archived_with, the session it went with. " +
			"A scratch that only they share goes; one that an open session outside them uses stays. A key that may archive the session named needs no more for those below. Archiving an archived session still archives an open one below it. " +
			"A session that a turn already sent opens later is not archived: it stays open, with the scratch it works in.\n\n" +
			"A result never brings an archived session back. When work it asked for ends later, the result stays in the record, a delivery.refused says why, and no turn starts.\n\n" +
			"The answer comes at once. Turns already sent run first; then each machine removes what it holds, or does so when it is back, and records files.removed with what went, the bytes, the reason (removed.reason) and the session.archived that decided it (removed.event). It works on any session the service knows -- through the record or, while its first turn is still queued, through the queue -- and is never refused for a running or queued turn.\n\n" +
			"Only an API key archives a session: a turn token of any mode gets 403, and nothing of its request is done. " +
			"AgentBus archives no session by itself.\n\n" +
			"archived false brings the session back, for a turn token too, and so does a turn sent to it. It brings back that session only, not those archived with it. Its old home does not come back: its next turn makes a new one, runs in an empty scratch when the session has no folder, and continues from AgentBus's record, or with the earlier turns as text for a harness whose own history was in the home.\n\n" +
			"closed is retired: close is gone. closed true archives the session, as archived true does; closed false is refused. Send archived instead.",
		body: SessionUpdate{},
		replies: []reply{ok(200, Renamed{}, "Done."), badRequest,
			fail(403, "A turn token's request is refused: error says why."), noSession, storeFailed},
		at:    atSession,
		serve: (*API).updateSession},
	{method: "GET", path: "/api/v0/sessions/{id}/events", op: "sessionEvents", level: policy.Read, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Read a session's events",
		doc: "One session's stored events, oldest first, a page at a time. With turn, only that turn's events. " +
			"With kind and no turn, only the session's events of those kinds, such as a session's turn.started events.\n\n" +
			"Without turn or kind, the page also holds each events.dropped that names the session. An event of an on or an automation is of no session: GET /api/v0/events sends it. " + byDoc,
		query: []param{qStore, qAfter,
			{name: "turn", doc: "Only this turn's events."},
			{name: "kind", doc: "Only events of these kinds, comma separated, such as turn.started,turn.completed. Ignored with turn."},
			{name: "limit", doc: "Events per page. 1000 when absent.", integer: true, min: 1, max: maxLimit}},
		replies: []reply{ok(200, Page{}, "A page."), badRequest, mismatch, storeFailed},
		at:      atSession,
		serve:   (*API).sessionEvents},
	{method: "GET", path: "/api/v0/sessions/{id}/search", op: "searchSession", level: policy.Read, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Search a session",
		doc:     "Search one session's stored history for a piece of text, newest first.\n\n" + searchDoc,
		query: []param{
			{name: "q", required: true, doc: "The text to find: 1 to 256 bytes of UTF-8, no NUL byte. Case is ignored."},
			{name: "before", doc: "The next_before of the previous page. Absent: start from the newest."},
			{name: "limit", doc: "Hits per page. 20 when absent.", integer: true, min: 1, max: maxSearchLimit}},
		replies:   []reply{ok(200, store.SearchResult{}, "A page of hits."), badRequest, noSession, storeFailed},
		at:        atSession,
		wrappable: true,
		serve:     (*API).search},
	{method: "GET", path: "/api/v0/sessions/{id}/context", op: "sessionContext", level: policy.Read, in: inPath, res: policy.Session,
		tag:     "Sessions",
		summary: "Read a session's context",
		doc: "A session's context: its token totals and a page of its turns, newest first, so the context's growth across the session is visible. Nothing is stored: the session's model.responded events are read now.\n\n" +
			"peak_context_tokens is the largest context any of the session's turns carried. cache_read_tokens and fresh_tokens (input + cache_write) are the session's calls summed. growth is a page of the turns, each with how big its context got (context_tokens) and its own cache split; later turns carry the earlier ones, so the context grows. Page older turns with before set to the previous page's next_before. For one turn's parts, see GET /api/v0/turns/{id}/context.",
		query: []param{
			{name: "before", doc: "Only turns before this position: the next_before of the previous page.", integer: true, min: 1},
			{name: "limit", doc: "Turns per page. 100 when absent.", integer: true, min: 1, max: maxTurnLimit}},
		replies:   []reply{ok(200, SessionContext{}, "The session's context."), badRequest, noSession, storeFailed},
		at:        atSession,
		wrappable: true,
		serve:     (*API).sessionContext},

	{method: "GET", path: "/api/v0/agents", op: "listAgents", level: policy.Read, in: inNone, res: policy.Agent,
		tag:     "Agents",
		summary: "List agents",
		doc: "The saved agents, in the order they were made. A turn names one in agent, by its id or its name. " +
			"ready says whether all that the package an agent was made from needs is met, and why names the first need that is not, with how to meet it. No turn is refused or held for it: one on a machine without its program ends failed, and says how to install it.\n\n" +
			"A new data folder starts with none, under agentbus up as under agentbus server: add one from a package (GET /api/v0/packages?kind=agent lists them, claude and codex among them), or save one of your own on a harness GET /api/v0/harnesses reports. A harness's name alone is no agent. " +
			"A data folder that already had agents keeps them.",
		replies:   []reply{ok(200, AgentList{}, "The agents."), badRequest},
		wrappable: true,
		serve:     plain((*API).listSaved)},
	{method: "POST", path: "/api/v0/agents", op: "createAgent", level: policy.Permissions, in: inNone, res: policy.Agent,
		tag:     "Agents",
		summary: "Save an agent",
		doc: "Save a new agent: a name, a harness, how it reaches its model, the model, its mode and, in description, its role. It gets a new id.\n\n" +
			"It gets a key of its own too, made with it in one write: key_id names it. The key is made by the caller's: the API key that asks (through a cockpit sign-in of it too), or, for a turn, the key of that turn's agent. So it ends when that key does, and may do no more than it. policy takes away from it, as POST /api/v0/keys takes one, and is held to the same rule. PATCH /api/v0/keys/{key_id} changes it later. No request names or attaches a key for an agent.\n\n" +
			"mode is required: direct. It says where the agent's edits land when it works on a folder, in the folder as it is, and nothing else of what it may do; there is no default. " +
			"A body without mode, or with another word, is refused with 400 and the error mode must be direct, and nothing is saved.\n\n" +
			"box: none asks to run the agent's turns with no box. Absent, they run in the box, wherever they work. The ask is granted by the agent's key: it must allow the action box on Box::none. The root key does, and so does every key that nobody narrowed. A line forbid permissions takes it away too, unless it has except: [box]. " +
			"The key is read as each turn starts. When it says no, the turn ends failed and its error names the line: it never runs in the box instead. Whoever asks makes no difference: a turn in the box that starts an agent of box none starts it with no box. What decides whether it may start it is startTurn on that agent, by the asking turn's own key. box: asker asks for the box of whoever asks the agent: in the box when that is a turn in it, else as none.\n\n" +
			"access subscription uses the tool's own login on the machine that runs the turn (GET /api/v0/runners shows each login). access openrouter needs a model in OpenRouter's naming. Control's relay adds the OpenRouter key, the secret model/openrouter (PUT /api/v0/secrets/model/openrouter), to the agent's model calls. " +
			"key_env names the variable the agent's CLI reads its key from: it holds only a placeholder, never the key, and control reads no key from its own environment. " +
			"The key itself is never sent to a runner or an agent, and never shown or logged. " +
			"access api uses the vendor's own API key, the secret model/<name> (PUT /api/v0/secrets/model/<name>: anthropic for claude, openai for codex, gemini for agy); control's relay adds it to the agent's calls, which carry only a placeholder, and a turn while none is set is refused with the secret to set. " +
			"access xai (a provider) needs a model in xAI's naming, such as grok-4.7; control's relay adds the xAI API key, the secret model/xai (PUT /api/v0/secrets/model/xai), to the agent's calls, which carry only a placeholder, and a turn while none is set is refused. " +
			"opencode runs on access openrouter or xai." + plannedRefused() + "\n\n" +
			"Made from a package: send from {package} and with (its inputs), and any of the fields above over the package's. " +
			"Its key gets the lines the package lists under needs.policy (GET /api/v0/packages shows them), held to the same rule: a key above that does not cover one refuses the create with 403 and names the line. policy in the body takes their place, whole; the two are never joined. A package that lists none leaves the agent every line of its maker. " +
			"The agent records once what it was made from: the reply and every later read carry from {package, version}, read-only, and the create's settings.changed event carries the same under package {package, version}. " +
			"Nothing compares it with a newer package, or updates the agent or its key from it; a newer package is a new agent to make.",
		body:    NewAgent{},
		replies: []reply{ok(201, SavedAgent{}, "Saved."), badRequest, fail(403, "The caller's policy refuses createAgent, or a key above does not cover a line of policy, or of the package's needs.policy: rule names it. Or the caller is a turn whose agent's key has ended: error names that key to a caller that may read it (getKey)."), fail(404, "This service keeps no saved agents."), fail(409, "Too many agents."), storeFailed},
		serve:   plain((*API).createSaved)},
	{method: "GET", path: "/api/v0/agents/{id}", op: "getAgent", level: policy.Read, in: inNone, res: policy.Agent,
		idDoc:   "A saved agent's id. Another shape gets 404.",
		tag:     "Agents",
		summary: "Get an agent",
		doc:     "One saved agent.",
		replies: []reply{ok(200, SavedAgent{}, "The agent."), badRequest, fail(404, "No such agent.")},
		serve:   (*API).getSaved},
	{method: "PUT", path: "/api/v0/agents/{id}", op: "updateAgent", level: policy.Permissions, in: inNone, res: policy.Agent,
		idDoc:   "A saved agent's id. Another shape gets 404.",
		tag:     "Agents",
		summary: "Edit an agent",
		doc: "Replace a saved agent's fields; its id stays. The same rules as saving one, but mode and box may be left out: then the agent keeps its own. Its mode is never changed: another than its own is refused with 400. box \"\" puts it back in the box. An agent whose key is neither the caller's own nor below it is refused with 403. " +
			"Every session of the agent runs its next turn on the agent as edited. The record keeps what each past turn ran on.",
		body:    AgentRequest{},
		replies: []reply{ok(200, SavedAgent{}, "Saved."), badRequest, fail(404, "No such agent."), storeFailed},
		serve:   (*API).updateSaved},
	{method: "DELETE", path: "/api/v0/agents/{id}", op: "removeAgent", level: policy.Permissions, in: inNone, res: policy.Agent,
		idDoc:   "A saved agent's id. Another shape gets 404.",
		tag:     "Agents",
		summary: "Remove an agent",
		doc: "Remove a saved agent and end its key, with every key made below it, in one write. One whose key is neither the caller's own nor below it is refused with 403. Its sessions stay in the record, and take no more turns: a turn that waits is cancelled when a runner would take it, and one that runs may finish, and sends nothing more through AgentBus. An agent it made stays in the list, and takes no more turns either. " +
			"An agent with a home of its own (home agent) has it removed from every machine it ran on, with the login it holds there, once its running turns end; a machine that is off does it when it is back. Its build cache goes from each machine the same way, whatever its home. Each records files.removed with removed.agent. " +
			"A turn that names it afterwards is refused with 403, \"was removed; pick another\", and one in a session of it says to start a new session. No body is read.",
		replies: []reply{{status: 204, doc: "Removed.", empty: true}, badRequest, fail(404, "No such agent."), storeFailed},
		serve:   (*API).removeSaved},
	{method: "GET", path: "/api/v0/tools", op: "listTools", level: policy.Read, in: inNone,
		tag:     "Tools",
		summary: "List tools",
		doc: "The tools control serves to agents, in a stable order: the built-in ones first, then the person's own. " +
			"The list carries facts only — a name, a description for a model, and where it runs (control). A tool carries no " +
			"effect; a call is decided as its route is, by the caller's key. A tool's full definition (its inputs as a JSON Schema " +
			"object and what it runs) is read from GET /api/v0/tools/{id}.",
		replies: []reply{ok(200, ToolList{}, "The tools."), badRequest},
		serve:   plain((*API).listTools)},
	{method: "POST", path: "/api/v0/tools", op: "addTool", level: policy.Permissions, in: inNone,
		tag:     "Tools",
		summary: "Add a tool",
		doc: "Add a custom tool in the stored format. A tool whose run kind is api names an AgentBus route by method and path; " +
			"its call is made as that request, with the caller's own token. " +
			"Or send from alone, {\"from\": {\"package\": ...}}, to add a tool package: a tool that is one call on this API, with its inputs in place, made with the caller's own key, so every check of that route applies as to the same call by hand. Its answer is that call's own answer. It is listed to turns only, as ask_agent is. " +
			"The tools every install serves, ask_agent for one, need no add; one that was removed can be added again this way. The steps of a tool of kind app cannot use streaming operations. A name already served is refused, and so is one an integration has, whether or not its service lists the tool now; a built-in that was removed may be re-added as a custom tool, which then behaves as any custom tool does.",
		body:    NewTool{},
		replies: []reply{ok(201, toolreg.Tool{}, "Added."), badRequest, fail(409, "A tool of that name already exists, an integration has the name, or there are too many."), storeFailed},
		serve:   plain((*API).createTool)},
	{method: "GET", path: "/api/v0/tools/{id}", op: "getTool", level: policy.Read, in: inNone,
		idDoc:   "A tool's name.",
		tag:     "Tools",
		summary: "Get a tool",
		doc: "One tool's full definition in the stored format: its name, its description for a model, its inputs as a JSON Schema object, " +
			"what it runs and where it runs. A tool carries no effect. The list (GET /api/v0/tools) carries facts only; this is where a tool's whole definition is read.",
		replies: []reply{ok(200, toolreg.Tool{}, "The tool."), badRequest, fail(404, "No such tool.")},
		serve:   (*API).getTool},
	{method: "DELETE", path: "/api/v0/tools/{id}", op: "removeTool", level: policy.Permissions, in: inNone,
		idDoc:   "A tool's name. Another shape gets 404.",
		tag:     "Tools",
		summary: "Remove a tool",
		doc: "Remove a tool by name: a custom tool is dropped; a built-in is marked removed and stops being served. " +
			"A removed built-in can be re-added as a custom tool. No body is read.",
		replies: []reply{{status: 204, doc: "Removed.", empty: true}, badRequest, fail(404, "No such tool."), storeFailed},
		serve:   (*API).removeTool},
	{method: "GET", path: "/api/v0/harnesses", op: "listHarnesses", level: policy.Read, in: inNone,
		tag:     "Machines",
		summary: "List harnesses",
		doc: "The harnesses an agent can run on: whether a runner finds each, its version, whether it is logged in there (yes, no, ineligible or unknown), " +
			"and the access and models each offers, for a form that saves an agent. Each also lists what of its own AgentBus turns off on every turn, in every mode, " +
			"and says which of those it cannot turn off. Each runner probes its own machine when it starts " +
			"and once a minute after, and reports it; this service never runs an agent's program to answer. " +
			"Just after a runner starts, the answer waits for its first report, up to 15 seconds.",
		replies: []reply{ok(200, HarnessList{}, "The harnesses."), badRequest, storeFailed},
		serve:   plain((*API).listHarnesses)},
	{method: "GET", path: "/api/v0/runners", op: "listRunners", level: policy.Read, in: inNone,
		tag:     "Machines",
		summary: "List runners",
		doc: "The runners control knows, one per machine, for a person: each one's name, id, role, labels, whether it is online, " +
			"when it was last seen, and its report. A machine is named by one id, con_ and 16 hex digits, which the machine makes once and keeps in its data folder: id and machine both hold it, and every route, event and field that names a machine uses it. " +
			"A machine is listed once control knows its id: from its approval, as agentbus join sends it, or else from its runner's first report. One that signs in again with the same data folder (agentbus join again) keeps its one row: its id, its turns at once and its sessions. " +
			"Its report: each CLI installed or not, its version and its login (yes, no, ineligible or unknown, with since and, for unknown, reason), its inventory, its storage, its logins (each agent home's own sign-in, as its runner's probe read it), and its traits. Online means it asked for work in the last minute. " +
			"finishing, set while its runner was asked to stop (as at an upgrade), says it finishes the turns it runs first and takes no new ones, and how many it still runs; turns that wait for the machine meanwhile say so in wait_reason and wait_why. " +
			"storage is what the runner's own folder holds, which the runner measures and control only reads: measured_at, when its walk found these figures; disk_free and disk_total, the bytes free and in all on that folder's disk; bytes, the folder whole; and kinds, one row each, in this order: " +
			"store (its own record), caches (each agent's build and package cache, one folder on this machine that all its turns in the box use), temps (the turns' private temp folders), agent_homes (homes of agents whose home is their own, with count; never removed by the runner), session_homes (with count; never removed by the runner, since a home can hold a conversation the record cannot rebuild), scratch (the scratch folders of sessions with no folder, with count), logs, " +
			"and unrecorded (with count: what is in its work folder that it has no record of, such as a folder made there by hand, which it never uses and never removes). " +
			"On macOS a file counts only its own bytes, those it does not share. disk_free is the true figure. The runner walks at start, after each job and once a probe interval, measuring again only what a job touched and the rest every 30 minutes. " +
			"The runner manages its own disk, and says how in storage. It works out two marks from the disk's size: tight_mark, 15% of disk_total or 20 GB, whichever is less, and full_mark, 5% or 5 GB. state is ok, tight or full, and low is true when it is tight or full. " +
			"Under tight_mark the runner clears what rebuilds itself, in this order, until free space is back above tight_mark plus 5% of the disk: the caches of agents with no running turn, least recently used first; its own store's free pages while no job runs; and its rotated service logs, oldest first, never one it writes now. It never clears a session's run log to make room: that log is not rebuildable, and goes only once unwritten for 30 days. " +
			"Whatever the state, it also clears an agent's cache with no turn of the agent for 24 hours, and a session's run log unwritten for 30 days. Each removal is made while no job uses what goes, after the facts it rests on are read again. " +
			"It logs what went, and freed_bytes says how much it cleared since it started, in all and on each kind's row. An agent's next turn makes its cache again. Homes, the record and anything outside its folder, but its own turns' temp folders, are never touched. " +
			"Under full_mark it also asks for no new turns: taking is false, and control hands it no turn, so a turn waits, queued, until free space is back above the mark. Turns already running carry on, and commands still run. A turn held this way holds no place in its workspace's order: a command made after it runs first. The runner reports the state it read before it starts clearing, and again when the clear ends. why says in words what state and taking come from. " +
			"outside_bytes is what else uses the disk: the person's caches, vendor transcripts, other programs. The runner never touches it. A runner before protocol 17 reports no state and takes turns whatever its disk holds; one before 16 reports no storage. " +
			"The report's age is read by control's clock: once reported_at is 3 probe intervals old, every login reads unknown (reason stale) and the runner has no traits, whatever it said last. " +
			"A machine that runs an older AgentBus is listed with older_protocol, and its logins read unknown (reason older_agentbus): update AgentBus there. " +
			"pending lists the machines that ran agentbus join and wait for the person's approval. " +
			"capacity is each machine's turns at once: how many delegated turns it runs at once, set on its row (PUT /api/v0/runners/{id}/turns-at-once) or, when nobody set it, the default its runner reports (half its CPUs, 2 to 8). " +
			"delegated says how delegated turns stand: how many are busy and how many wait for a place, in all and on each runner. " +
			"Turns the person sends are not counted and start at once; only a turn running in their workspace, or their session's own earlier turn, holds one back. " +
			"A runner that stopped stays listed, offline, until removed. A connector of a build before 0.5 is listed only while no runner reports its machine. " +
			"record is control's record, which control reports: the disk its file takes, the bytes in use and free inside it, how many bytes it adds a day (measured from a sample control keeps once a day), the free space on its disk, and, under 8 GB free, low_disk with a warning naming the free space and the data folder. AgentBus deletes nothing to make room. " +
			"No token is in the answer. No body is read.",
		replies: []reply{ok(200, RunnerList{}, "The runners."), badRequest, storeFailed},
		serve:   plain((*API).listRunners)},
	{method: "GET", path: "/api/v0/runners/{id}", op: "getRunner", level: policy.Read, in: inNone,
		idDoc:   "A machine's id (con_ and 16 hex digits), as id in GET /api/v0/runners names it. Any other shape gets 404, a runner's sign-in id (run_...) of a build before 0.7.1 among them.",
		tag:     "Machines",
		summary: "Get a runner",
		doc: "One runner and its report: exactly its row of GET /api/v0/runners, built by the same code, with the same fields. " +
			"A new fact a runner reports is a new section of this report, never a new route. A runner.reported event says its CLIs changed; generation says whether the report changed: the same generation is the same report. " +
			"A connector of a build before 0.5 whose machine a runner reports is not listed, and is 404 here too. No token is in the answer. No body is read.",
		replies: []reply{ok(200, RunnerInfo{}, "The runner."), badRequest, fail(404, "No machine by that id."), storeFailed},
		serve:   (*API).getRunner},
	{method: "POST", path: "/api/v0/runners/pending/{id}/approve", op: "approveMachine", level: policy.Permissions, in: inNone,
		idDoc:   "A waiting machine's id (lgn_ and 16 hex digits), from pending in GET /api/v0/runners. Another shape gets 404.",
		tag:     "Machines",
		summary: "Approve a machine",
		doc: "Let a machine that ran agentbus join become a runner of this control. Type the code the machine shows: the list never holds it, " +
			"so only the person in front of that machine can approve it. Until approved, a machine takes no job and its token works for nothing else. " +
			"Within 2 seconds the machine gets its runner credential and starts. It is listed in GET /api/v0/runners by its machine id, which agentbus join sends from the machine's data folder, and a runner.enrolled event is stored; a request that named no machine is listed once its runner's first report names it. " +
			"When the request names a machine already listed (machine in pending), approving moves that machine to this sign-in: it keeps its row, its turns at once and its sessions, and its old sign-in's token stops working at once. Only an approval moves a machine: a runner's report that names another machine than its sign-in's is refused. It is at permissions, for an API key and a turn alike.",
		body: Approval{},
		replies: []reply{{status: 204, doc: "Approved.", empty: true}, badRequest, fail(404, "No machine waits by that id."),
			fail(409, "It was approved or refused already, or waited longer than 15 minutes."), storeFailed},
		serve: (*API).approveMachine},
	{method: "POST", path: "/api/v0/runners/pending/{id}/refuse", op: "refuseMachine", level: policy.Permissions, in: inNone,
		idDoc:   "A waiting machine's id (lgn_ and 16 hex digits), from pending in GET /api/v0/runners. Another shape gets 404.",
		tag:     "Machines",
		summary: "Refuse a machine",
		doc:     "Refuse a machine that ran agentbus join: it never becomes a runner, and agentbus join on it says so. It is at permissions, for an API key and a turn alike. No body is read.",
		replies: []reply{{status: 204, doc: "Refused.", empty: true}, badRequest, fail(404, "No machine waits by that id."),
			fail(409, "It was approved or refused already, or waited longer than 15 minutes."), storeFailed},
		serve: (*API).refuseMachine},
	{method: "POST", path: "/api/v0/runners/{id}/remove", op: "removeRunner", level: policy.Permissions, in: inNone,
		idDoc:   "A machine's id (con_ and 16 hex digits), as id in GET /api/v0/runners names it. Any other shape gets 404, a runner's sign-in id (run_...) of a build before 0.7.1 among them.",
		tag:     "Machines",
		summary: "Remove a runner",
		doc: "Remove a machine that is offline: its runner token works no more, so it never takes work again, and it leaves the list. " +
			"Its sessions, jobs and their events stay in the record, but its sessions take no more turns or reviews: a turn or review of one waiting now ends failed, and a new one gets 409, each saying the machine was removed, until the same machine joins again with its data folder. A runner.removed event is stored. " +
			"An online runner is refused: stop it on its machine first. To add the machine again, run agentbus join on it. It is at permissions, for an API key and a turn alike. No body is read.",
		replies: []reply{{status: 204, doc: "Removed.", empty: true}, badRequest, fail(404, "No machine by that id."),
			fail(409, "It is online."), storeFailed},
		serve: (*API).removeRunner},
	{method: "PUT", path: "/api/v0/runners/{id}/turns-at-once", op: "setTurnsAtOnce", level: policy.Permissions, in: inNone,
		idDoc:   "A machine's id (con_ and 16 hex digits), as id in GET /api/v0/runners names it. Any other shape gets 404, a runner's sign-in id (run_...) of a build before 0.7.1 among them.",
		tag:     "Machines",
		summary: "Set turns at once",
		doc: "Set how many delegated turns (turns agents started, and replies delivered into sessions agents started) this machine runs at once, 1 to 64, " +
			"or send null to return to its default, which its runner works out (half its CPUs, at least 2 and at most 8) and reports. Nobody has to set it. " +
			"The value is stored once, on the machine's row on control: a runner's beat never changes it, it stays when the machine signs in again with the same data folder, and the runner needs no restart. The next turn it takes holds to it. " +
			"Delegated turns past it wait in the queue, oldest first; none is refused. Turns the person sends are not counted. It is at permissions, for an API key and a turn alike.",
		body:    TurnsAtOnce{},
		replies: []reply{ok(200, RunnerInfo{}, "The runner, with its new capacity."), badRequest, fail(404, "No machine by that id."), storeFailed},
		serve:   (*API).setTurnsAtOnce},
	{method: "GET", path: "/api/v0/folders", op: "listFolders", level: policy.Read, in: inNone,
		tag:     "Machines",
		summary: "List folders",
		doc: "The folders the runners hold, each by its name and its reference: a first turn names one as folder or folder_ref, with on for the machine when two match, and runs on that machine. " +
			"Each is a row of its machine's report: the runner on that machine owns its folders, and control keeps no list of its own, in agentbus up as in agentbus server. " +
			"A folder's path stays on the machine that owns it; the answer has only the last part of it. " +
			"A folder the machine's report no longer holds is gone from the list at its next report. A report not confirmed for 3 probe intervals reads stale, and its folders say so in reason. " +
			"Folders tidy themselves, with no route to remove one: a machine leaves out a folder no job used for 30 days (it stays protected there), marks one no longer there as missing, and forgets it after 7 days missing. " +
			"A copy a release before 0.7.7 made is never listed. No body is read.",
		replies: []reply{ok(200, FolderList{}, "The folders."), badRequest, storeFailed},
		serve:   plain((*API).listFolders)},
	{method: "POST", path: "/api/v0/machine-actions", op: "startMachineAction", level: policy.Read, in: inNone, perCall: true,
		tag:     "Machines",
		summary: "Ask a machine to act",
		doc:     machineActionsDoc(),
		body:    MachineActionRequest{},
		replies: []reply{ok(202, MachineAction{}, "The action, queued."), badRequest,
			fail(403, "The token's grant does not hold the kind's class, or a turn that works in no folder asked, which has no machine but its scratch's. Or the asking turn's agent's key, or one above it, has ended: error names that key to a caller that may read it (getKey)."),
			fail(404, "This service keeps no queue."), fail(409, "idempotency_key already asked for another action, or on another machine."),
			tooMany, fail(503, "The machine named, or every machine, is offline."), storeFailed},
		serve: plain((*API).startMachineAction)},
	{method: "GET", path: "/api/v0/machine-actions/{id}", op: "getMachineAction", level: policy.Read, in: inNone,
		idDoc:   "A machine action's id (job_ and 16 hex digits), from the 202 of POST /api/v0/machine-actions, or of POST /api/v0/workspaces or POST /api/v0/sessions with a typed folder. Another shape gets 404.",
		tag:     "Machines",
		summary: "Get a machine action",
		doc: "One machine action: queued until the machine's runner answers, then done with the kind's result, or refused with why. " +
			"A folder.check from POST /api/v0/workspaces names the workspace it makes in result.workspace from the start. " +
			"A result held in memory only (a folder.list's or folder.make's) is held for 10 minutes; read after that, or after control restarts, the action reads refused, asking to list the folder again: a make read so may have made its folder. " +
			"A turn token may read an action only when its own workspace works in that machine's folders as they are; any other is 404 to it. No body is read.",
		replies: []reply{ok(200, MachineAction{}, "The action."), fail(404, "No such machine action."), storeFailed},
		serve:   (*API).machineAction},
	{method: "GET", path: "/api/v0/folders/{id}/home-files", op: "folderHomeFiles", level: policy.Read, in: inNone,
		idDoc:   "A folder's reference (fld_ and 16 hex digits), from GET /api/v0/folders. Another shape gets 404.",
		tag:     "Machines",
		summary: "List the usual config files",
		doc: "Which of the usual config files are in the home of the folder's machine, for \"Use my config\": a cockpit fills Home files (home_files) with them, and the person saves. " +
			"The machine's runner looks, not the server, and answers each path's name, kind (file or folder) and size only, never its content. " +
			"The paths looked for, in this order: ~/.claude/settings.json, ~/.claude/CLAUDE.md, ~/.claude/skills/, ~/.claude/commands/, ~/.claude/agents/, " +
			"~/.claude.json (its mcpServers part only), ~/.codex/config.toml, ~/.codex/AGENTS.md, ~/.gemini/config/mcp_config.json (agy's MCP servers), " +
			"~/.aws/config, ~/.gitconfig and ~/.ssh/config. A path the home does not hold is left out. " +
			"A vendor sign-in file (claude's .credentials.json, codex's auth.json, agy's token) is never listed or counted, and home_files refuses one. " +
			"Nothing is stored. The reply waits up to 15 seconds for the folder's machine. No body is read.",
		query: []param{{name: "machine", doc: "The folder's machine (con_ and 16 hex digits), from GET /api/v0/folders: needed only when two machines hold a folder of that reference."}},
		replies: []reply{ok(200, HomeFileList{}, "The config files that machine's home holds."), badRequest,
			jobKeyEnded, fail(404, "No runner holds that folder."), fail(409, "The machine's runner could not list its home: error says why."), tooMany,
			fail(503, "The folder's machine is offline."), fail(504, "The folder's machine did not answer within 15 seconds."), storeFailed},
		serve: (*API).homeFiles},

	{method: "GET", path: "/api/v0/events", op: "streamEvents", level: policy.Read, in: inQuery, res: policy.Session,
		at:      atSessionQuery,
		tag:     "Events",
		summary: "Stream events",
		doc: "A live stream of the record's events: every session's, or one session's. A cockpit follows it; an export reads it from the start. " +
			"turn.asked, turn.taken, turn.ended, on.registered and on.removed belong to no session, so one session's stream leaves them out: job_session names theirs. " +
			"With them a client follows GET /api/v0/turns and GET /api/v0/ons without polling either. " +
			"An event of a session is sent to a caller whose policy lets it read that session. One of no session is sent to a caller that may read what it holds: a key's to one that may read the key, a turn's to one that may read its session, a setting's, a secret's or a machine's to one that may list them. The rest is left out, with no notice. " + byDoc + "A key's lines hold on its open streams from the next event; a stream whose key has ended closes. " +
			"So it follows GET /api/v0/runners with runner.asked, runner.declined, runner.enrolled, runner.gone, runner.back, runner.reported and runner.removed, which belong to no session either.\n\n" + streamDoc,
		query: []param{qStore, qAfter,
			{name: "session", doc: "Only this session's events, plus the drops that name it. Sent twice, empty or not a session id, it is refused (400), whoever asks."}},
		replies: []reply{streamReply("The stream.", eventsExample), badRequest, mismatch, tooMany,
			fail(500, "This connection cannot stream.")},
		serve: plain((*API).stream)},
	{method: "POST", path: "/api/v0/events", op: "writeEvent", level: policy.Write, in: inBody, res: policy.Session,
		tag:     "Events",
		summary: "Write a program event",
		doc:     "A program writes its own event, of a kind x.<program>.<name>, into a session's record.",
		body:    EventRequest{},
		replies: []reply{ok(201, Written{}, "Stored."), badRequest, noSession, storeFailed},
		serve:   plain((*API).writeEvent)},

	{method: "POST", path: "/api/v0/mcp", op: "mcp", level: policy.Read, in: inNone, perCall: true,
		tag:     "Service",
		summary: "Call the API as tools",
		doc: "AgentBus as a tool server, over the Model Context Protocol: stateless Streamable HTTP, one JSON-RPC message per POST, answered as JSON. An assistant connects with an API key, as Authorization: Bearer; a turn's harness is connected with the turn's own token.\n\n" +
			"Both get two tools that reach the whole API with the caller's own rights. read_api makes one GET and is marked read-only. call_api makes any one call, by method, path and body. Both also read the guide, /docs/llms.txt, which says how to start and follow work: read it first. " +
			"The tools of the ready integrations the key may use are listed too; one whose server runs on a runner is listed to a turn only. ask_agent, run_command, the other tools of several calls and any tool added from a package are for a turn, so only a turn gets them.\n\n" +
			"Each call's own route decides it, as over HTTP. The reply of read_api or call_api is cut at 64 KiB, with a note naming, for a GET, the from argument that reads the next part; a write is never called again.\n\n" +
			"tools/list answers the tools the token's key lets it call. " +
			"The list is discovery only. tools/call sends the operation it names through this API with the same token, so it is refused, limited and answered exactly as that HTTP call is. " +
			"A tool's answer is the operation's JSON; one that failed is an error result that starts with its HTTP status. " +
			"Each operation's tools are in its x-agentbus-tools. No session is kept: a token that has stopped working gets 401.",
		body:    map[string]any{},
		replies: []reply{{status: 200, doc: "The JSON-RPC answer.", raw: true}, {status: 202, doc: "A notification or a response, taken.", empty: true}, badRequest},
		serve:   plain((*API).mcp)},
	{method: "GET", path: "/api/v0/version", op: "getVersion", level: policy.Read, in: inNone,
		tag:     "Service",
		summary: "Get the version",
		doc:     "Which build of AgentBus this service is: the values agentbus version prints. No body is read.",
		replies: []reply{ok(200, Version{}, "The version."), badRequest},
		serve:   plain((*API).version)},
	{method: "GET", path: "/api/v0/openapi.json", op: "openapi", level: policy.Read, in: inNone,
		tag:     "Service",
		summary: "Get this description",
		doc:     "This description. The runner protocol's is at /api/v0/runner/openapi.json.",
		replies: []reply{ok(200, map[string]any{}, "This document.")},
		public:  true},
	{method: "POST", path: SignInPath, op: "signIn", level: policy.Permissions, in: inNone,
		tag:     "Service",
		summary: "Sign in with a code",
		doc: "Trade a one-time sign-in code for a sign-in: how the cockpit that agentbus up serves signs in. " +
			"agentbus up prints http://127.0.0.1:<port>/?t=<code> when it starts, and agentbus open prints and opens a new one for the running service, through its socket in the data folder; the page sends the code here once. " +
			"A code works once, for 10 minutes. Takes no token. " +
			"The reply is a token for a new sign-in: a credential of the key that made the code, or, from a link agentbus up or agentbus open made, of the root key (with the root key revoked, of a new root key with no value). It is no key: it has no policy and owns nothing, and what it asks is asked by its key, which the record names, with by.signin. A signin.created event records it. " +
			"It is labelled after the browser and the day, such as cockpit, Chrome, Dec 9 (the browser is one word of a fixed list, read from the User-Agent's product tokens; cockpit, Dec 9 when none is known). GET /api/v0/keys/{id}/signins lists it and DELETE /api/v0/keys/{id}/signins/{signin} ends it. Past 10 sign-ins of one key, the one used longest ago ends. The end of its key, or of one above it, ends it. " +
			"A cockpit given a key's value pasted signs in the same way: it makes a code with that key (POST /api/v0/signin/codes) and trades it here, so the browser keeps a sign-in, not the key. " +
			"Only this service's own address may call it: a request whose Origin is another address, or that the browser marks cross-site, is refused with 403, " +
			"the reply never carries Access-Control-Allow-Origin, and no preflight for it is answered. The body must be application/json.",
		body: SignInRequest{},
		replies: []reply{ok(200, SignedIn{}, "The sign-in's token."), badRequest,
			fail(http.StatusUnauthorized, "The code is wrong, used or expired."),
			fail(http.StatusUnsupportedMediaType, "The body is not application/json."),
			fail(http.StatusServiceUnavailable, "Sign-in is not available here, or the sign-in could not be made.")},
		public: true},
	{method: "POST", path: SignInCodesPath, op: "newSignInCode", level: policy.Permissions, in: inNone,
		tag:     "Service",
		summary: "Make a sign-in code",
		doc: "Make a new one-time sign-in code for the cockpit, with no restart: what agentbus open calls. " +
			"The link is http://<this service's address>/?t=<code>; it works once, for 10 minutes, through POST /api/v0/signin. " +
			"It trades for a sign-in of the key that makes the code, or, made by a turn, of that turn's agent's key. It is at permissions, for an API key and a turn alike. agentbus open does not call this: it asks the service through its socket in the data folder, which only the person's OS user can open, with a proof read from the data folder that no turn in the box can read, and which needs no key, so the person gets back in with every key revoked. A turn whose agent's key forbids permissions gets 403, since the code trades for a sign-in that acts as a key; any other turn may make one, as it may make a key. Each code made is recorded as a signin.code_made event, never the code. No body is read.",
		replies: []reply{ok(200, SignInCode{}, "The new code."), badRequest},
		serve:   plain((*API).newSignInCode)},
}, packageRoutes, commandRoutes, runnerRoutes, settingsRoutes, subscriptionRoutes, keyRoutes(), secretRoutes, automationRoutes, integrationRoutes, integrationHTTPRoutes, apiKeyRoutes, []route{modelsRoute})

// wholePaths are the routes' paths that hold no parameter.
var wholePaths = map[string]bool{}

func init() {
	for i := range routes {
		if p := routes[i].path; !strings.Contains(p, "{") {
			wholePaths[p] = true
		}
	}
}

// match reports whether p is rt's path, the id in it, and the values of its
// other parameters, by name.
//
// A path some route names whole (/api/v0/keys/me) is that route's alone: no
// route's {id} takes it, for any method.
func (rt *route) match(p string) (id string, vals map[string]string, ok bool) {
	if p != rt.path && wholePaths[p] {
		return "", nil, false
	}
	want, got := strings.Split(rt.path, "/"), strings.Split(p, "/")
	if last := len(want) - 1; want[last] == "{path}" && len(got) > len(want) {
		// {path}, last: one or more parts, kept whole (an integration's
		// pass-through, integrations.go).
		got = append(got[:last], strings.Join(got[last:], "/"))
	}
	if len(want) != len(got) {
		return "", nil, false
	}
	for i, w := range want {
		switch {
		case w == "{id}":
			if !sessionID.MatchString(got[i]) {
				return "", nil, false
			}
			id = got[i]
		case w == "{kind}" || w == "{name}":
			// A package's kind (packages.go), or the two parts of a secret's
			// name (secrets.go).
			if !secretPart.MatchString(got[i]) {
				return "", nil, false
			}
			if vals == nil {
				vals = map[string]string{}
			}
			vals[strings.Trim(w, "{}")] = got[i]
		case w == "{path}":
			if got[i] == "" {
				return "", nil, false
			}
			if vals == nil {
				vals = map[string]string{}
			}
			vals["path"] = got[i]
		case w == "{call}" || w == "{n}" || w == "{message}" || w == "{signin}":
			if (w != "{n}" && !sessionID.MatchString(got[i])) || (w == "{n}" && !pieceNumber.MatchString(got[i])) {
				return "", nil, false
			}
			if vals == nil {
				vals = map[string]string{}
			}
			vals[strings.Trim(w, "{}")] = got[i]
		case w != got[i]:
			return "", nil, false
		}
	}
	return id, vals, true
}

// withValues hands a route's parameters to its handler, as r.PathValue.
func withValues(r *http.Request, vals map[string]string) {
	for k, v := range vals {
		r.SetPathValue(k, v)
	}
}

// route serves a request that has passed the Host, CORS and token checks, with
// the grant its token carries. Every request is checked against its grant at
// one door (allow, tokens.go) before the handler runs.
func (a *API) route(w http.ResponseWriter, r *http.Request, g run.Grant) {
	var allow []string
	for i := range routes {
		rt := &routes[i]
		if rt.public || rt.self {
			continue
		}
		id, vals, ok := rt.match(r.URL.Path)
		if !ok {
			continue
		}
		if rt.method == r.Method {
			withValues(r, vals)
			if r, ok = a.allow(w, r, rt, id, g); !ok {
				return
			}
			if a.beforeServe != nil {
				a.beforeServe(r)
			}
			rt.serve(a, w, r, id)
			return
		}
		allow = append(allow, rt.method)
	}
	if allow != nil {
		notAllowed(w, strings.Join(allow, ", "))
		return
	}
	writeError(w, http.StatusNotFound, "no such API path")
}

// self serves a request on a route that checks its own token (route.self),
// and says whether it did.
func (a *API) self(w http.ResponseWriter, r *http.Request) bool {
	for i := range routes {
		rt := &routes[i]
		if !rt.self || rt.method != r.Method {
			continue
		}
		if id, vals, ok := rt.match(r.URL.Path); ok {
			withValues(r, vals)
			rt.serve(a, w, r, id)
			return true
		}
	}
	return false
}

// Methods is every HTTP method the client API's routes take, in the order
// the route table first names them.
func Methods() []string {
	var out []string
	for i := range routes {
		if !slices.Contains(out, routes[i].method) {
			out = append(out, routes[i].method)
		}
	}
	return out
}

// plannedRefused is the sentence of createAgent's doc that names the planned
// harnesses, from the registry's list, or "" while none is planned.
func plannedRefused() string {
	if harness.PlannedList() == "" {
		return ""
	}
	return " A harness that is only planned (" + harness.PlannedList() + ") is refused: not available yet."
}

// packageRoutes are /api/v0/packages: list, read and check. The packages
// served are the built-ins this binary carries; adding one is
// POST /api/v0/agents with from.
var packageRoutes = []route{
	{method: "GET", path: "/api/v0/packages", op: "listPackages", level: policy.Read, in: inNone,
		tag:     "Packages",
		summary: "List packages",
		doc: "The packages control serves, by kind and then name: facts only, with the first line of each description as summary, and needs, what it needs to work: a secret, something a runner must have, each with how to get it and whether it is met now, and for an agent the policy lines its role needs. They can be read before anything is added, and an unmet one stops no add. The whole package is read from GET /api/v0/packages/{kind}/{id}.\n\n" +
			"Today these are the built-ins: the packages of the public registry repository, StaysUp/agentbus-registry, which every build carries, one made from source too. " +
			"A folder of that repository holds one kind, one file per package: agents/ holds the agent packages, and agents/founder.yaml is the agent package founder. " +
			"An automation package is added with POST /api/v0/automations, and a tool package with POST /api/v0/tools; the few every install serves, ask_agent, run_automation and run_command, are served without it. " +
			"Nothing reads a policy package yet: a key takes its policy in the call that makes it.",
		query:     []param{{name: "kind", doc: "Only packages of this kind: agent, integration, policy, tool or automation. Another word is 400."}},
		replies:   []reply{ok(200, PackageList{}, "The packages."), badRequest},
		wrappable: true,
		serve:     plain((*API).listPackages)},
	{method: "GET", path: "/api/v0/packages/{kind}/{id}", op: "getPackage", level: policy.Read, in: inNone,
		idDoc:   "The package's name, such as founder.",
		tag:     "Packages",
		summary: "Get a package",
		doc: "One package, whole: its header, its inputs, its needs as the file has them (the list says which are met) and its spec, the body of its kind's create request with $inputs.<name> where an input's value goes. A tool has call in its place: one call on this API, with {inputs.<name>} where an input goes. " +
			"kind is the singular word, agent, while the registry repository's folder is plural: agents/founder.yaml is GET /api/v0/packages/agent/founder.",
		replies: []reply{ok(200, packages.Package{}, "The package."), badRequest, fail(404, "No such package.")},
		serve:   (*API).getPackage},
	{method: "POST", path: "/api/v0/packages/check", op: "checkPackage", level: policy.Read, in: inNone,
		tag:     "Packages",
		summary: "Check a package",
		doc: "Check a package, sent as the body in YAML or JSON, as a file of the registry repository holds it. Nothing is stored. " +
			"It is the one check: the same code checks the built-ins this binary carries, the registry repository's pull requests (agentbus packages check), and every package read. " +
			"The reply says whether it is valid and, when it is not, the field and why: one refusal, the first found. " +
			"It refuses any field that could hold a secret (by its name, such as api_key or token, or a value shaped like a key), a value that holds $inputs other than as the whole value $inputs.<name>, and an input no field uses. " +
			"An agent's spec is checked as POST /api/v0/agents checks its body, with a fitting sample in place of each input. " +
			"An input that fills name, harness, access or mode must be required or have a default, as a create needs those fields. " +
			"Then every value of every enum is tried, and one that fits beside no choice of the other inputs is refused, as are defaults that do not fit together. " +
			"A value that fits beside some choices only is taken: the create refuses the pairs that do not fit. " +
			"An agent package may have needs, with policy only: the lines its role needs, checked as the policy of POST /api/v0/keys is, with no $inputs. Another field there, such as a harness or a server it depends on, is refused: this release matches no runner to them. " +
			"A tool's call is checked against this API: refused are a route that does not exist or that no turn may call, a body field the route does not take, an input the package does not have or does not use, an input in the path that may be absent, and more than one call. " +
			"An automation is checked as POST /api/v0/automations with dry_run checks it. " +
			"A policy's spec (allow, forbid) is checked by its shape: each line has an action, and optionally on and except; on, present, and each object of except must be written Type::name, never empty; " +
			"an input stands only in on, each one required or with a default, and its default and every enum value an object; no field takes a decimal. A line that names an action, a type or an object AgentBus does not know is kept: warnings names it, and it matches nothing.",
		body:    packages.Package{},
		replies: []reply{ok(200, PackageChecked{}, "Checked: valid, or the field and why."), badRequest, fail(413, "The body is over 64 KiB."), storeFailed},
		serve:   plain((*API).checkPackage)},
}
