package runner

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// trimLog is a runner's log, read back by a test.
type trimLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *trimLog) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

// kept is the why of each history.kept line of turn.
func (l *trimLog) kept(turn string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, s := range l.lines {
		if strings.HasPrefix(s, "history.kept ") && strings.Contains(s, " turn="+turn+" ") {
			_, why, _ := strings.Cut(s, "why=")
			out = append(out, why)
		}
	}
	return out
}

// summary is the trim's history.trim line.
func (l *trimLog) summary(t *testing.T) string {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.lines {
		if strings.HasPrefix(s, "history.trim turns=") {
			return s
		}
	}
	t.Fatalf("the trim logged no summary: %q", l.lines)
	return ""
}

// The trim keeps a turn an outbox entry, a kept end or a running attempt
// names, whatever control holds, and says so: one history.kept line per
// turn, in fixed words, and its summary counts the kept turns by why. (12-16:
// 793 of the 810 turns the trim kept had no line; this path was one.)
func TestTrimSaysWhyItKeepsAWaitingTurn(t *testing.T) {
	for _, c := range []struct {
		name  string
		names func(r *Runner, at *attempt)
		why   string
	}{
		{"an outbox entry", func(r *Runner, at *attempt) { r.openOutbox(at) }, keptOutbox},
		{"a kept end", func(r *Runner, at *attempt) { r.keep(at, queue.Finish{}) }, keptFinish},
		{"a running attempt", func(r *Runner, at *attempt) { r.registerAttempt(at) }, keptRunning},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newOutboxWorld(t)
			ctl := newStoreControl(t)
			var log trimLog
			r := w.historyRunner(t, ctl)
			r.cfg.Logf = log.logf
			relayedTurn(t, w.st, ctl.st, "s1", "t_1")
			at := relayedAttempt(r)
			c.names(r, at)
			r.trim(context.Background())
			if n := eventsOf(t, w.st, "s1", "t_1"); n != 6 {
				t.Fatalf("the trim left %d of 6 of a turn %s names", n, c.name)
			}
			if got := log.kept("t_1"); len(got) != 1 || got[0] != fmt.Sprintf("%q", c.why) {
				t.Fatalf("history.kept lines of the turn: %q, want one with why %q", got, c.why)
			}
			if s := log.summary(t); !strings.Contains(s, "kept=1 ") || !strings.Contains(s, fmt.Sprintf("kept_by=%q", c.why+": 1")) {
				t.Fatalf("the summary does not count the kept turn by its why: %s", s)
			}
		})
	}
}

