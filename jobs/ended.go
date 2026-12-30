package jobs

// turn.ended: control's one record that a turn job ended, whatever its outcome.
// A reactor (the delivery, queue.FireOns) reads it to learn a turn ended from
// the record rather than from the scheduler's jobs table (C0, DESIGN_C0 §1).
//
// It is written in two places, both idempotent by the job's id (endedID), so
// the two never store a second and a crash loses no delivery:
//   - the finisher, as it ends a turn job (endAccepted), for the prompt path;
//   - the sweep's reconciler (RecordTurnEnds), at startup and each tick, for
//     the ends that do not go through the finisher — a lost runner, a cancel —
//     and for any the finisher wrote to jobs.db but could not append before a
//     stop. jobs.db and the record are two files, so the reconciler closes that
//     window: it walks ended turn jobs and appends any turn.ended still missing.

import (
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// appender is the slice of the record turn.ended needs: one idempotent append.
type appender interface {
	AppendOnce(e event.Event) (bool, error)
}

// endedID is the fixed id of a turn job's turn.ended, so a write done twice
// (the finisher and the reconciler, or a retry) stores it once.
func endedID(jobID string) string { return "evt_tn_" + jobID }

// recordTurnEnded appends turn.ended for turn job j ending in state (one of
// finished, failed, stopped) with reason, at now. It is a no-op for a job that
// is not a turn or never got a turn id (nothing to deliver). AppendOnce makes
// it idempotent by endedID; stored says whether this call wrote it.
//
// turn.ended carries NO session, on purpose: it is control's reactor-trigger
// record, keyed on the turn, not part of a session's event stream. A session is
// established by run.started / turn.started, never by a turn.ended. So a
// turn refused before it ever ran (no such session, missing agent) cannot
// conjure a phantom session or shift a real one's snapshot, because every
// session-derived view keys on the session and this event has none (review P1,
// 2026-11-19). FireOns finds it by turn (store.TurnEnded), which needs no
// session.
//
// It names the job's session in JobSession instead: the one control gave the
// job when it made it, never a runner's word. JobSession is no session
// column, so it makes no session appear.
//
// An exec job (a command an agent handed to AgentBus) gets command.ended in
// its place, from the same two writers: result is the job's result (the
// finish's, as the finisher ends it), read for the exit code and output.
//
// It carries the job's end number (EndSeq), the queue's order of ends, and
// its state is the turn's (queue.TurnState): completed, failed or canceled.
func recordTurnEnded(rec appender, j queue.Job, result []byte, state, reason string, now time.Time) (stored bool, err error) {
	if j.Turn == "" {
		return false, nil
	}
	switch j.Kind {
	case queue.KindTurn:
		// A continue that was dropped says it was not needed, and why
		// (queue/retry.go).
		if reason == queue.ReasonSuperseded || reason == queue.ReasonNotContinued {
			if r, _ := queue.ReadResult(result); r.Error != "" {
				reason = r.Error
			}
		}
		// One refused because a key ended says so, and one whose key does not
		// let it run with no box names the line (queue/box.go).
		if reason == queue.ReasonRevoked || reason == queue.ReasonNoBox {
			if r, _ := queue.ReadResult(result); r.Refused != "" {
				reason += ": " + r.Refused
			}
		}
		ws, mode := placeOf(j)
		return rec.AppendOnce(event.Event{ID: endedID(j.ID), Kind: event.TurnEnded, Time: now,
			Turn: j.Turn, JobSession: j.Session, JobWorkspace: ws, State: state, Error: reason, AgentID: j.Spec.AgentID, Origin: jobOrigin(j),
			Message: j.Links.Message, EndSeq: j.EndSeq, KeyID: j.Links.KeyID, KeyName: j.Links.KeyName, SignIn: signInOf(j), AgentKeyID: j.Spec.AgentKey, Policy: mode})
	case queue.KindExec:
		return rec.AppendOnce(commandEnded(j, result, state, reason, now))
	}
	return false, nil
}

// commandEnded is exec job j's command.ended: its command and how it ended,
// from result.
func commandEnded(j queue.Job, result []byte, state, reason string, now time.Time) event.Event {
	r, _ := queue.ReadResult(result)
	c := &event.Command{ID: j.Turn, Line: j.Spec.Command, Output: r.Output, OutputBytes: r.OutputBytes,
		TimedOut: r.TimedOut, DurationMS: r.DurationMS}
	if r.ExitCode != nil {
		c.ExitCode = *r.ExitCode
	}
	why := reason
	if msg := r.Refused; msg != "" {
		why = msg
	} else if r.Error != "" {
		why = r.Error
	}
	e := event.Event{ID: commandEndedID(j.ID), Kind: event.CommandEnded, Time: now, Turn: j.Turn, State: state,
		Error: why, Command: c}
	if ch := j.Links.Chain; ch != nil && ch.By != "" {
		e.Origin = &event.Origin{Kind: event.OriginAsked, Session: ch.BySession, Turn: ch.By}
	}
	return e
}

// commandEndedID is the fixed id of an exec job's command.ended.
func commandEndedID(jobID string) string { return "evt_cn_" + jobID }

// TurnEndedGrace is how long the reconciler leaves a just-ended turn to the
// finisher's own prompt turn.ended before it would write one itself. It only
// backfills ends older than this (and the ends the finisher never writes: a
// lost runner, a cancel), so the two writers never race on the same job and the
// reconciler never writes turn.ended in the window of an unrelated request.
const TurnEndedGrace = 5 * time.Second

// RecordTurnEnds appends turn.ended for ended turn jobs that ended at or before
// atOrBefore, oldest end first, from after (nil to start at the first). It
// returns how many it stored, and the last ended turn job it reached, to pass
// back as after next time: the sweep walks forward, and startup (after nil)
// walks every ended turn job once. It is idempotent — a job whose turn.ended is
// already in the record is appended again as a no-op (AppendOnce), so a
// repeated or reset after costs a lookup, never a double — which is why it is
// safe as the backstop for the finisher's window and for ends that never reach
// the finisher. atOrBefore is the finisher's head start (TurnEndedGrace).
func RecordTurnEnds(q *queue.Queue, rec appender, after *queue.Job, atOrBefore time.Time, limit int) (int, *queue.Job, error) {
	list, err := q.EndedTurns(after, atOrBefore, limit)
	if err != nil {
		return 0, after, err
	}
	n := 0
	last := after
	for i := range list {
		j := list[i]
		stored, err := recordTurnEnded(rec, j, j.Result, queue.TurnState(j.State), j.Reason, endedAt(j))
		if err != nil {
			return n, last, err
		}
		if stored {
			n++
		}
		last = &list[i]
	}
	return n, last, nil
}

// placeOf is the workspace and the mode an event of turn job j names: neither
// for a session with no folder, whose job names its scratch there.
func placeOf(j queue.Job) (ws, mode string) {
	if j.Spec.Scratch != "" {
		return "", ""
	}
	return string(j.Spec.Workspace), modeOf(j)
}
