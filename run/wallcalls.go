package run

// The calls of a turn that something refused, for the record (issue #866).
// The gateway stored each tool call and its result, so the record itself
// says which results hold the system's refusal words (replay.CallRefused).
// They are read once, as the turn ends and its calls have settled, so a
// history the vendor's requests repeat records nothing twice. A turn ends once
// on its runner: control never hands out again one that started (queue's lost
// attempts). A turn a stopped runner left open is read as the next one starts
// (recordLeft), and only when it holds no wall.refused: a turn's are stored in
// one transaction, so a turn that holds one holds them all, with what the last
// says of the rest (more, more_calls, incomplete).
//
// The words are the system's, not the wall's: a file's flags or another
// guard bring them too. Only the wall's own report says the wall refused
// something, and it names no call. So a call is tied to a refused write only
// where its result names the write's path beside the words (namesPath). Any
// other is recorded as unconfirmed, with no path: Linux's always, whose wall
// keeps no report.

import (
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/gateway"
	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/replay"
	"github.com/staysup/agentbus/store"
)

// refusedCommand is the most bytes of one command a wall.refused holds; its
// tool.requested has it whole.
const refusedCommand = 4 << 10

// unconfirmedText is the text of a wall.refused that only the words say.
const unconfirmedText = "This call's result holds the system's words for a refusal (\"Operation not permitted\" or \"Read-only file system\"). " +
	"AgentBus saw only the words: the wall may have refused something the call did, or something else did, or the call only printed them."

// countedText is the text of a wall.refused of a call whose refused writes are
// all past the turn's RefusalsKept.
const countedText = "The wall refused a write of this call. The turn had more refused writes than its record keeps, so this one is only counted."

// turnCall is a refused call of a turn's record.
type turnCall struct {
	replay.RefusedCall
	lines []string // its result's lines that hold the words
}

// on is ev naming the call, with its commands on its first event only.
func (c turnCall) on(ev event.Event, first bool) event.Event {
	ev.ToolID, ev.ToolName = c.ID, c.Tool
	if first {
		for _, cmd := range c.Commands {
			ev.Commands = append(ev.Commands, redact.Cut(redact.Known.Hide(cmd), refusedCommand))
		}
	}
	return ev
}

// refusedCalls are the refused calls of (session, turn) in its record, each
// once, in the order their results came. recorded says the turn holds its
// wall.refused already.
func (e *Engine) refusedCalls(session, turn string) (out []turnCall, recorded bool, err error) {
	type request struct {
		tool     string
		commands []string
	}
	asked := map[string][]request{}
	var results []event.Event
	filter := store.Filter{Turn: turn, TurnSession: session,
		Kinds: []string{string(event.ToolRequested), string(event.ToolCompleted), string(event.WallRefused)}}
	for after, more := int64(0), true; more; {
		var recs []store.Record
		recs, more, err = e.cfg.Store.Page(after, filter, 1000, store.PageBytes)
		if err != nil {
			return nil, false, err
		}
		for _, r := range recs {
			after = r.Seq
			if r.Kind == event.WallRefused {
				return nil, true, nil
			}
			var ev event.Event
			if err := json.Unmarshal(r.Data, &ev); err != nil {
				return nil, false, err
			}
			if ev.Kind == event.ToolRequested {
				asked[ev.ToolID] = append(asked[ev.ToolID], request{ev.ToolName, gateway.ToolCommands(ev.Vendor, ev.ToolName, ev.ToolInput)})
			} else if lines := replay.RefusalLines(ev.ToolOutput); len(lines) > 0 {
				results = append(results, ev)
			}
		}
	}
	seen := map[string]bool{}
	for _, ev := range results {
		c := turnCall{RefusedCall: replay.RefusedCall{ID: ev.ToolID}}
		key := ev.ToolID // names the call in the turn
		switch reqs := asked[ev.ToolID]; {
		case len(reqs) == 1:
			c.Tool, c.Commands = reqs[0].tool, reqs[0].commands
		case len(reqs) > 1:
			// The Gemini API's own calls carry no id, and several share their
			// tool's name: which of them this result is of is not known, and
			// two that print the same read as one result sent again. No
			// harness here sends such calls: agy's carry an id (1.5.29).
			c.Tool, key = reqs[0].tool, ev.ToolID+"\n"+ev.ToolOutput
		}
		if seen[key] || !replay.CallRefused(c.Commands, ev.ToolError, ev.ToolOutput) {
			continue
		}
		seen[key] = true
		c.lines = replay.RefusalLines(ev.ToolOutput)
		out = append(out, c)
	}
	return out, false, nil
}

// names says one of the call's refusal lines names path p.
func (c turnCall) names(p string) bool {
	for _, l := range c.lines {
		if namesPath(l, p) {
			return true
		}
	}
	return false
}

// namesPath says line names path p whole, as the kernel names it or as macOS
// shows it (/tmp for /private/tmp): never a part of a longer path.
func namesPath(line, p string) bool {
	ways := []string{p}
	if short, ok := strings.CutPrefix(p, "/private"); ok && strings.HasPrefix(short, "/") {
		ways = append(ways, short)
	}
	for _, w := range ways {
		for from := 0; ; {
			i := strings.Index(line[from:], w)
			if i < 0 {
				break
			}
			i += from
			end := i + len(w)
			if (i == 0 || strings.IndexByte(" \t'\"`(:=", line[i-1]) >= 0) &&
				(end == len(line) || strings.IndexByte(" \t'\"`):,\\", line[end]) >= 0) {
				return true
			}
			from = i + 1
		}
	}
	return false
}

// recordLeft records the refused calls of the walled turns a stopped runner
// left open, before their run.ended is stored (store.CloseStaleHolds). Their
// walls' reports are not read, so each is unconfirmed. A turn whose calls could
// not be recorded stays open for the next start, as one whose run.ended could
// not be; one whose events can never be stored (store.ErrNeverStored) is only
// logged, so it does not keep the runner from starting.
func (e *Engine) recordLeft(at time.Time) error {
	holds, err := e.cfg.Store.OpenHolds(e.cfg.Store.Last())
	if err != nil {
		return err
	}
	for _, h := range holds {
		if h.Turn == "" {
			continue
		}
		level, err := e.cfg.Store.TurnWall(h.Session, h.Turn)
		if err != nil {
			return err
		}
		if level == WallCopy {
			if err := e.recordRefusals(h.Session, h.Turn, nil, false, at, nil); err != nil && !errors.Is(err, store.ErrNeverStored) {
				return err
			}
		}
	}
	return nil
}
