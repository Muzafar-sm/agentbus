package api

// POST /api/v0/commands and its two routes by id were how a turn handed a
// long command to AgentBus from 0.6.8 (H1): an exec job in the asking turn's
// own workspace. They are retired: a command is now a turn, started
// by POST /api/v0/turns with command, as the tool run_command sends it
// (shellturn.go), and the turn routes read and stop it. Each of the three
// answers 410 with one plain line saying what to use, so an older client or a
// note that names them learns where the work went.
//
// A command queued before the upgrade still runs to its end and is delivered
// (queue.KindExec, runner/command.go): only these routes are gone.

import (
	"net/http"

	"github.com/staysup/agentbus/policy"
)

// commandsGone is the one answer of the retired command routes.
const commandsGone = "POST /api/v0/commands was removed: a command is now a turn, POST /api/v0/turns with command. " +
	"From a turn, call the run_command tool. Its answer names a turn (t_...): read it at GET /api/v0/turns/{id} and stop it with POST /api/v0/turns/{id}/stop"

func (a *API) commandsRetired(w http.ResponseWriter, _ *http.Request) {
	writeError(w, http.StatusGone, commandsGone)
}

// retired is the reply of each retired command route.
var commandsRetiredReplies = []reply{fail(http.StatusGone, "Removed: a command is a turn, POST /api/v0/turns with command (the run_command tool). error says what to call instead.")}

const commandsRetiredDoc = "Removed. It answers 410, whatever is sent, to an API key and to a turn token alike, with one line saying what to use instead. " +
	"A command is now a turn, POST /api/v0/turns with command: from a turn, call the run_command tool, whose answer names that turn (t_...). " +
	"GET /api/v0/turns/{id} reads it and POST /api/v0/turns/{id}/stop stops it. A command queued before the upgrade still runs and its result is still delivered."

// commandRoutes are the retired routes of commands, kept to answer 410.
var commandRoutes = []route{
	{method: "POST", path: "/api/v0/commands", op: "runCommand", level: policy.Write, in: inNone,
		tag:     "Commands",
		summary: "Run a command (removed)",
		doc:     commandsRetiredDoc,
		replies: commandsRetiredReplies,
		serve:   plain((*API).commandsRetired)},
	{method: "GET", path: "/api/v0/commands/{id}", op: "getCommand", level: policy.Read, in: inNone,
		idDoc:   "A command's id (c_ and 16 hex digits).",
		tag:     "Commands",
		summary: "Get a command (removed)",
		doc:     commandsRetiredDoc,
		replies: commandsRetiredReplies,
		serve:   plain((*API).commandsRetired)},
	{method: "POST", path: "/api/v0/commands/{id}/stop", op: "stopCommand", level: policy.Write, in: inNone,
		idDoc:   "A command's id (c_ and 16 hex digits).",
		tag:     "Commands",
		summary: "Stop a command (removed)",
		doc:     commandsRetiredDoc,
		replies: commandsRetiredReplies,
		serve:   plain((*API).commandsRetired)},
}
