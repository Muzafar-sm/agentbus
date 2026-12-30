package api

// A turn of a harness with no model (the shell, harness.Info.NoModel) runs
// one command line. Two callers may ask for one:
//
//   - The person, with an API key: a "!" line in a session's chat. It is
//     a turn of that session, in its workspace, queued behind its earlier
//     turns like any turn, so it sees the agent's edits and what it writes is
//     the session's work to review and apply. The session's box holds it too.
//   - An agent's turn, by the tool run_command: it runs in a new session where
//     the asking turn works, on the same files, and names no place itself
//     (placesCommand). The workspace's one line
//     (queue.laneTake) is what orders it there: it starts once the asking turn
//     has ended, never beside another command, and a turn passes it
//     (queue.Passes). It is held to its asking turn here, before anything is
//     queued: it never gets more than that turn may do.
//
// A step of an automation is one of the two: its run asks as the key, or as the
// turn, that called it or added it (reactor.go, stepCaller).
//
// Both send command (TurnRequest.Command) in place of agent and prompt.
//
// Who may ask for one is its key's to say: runShell for the person's line,
// runCommand for an agent's (turnpolicy.go). No rule reads the line itself.

import (
	"net/http"
	"strings"

	"github.com/staysup/agentbus/agents"
	"github.com/staysup/agentbus/harness"
)

// A command line's time limits, in minutes.
const (
	DefaultCommandMinutes = 30
	MaxCommandMinutes     = 240
)

// MaxCommandLine bounds a command line, in bytes.
const MaxCommandLine = 16 << 10

// Refusals of a shell turn. Fixed wording.
const (
	commandBeyondTurn   = "AgentBus runs a command with no wall of its own yet, so it runs one only where it would get no more than your turn may do, and here it would: "
	commandLimitUnknown = "your turn's runner runs an agentbus from before commands, so its record does not say what a command of your turn may do, and the command does not run; run it in your own shell"
	commandNoStart      = "control's record holds no start of your turn, so it cannot say what a command of your turn may do, and the command does not run"
	commandBadLine      = "command is required: from 1 byte to 16 KiB, no NUL byte"
	commandBadTimeout   = "timeout_minutes must be from 1 to 240"
)

// refuseLimit refuses a command that would get more than its turn may do.
func refuseLimit(w http.ResponseWriter, limit string) {
	writeError(w, http.StatusForbidden, commandBeyondTurn+limit)
}

// commandElsewhere refuses a turn's command that names a place: it runs where
// the turn works, on the files its caller's own box holds, and nowhere else.
const commandElsewhere = "a command of an agent's turn runs where your turn works, always: leave out session, folder, folder_ref, on and scratch"

// placesCommand says b, a turn's, is a command that names where to run. It is
// asked for both forms a command has, command and agent shell.
func (b *TurnRequest) placesCommand(c *caller, sentSession bool) bool {
	return c.Turn != "" && agents.IsCommand(string(b.Agent)) && (sentSession || b.Folder != "" || b.FolderRef != "" || b.On != "" || b.Scratch != "")
}

// commandAlone refuses a command sent with what names an agent's work.
const commandAlone = "send command, or agent and prompt, not both: a command names no agent and no model"

// commandNoFolder refuses a command that names a folder: it runs where its
// caller works, and a command on a folder needs a workspace of it.
const commandNoFolder = "a command runs where its caller works, so it names no folder: send session to run it in that session's"

// badCommandLine says line is none a shell turn runs.
func badCommandLine(line string) bool {
	return strings.TrimSpace(line) == "" || len(line) > MaxCommandLine || strings.ContainsRune(line, 0)
}

// readCommand makes b, which sent command, the turn it stands for: one of the
// harness with no model, whose prompt is the line. It says why it cannot.
func (b *TurnRequest) readCommand() string {
	if b.Agent != "" || b.Prompt != "" || b.Model != "" {
		return commandAlone
	}
	if b.Folder != "" || b.FolderRef != "" || b.On != "" {
		return commandNoFolder
	}
	if badCommandLine(b.Command) {
		return commandBadLine
	}
	b.Agent, b.Prompt = harness.Shell, b.Command
	return ""
}

// shellTurn checks a no-model turn's prompt, its caller and its time limit,
// and answers the limit in seconds, or false once it has answered why not.
func (a *API) shellTurn(w http.ResponseWriter, c *caller, body *TurnRequest) (int64, bool) {
	if badCommandLine(body.Prompt) {
		writeError(w, http.StatusBadRequest, commandBadLine)
		return 0, false
	}
	minutes := body.TimeoutMinutes
	if minutes == 0 {
		minutes = DefaultCommandMinutes
	}
	if c.Turn == "" {
		// The person's own line, in any session the grant reaches, after its
		// earlier turns: a turn with no model reads no conversation (run:
		// ByNone), so none of it reaches the line. It is its own action,
		// runShell, at permissions (DESIGN_policy.md section 4), decided with
		// the turn's other checks (decideTurn): the "!" line is the person's, and only a
		// key whose policy allows it sends one.
		return int64(minutes) * 60, true
	}
	if c.Session == "" {
		writeError(w, http.StatusForbidden, commandNoStart)
		return 0, false
	}
	// It never gets more than the asking turn itself may do: the one rule is
	// harness.CommandLimit, which the asking turn's runner decided at its
	// launch and recorded on its turn.started.
	may, beyond, found, err := a.cfg.Store.TurnCommands(c.Session, c.Turn)
	switch {
	case err != nil:
		a.internal(w)
		return 0, false
	case !found:
		writeError(w, http.StatusForbidden, commandNoStart)
		return 0, false
	case !may && beyond == "":
		writeError(w, http.StatusForbidden, commandLimitUnknown)
		return 0, false
	case !may:
		refuseLimit(w, beyond)
		return 0, false
	}
	return int64(minutes) * 60, true
}
