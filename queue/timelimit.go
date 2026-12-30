package queue

import "fmt"

// AgentTurnMinutes is the most minutes a turn no person started may run when
// its request named no limit (timeout_minutes). Fixed: no setting changes it
// (0.7.4). Picked from what agents ran: of 743 turns in the transcripts of
// agents' copy sessions, the median ran 2 minutes, the 99th percentile 53 and
// the longest 138, so 180 stops only a stuck turn (#487, 2026-12-16).
//
// A turn an agent asked for, or one AgentBus started to deliver a result, may
// have nobody watching it: stuck, it would hold its workspace's lane and a
// turns-at-once place until a person pressed Stop. So every such turn job is
// made with a time limit in one place, createAt, which every turn job but a
// retry's goes through; a retry keeps the limit of the turn it continues
// (retry.go copies its spec). The runner ends a turn at Spec.TimeLimit. A
// person's own turns (the cockpit, the command line, an API key) get none.
const AgentTurnMinutes = 180

// startedByAgent says a new turn job of links was started by an agent or by
// AgentBus, not by a person: an agent's token asked for it (Chain.By), it
// carries a result an on delivers (ResultOf), a
// timer started it (Fired), or a step of an automation's run did (Step).
func startedByAgent(links Links) bool {
	return (links.Chain != nil && links.Chain.By != "") || links.ResultOf != nil || links.Fired != nil || links.Step != nil
}

// timeLimitOf is the TimeLimit, in seconds, a new job of kind is made with:
// the request's own when it named one, else AgentTurnMinutes for a turn no
// person started, else none.
func timeLimitOf(kind string, spec Spec, links Links) int64 {
	if kind != KindTurn || spec.TimeLimit > 0 || !startedByAgent(links) {
		return spec.TimeLimit
	}
	return AgentTurnMinutes * 60
}

// TimedOutWhy is how a turn ended by its time limit of limit seconds ended,
// in fixed wording: what a turn's error and a delivered result say.
func TimedOutWhy(limit int64) string {
	switch {
	case limit <= 0:
		return "it ran past its time limit and was stopped"
	case limit == 60:
		return "it ran past its time limit of 1 minute and was stopped"
	case limit%60 == 0:
		return fmt.Sprintf("it ran past its time limit of %d minutes and was stopped", limit/60)
	default:
		return fmt.Sprintf("it ran past its time limit of %d seconds and was stopped", limit)
	}
}
