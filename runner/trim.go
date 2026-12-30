package runner

// What this runner's own store removes once control holds it (outbox.go):
// a finished turn, checked against control first, at its attempt's end and,
// for what an older runner left, from start, beside the jobs (trim). Then the
// pieces no call names go (reclaim).
//
// The runner gives no space back to the disk: SQLite reuses the pages a
// delete frees for the next writes, so the file stops growing. Making it
// smaller is a rewrite of the whole file, the copy-and-swap tool's work in a
// maintenance window, never a runner's while turns run.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/store"
)

// held says, of a turn this runner ran and holds as h, whether control holds
// all of it: every event, call and reply. It asks in parts of at most
// jobs.MaxHeld names each. Anything else, control away, a refusal, a part it
// lacks, answers false.
func (r *Runner) held(ctx context.Context, session, turn string, h store.TurnHolding) (bool, string) {
	if h.NoID > 0 {
		return false, keptNoID
	}
	var asks []jobs.HeldAsk
	for i := 0; i < len(h.Events); i += jobs.MaxHeld {
		asks = append(asks, jobs.HeldAsk{Events: h.Events[i:min(i+jobs.MaxHeld, len(h.Events))]})
	}
	for i := 0; i < len(h.Calls); i += jobs.MaxHeld {
		asks = append(asks, jobs.HeldAsk{Calls: h.Calls[i:min(i+jobs.MaxHeld, len(h.Calls))]})
	}
	for i := 0; i < len(h.Replies); i += jobs.MaxHeld {
		asks = append(asks, jobs.HeldAsk{Replies: h.Replies[i:min(i+jobs.MaxHeld, len(h.Replies))]})
	}
	if len(asks) == 0 {
		// A turn whose holding names nothing to check (its only events are
		// of a kind the runner never sends, session.status_changed) is
		// still asked of, with no names: control answers it only when the
		// turn ran on this runner and ended there. Without the ask such a
		// turn was passed over with no line and kept for good (12-16: 793
		// of 810 kept turns had no line).
		asks = []jobs.HeldAsk{{}}
	}
	for _, a := range asks {
		a.Protocol, a.Session, a.Turn = jobs.ProtocolVersion, session, turn
		// A reply is an answer only when it says it checked every name
		// asked: an empty one, null, or any other JSON is no answer, never
		// "nothing lacking" (Fable t_7de2f8c9c8e28cc5 P1, t_03cdf0d2af69f571
		// P2). A control from before checked never answers, so this runner
		// keeps its turns until control is upgraded.
		// The count must be there, not only match: an ask with no names
		// wants 0, which a reply with no count (an empty one, or a control
		// from before checked) also reads as (CodeRabbit on this change).
		var reply heldReply
		status, err := callErr(ctx, r.client(), r.cfg.Queue+"/api/v0/runner/record/held", r.token, a, &reply, nil)
		if err == nil && status == http.StatusOK && (reply.Checked == nil || *reply.Checked != len(a.Events)+len(a.Calls)+len(a.Replies)) {
			err = errReplyUnread
		}
		lacking := reply.Lacking
		switch {
		case err != nil:
			return false, askFailed(err)
		case status == http.StatusForbidden:
			return false, keptNotEnded
		case status != http.StatusOK:
			return false, "control answered " + http.StatusText(status)
		case !lacking.Empty():
			return false, keptLacks
		}
	}
	return true, ""
}

// heldReply is control's answer to a held question: what it lacks, and how
// many names it checked, read as absent when the reply has no count.
type heldReply struct {
	store.Lacking
	Checked *int `json:"checked"`
}

