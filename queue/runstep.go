package queue

// The turns of an automation's run (api/reactor.go). A step's turn is made as
// any asked turn is (Asked), under a key fixed by the run and the step, so one
// step never starts two; its job names the step (Links.Step), which is how the
// turn is found again from the step, and the step from the turn. The run
// itself is control's record's, and nothing of it is kept here.

import (
	"database/sql"
	"errors"
	"fmt"
)

// Step is a step of a run of an automation, as a job names it.
type Step struct {
	Automation string `json:"automation"`
	Run        string `json:"run"`
	Step       string `json:"step"`
}

// StepAsk is the step a turn is asked for by. Open is asked in the job's own
// write, and its error makes no job: ErrRunEnded once the run has ended. A run
// is stopped under the same lock (WithLive), so of a stop and a step's turn
// one is always first, and a stopped run is never left with a turn nobody
// stops.
type StepAsk struct {
	Step
	Open func() error
	// From is the run, with all it is below, its via and its keys (carries.go).
	From Cause
}

// ErrRunEnded: the run has ended, so its step starts no turn; or it was stopped,
// and nothing that carries it is made (carries.go).
var ErrRunEnded = errors.New("queue: the automation's run has ended")

// StepScope is the scope of the idempotency keys of run's steps (Asked.Scope).
// No caller's scope is one.
func StepScope(run string) string { return "run/" + run }

// RunStopped says whether a run of an automation was stopped, from control's
// record.
type RunStopped func(run string) (bool, error)

// ReadRunStoppedWith sets how the queue reads that a run was stopped. Without
// it no work is refused for one.
func (q *Queue) ReadRunStoppedWith(r RunStopped) { q.runStopped = r }

// StepTurn is the turn job step s started, found by the key its call carried
// (idem, in StepScope): the turn that goes on with it when its vendor could
// not be reached (retry.go). found is false when it started none.
func (q *Queue) StepTurn(team string, s Step, idem string) (j Job, found bool, err error) {
	var id string
	err = q.rd.QueryRow(`SELECT COALESCE((SELECT c.id FROM jobs c INDEXED BY jobs_session
			WHERE c.session = f.session AND c.team = f.team AND c.kind = f.kind AND json_extract(c.links, '$.retry.first') = f.turn
			ORDER BY c.rowid DESC LIMIT 1), f.id)
		FROM jobs f WHERE f.team = ? AND f.idem_scope = ? AND f.idem_key = ?`, team, StepScope(s.Run), idem).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("queue: read a step's turn: %w", err)
	}
	j, err = q.Get(team, id)
	return j, err == nil, err
}

// LastReply is the last reply of turn job j, a command's its output (replyOf).
func (q *Queue) LastReply(j Job) (string, error) { return q.replyOf(j) }

// RunResult is a run's result on its way to a session.
type RunResult struct {
	Automation, Run string
	// Maker is the turn that started the run, or added what did, whose session
	// hears it.
	Maker Maker
	// Prompt is the notice.
	Prompt string
}

// DeliverRun queues the turn that carries r to its session, on the agent of
// the session, once: a second call finds the first's turn. why says that it never will be
// delivered. A full queue is ErrFull, to try again later. to and
// agent are FireOns'.
func (q *Queue) DeliverRun(team string, r RunResult, to func(session string) (DeliverTo, bool, error), agent AgentOf) (why string, err error) {
	key := ResultKey("automation", r.Run, r.Maker.Session)
	// Made before, by a call whose end was not recorded: whatever has changed
	// since, such as the session's agent, it is that delivery.
	if made, err := q.HasAskedKey(team, Asked{Key: key}); err != nil || made {
		return "", err
	}
	if to != nil {
		if _, there, err := to(r.Maker.Session); err != nil {
			return "", err
		} else if !there {
			return "the session it goes to is not in the record, so the result was not delivered", nil
		}
	}
	d := delivery{key: key, prompt: r.Prompt,
		of: ResultOf{Kind: ResultAutomation, Automation: r.Automation, Run: r.Run}}
	_, why, err = q.deliver(team, r.Maker.Session, r.Maker, d, to, agent, nil)
	return why, err
}

// ResultAutomation is ResultOf.Kind of a run's result.
const ResultAutomation = "automation"
