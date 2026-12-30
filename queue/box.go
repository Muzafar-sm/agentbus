package queue

// Whether a turn runs with no box (DESIGN_one_permission_system.md, section 4).
//
// Every turn runs in the box, a wall its runner builds around its processes.
// A turn runs with none only when three things hold:
//
//   - it works in the folder as it is, or in scratch, which holds nothing of
//     the person's;
//   - its agent asks (Spec.AgentBox): a saved agent by its box: none, frozen
//     on the job as its mode is; a command, and an agent of box: asker, as
//     whoever asks runs (askedBox);
//   - the key it acts with allows it (policy.BoxAsk).
//
// The key is read once, in Start, by the very lines the attempt is pinned with
// (pinLines): a running turn keeps what it started with, and a change of the
// key holds from the next turn. A turn whose key says no ends failed there,
// with the line named. Control ends it, not the runner, so a runner of any
// version starts nothing.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/policy"
)

// NoBox says a job of kind with spec is a turn that asks for no box where one
// may go without. Anything else, a job that says nothing included, is not. In
// a boxed scratch (Spec.ScratchBoxed) nothing goes without: a command runs in
// the box there, and what cannot is refused at its start (scratchRefusal).
func NoBox(kind string, spec Spec) bool {
	return kind == KindTurn && spec.AgentBox == policy.BoxNone && !spec.ScratchBoxed && (spec.Scratch != "" || InFolder(kind, spec))
}

// The refusals of a boxed scratch, each naming scratch own as the way on.
// Fixed wording.
const (
	scratchBoxedAgent = "this session's scratch runs everything in the box: it was asked for with scratch: own, and its first agent ran in the box. " +
		"This agent asks to run with no box (box: none). Put the agent back in the box, or ask it with scratch: own, which gives it an empty scratch of its own where it may run with no box"
	scratchBoxedOther = "this session's scratch runs everything in the box (it was asked for with scratch: own), and this work runs with no box. " +
		"Send a command again with run_command, which runs it in the box, or ask for the work with scratch: own, which gives it a scratch of its own"
)

// scratchRefusal is why a job of kind with spec, in a boxed scratch, cannot
// start there, "" when it may: the one decision of every kind of job in such
// a scratch. A turn runs in the box (NoBox), but for an agent that asks for
// none: an agent's own box is never swapped for another. A removal of the
// scratch starts no process. Every other kind is refused: an exec job (the
// run_command of a build before 0.7) runs with no box, and no other kind
// belongs in a scratch.
func scratchRefusal(kind string, spec Spec) string {
	switch {
	case !spec.ScratchBoxed, kind == KindRemove:
		return ""
	case kind == KindTurn && (isCommand(spec) || spec.AgentBox != policy.BoxNone):
		return ""
	case kind == KindTurn:
		return scratchBoxedAgent
	}
	return scratchBoxedOther
}

// isCommand says a turn of spec runs a command line and no model (the shell,
// harness.Info.NoModel). It is no agent's: it has no row, no mode and no key of
// its own, and what an agent's row would say of it is its caller's (callerKey,
// askedBox).
func isCommand(spec Spec) bool {
	h, ok := harness.Get(spec.Harness)
	return ok && h.Info().NoModel
}

// commandOf is spec, a command's asked for with links l, as it may run: on its
// caller's key (callerKey), in its caller's box (askedBox), and in the wall that
// follows.
func commandOf(tx *sql.Tx, team string, spec Spec, l Links) (Spec, error) {
	var err error
	if spec.AgentKey, err = callerKey(tx, team, l); err != nil {
		return spec, err
	}
	if spec.AgentBox, err = askedBox(tx, team, spec, l); err != nil {
		return spec, err
	}
	spec.Wall = WallOf(KindTurn, spec)
	return spec, nil
}