// removeHeld removes (session, turn) from this runner's store when control
// holds all of it. It answers what it removed, or why it kept the turn, in
// fixed words, and logs that why: every turn it keeps has one line. It
// removes nothing under a control that serves no history (outbox.go), nor
// of a turn that grew while control was asked.
func (r *Runner) removeHeld(ctx context.Context, session, turn string) (store.Removed, string) {
	st := r.cfg.Store
	if st == nil || turn == "" || session == "" || !r.controlServesHistory() {
		return store.Removed{}, r.kept(session, turn, keptNoHistory)
	}
	h, err := st.HoldingOf(session, turn)
	if err != nil {
		return store.Removed{}, r.kept(session, turn, keptUnreadable)
	}
	if ok, why := r.held(ctx, session, turn, h); !ok {
		return store.Removed{}, r.kept(session, turn, why)
	}
	gone, err := st.RemoveTurn(session, turn, h)
	if errors.Is(err, store.ErrTurnGrew) {
		return store.Removed{}, r.kept(session, turn, keptGrew)
	}
	if err != nil {
		return store.Removed{}, r.kept(session, turn, keptRemoveFailed)
	}
	r.removals.Add(1)
	return gone, ""
}

// Why a turn is kept in this runner's store, in fixed words. Each kept turn
// logs one history.kept line with one of these (or askFailed's), and the
// trim's summary counts its kept turns by them.
const (
	keptOutbox       = "an outbox entry names it: its record is still being sent"
	keptFinish       = "a kept end names it: its end is not sent yet"
	keptRunning      = "it runs on this runner now"
	keptNoHistory    = "control serves no history"
	keptUnreadable   = "the store could not read it"
	keptNoID         = "an event has no id"
	keptNotEnded     = "control has no ended job of this turn on this runner"
	keptLacks        = "control lacks part of it"
	keptGrew         = "it grew while control was asked"
	keptRemoveFailed = "the store could not remove it"
)

// kept logs that (session, turn) stays in the store, and why, and answers
// the why.
func (r *Runner) kept(session, turn, why string) string {
	r.cfg.Logf("history.kept session=%s turn=%s why=%q", session, turn, why)
	return why
}

// trim removes every turn of this store that control holds whole, has ended
// on this runner, and that no outbox entry, kept end or running attempt
// names: what a runner before protocol 15 left. It runs beside the runner's
// jobs from its start, so a store of many turns holds back no job; each turn
// is checked and removed on its own, and a turn that runs is never one
// (control answers 403 for it too, and RemoveTurn refuses a turn that grew).
// It logs what the store held before and after.
func (r *Runner) trim(ctx context.Context) {
	st := r.cfg.Store
	if st == nil || !r.cfg.Forward {
		return
	}
	if !r.controlServesHistory() {
		r.cfg.Logf("history.trim skipped=%q", "control serves no history (runner protocol below 15)")
		return
	}
	// What an older runner left is due a sweep whatever this trim removes:
	// a trim or a sweep that fails leaves it due, and reclaim tries again.
	r.removals.Add(1)
	began := clock.Now()
	before, err := st.Count()
	if err != nil {
		r.cfg.Logf("history.trim failed=%q", "the store could not be read")
		return
	}
	waiting := r.waitingTurns()
	turns, err := st.RecordedTurns()
	if err != nil {
		r.cfg.Logf("history.trim failed=%q", "the store could not be read")
		return
	}
	// No job's own work: a runner that retires ends it at once, a call
	// under way cut, and what it did not check is trimmed by the next.
	ctx, stop := r.untilRetired(ctx)
	defer stop()
	var gone store.Removed
	removed, kept, unchecked := 0, 0, 0
	keptBy := map[string]int{}
	for i, t := range turns {
		if ctx.Err() != nil || r.retiring() {
			unchecked = len(turns) - i
			break
		}
		why := waiting[t]
		if why == "" && r.runs(t) {
			why = keptRunning
		}
		if why != "" {
			r.kept(t.Session, t.Turn, why)
		} else {
			var g store.Removed
			if g, why = r.removeHeld(ctx, t.Session, t.Turn); why == "" {
				gone.Add(g)
				removed++
				continue
			}
		}
		kept++
		keptBy[why]++
	}
	pieces, err := r.sweep()
	if err != nil {
		r.cfg.Logf("history.sweep_failed")
	}
	after, _ := st.Count()
	r.cfg.Logf("history.trim turns=%d removed=%d kept=%d unchecked=%d kept_by=%q events_before=%d events_after=%d calls_before=%d calls_after=%d replies_before=%d replies_after=%d pieces_before=%d pieces_after=%d pieces_removed=%d took=%s",
		len(turns), removed, kept, unchecked, keptByLine(keptBy), before.Events, after.Events, before.Calls, after.Calls, before.Replies, after.Replies,
		before.Pieces, after.Pieces, pieces, clock.Since(began).Round(time.Millisecond))
}