// A turn whose only events are of a kind the runner never sends
// (session.status_changed, retired in 0.6.14) holds nothing a check names.
// The trim still asks control of it, and removes it once control answers that
// the turn ran here and ended: before, it passed over such a turn with no
// line, so the turn stayed in the store for good.
func TestTrimRemovesATurnWhoseHoldingNamesNothing(t *testing.T) {
	w := newOutboxWorld(t)
	ctl := newStoreControl(t)
	var log trimLog
	r := w.historyRunner(t, ctl)
	r.cfg.Logf = log.logf
	if _, _, err := w.st.Append(event.Event{ID: "ss_q1", Kind: event.SessionStatusChanged, Session: "s1", Turn: "t_status", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	r.trim(context.Background())
	turns, err := w.st.RecordedTurns()
	if err != nil {
		t.Fatal(err)
	}
	if len(turns) != 0 {
		t.Fatalf("the trim left %v: a turn control holds whole, whose holding names nothing", turns)
	}
	if s := log.summary(t); !strings.Contains(s, "removed=1 kept=0 ") {
		t.Fatalf("the summary: %s", s)
	}
}

// A turn whose holding names nothing is kept, with its why, when control
// does not answer that the turn ran here and ended: the ask with no names
// still goes, so control's check of the turn is never skipped.
func TestTrimKeepsATurnWhoseHoldingNamesNothingWhenControlRefuses(t *testing.T) {
	w := newOutboxWorld(t)
	var log trimLog
	r := w.historyRunner(t, refusingControl{})
	r.cfg.Logf = log.logf
	if _, _, err := w.st.Append(event.Event{ID: "ss_q1", Kind: event.SessionStatusChanged, Session: "s1", Turn: "t_status", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	r.trim(context.Background())
	if turns, _ := w.st.RecordedTurns(); len(turns) != 1 {
		t.Fatalf("the store holds %v, want the turn control refused", turns)
	}
	if got := log.kept("t_status"); len(got) != 1 || got[0] != fmt.Sprintf("%q", keptNotEnded) {
		t.Fatalf("history.kept lines of the turn: %q, want one with why %q", got, keptNotEnded)
	}
	if s := log.summary(t); !strings.Contains(s, fmt.Sprintf("kept_by=%q", keptNotEnded+": 1")) {
		t.Fatalf("the summary does not count the kept turn by its why: %s", s)
	}
}

// The trim's summary counts every kept turn by its why, the turns control
// lacks part of too, and each kept turn has its own line.
func TestTrimCountsKeptTurnsByWhy(t *testing.T) {
	w := newOutboxWorld(t)
	ctl := newStoreControl(t)
	var log trimLog
	r := w.historyRunner(t, ctl)
	r.cfg.Logf = log.logf
	relayedTurn(t, w.st, ctl.st, "s1", "t_1")      // an outbox entry names it
	relayedTurn(t, w.st, ctl.st, "s1", "t_lacks")  // control lacks its own events
	relayedTurn(t, w.st, ctl.st, "s1", "t_lacks2") // and this one's
	r.openOutbox(relayedAttempt(r))
	r.trim(context.Background())
	want := fmt.Sprintf("kept_by=%q", keptOutbox+": 1; "+keptLacks+": 2")
	if s := log.summary(t); !strings.Contains(s, "kept=3 ") || !strings.Contains(s, want) {
		t.Fatalf("the summary: %s, want %s", s, want)
	}
	for _, turn := range []string{"t_1", "t_lacks", "t_lacks2"} {
		if got := log.kept(turn); len(got) != 1 {
			t.Fatalf("history.kept lines of %s: %q, want one", turn, got)
		}
	}
}

// refusingControl answers every question of what it lacks as control does
// for a turn that did not run on the asking runner, or has not ended: 403.
type refusingControl struct{}

func (refusingControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/record/held") {
		markControl(w)
		w.WriteHeader(http.StatusForbidden)
		w.Write([]byte(`{"error":"a runner asks only of a turn it ran and has ended"}`))
		return
	}
	markControl(w)
	w.WriteHeader(http.StatusNotFound)
}

// countlessControl answers every question of what it lacks 200 with no
// count of the names it checked: an empty reply, or a control from before
// the count.
type countlessControl struct{}

func (countlessControl) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/record/held") {
		w.Write([]byte(`{}`))
		return
	}
	markControl(w)
	w.WriteHeader(http.StatusNotFound)
}

// A reply with no count is no answer, even to a question with no names,
// whose count would be 0: the turn is kept, and says why.
func TestTrimKeepsATurnWhoseHoldingNamesNothingOnAReplyWithNoCount(t *testing.T) {
	w := newOutboxWorld(t)
	var log trimLog
	r := w.historyRunner(t, countlessControl{})
	r.cfg.Logf = log.logf
	if _, _, err := w.st.Append(event.Event{ID: "ss_q1", Kind: event.SessionStatusChanged, Session: "s1", Turn: "t_status", Time: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	r.trim(context.Background())
	if turns, _ := w.st.RecordedTurns(); len(turns) != 1 {
		t.Fatalf("the store holds %v, want the turn control gave no count for", turns)
	}
	want := fmt.Sprintf("%q", askFailed(errReplyUnread))
	if got := log.kept("t_status"); len(got) != 1 || got[0] != want {
		t.Fatalf("history.kept lines of the turn: %q, want one with why %s", got, want)
	}
}
