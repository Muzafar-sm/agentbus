package api

// A turn's record: GET /api/v0/turns/{id}/record, and the lists of its model calls
// (/calls) and tool calls (/tools), read from its events.

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

// CallsSummary is a turn's model calls in summary. The list is at
// GET /api/v0/turns/{id}/calls.
type CallsSummary struct {
	Count        int          `json:"count" doc:"The turn's model.requested events."`
	Usage        *event.Usage `json:"usage" doc:"Summed over the replies that carried usage. Null when none did."`
	CostUSD      *float64     `json:"cost_usd" doc:"Summed over the turn's replies. Null when it is unknown: cost_complete is false and nothing in it has a known cost above $0. Never 0 for an unknown cost."`
	CostComplete bool         `json:"cost_complete" doc:"False when a reply lacks a complete cost."`
	Models       []ModelCount `json:"models" doc:"Calls per model, in the order each model was first asked for."`
}

// ModelCount is how many calls asked for one model.
type ModelCount struct {
	Model string `json:"model"`
	Calls int    `json:"calls"`
}

// ModelCall is one model call of a turn.
type ModelCall struct {
	Exchange  string       `json:"exchange" doc:"GET /api/v0/turns/{id}/calls/{exchange} shows what the call sent."`
	Model     string       `json:"model"`
	Status    int          `json:"status,omitempty" doc:"The HTTP status of the vendor's reply. Absent until it came."`
	Usage     *event.Usage `json:"usage,omitempty"`
	CostUSD   *float64     `json:"cost_usd,omitempty" doc:"The call's cost. Absent when it is unknown, as for a call recorded before #94 with cost_usd 0 and cost_complete false. Never 0 for an unknown cost."`
	LatencyMS *int64       `json:"latency_ms,omitempty"`
	Error     string       `json:"error,omitempty" doc:"Why the call failed, in the vendor's words, or AgentBus's when no vendor answered. Absent when it did not fail."`
	ErrorType string       `json:"error_type,omitempty" doc:"The vendor's own word for the kind of error, such as invalid_request_error. Absent when its error body named none, and before 0.7.4."`
	RequestID string       `json:"request_id,omitempty" doc:"The vendor's id of a failed call, to quote to the vendor. Absent when its error body held none, and before 0.7.4."`
	Side      bool         `json:"side,omitempty" doc:"A side call, made beside the agent's own line, such as a title or a check of a command. changed never compares it."`
	Changed   *CallChange  `json:"changed,omitempty" doc:"What differs from the turn's main call before this one: its model, its tools, or both. Main calls only: a side call has none and is passed over, and so is a call whose request could not be read. Absent when nothing differs, and on the turn's first main call."`
	// ReplayChanged is its model.requested's.
	ReplayChanged *event.ReplayChanged `json:"replay_changed,omitempty" doc:"What AgentBus left out of the request when it put the session's history in front, as counts. Absent when it left nothing out, and before 0.7.4."`
}

// CallChange is how a main call's request differs from the main call before
// it. Names only.
type CallChange struct {
	Model *ModelChange `json:"model,omitempty" doc:"Absent when both calls asked for the same model."`
	Tools *ToolsChange `json:"tools,omitempty" doc:"Absent when both calls offered the same tools. Their order is no change."`
}

// ModelChange is a change of model between two calls.
type ModelChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// ToolsChange is a change of the tools offered between two calls. A renamed
// tool is in both lists.
type ToolsChange struct {
	Added   []string `json:"added,omitempty" doc:"The tools this call offers and the one before did not."`
	Removed []string `json:"removed,omitempty" doc:"The tools the call before offered and this one does not."`
}

// changeOf is how the request now differs from prev, nil when it does not.
func changeOf(prev, now event.Event) *CallChange {
	var c CallChange
	if prev.Model != now.Model {
		c.Model = &ModelChange{From: prev.Model, To: now.Model}
	}
	added, removed := notIn(now.ToolsOffered, prev.ToolsOffered), notIn(prev.ToolsOffered, now.ToolsOffered)
	if len(added)+len(removed) > 0 {
		c.Tools = &ToolsChange{Added: added, Removed: removed}
	}
	if c == (CallChange{}) {
		return nil
	}
	return &c
}

