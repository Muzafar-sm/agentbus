package run

// What AgentBus itself tells every turn, as an instruction of its agent's own:
// Claude Code's --append-system-prompt-file and codex's
// developer_instructions, never inside the prompt. First the saved agent's
// name and role (agentText), then the turn's own facts (turnText). The words
// are fixed: no setting holds a text for every turn (0.7.4). What a person
// wants an agent to be told is the agent's role, or the folder's AGENTS.md.
//
// Keep the text the same across a session's turns: own replay and the
// vendor's prompt cache rely on it. A session's working folder and runner never
// change.

import (
	"strings"
)

// agentText is what a turn is told of its saved agent: its name, and its
// description when it has one. The description is the agent's role, up to
// 16 KiB (agents.MaxDescription): it is told whole, its lines as written,
// only the space around it trimmed. The same words, in the same place, for
// every harness. "" for a turn with no saved agent.
func agentText(name, description string) string {
	if name == "" {
		return ""
	}
	text := `You are the AgentBus agent "` + name + `".`
	if d := strings.TrimSpace(description); d != "" {
		text += " What you are for: " + d
	}
	return text
}

// turnText is what a turn cannot learn elsewhere: the session it is in, where
// it works (placeText), and how it reaches AgentBus. tools says the turn has
// the agentbus MCP tools. It names few facts and points to the tools' own
// descriptions and the guide (/docs/llms.txt) for the rest, so each fact has
// one owner.
func turnText(session, place string, tools bool) string {
	how := noToolsText
	if tools {
		how = toolsText
	}
	return "You run in AgentBus, in session " + session + ". " + place + "\n" + how
}

// placeText is where the turn works: folder, its working folder, and runner,
// the name of the runner that holds it ("" when the service has none). A turn
// with no working folder has "" for folder: it runs in its session's scratch.
func placeText(folder, runner string) string {
	on := ""
	if runner != "" {
		on = " on the runner " + runner
	}
	if folder == "" {
		return "You have no working folder of the person's. You work in the session's scratch folder" + on + ", your current folder: files there last until the session is archived."
	}
	return "Your working folder is " + folder + on + ". It is the person's own: your edits land there at once."
}

// toolsText is told to a turn with the agentbus MCP tools. It names no route
// or rule: each tool describes itself, and the guide holds the rest
// (run_command for long commands, stopping a turn).
const toolsText = `AgentBus gives you tools to work with other agents and with AgentBus itself. Each tool says what it does; for everything else, read the guide (read_api /docs/llms.txt).
Work you hand to others comes back as a later turn: don't wait for it.`

// noToolsText is told to a turn without them: the harness takes no tool
// server. Such a turn cannot
// reach AgentBus at all: an agent reaches it through tools only.
const noToolsText = `This turn has no AgentBus tools, so it cannot reach AgentBus: it cannot ask other agents or read the record.`

// ToolServerInstructions is the tool server's own instructions (POST
// /api/v0/mcp, initialize), which a harness may show its model. It describes
// the tools only, to a turn and to an assistant with a key alike: where a turn
// works is its context's to say (placeText), once.
const ToolServerInstructions = "AgentBus tools. Each tool says what it does; the guide to everything else is read_api /docs/llms.txt."
