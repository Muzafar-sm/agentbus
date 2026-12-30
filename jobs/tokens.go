package jobs

// Turn tokens for runners' turns, minted by control. A runner gets one with
// each turn or review it starts (AttemptStarted.Token), and its agent's tool
// server client sends it from the CLI's environment (harness.ToolsKeyEnv), to
// call control's API through tools (read its request tree, ask other
// agents). The runner never names what the token is for: it names the
// attempt control assigned, and control reads the job's session, request
// tree and access from its own queue.
//
// A token is the runner, the attempt and its number, signed with control's
// turn key (TurnKeys), so control keeps none of them: it works while
// that attempt is current (taken, not ended, its lease not run out) and the
// turn's child runs, across a restart of control too. A key revoked meanwhile
// ends neither: a turn that runs may finish, but sends nothing more (queue/live.go).
//
// The agent's model calls carry a stand-in instead (AttemptStarted.StandIn),
// never the turn token: the stand-in is what sits in the agent's sign-in, its
// key variable or its sign-in file, and the agent sends it on calls that never
// reach AgentBus too. Claude Code 2.1.321 sends its sign-in to api.anthropic.com
// (feature flags, bootstrap, event logging) and agy 1.5.9 to
// www.googleapis.com/oauth2/v2/userinfo and play.googleapis.com (measured
// 2026-11-15). A stand-in is good for one thing only: control's relay swaps it
// for the real credential on the turn's own model calls (relay.go). It is
// refused on control's API, and the turn token is refused on the relay.
//
// A stand-in is the same runner, attempt and number, sealed with control's
// other key (TurnKeys.StandIn), behind a random nonce: it reads as random
// bytes, names nothing to whoever gets it, and lives exactly as long as the
// turn token: while the attempt is current and the turn's child runs, across a
// restart of control.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"

	"github.com/staysup/agentbus/tokenshape"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
)

// TokenPrefix marks a turn token control minted. It is the gateway's, which
// never sends a token with it to a vendor (gateway/own.go).
const TokenPrefix = tokenshape.TokenPrefix

func (s *Server) sign(msg string) string {
	m := hmac.New(sha256.New, s.tokenKey[:])
	m.Write([]byte(msg))
	return hex.EncodeToString(m.Sum(nil))
}

// mint is the token of attempt number of attemptID, taken by runnerID.
func (s *Server) mint(runnerID, attemptID string, number int) string {
	msg := runnerID + "." + attemptID + "." + strconv.Itoa(number)
	tok := TokenPrefix + msg + "." + s.sign(msg)
	knownToken(tok)
	return tok
}

// turnJob is the job of a token's attempt while it is current, and what the
// token may do as a turn token.
func (s *Server) turnJob(tok string) (queue.Job, run.Grant, bool) {
	rest, ok := strings.CutPrefix(tok, TokenPrefix)
	if !ok {
		return queue.Job{}, run.Grant{}, false
	}
	i := strings.LastIndexByte(rest, '.')
	if i < 0 || !hmac.Equal([]byte(rest[i+1:]), []byte(s.sign(rest[:i]))) {
		return queue.Job{}, run.Grant{}, false
	}
	j, g, ok := s.attemptJob(rest[:i])
	if ok {
		knownToken(tok)
	}
	return j, g, ok
}

// attemptJob is the job of the attempt msg names (runner.attempt.number)
// while it is current, and what its turn's token may do.
func (s *Server) attemptJob(msg string) (queue.Job, run.Grant, bool) {
	parts := strings.Split(msg, ".")
	if len(parts) != 3 {
		return queue.Job{}, run.Grant{}, false
	}
	number, err := strconv.Atoi(parts[2])
	if err != nil {
		return queue.Job{}, run.Grant{}, false
	}
	j, _, err := s.cfg.Queue.CurrentAttempt(parts[0], parts[1], number)
	if err != nil {
		return queue.Job{}, run.Grant{}, false
	}
	session := assignedSession(j)
	if session == "" {
		return queue.Job{}, run.Grant{}, false
	}
	// The attempt stays current from the child's exit until the runner reports
	// it finished, which can take seconds. The token and the stand-in must not
	// outlive the child: the engine stores the turn's run.ended once the child
	// has exited and its output is in, before the runner finishes the attempt,
	// so from then on a process the child left behind holds neither. A record
	// read error keeps the turn working, so a transient error never ends a
	// live one.
	if s.cfg.Record != nil {
		if closed, err := s.cfg.Record.TurnClosed(session, j.Turn); err == nil && closed {
			return queue.Job{}, run.Grant{}, false
		}
	}
	// Everything the grant says of the turn is read from its job,
	// the one copy, by the one function that builds a turn's grant: its owner,
	// its mode, its place in the request tree (the tree the job recorded when
	// it was made).
	return j, TurnGrant(j), true
}

