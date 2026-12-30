package jobs

// A call of an integration's local server (integration/local.go): its server is
// on the machine where the turn runs, so the turn's runner makes the call. A
// runner calls control and never the reverse, so the call rides what the runner
// sends already:
//
//   - the answer to the attempt's next heartbeat names it (AttemptBeat.LocalCalls),
//     within Heartbeat, 2 seconds;
//   - the runner reads it (GET .../calls/{call}) and makes it on its own loopback.
//     It reads it again before each request to the server: a read is refused, and
//     ends the call, once its caller may send nothing more (LocalCall.Live);
//   - it posts the answer (POST .../calls/{call}), which ends the wait.
//
// A heartbeat names a call and never holds one, so no argument, however long,
// slows what keeps the turn's lease. It names each call until it has ended, and
// the runner starts each once; a call it makes that a heartbeat names no more has
// nobody waiting, and the runner ends it.
//
// The calls under way are in memory only, as the turn's own request that waits for
// each is: a control that restarts has ended both. What they say is never in the
// queue, the record or a log.

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/staysup/agentbus/integration"
	"github.com/staysup/agentbus/queue"
)

// MaxLocalAnswer bounds the body of a local call's answer: a text of
// integration.MaxMCPAnswer, 4 MiB, each byte of which JSON may write as six.
const MaxLocalAnswer = 6*integration.MaxMCPAnswer + 1<<20

const attemptPath = "/api/v0/runner/attempts/"

// IsLocalAnswer says r is a local call's answer, whose body has a limit of its
// own (MaxLocalAnswer).
func IsLocalAnswer(r *http.Request) bool {
	rest, ok := strings.CutPrefix(r.URL.Path, attemptPath)
	parts := strings.Split(rest, "/")
	return ok && r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "calls"
}

// LocalAnswered is the body of a local call's answer.
type LocalAnswered struct {
	Number int                     `json:"number" doc:"The attempt's number."`
	Answer integration.LocalAnswer `json:"answer" doc:"What came of the call."`
}

// localCall is one call that waits for its answer.
type localCall struct {
	id   string
	call integration.LocalCall
	sent bool          // the runner has read it, so it may have been made
	end  chan localEnd // holds one: the first end stands
}

// localEnd is how a call ended: its answer, or why control ended it.
type localEnd struct {
	answer integration.LocalAnswer
	why    string
}

// localCalls are the calls under way, by attempt.
type localCalls struct {
	mu sync.Mutex
	by map[string][]*localCall
}

func (l *localCalls) add(attempt string, call integration.LocalCall) *localCall {
	c := &localCall{id: queue.NewID("lc_"), call: call, end: make(chan localEnd, 1)}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.by == nil {
		l.by = map[string][]*localCall{}
	}
	l.by[attempt] = append(l.by[attempt], c)
	return c
}

// take removes the call id of attempt, and says whether it was there: whoever
// takes it is the one who ends it.
func (l *localCalls) take(attempt, id string) (*localCall, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, c := range l.by[attempt] {
		if c.id == id {
			l.by[attempt] = append(l.by[attempt][:i:i], l.by[attempt][i+1:]...)
			if len(l.by[attempt]) == 0 {
				delete(l.by, attempt)
			}
			return c, true
		}
	}
	return nil, false
}

