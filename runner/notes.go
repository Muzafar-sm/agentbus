package runner

// A note for a running turn (queue/notes.go). Control sends the notes of the
// turn's session the record does not hold as given, on the attempt's start
// and every heartbeat; the attempt keeps those it has not given yet, its own
// work in progress. Each is given at the turn's next main-thread model call,
// its first one too: the gateway's own replay takes it (TakeNotes) and adds
// it to the call. A call the vendor does not accept gives it back
// (ReturnNotes), for the next call. A harness own replay does not serve (agy
// today) takes none, and its notes stay on control. Each note goes to the
// turn once: the heartbeats that come before control's record holds it as
// given send it again, and it is not taken twice. A note the turn never took
// stays on control, for the session's next turn.
//
// A note that carries a message is claimed at control before a call takes it
// (claimNotes, queue.ClaimNotes): one control refuses (its message was
// cancelled, runs as a turn, or waits behind a barrier of its workspace) is
// dropped, and one control cannot be asked about waits for a later call. The
// turn's finish names the notes of control's a call carried that the vendor
// accepted (givenNotes), so control knows of each before it frees the session's
// lane, however late the turn's context.added reaches it (queue.Finish.Notes).

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/notice"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/replay"
)

// noteText is a note as the agent gets it: a notice of AgentBus's, or one that
// carries a message sent while the turn ran and says who sent it, so the
// agent never takes an agent's words, or AgentBus's, for the person's. A piece
// of the turn's context is a notice already (run.contextText) and goes as it
// is.
func noteText(n queue.Note) string {
	if n.From == nil {
		if c, ok := notice.Read(n.Text); ok && c.Kind == notice.Context {
			return n.Text
		}
		return notice.Of(notice.Note, n.Text)
	}
	m := notice.Message{By: "AgentBus", ID: string(n.Message), Text: n.Text}
	switch n.From.Kind {
	case event.ByPerson:
		m.By = "the person"
	case event.ByAgent:
		m.By = "another agent"
		if n.From.Agent != "" {
			m.Agent = string(n.From.Agent)
			m.By = "agent " + m.Agent
		}
		if n.From.Turn != "" {
			m.By += " (session " + n.From.Session + ", turn " + n.From.Turn + ")"
		}
	}
	return m.Notice().Text()
}

// heardNotes keeps the notes control sent that the attempt has neither given
// nor kept already.
func (at *attempt) heardNotes(notes []queue.Note) {
	if len(notes) == 0 {
		return
	}
	at.mu.Lock()
	defer at.mu.Unlock()
	for _, n := range notes {
		if _, given := at.given[n.ID]; given || at.kept(n.ID) {
			continue
		}
		at.notes = append(at.notes, n)
	}
}

// kept says note id waits in the attempt. Called with at.mu held.
func (at *attempt) kept(id int64) bool {
	for _, n := range at.notes {
		if n.ID == id {
			return true
		}
	}
	return false
}

// takeNotes gives the turn the notes it keeps: each as a context.added piece,
// marked given, so it is never taken again. A note that carries a message is
// given only when claim holds it (claimNotes): one claim refuses is dropped,
// and all wait for a later call when claim fails. A nil claim holds every one.
func (at *attempt) takeNotes(claim func([]int64) ([]int64, error)) []event.Added {
	at.mu.Lock()
	var ask []int64
	asked := map[int64]bool{}
	for _, n := range at.notes {
		if n.Message != "" {
			ask = append(ask, n.ID)
			asked[n.ID] = true
		}
	}
	at.mu.Unlock()
	held := map[int64]bool{}
	answered := true
	if len(ask) > 0 && claim != nil {
		got, err := claim(ask)
		answered = err == nil
		for _, id := range got {
			held[id] = true
		}
	} else {
		for _, id := range ask {
			held[id] = true
		}
	}
	at.mu.Lock()
	defer at.mu.Unlock()
	var keep, take []queue.Note
	for _, n := range at.notes {
		switch {
		case n.Message == "" || held[n.ID]:
			take = append(take, n)
		case !answered || !asked[n.ID]:
			// Control did not answer, or the note came while it was asked
			// (CodeRabbit): it waits for a later call's claim.
			keep = append(keep, n)
		}
		// Else refused: its message was cancelled, or runs as a turn.
	}
	at.notes = keep
	if len(take) == 0 {
		return nil
	}
	if at.given == nil {
		at.given = map[int64]queue.Note{}
	}
	out := make([]event.Added, 0, len(take))
	for _, n := range take {
		at.given[n.ID] = n
		text := noteText(n)
		a := event.Added{Kind: event.AddedNote, Bytes: len(text), Text: text, Note: n.ID, Message: n.Message}
		if f := n.From; f != nil {
			a.From = &event.By{Kind: f.Kind, Session: f.Session, Turn: f.Turn, Agent: f.Agent, KeyID: f.KeyID, KeyName: f.KeyName}
		}
		out = append(out, a)
	}
	return out
}