// StandInPrefix marks a turn's stand-in credential. It is the gateway's,
// which never sends a token with it to a vendor (gateway/own.go).
const StandInPrefix = tokenshape.StandInPrefix

// TurnKeys are control's two secrets for turns: Turn signs turn tokens, StandIn
// seals stand-ins. The data folder keeps them (cmd/agentbus, turnKeysFile),
// apart from every API key: they sign what control hands a turn, and no key may
// stand in for them (0.6.15).
type TurnKeys struct {
	Turn, StandIn [32]byte
}

func (k TurnKeys) zero() bool { return k == TurnKeys{} }

// TurnKeysOf are keys derived from seed, the same each time: for tests,
// which need control and its runners to agree. Control itself uses
// NewTurnKeys, derived from no key (cmd/agentbus, loadTurnKeys).
func TurnKeysOf(mainToken string) TurnKeys {
	return TurnKeys{
		Turn:    sha256.Sum256([]byte("agentbus runner turn tokens\x00" + mainToken)),
		StandIn: sha256.Sum256([]byte("agentbus runner stand-ins\x00" + mainToken)),
	}
}

// NewTurnKeys are two random keys.
func NewTurnKeys() (TurnKeys, error) {
	var k TurnKeys
	if _, err := rand.Read(k.Turn[:]); err != nil {
		return k, err
	}
	_, err := rand.Read(k.StandIn[:])
	return k, err
}

// standInSealer seals stand-ins with key, never the key that signs turn
// tokens.
func standInSealer(key [32]byte) cipher.AEAD {
	b, err := aes.NewCipher(key[:])
	if err != nil {
		panic("jobs: AES with a 32-byte key: " + err.Error())
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		panic("jobs: GCM: " + err.Error())
	}
	return a
}

// standIn is the stand-in credential of attempt number of attemptID, taken
// by runnerID: a fresh one each call, every one good while the attempt is
// current and the turn's child runs. Empty when no random nonce could be read.
func (s *Server) standIn(runnerID, attemptID string, number int) string {
	nonce := make([]byte, s.sealer.NonceSize(), s.sealer.NonceSize()+64)
	if _, err := rand.Read(nonce); err != nil {
		return ""
	}
	msg := runnerID + "." + attemptID + "." + strconv.Itoa(number)
	tok := StandInPrefix + hex.EncodeToString(s.sealer.Seal(nonce, nonce, []byte(msg), []byte(StandInPrefix)))
	knownToken(tok)
	return tok
}

// standInJob is the job of a stand-in's attempt while it is current and the
// turn's child runs. A turn token, an ended attempt's stand-in, or one control
// did not seal is not one.
func (s *Server) standInJob(tok string) (queue.Job, bool) {
	rest, ok := strings.CutPrefix(tok, StandInPrefix)
	if !ok {
		return queue.Job{}, false
	}
	b, err := hex.DecodeString(rest)
	if err != nil || len(b) < s.sealer.NonceSize() {
		return queue.Job{}, false
	}
	n := s.sealer.NonceSize()
	msg, err := s.sealer.Open(nil, b[:n], b[n:], []byte(StandInPrefix))
	if err != nil {
		return queue.Job{}, false
	}
	j, _, ok := s.attemptJob(string(msg))
	if ok {
		knownToken(tok)
	}
	return j, ok
}

// TurnTokenEnded says tok is a turn token control minted that no longer
// works: its turn's child exited, its turn ended, or another attempt replaced
// it.
func (s *Server) TurnTokenEnded(tok string) bool {
	rest, ok := strings.CutPrefix(tok, TokenPrefix)
	if !ok {
		return false
	}
	i := strings.LastIndexByte(rest, '.')
	if i < 0 || !hmac.Equal([]byte(rest[i+1:]), []byte(s.sign(rest[:i]))) || len(strings.Split(rest[:i], ".")) != 3 {
		return false
	}
	_, _, live := s.turnJob(tok)
	return !live
}

// TurnGrant says what a runner turn's token may do on the API, while its
// attempt is current and the turn's child runs. ok is false for any other
// token.
func (s *Server) TurnGrant(tok string) (run.Grant, bool) {
	_, g, ok := s.turnJob(tok)
	return g, ok
}

// assignedSession is the session control assigned a job when it made it: a
// turn's own. Any other job (a folder's check) has none. B15: a review is a normal
// turn, so it has no separate review session.
func assignedSession(j queue.Job) string {
	if j.Kind == queue.KindTurn {
		return j.Session
	}
	return ""
}