// runs says an attempt of turn t runs on this runner now: one that started
// after the trim read what waits.
func (r *Runner) runs(t store.TurnRef) bool {
	r.attemptsMu.Lock()
	defer r.attemptsMu.Unlock()
	for _, at := range r.attempts {
		if at.job.Turn == t.Turn && at.job.Session == t.Session {
			return true
		}
	}
	return false
}

// waitingTurns are the turns an outbox entry or a kept end names, with why
// they wait: the drain or the end's send still has them to do.
func (r *Runner) waitingTurns() map[store.TurnRef]string {
	out := map[store.TurnRef]string{}
	if entries, err := os.ReadDir(r.cfg.Outbox); err == nil && r.cfg.Outbox != "" {
		for _, d := range entries {
			if !strings.HasSuffix(d.Name(), ".json") {
				continue
			}
			if e, ok := r.readEntry(d); ok {
				out[store.TurnRef{Session: e.Session, Turn: e.Turn}] = keptOutbox
			}
		}
	}
	if r.cfg.Finishes != "" {
		if entries, err := os.ReadDir(r.cfg.Finishes); err == nil {
			for _, d := range entries {
				id, ok := strings.CutSuffix(d.Name(), ".json")
				if !ok {
					continue
				}
				if k, ok := r.readKept(id); ok {
					s := k.Session
					if s == "" {
						s = k.Job.Session
					}
					t := store.TurnRef{Session: s, Turn: k.Job.Turn}
					if out[t] == "" {
						out[t] = keptFinish
					}
				}
			}
		}
	}
	return out
}

// keptByLine is the trim's count of kept turns by why, as one line:
// "why: n; why: n", in the order of the whys.
func keptByLine(by map[string]int) string {
	whys := make([]string, 0, len(by))
	for w := range by {
		whys = append(whys, w)
	}
	slices.Sort(whys)
	parts := make([]string, len(whys))
	for i, w := range whys {
		parts[i] = w + ": " + strconv.Itoa(by[w])
	}
	return strings.Join(parts, "; ")
}

// readKept reads the kept end of attempt id.
func (r *Runner) readKept(id string) (kept, bool) {
	b, err := os.ReadFile(r.keptPath(id))
	var k kept
	if err != nil || json.Unmarshal(b, &k) != nil || k.Attempt.ID != id {
		return k, false
	}
	return k, true
}

// reclaim, once a pass, removes the pieces no call names any more after a
// turn was removed. Their pages are reused for new writes.
func (r *Runner) reclaim() {
	st := r.cfg.Store
	if st == nil || !r.controlServesHistory() || r.removals.Load() == r.swept.Load() {
		return
	}
	if _, err := r.sweep(); err != nil {
		r.cfg.Logf("history.sweep_failed")
	}
}

// sweep sweeps the store's pieces and, when it ends without an error, notes
// the removals it began after as swept: a removal during it stays due.
func (r *Runner) sweep() (int64, error) {
	seen := r.removals.Load()
	gone, err := r.cfg.Store.SweepPieces()
	if err == nil {
		// Never back: of two sweeps, the later count stands.
		for {
			old := r.swept.Load()
			if old >= seen || r.swept.CompareAndSwap(old, seen) {
				break
			}
		}
	}
	return gone, err
}