// returnNotes puts notes the turn was handed back, first, so the next call
// takes them again.
func (at *attempt) returnNotes(notes []event.Added) {
	at.mu.Lock()
	defer at.mu.Unlock()
	back := make([]queue.Note, 0, len(notes)+len(at.notes))
	for _, a := range notes {
		n, given := at.given[a.Note]
		if !given {
			continue
		}
		delete(at.given, a.Note)
		back = append(back, n)
	}
	at.notes = append(back, at.notes...)
}

// gaveNotes marks notes a call carried that the vendor accepted.
func (at *attempt) gaveNotes(notes []event.Added) {
	at.mu.Lock()
	defer at.mu.Unlock()
	if at.confirmed == nil {
		at.confirmed = map[int64]bool{}
	}
	for _, a := range notes {
		if _, given := at.given[a.Note]; given {
			at.confirmed[a.Note] = true
		}
	}
}

// givenNotes are the ids of control's notes the turn was given, for its
// finish: those a call carried that the vendor accepted (gaveNotes). One a
// call took whose answer never came is not named, and control releases its
// claim (Codex review t_fce357b6dda49306, P2). A note the runner gave itself
// (an id below zero) is not control's.
func (at *attempt) givenNotes() []int64 {
	at.mu.Lock()
	defer at.mu.Unlock()
	var out []int64
	for id := range at.confirmed {
		if _, given := at.given[id]; given && id > 0 {
			out = append(out, id)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// claimNotes asks control which of these notes the turn may give
// (queue.ClaimNotes).
func (at *attempt) claimNotes(ids []int64) ([]int64, error) {
	ctx, cancel := context.WithTimeout(context.Background(), askTimeout)
	defer cancel()
	var out jobs.NoteClaim
	status, err := at.post(ctx, "notes/claim", jobs.NoteClaim{Number: at.a.Number, Notes: ids}, &out, nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, errClaim
	}
	return out.Notes, nil
}

// errClaim: control did not hold or refuse the claim; the notes wait.
var errClaim = errors.New("runner: control did not answer the notes claim")

// askTimeout bounds the one call to control a main-thread model call may wait for.
const askTimeout = 2 * time.Second

// TakeNotes gives the running turn of session with this id the notes it
// keeps, for its next main-thread model call (replay.Notes). A turn this
// runner does not run, or one of another session, has none.
func (r *Runner) TakeNotes(session, turn string) []event.Added {
	if at := r.sessionAttempt(session, turn); at != nil {
		return at.takeNotes(at.claimNotes)
	}
	return nil
}

// ReturnNotes gives back notes a call of the turn took that the vendor did
// not accept (replay.Notes).
func (r *Runner) ReturnNotes(session, turn string, notes []event.Added) {
	if at := r.sessionAttempt(session, turn); at != nil {
		at.returnNotes(notes)
	}
}

// localNote keeps a note the runner itself gives the turn, such as its wall's, to
// go with its next main-thread call. Its id is below zero: it is no note of
// control's, and the record holds it as given.
func (at *attempt) localNote(text string) {
	at.mu.Lock()
	defer at.mu.Unlock()
	at.local--
	at.notes = append(at.notes, queue.Note{ID: at.local, Text: text})
}

// Refused says the turn's agent read a refusal of the system (replay.Notes):
// the turn gets its wall's note for it (run.Engine.WallNote) as a note of the
// runner's own, for the call being made: the refusal the wall's report holds
// and the one way round it, each kind once a turn, or the general note once,
// and the calls whose results hold it.
// A turn with no wall gets nothing. It answers whether it kept a note now.
func (r *Runner) Refused(session, turn string, calls []replay.RefusedCall) bool {
	at := r.sessionAttempt(session, turn)
	if at == nil || r.cfg.Engine == nil {
		return false
	}
	text := r.cfg.Engine.WallNote(session, turn, calls)
	if text == "" {
		return false
	}
	at.localNote(text)
	return true
}

// GaveNotes marks the notes a call of the turn carried that the vendor
// accepted (replay.Notes).
func (r *Runner) GaveNotes(session, turn string, notes []event.Added) {
	if at := r.sessionAttempt(session, turn); at != nil {
		at.gaveNotes(notes)
	}
}

// sessionAttempt is the attempt this runner runs turn with, when it is of
// session.
func (r *Runner) sessionAttempt(session, turn string) *attempt {
	at := r.attemptForTurn(turn)
	if at == nil {
		return nil
	}
	own := string(at.job.Spec.Session)
	if own == "" {
		own = at.job.Session
	}
	if own != session {
		return nil
	}
	return at
}