// notIn is the names of a that b lacks, each once, in a's order.
func notIn(a, b []string) []string {
	seen := make(map[string]bool, len(b))
	for _, n := range b {
		seen[n] = true
	}
	var out []string
	for _, n := range a {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// ToolsSummary is a turn's tool calls in summary. The list, each tool call
// with the commands it ran, is at GET /api/v0/turns/{id}/tools.
type ToolsSummary struct {
	Count int `json:"count" doc:"The turn's tool.requested events."`
}

// ToolCall is one tool call of a turn.
type ToolCall struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Input       json.RawMessage `json:"input,omitempty" doc:"The tool's input as the model sent it, when it is at most 4 KiB."`
	InputCut    bool            `json:"input_left_out,omitempty" doc:"The input is over 4 KiB: GET /api/v0/sessions/{id}/events?turn={turn} has it whole."`
	Commands    []string        `json:"commands,omitempty" doc:"The shell commands the call runs, when it runs any."`
	Error       *bool           `json:"error,omitempty" doc:"From the call's tool.completed. Absent until it came, or when the vendor did not say."`
	RefusedRule string          `json:"refused_rule,omitempty" doc:"The harness's replacement the gateway refused the call by, such as Bash run_in_background=true -> run_command. On a turn from before 0.7.4 it can be a forbid entry of the permission rules."`
}

// CommandRecord is one shell command a turn ran, as its agent's tool call
// reported it: the machine half of GET /api/v0/turns/{id}/record, derived from
// the turn's tool.requested (the command line) and tool.completed (the output).
// It is what the agent asked its shell tool to run and what the tool returned,
// not an independent reading of the machine.
type CommandRecord struct {
	ID          string `json:"id" doc:"The shell tool call's id (tool.requested / tool.completed), so a command can be found in the turn's tool calls at GET /api/v0/turns/{id}/tools."`
	Line        string `json:"line" doc:"The command line the agent asked its shell tool to run."`
	Running     bool   `json:"running,omitempty" doc:"The tool call has no result yet: the command has not ended, or the turn did not record its end."`
	Error       *bool  `json:"error,omitempty" doc:"From the tool call's result: the shell tool reported the command as an error. Absent until the result came, or when the vendor did not say."`
	Output      string `json:"output,omitempty" doc:"The output the agent's shell tool returned, as the model received it, inline up to the cap. When truncated, the start is here and the whole output is on the tool call's tool.completed at GET /api/v0/sessions/{id}/events?turn={turn}."`
	OutputBytes int64  `json:"output_bytes,omitempty" doc:"The returned output's size in bytes."`
	Truncated   bool   `json:"truncated,omitempty" doc:"The inline output was cut to the cap; output_bytes is the whole size."`
}

// recordOutputCap bounds a command's inline output in the record, cut on a
// rune boundary. The whole output is on the turn's tool.completed. (Keeping it
// as its own rooted, readable blob is a follow-up: framework/TODO.md.)
const recordOutputCap = 16 << 10

// NetworkRefusal is one host a closed-off turn was refused, from a
// network.refused.
type NetworkRefusal struct {
	Host  string `json:"host" doc:"The host and port the turn asked for, such as example.com:443."`
	Error string `json:"error,omitempty" doc:"Why the policy refused it."`
}

// TurnRecord is the answer to GET /api/v0/turns/{id}/record: a turn's two
// halves in one read. The machine half leads — the commands it ran, then the
// network it was refused — and the agent half follows: its model calls and their
// cost. Each command's output is kept to a cap (the whole output is on the tool
// call's tool.completed in the turn's events). The commands are what the agent asked its shell tool to run, not an independent
// reading of the machine.
type TurnRecord struct {
	Store   string `json:"store" doc:"The store these came from, for streaming more from GET /api/v0/events."`
	Seq     int64  `json:"seq" doc:"The store's last seq when this was read."`
	Turn    string `json:"turn"`
	Session string `json:"session"`
	Agent   string `json:"agent" doc:"The harness that ran the turn."`
	State   string `json:"state" doc:"The turn's state, as GET /api/v0/turns/{id} says: submitted, working, completed, failed or canceled."`
	// The machine half.
	Commands []CommandRecord  `json:"commands" doc:"Each shell command the turn ran, oldest first, with its output, as the agent's tool calls reported them. A tool call the gateway refused is left out: it never ran."`
	Network  []NetworkRefusal `json:"network" doc:"Each host the turn was refused when closed off from the network, oldest first."`
	// The agent half.
	ModelCalls CallsSummary `json:"model_calls" doc:"The turn's model calls, in summary with their cost; the list pages at GET /api/v0/turns/{id}/calls."`
}

// maxToolInput: a tool call's input is left out past this, with input_left_out.
const maxToolInput = 4 << 10

// activityPageLimit is the events a page of buildActivity reads, unless
// API.activityPage names fewer: a test lowers that on its own API to reach
// many pages with few events, since buildActivity reads every page, with no
// cap on their number.
const activityPageLimit = 1000

// GET /api/v0/turns/{id}/record: a turn's two halves in one read, read from
// the one log. The machine half leads — the commands it ran with their output,
// then the network it was refused — and the agent half follows.
func (a *API) turnRecord(w http.ResponseWriter, r *http.Request, id string) {
	// The reads below settle state and the seq cursor. Take them in an
	// order that cannot tear: sample seq first, so the cursor a client streams
	// from never skips an event left out of the state here; then read the job
	// before the turn, so once the job has ended (and its run.ended is
	// stored) the turn read reflects it.
	seq := a.cfg.Store.Last()
	var j queue.Job
	haveJob := false
	if a.cfg.Queue != nil {
		jj, err := a.cfg.Queue.JobByTurn(queue.DefaultTeam, id)
		switch {
		case err == nil:
			j, haveJob = jj, true
		case !errors.Is(err, queue.ErrNotFound):
			a.internal(w)
			return
		}
	}
	t, ok := a.turnByID(w, r, id)
	if !ok {
		return
	}
	rec := TurnRecord{Store: a.cfg.Store.ID(), Seq: seq,
		Turn: t.ID, Session: t.Session, Agent: t.Harness, State: t.State,
		Commands: []CommandRecord{}, Network: []NetworkRefusal{},
		ModelCalls: CallsSummary{Count: t.ModelCalls, Usage: t.Usage, CostUSD: t.CostUSD,
			CostComplete: t.CostComplete, Models: []ModelCount{}}}
	// Running until the job has ended, unless it was stopped, as
	// GET /api/v0/turns/{id} says.
	if haveJob && j.Ended == nil {
		res, _ := queue.ReadResult(j.Result)
		if j.Session == t.Session || res.Session == t.Session {
			switch rec.State {
			case queue.TurnCanceled, queue.TurnSubmitted:
			default:
				rec.State = queue.TurnWorking
			}
		}
	}
	act, err := a.buildActivity(t.ID, t.Session)
	if err != nil {
		a.internal(w)
		return
	}
	rec.Commands, rec.Network, rec.ModelCalls.Models = act.Commands, act.Network, act.Models
	writeJSON(w, http.StatusOK, rec)
}

// activity is a turn's model calls, tool calls and per-model counts, read
// whole from its events: no cap, so a list route pages them and the summary
// counts them. Models is an aggregate; Calls and Tools are the full lists,
// oldest first (each tool call carries its own commands).
type activity struct {
	Models   []ModelCount
	Calls    []ModelCall
	Tools    []ToolCall
	Commands []CommandRecord  // the machine half: each shell command the turn ran
	Network  []NetworkRefusal // hosts a closed-off turn was refused
}

// noCmdSlot is the FIFO slot a non-shell tool call reserves: it pairs its
// result but has no command record.
const noCmdSlot = -1

// cmdDone is a tool call's result, already cut to the inline cap, waiting in
// buildActivity to pair with the tool.requested of the same tool id. It holds
// only the capped prefix, so a result stored before its request never pins a
// large output.
type cmdDone struct {
	output    string // the inline prefix, cut on a rune boundary
	bytes     int64  // the whole result's size
	truncated bool
	err       *bool
}

// doneOf caps a result's output for the inline record.
func doneOf(output string, err *bool) cmdDone {
	cut, truncated := capRunes(output, recordOutputCap)
	return cmdDone{output: cut, bytes: int64(len(output)), truncated: truncated, err: err}
}

// buildActivity reads a turn's model calls, tool calls and commands from its
// events, every one: it pages to the end, so a later call after many tool
// events is counted and listed, never dropped by a page cap.
func (a *API) buildActivity(turn, session string) (*activity, error) {
	f := store.Filter{Turn: turn, TurnSession: session}
	out := &activity{Models: []ModelCount{}, Calls: []ModelCall{}, Tools: []ToolCall{},
		Commands: []CommandRecord{}, Network: []NetworkRefusal{}}
	callIdx := map[string]int{} // exchange -> index in Calls
	var main *event.Event       // the last main call's model.requested
	models := map[string]int{}
	toolIdx := map[string]int{} // tool id -> index in Tools
	// A tool call's tool.requested (its line) and tool.completed (its result)
	// can be stored in either order, and a tool id can repeat (plain Gemini
	// parallel run_command calls share the name as their id). So EVERY tool
	// call reserves a slot in a per-id FIFO, and request and result pair
	// one-to-one, oldest to oldest, whatever the order: a shell call's slot is
	// its command's index, any other call's slot is noCmdSlot. cmdWaiting holds
	// reserved slots awaiting a result; doneWaiting holds results awaiting their
	// call. A result is capped before it waits, so an out-of-order one never
	// pins a large output.
	cmdWaiting := map[string][]int{}
	doneWaiting := map[string][]cmdDone{}
	applyDone := func(slot int, d cmdDone) {
		if slot == noCmdSlot {
			return // a non-shell call: its result is not a command
		}
		c := &out.Commands[slot]
		c.Running, c.Error, c.Output, c.OutputBytes, c.Truncated = false, d.err, d.output, d.bytes, d.truncated
	}
	// The gateway stores a call's tool.refused before its tool.requested,
	// so a refusal waits here for its call.
	refused := map[string]string{}
	page := activityPageLimit
	if a.activityPage > 0 {
		page = a.activityPage
	}
	var after int64
	for {
		recs, more, err := a.cfg.Store.Page(after, f, page, store.PageBytes)
		if err != nil {
			return nil, err
		}
		for _, rec := range recs {
			after = rec.Seq
			switch rec.Kind {
			case event.ModelRequested, event.ModelResponded, event.ToolRequested, event.ToolCompleted,
				event.ToolRefused, event.NetworkRefused:
			default:
				continue
			}
			var e event.Event
			if json.Unmarshal(rec.Data, &e) != nil {
				continue
			}
			switch e.Kind {
			case event.ModelRequested:
				if i, ok := models[e.Model]; ok {
					out.Models[i].Calls++
				} else {
					models[e.Model] = len(out.Models)
					out.Models = append(out.Models, ModelCount{Model: e.Model, Calls: 1})
				}
				callIdx[e.Exchange] = len(out.Calls)
				c := ModelCall{Exchange: e.Exchange, Model: e.Model, Side: e.Side, ReplayChanged: e.ReplayChanged}
				if e.Error == "" {
					// A request that offers no tools is a side call, also in a
					// record from before side was marked.
					c.Side = c.Side || len(e.ToolsOffered) == 0
					if !c.Side {
						if main != nil {
							c.Changed = changeOf(*main, e)
						}
						main = &e
					}
				}
				out.Calls = append(out.Calls, c)
			case event.ModelResponded:
				if i, ok := callIdx[e.Exchange]; ok {
					c := &out.Calls[i]
					c.Status, c.Usage, c.LatencyMS = e.Status, e.Usage, e.LatencyMS
					c.Error, c.ErrorType, c.RequestID = e.Error, e.ErrorType, e.RequestID
					// A call recorded before #94 may hold cost_usd 0 beside
					// cost_complete false: it reads unknown, as the turn's sum does.
					if e.CostUSD != nil {
						c.CostUSD = event.KnownCost(*e.CostUSD, e.CostComplete != nil && *e.CostComplete)
					}
				}
			case event.ToolRequested:
				cmds := gateway.ToolCommands(e.Vendor, e.ToolName, e.ToolInput)
				tc := ToolCall{ID: e.ToolID, Name: e.ToolName, Commands: cmds, RefusedRule: refused[e.ToolID]}
				if len(e.ToolInput) <= maxToolInput {
					tc.Input = e.ToolInput
				} else {
					tc.InputCut = true
				}
				toolIdx[e.ToolID] = len(out.Tools)
				out.Tools = append(out.Tools, tc)
				// Every tool call reserves a FIFO slot so request and result pair
				// one-to-one. A shell call's slot is its command record (running
				// until its result comes; dropped at the end if it was refused —
				// it never ran); any other call's slot is noCmdSlot.
				slot := noCmdSlot
				if len(cmds) > 0 {
					slot = len(out.Commands)
					out.Commands = append(out.Commands, CommandRecord{
						ID: e.ToolID, Line: strings.Join(cmds, "\n"), Running: true})
				}
				if q := doneWaiting[e.ToolID]; len(q) > 0 {
					applyDone(slot, q[0]) // its result came first
					doneWaiting[e.ToolID] = q[1:]
				} else {
					cmdWaiting[e.ToolID] = append(cmdWaiting[e.ToolID], slot)
				}
			case event.ToolCompleted:
				if i, ok := toolIdx[e.ToolID]; ok && e.ToolError != nil {
					out.Tools[i].Error = e.ToolError
				}
				if q := cmdWaiting[e.ToolID]; len(q) > 0 {
					applyDone(q[0], doneOf(e.ToolOutput, e.ToolError))
					cmdWaiting[e.ToolID] = q[1:]
				} else {
					// Its tool.requested is not in yet (a result stored first);
					// hold the capped result until it arrives.
					doneWaiting[e.ToolID] = append(doneWaiting[e.ToolID], doneOf(e.ToolOutput, e.ToolError))
				}
			case event.ToolRefused:
				if i, ok := toolIdx[e.ToolID]; ok {
					out.Tools[i].RefusedRule = e.Rule
				}
				// Mark it refused whichever order it arrives in; the command it
				// would be is dropped at the end. A refusal with no id (a refused
				// MCP tool) names no call, so it marks none.
				if e.ToolID != "" {
					refused[e.ToolID] = e.Rule
				}
			case event.NetworkRefused:
				out.Network = append(out.Network, NetworkRefusal{Host: e.Host, Error: e.Error})
			}
		}
		if !more {
			break
		}
	}
	// Drop the commands of refused tool calls: the gateway stopped them, so
	// they never ran. A refusal can arrive before or after its tool.requested,
	// so this filters once at the end.
	if len(refused) > 0 {
		kept := out.Commands[:0]
		for _, c := range out.Commands {
			if _, no := refused[c.ID]; !no {
				kept = append(kept, c)
			}
		}
		out.Commands = kept
	}
	return out, nil
}

// capRunes returns s cut to at most max bytes on a rune boundary, and whether
// it was cut, so the inline output is never invalid UTF-8.
func capRunes(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// askedBy is who sent request r, as an event's by names it: an
// agent (a turn's token, with its session and turn), else the person (the
// API key). Never the token.
func askedBy(r *http.Request) *queue.By { return callerOf(r).actor() }