// read is the call id of attempt, for the runner that is to make it, or its next
// request. One whose caller may send nothing more ends here instead.
func (l *localCalls) read(attempt, id string) (integration.LocalCall, bool) {
	l.mu.Lock()
	i := slices.IndexFunc(l.by[attempt], func(c *localCall) bool { return c.id == id })
	if i < 0 {
		l.mu.Unlock()
		return integration.LocalCall{}, false
	}
	c := l.by[attempt][i]
	sent := c.sent
	l.mu.Unlock()
	if why := c.call.Live.Refusal(sent); why != "" {
		if c, ok := l.take(attempt, id); ok {
			c.end <- localEnd{why: why}
		}
		return integration.LocalCall{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	c.sent = true
	return c.call, true
}

func (l *localCalls) wasSent(c *localCall) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return c.sent
}

// waiting are the calls under way of attempt, by id, oldest first.
func (l *localCalls) waiting(attempt string) (ids []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.by[attempt] {
		ids = append(ids, c.id)
	}
	return ids
}

// LocalCall hands call to the runner that runs turn now, and waits for what came
// of it: until the answer, the end of ctx, or the end of the turn's attempt,
// which is also how a runner that went away is told (its lease). It sets no limit
// of its own. runner is the runner's name. err is an *integration.Refused.
func (s *Server) LocalCall(ctx context.Context, turn string, call integration.LocalCall) (ans integration.LocalAnswer, runner string, err error) {
	refuse := func(sent bool, why string) (integration.LocalAnswer, string, error) {
		return integration.LocalAnswer{}, runner, &integration.Refused{Why: why, NotSent: !sent}
	}
	changed, stop := s.cfg.Queue.Notify()
	defer stop()
	attempt, runner, ok, err := s.cfg.Queue.TurnAttempt(queue.DefaultTeam, turn)
	switch {
	case err != nil:
		return refuse(false, "the runner of this turn could not be read, so the call was not made; try again")
	case !ok:
		return refuse(false, "no runner runs this turn now, so nothing could call its local server")
	}
	c := s.local.add(attempt, call)
	defer s.local.take(attempt, c.id)
	ended := func(e localEnd) (integration.LocalAnswer, string, error) {
		if e.why != "" {
			return refuse(s.local.wasSent(c), e.why)
		}
		return e.answer, runner, nil
	}
	for {
		select {
		case e := <-c.end:
			return ended(e)
		case <-ctx.Done():
			why := "the call to " + call.Endpoint + " on the runner " + runner
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return refuse(s.local.wasSent(c), why+" was not answered in time")
			}
			return refuse(s.local.wasSent(c), why+" was ended before it answered")
		case <-changed:
			now, _, ok, err := s.cfg.Queue.TurnAttempt(queue.DefaultTeam, turn)
			if err != nil || ok && now == attempt {
				continue
			}
			select {
			case e := <-c.end: // answered just before its attempt ended
				return ended(e)
			default:
			}
			sent := s.local.wasSent(c)
			why := "the runner " + runner + " stopped running this turn before it answered for " + call.Endpoint
			if sent {
				why += "; the call may have been made"
			}
			return refuse(sent, why)
		}
	}
}

// localWaiting are the calls a heartbeat of attempt names to its runner. An older
// runner may still end the turn it held as control was updated (MinProtocol). It
// would not ask again before each request whether the turn was stopped, or knows no
// such call, so each ends here.
func (s *Server) localWaiting(rn queue.Runner, attempt string, protocol int) []string {
	ids := s.local.waiting(attempt)
	if speaks(protocol) {
		return ids
	}
	for _, id := range ids {
		if c, ok := s.local.take(attempt, id); ok {
			c.end <- localEnd{why: "the runner " + rn.Name + " runs an older AgentBus, which cannot call a server on its own machine safely: update AgentBus there"}
		}
	}
	return nil
}

// localNumber reads the attempt's number of a GET.
func localNumber(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("number"))
	return n
}

const noLocalCall = "no such call: nobody waits for it any more"

// readLocalCall answers a runner with one call its attempt's heartbeat named.
func (s *Server) readLocalCall(w http.ResponseWriter, r *http.Request, rn queue.Runner) {
	if _, err := s.cfg.Queue.Current(rn.ID, r.PathValue("id"), localNumber(r)); err != nil {
		s.queueError(w, err)
		return
	}
	call, ok := s.local.read(r.PathValue("id"), r.PathValue("call"))
	if !ok {
		fail(w, http.StatusNotFound, noLocalCall)
		return
	}
	writeJSON(w, http.StatusOK, call)
}

// answerLocalCall takes a call's answer from the runner that holds its attempt.
func (s *Server) answerLocalCall(w http.ResponseWriter, r *http.Request, rn queue.Runner) {
	var b LocalAnswered
	if !decode(r, &b) {
		fail(w, http.StatusBadRequest, "the body must be one JSON object with number and answer")
		return
	}
	if _, err := s.cfg.Queue.Current(rn.ID, r.PathValue("id"), b.Number); err != nil {
		s.queueError(w, err)
		return
	}
	c, ok := s.local.take(r.PathValue("id"), r.PathValue("call"))
	if !ok {
		fail(w, http.StatusNotFound, noLocalCall)
		return
	}
	c.end <- localEnd{answer: b.Answer}
	w.WriteHeader(http.StatusNoContent)
}
