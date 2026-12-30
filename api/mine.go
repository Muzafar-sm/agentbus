package api

import (
	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
)

// withMine sets mine on each of sessions for caller c: whether the key c acts
// with (an agent's key for a turn) started it. It is the one rule, for the list
// and the single session, and it reads the queue twice for the whole page,
// never once per row: the keys whose sessions are c's own (queue.Starters), and
// the first turn's key of each session that names no owners. Nothing is kept:
// the answer is the caller's.
//
// Who started a session, in order: the key on its session.created (owners),
// when no turn opened it; for one from before 0.7.6, the key that asked for its
// first turn; for one from before there were keys, the first key. A session a
// turn, an automation's step or a command began is no one's: it has an origin,
// or the agent shell, as a client tells them apart.
func (a *API) withMine(c *caller, sessions []*Session) error {
	if a.cfg.Queue == nil || len(sessions) == 0 {
		return nil
	}
	var older []string
	for _, s := range sessions {
		if began(s) && len(s.OwnerKeys) == 0 {
			older = append(older, s.ID)
		}
	}
	firsts, err := a.cfg.Queue.FirstTurnKeys(queue.DefaultTeam, older)
	if err != nil {
		return err
	}
	own, err := a.cfg.Queue.Starters(queue.DefaultTeam, c.Acts)
	if err != nil {
		return err
	}
	for _, s := range sessions {
		s.Mine = false
		if !began(s) {
			continue
		}
		by := s.OwnerKeys
		if len(by) == 0 {
			by = []string{firsts[s.ID]}
			if by[0] == "" {
				by[0] = own.First
			}
		}
		for _, k := range by {
			if own.Keys[k] {
				s.Mine = true
			}
		}
	}
	return nil
}

// began says a key began s itself: no turn, step of an automation or command
// did. A client tells those apart by origin and agent, and mine agrees.
func began(s *Session) bool {
	return s.Origin == nil && s.AgentID != harness.Shell
}
