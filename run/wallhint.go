package run

// A walled turn's hint: what the turn may use instead, for an agent that just
// read a refusal of the system (item 8g of the 0.7.0 queue, his rule
// 2026-12-15). It names the refusal, as Claude Code's own refusals do:
// what was refused, the one way to do what it was for, and not to try
// another way round. It is built from the list the wall enforces
// (Config.WallWritable, which is wall.Spec.Writable) and the wall's own report
// of what it refused (Config.WallRefused), so the hint and the wall never
// disagree: one owner per fact. It is the same for every harness, with no
// case per command.
//
// The engine only keeps it while the turn runs. When the gateway's own replay
// sees the system's refusal words in what the agent read since it last spoke
// (replay/refusals.go), the turn's runner asks for a note (WallNote) and gives
// it as a note of its own (runner.Refused), by the one note path there is.
// The note reads the wall's report as it is at that moment: on macOS the
// launcher appends each refused write to it as the system log shows it,
// while the turn runs (wall/launch.mjs). A refused write the report holds
// that no earlier note looked at is named, by its kind: one in a shared temp
// folder is told to use $TMPDIR, any other is told where the turn may write.
// A refusal the report does not hold, or one whose kind was named already,
// gets the general note (generalHint),
// which lists everything the turn may use: a refused ps is no write, and
// never shows in the report; Linux's wall keeps no report at all; and the
// log shows a write a moment after it, so the agent may ask before the
// report holds it. Each kind comes once a turn.
//
// The note ends with the calls whose results hold the words (callsLine), by
// the rule the record names them with (replay.CallRefused).
//
// It is a help to the agent, not a guard: the words are matched in tool
// output, so a refusal that is not the wall's brings it too, and a refusal
// whose program printed other words brings none.

import (
	"strconv"
	"strings"
	"sync"

	"github.com/staysup/agentbus/redact"
	"github.com/staysup/agentbus/replay"
)

// hintKind is a kind of refusal the hint names, each once a turn.
type hintKind int

const (
	// hintGeneral: a refusal the wall's report does not hold.
	hintGeneral hintKind = iota
	// hintTemp: a refused write in a shared temp folder (sharedTemp).
	hintTemp
	// hintWrite: any other refused write.
	hintWrite
)

// wallHint is what a live walled turn's hint is built from, and what its
// notes have said so far.
type wallHint struct {
	writable []string // the wall's allow-list, as the wall put it in
	tmp      string   // the turn's $TMPDIR, as its environment holds it
	turn     string
	dir      string                // the wall's own folder (Wall.Dir), where its report is
	expected func(path string) int // the harnesses' own refused writes (expectedMatch)

	looked map[WallRefusal]bool // the report's entries a note already looked at
	given  map[hintKind]bool
}

// wallHints are the live walled turns' hints, by turn (WallNote).
type wallHints struct {
	mu sync.Mutex
	m  map[turnKey]*wallHint
}

func (h *wallHints) set(session, turn string, w *wallHint) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.m == nil {
		h.m = map[turnKey]*wallHint{}
	}
	h.m[turnKey{session, turn}] = w
}

func (h *wallHints) clear(session, turn string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.m, turnKey{session, turn})
}

// dir is the wall's own folder of a live walled turn, "" for another.
func (h *wallHints) dir(session, turn string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if w := h.m[turnKey{session, turn}]; w != nil {
		return w.dir
	}
	return ""
}

// WallNote is the note for the live walled turn of session whose agent just
// read a refusal of the system: the refusals of the wall's report no earlier
// note looked at, each kind not named yet, with the one alternative for it;
// or, when the report holds none, the general note, once a turn. "" when
// there is nothing new to say, for a turn with no wall, or one not running
// here. calls are the tool calls whose results hold the refusal: the note
// names them.
func (e *Engine) WallNote(session, turn string, calls []replay.RefusedCall) string {
	dir := e.wallHints.dir(session, turn)
	if dir == "" {
		return ""
	}
	// The report is read outside the lock: it is a file the launcher may be
	// appending to.
	var report []WallRefusal
	if e.cfg.WallRefused != nil {
		report, _ = e.cfg.WallRefused(dir)
	}
	e.wallHints.mu.Lock()
	defer e.wallHints.mu.Unlock()
	w := e.wallHints.m[turnKey{session, turn}]
	if w == nil {
		return ""
	}
	note := w.note(report)
	if note == "" || len(calls) == 0 {
		return note
	}
	return note + "\n" + callsLine(calls)
}

// noteCalls is the most calls a note names, and noteCommand the most bytes of
// each one's command: the agent has both whole in its conversation.
const (
	noteCalls   = 5
	noteCommand = 200
)

