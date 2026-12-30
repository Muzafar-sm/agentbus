package api

import (
	"fmt"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
)

// sessionScratchOwn is what session's session.created says of scratch own.
func sessionScratchOwn(t *testing.T, e *env, session string) bool {
	t.Helper()
	for _, ev := range kindEvents(t, e, event.SessionCreated) {
		if ev.Session == session {
			return ev.ScratchOwn
		}
	}
	t.Fatalf("no session.created of %s", session)
	return false
}

// A session asked for with scratch own says so on its session.created, and
// every job in its scratch carries it from the record (queue.Spec.ScratchOwn),
// so the first to start there marks the scratch: its first turn, its next,
// and one of a session that shares it by scratch asker. A scratch of a key's
// own with no scratch sent says nothing of it, as today.
func TestScratchOwnIsRecordedForTheMark(t *testing.T) {
	t.Parallel()
	e, grants := scratchEnv(t)
	runnerOf(t, e, machineA)
	code, _, raw := postTurnBody(t, e, `{"agent":"Writer","prompt":"hi","scratch":"own"}`)
	own := startedOf(t, code, raw)
	if !sessionScratchOwn(t, e, own.Session) || !turnJob(t, e, own.Turn).Spec.ScratchOwn {
		t.Fatalf("scratch own: session.created %v, first job %+v", sessionScratchOwn(t, e, own.Session), turnJob(t, e, own.Turn).Spec)
	}
	code, _, raw = postTurnBody(t, e, fmt.Sprintf(`{"session":%q,"prompt":"more"}`, own.Session))
	if sp := turnJob(t, e, startedOf(t, code, raw).Turn).Spec; !sp.ScratchOwn {
		t.Errorf("its next turn: %+v, want scratch own", sp)
	}
	// A session that shares it is in the same scratch, and the mark is the
	// scratch's, so its job carries its owner's scratch own.
	grants["tok_own"] = jobs.TurnGrant(turnJob(t, e, own.Turn))
	code, raw = callAs(t, e, "tok_own", "POST", "/api/v0/turns", `{"agent":"Writer","prompt":"help","scratch":"asker"}`)
	shared := startedOf(t, code, raw)
	if sp := turnJob(t, e, shared.Turn).Spec; string(sp.Scratch) != own.Session || !sp.ScratchOwn || sessionScratchOwn(t, e, shared.Session) {
		t.Errorf("scratch asker: %+v, session.created scratch own %v; want the owner's scratch, marked by its owner's", sp, sessionScratchOwn(t, e, shared.Session))
	}

	code, _, raw = postTurnBody(t, e, `{"agent":"Writer","prompt":"plain"}`)
	plain := startedOf(t, code, raw)
	if sessionScratchOwn(t, e, plain.Session) || turnJob(t, e, plain.Turn).Spec.ScratchOwn {
		t.Errorf("a key's scratch with no scratch sent says scratch own: %+v", turnJob(t, e, plain.Turn).Spec)
	}
}
