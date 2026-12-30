package jobs

import (
	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// jobOrigin is control's request-tree fact, including for a turn that never
// started. Every forwarded event uses it rather than a runner's claim.
func jobOrigin(j queue.Job) *event.Origin {
	switch l := j.Links; {
	case l.Retry != nil:
		return &event.Origin{Kind: event.OriginRetry, Session: j.Session, Turn: l.Retry.Of}
	case l.ResultOf != nil:
		return &event.Origin{Kind: event.OriginResult, Session: l.ResultOf.Session, Turn: l.ResultOf.Turn,
			TurnKind: l.ResultOf.Kind, Agent: l.ResultOf.Agent, ReplyTo: l.ResultOf.ReplyTo,
			Automation: l.ResultOf.Automation, Run: l.ResultOf.Run}
	case l.Fired != nil:
		return &event.Origin{Kind: event.OriginOn, On: l.Fired.On, Due: &l.Fired.Due}
	case l.Step != nil:
		return event.StepOrigin(l.Step.Automation, l.Step.Run, l.Step.Step, l.AskedIn(), l.AskedBy())
	case l.Chain != nil && l.Chain.By != "":
		return &event.Origin{Kind: event.OriginAsked, Session: l.Chain.BySession, Turn: l.Chain.By}
	}
	return nil
}