// callerKey is the key a command acts with: that of whoever asks for it with
// links l, the asking turn's (an on's maker is one that asks), or the API key,
// or the root for the person with none. ErrNoAgentKey when none is found: such
// a command is never made, so it never runs on a wider key in its place.
func callerKey(db rowReader, team string, l Links) (key string, err error) {
	switch turn := askerTurn(l); {
	case turn != "":
		key, err = keyOfTurn(db, team, turn)
	case l.MadeBy != "":
		key, err = actingKey(db, team, l.MadeBy)
	default:
		key, err = actingKey(db, team, l.KeyID)
	}
	if err == nil && key == "" {
		err = ErrNoAgentKey
	}
	return key, err
}

// askedBox is the box a new turn of spec asks for with links l, and the one place
// that is decided. The rule: a command runs in its caller's box, so a turn in the
// box cannot step out of it by handing a command over; and so does an agent whose
// box is asker. A caller is in the box when it is a turn that runs in it; the
// person has none. A command asks for none only when the caller's key, the one it
// acts with (spec.AgentKey), allows that too. Any other agent asks as it is saved.
func askedBox(db rowReader, team string, spec Spec, l Links) (string, error) {
	command := isCommand(spec)
	if !command && spec.AgentBox != policy.BoxAsker {
		return spec.AgentBox, nil
	}
	if turn := askerTurn(l); turn != "" {
		var kind, raw string
		err := db.QueryRow(`SELECT kind, spec FROM jobs WHERE team = ? AND turn = ?`, team, turn).Scan(&kind, &raw)
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil // an asker no job holds: the box
		}
		if err != nil {
			return "", fmt.Errorf("queue: read job: %w", err)
		}
		var asker Spec
		if json.Unmarshal([]byte(raw), &asker) != nil || !NoBox(kind, asker) {
			return "", nil
		}
	}
	if !command {
		return policy.BoxNone, nil
	}
	chain, err := chainOf(db, team, spec.AgentKey)
	if err != nil && !errors.Is(err, ErrTreeRevoked) {
		return "", err
	}
	if !policy.Decide(chain, policy.BoxAsk()).Allow {
		return "", nil
	}
	return policy.BoxNone, nil
}

// decideBox says whether turn job j may start by chain, its key's: yes for one
// in the box, else what the key says of running with none.
func decideBox(j Job, chain []policy.Link) policy.Decision {
	if !NoBox(j.Kind, j.Spec) {
		return policy.Decision{Allow: true}
	}
	return policy.Decide(chain, policy.BoxAsk())
}

// refuseBox ends turn job j, taken by attempt a and not started, as failed: its
// key does not let it run with no box, and d names the line. It never runs in
// the box instead: that would hide the refusal. Its turn.ended is written from
// the job, as every end no runner sent is (jobs.RecordTurnEnds).
func refuseBox(tx *sql.Tx, a Attempt, j Job, d policy.Decision, now time.Time) error {
	why := "the agent asks to run with no box (box: " + policy.BoxNone + "), and its key does not allow it: " + d.Line() +
		". Change the key's policy, or take the box setting off the agent"
	if isCommand(j.Spec) {
		why = "the command was asked for with no box, and the key it acts with, its caller's, no longer allows that: " + d.Line() + ". Send it again, and it runs in the box"
	}
	return refuseStart(tx, a, j, why, now)
}

// refuseStart ends job j, taken by attempt a and not started, as failed for
// the box, with why: refuseBox's end, and a boxed scratch's (scratchRefusal).
func refuseStart(tx *sql.Tx, a Attempt, j Job, why string, now time.Time) error {
	res, _ := json.Marshal(Result{Refused: why, Status: 403})
	if _, err := tx.Exec(`UPDATE attempts SET state = ?, ended = ?, reason = ?, result = ? WHERE id = ?`,
		Failed, nanos(now), ReasonNoBox, string(res), a.ID); err != nil {
		return fmt.Errorf("queue: write attempt: %w", err)
	}
	if _, err := tx.Exec(`UPDATE jobs SET state = ?, reason = ?, result = ?, updated = ?, ended = ? WHERE id = ?`,
		Failed, ReasonNoBox, string(res), nanos(now), nanos(now), j.ID); err != nil {
		return fmt.Errorf("queue: write job: %w", err)
	}
	return committed{ErrStale}
}