// callsLine names the calls whose results hold the system's refusal words.
func callsLine(calls []replay.RefusedCall) string {
	var b strings.Builder
	b.WriteString("The refusal is in the result of: ")
	for i, c := range calls {
		if i == noteCalls {
			b.WriteString("; and " + strconv.Itoa(len(calls)-i) + " more")
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		b.WriteString(strings.TrimSpace(c.Tool + " call " + c.ID))
		if cmd := redact.Known.Hide(strings.Join(c.Commands, "\n")); cmd != "" {
			b.WriteString(" (" + strings.Join(strings.Fields(redact.Cut(cmd, noteCommand)), " ") + ")")
		}
	}
	return b.String() + "."
}

// note is the note for a refusal the agent read, given the wall's report as
// it is now, and marks what it says as said. Called with wallHints.mu held.
func (w *wallHint) note(report []WallRefusal) string {
	if w.looked == nil {
		w.looked, w.given = map[WallRefusal]bool{}, map[hintKind]bool{}
	}
	// The report's new refused writes by kind, the first of each and how
	// many writes it and the others of its kind stand for.
	first := map[hintKind]WallRefusal{}
	count := map[hintKind]int{}
	for _, r := range report {
		key := WallRefusal{Path: r.Path, Operation: r.Operation, Process: r.Process}
		if w.looked[key] {
			continue
		}
		w.looked[key] = true
		if w.expected != nil && w.expected(r.Path) >= 0 {
			continue
		}
		k := hintWrite
		if sharedTemp(r.Path) {
			k = hintTemp
		}
		if _, ok := first[k]; !ok {
			first[k] = r
		}
		count[k] += max(r.Count, 1)
	}
	var lines []string
	for _, k := range []hintKind{hintTemp, hintWrite} {
		r, ok := first[k]
		if !ok || w.given[k] {
			continue
		}
		w.given[k] = true
		line := "Refused by this turn's wall: " + refusedAction(r.Operation) + " " + r.Path
		if more := count[k] - 1; more > 0 {
			line += " (and " + strconv.Itoa(more) + " more like it)"
		}
		line += ". "
		if k == hintTemp {
			line += "To keep temporary files, use $TMPDIR"
			// The turn's TMPDIR exactly, its trailing slash too: the
			// runner names it by its real path (rootPathOf), as the
			// wall's report names what it refused (2026-12-22).
			if w.tmp != "" {
				line += " (" + w.tmp + ")"
			}
			line += "."
		} else {
			line += "This turn may write only in: " + strings.Join(w.writable, ", ") + "."
		}
		lines = append(lines, line)
	}
	// Every refusal says what the turn may use instead: one with no named
	// line left for it (none new in the report, or only kinds named
	// already, while a ps was refused) gets the general note, once a turn.
	if len(lines) == 0 {
		if w.given[hintGeneral] {
			return ""
		}
		w.given[hintGeneral] = true
		return generalHint(w.writable, w.tmp, w.turn)
	}
	return strings.Join(lines, "\n") + "\nDon't try another path or tool to get around it; the wall refuses the same."
}

// refusedAction is a refused write's operation, as the kernel names it
// (file-write-unlink, file-write-create and the like), in a word.
func refusedAction(op string) string {
	if op == "file-write-unlink" {
		return "removing"
	}
	return "writing"
}

// newWallHint is turn's hint: writable is the wall's allow-list, each path as
// the wall put it in (wall.Spec.Writable); tmp the turn's $TMPDIR as its
// environment holds it; dir the wall's own folder; expected the harnesses'
// own refused writes, which a note never names.
func newWallHint(writable []string, tmp, turn, dir string, expected func(string) int) *wallHint {
	return &wallHint{writable: writable, tmp: tmp, turn: turn, dir: dir, expected: expected}
}

// generalHint is the note for a refusal the wall's report does not hold: every
// path the turn may write, its $TMPDIR, and where its own processes are
// listed. Fixed words around those.
func generalHint(writable []string, tmp, turn string) string {
	var b strings.Builder
	b.WriteString("Something this turn ran was refused by the system (\"Operation not permitted\" or \"Read-only file system\"). " +
		"If it was this turn's wall, this is what the turn may use instead. This note comes once a turn.\n\n")
	b.WriteString("- Writes: the wall lets this turn write only these paths and what is below them; it refuses every other write:\n")
	for _, p := range writable {
		b.WriteString("  - " + p + "\n")
	}
	if tmp != "" {
		b.WriteString("- Temporary files go in $TMPDIR, which is " + tmp + ", never elsewhere in /tmp or in the system's temp folder. " +
			"Give mktemp a template there: mktemp \"$TMPDIR/x.XXXXXX\".\n")
	}
	b.WriteString("- Processes: the wall may refuse programs that list or inspect the machine's processes, such as ps and top. " +
		"This turn's own processes are at GET /api/v0/turns/" + turn + "/processes (call_api). " +
		"Facts about the whole machine come from an agent that can see them, such as one in a Direct session: ask it.")
	return b.String()
}
