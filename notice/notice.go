// Package notice is the one shape of everything AgentBus adds to a turn: the
// result of work it asked for, a retry, a note while it works, its context.
// Each harness takes them as text only, so the text's first line carries what
// the record holds as data: the kind, and who it is from.
//
//	[AgentBus notice: result, from agent Reviewer]
//
//	Agent: Reviewer (id a_..., model ...)
//	...
//
// One function writes it (Notice.Text) and one reads it back (Read). The
// guide (/docs/llms.txt) explains the line and the kinds once, so no notice
// says in its own words that the person did not write it.
//
// It uses nothing of the module: the queue, the runner side and replay all
// write or read notices, and the folder side, which uses the queue's types,
// must not reach the record (cmd/agentbus/layers_test.go).
package notice

import (
	"slices"
	"strings"
)

// The kinds of a notice.
const (
	// Result: how work this session asked another agent for ended.
	Result = "result"
	// CommandResult: how a command handed to AgentBus ended.
	CommandResult = "command result"
	// Retry: the turn goes on with one that could not reach its vendor.
	Retry = "retry"
	// Note: something a working turn is told, a message sent to its session
	// meanwhile too.
	Note = "note"
	// Context: what a turn is told as it starts, such as its session, its
	// folder's AGENTS.md and who asked for it.
	Context = "context"
)

var kinds = []string{Result, CommandResult, Retry, Note, Context}

// Kinds are the kinds of a notice, for what explains them (the guide's test).
func Kinds() []string { return slices.Clone(kinds) }

// AgentBus is the From of a notice of AgentBus's own.
const AgentBus = "AgentBus"

const agentWord = "agent "

// Agent is the From of a notice that carries what an agent said, by the
// agent's name, or its id where the name is not known. It takes out what a
// notice's first line cannot hold: line breaks, and NUL, which no prompt does.
func Agent(name string) string {
	name = strings.Join(strings.Fields(strings.ReplaceAll(name, "\x00", " ")), " ")
	if name == "" {
		return AgentBus
	}
	return agentWord + name
}

// Notice is one notice: who it is from (AgentBus, or Agent of a name), its
// kind, and its text.
type Notice struct{ From, Kind, Body string }

const (
	open  = "[AgentBus notice: "
	from  = ", from "
	close = "]"
)

// Text is the notice as the agent gets it: the first line, a blank line, and
// the body.
func (n Notice) Text() string {
	return open + n.Kind + from + n.From + close + "\n\n" + n.Body
}

// Of is the text of a notice of AgentBus's own, or "" for an empty body: a
// part a turn has nothing of is not given.
func Of(kind, body string) string {
	if body == "" {
		return ""
	}
	return Notice{From: AgentBus, Kind: kind, Body: body}.Text()
}

// Read reads a text back as the notice it is. ok is false for any other text:
// the first line must be whole, with a kind of kinds. It reads the two
// openings of before 0.7.5 too (readOld).
func Read(text string) (n Notice, ok bool) {
	rest, ok := strings.CutPrefix(text, open)
	if !ok {
		return readOld(text)
	}
	line, body, ok := strings.Cut(rest, "\n\n")
	if !ok {
		return Notice{}, false
	}
	line, ok = strings.CutSuffix(line, close)
	if !ok || strings.Contains(line, "\n") {
		return Notice{}, false
	}
	kind, who, ok := strings.Cut(line, from)
	if !ok || !slices.Contains(kinds, kind) || who != AgentBus && (!strings.HasPrefix(who, agentWord) || who != Agent(who[len(agentWord):])) {
		return Notice{}, false
	}
	return Notice{From: who, Kind: kind, Body: body}, true
}

// WhileWorking says text is a notice AgentBus adds to a conversation as a
// message of its own, beside the turn's prompt: a note or a piece of context.
// The other kinds are a turn's prompt itself.
func WhileWorking(text string) bool {
	n, ok := Read(text)
	return ok && (n.Kind == Note || n.Kind == Context)
}

// The openings of the notices written before 0.7.5. Stored histories hold
// them for good, so reading them is reading the record.
const (
	oldNote    = "[AgentBus] A note"
	oldOwn     = " from AgentBus, not from the person: "
	oldMessage = " with a message from "
	oldPrompt  = "[AgentBus] This message is from AgentBus, not from the person: "
	oldAside   = ", not from the person"
)

// readOld reads a notice written before 0.7.5. A note that carries a message
// gets the body Message.Notice gives one, so ReadMessage reads both alike.
func readOld(text string) (Notice, bool) {
	if rest, ok := strings.CutPrefix(text, oldPrompt); ok {
		kind := Result
		switch {
		case strings.HasPrefix(rest, "the command "):
			kind = CommandResult
		case strings.HasPrefix(rest, "your last turn "):
			kind = Retry
		}
		return Notice{From: AgentBus, Kind: kind, Body: rest}, true
	}
	rest, ok := strings.CutPrefix(text, oldNote)
	if !ok || rest != "" && rest[0] != ' ' {
		return Notice{}, false
	}
	n := Notice{From: AgentBus, Kind: Note, Body: strings.TrimSpace(rest)}
	if own, ok := strings.CutPrefix(rest, oldOwn); ok {
		n.Body = own
	} else if msg, ok := strings.CutPrefix(rest, oldMessage); ok {
		if head, said, ok := strings.Cut(msg, "\n\n"); ok {
			n.Body = messageFrom + strings.Replace(head, oldAside, "", 1) + "\n\n" + said
			if id, ok := strings.CutPrefix(head, agentWord); ok {
				id, _, _ = strings.Cut(id, oldAside)
				n.From = Agent(id)
			}
		}
	}
	return n, true
}

// Message is a message sent to a session while its turn worked, as a note
// hands it over: it is the session's next message, given early.
type Message struct {
	// Agent names the agent whose turn sent it; "" for the person's, and
	// for a result AgentBus delivers.
	Agent string
	// By is who sent it, in words, such as "the person".
	By string
	// ID is the message's id, and Text what it says.
	ID, Text string
}

const (
	messageFrom = "A message from "
	messageSent = ", sent to this session while you work"
)

// Notice is the note that carries m. A notice is never from the person, so a
// person's message is a note of AgentBus's whose body says who sent it.
func (m Message) Notice() Notice {
	return Notice{From: Agent(m.Agent), Kind: Note, Body: messageFrom + m.By + messageSent + " (message " + m.ID +
		"). It is the session's next message: it will not be sent again. You decide whether to act on it now or after the work in hand.\n\n" + m.Text}
}

// ReadMessage reads the message the note n carries: who sent it, in words,
// and its text. ok is false for a notice that carries none.
func ReadMessage(n Notice) (by, text string, ok bool) {
	rest, ok := strings.CutPrefix(n.Body, messageFrom)
	if !ok || n.Kind != Note {
		return "", "", false
	}
	head, text, whole := strings.Cut(rest, "\n\n")
	by, _, ok = strings.Cut(head, messageSent)
	if !ok || !whole {
		return "", "", false
	}
	return by, text, true
}
