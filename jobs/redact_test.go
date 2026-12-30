package jobs

import (
	"crypto/rand"
	"encoding/hex"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/redact"
)

// r3#6: a runner token control gives out, enrolled or signed in, is a known
// value from then on.
func TestRunnerTokenIsKnown(t *testing.T) {
	e := enroll(t, newServer(t), 1)
	if !redact.Known.Knows(e.Token) {
		t.Fatal("an enrolled runner's token is not known")
	}
	srv, _, _ := loginEnv(t, filepath.Join(t.TempDir(), "jobs.db"), newClock())
	l := startLogin(t, srv)
	if !redact.Known.Knows(l.Token) {
		t.Fatal("a sign-in's token is not known")
	}
}

// Codex round 5, #5: a runner's token control accepts is known from then on
// and never forgotten, though control did not mint it in this process (a
// runner enrolled before a restart): its first call teaches control the token.
func TestAcceptedRunnerTokenIsPinned(t *testing.T) {
	srv, q := newServerQ(t)
	// A new token each run: the known values are the process's, so a fixed
	// one would be known already on a second run (-count=2).
	tok := "abr_FAKEbeforeRestart" + queue.NewID("")
	if _, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken(tok), nil); err != nil {
		t.Fatal(err)
	}
	if redact.Known.Knows(tok) {
		t.Fatal("known before any call: the test would prove nothing")
	}
	send(t, srv, tok, "POST", "/api/v0/runner/heartbeat", map[string]any{}, nil)
	for i := range 2 * redact.MaxKnownBytes / redact.MaxKnownLen {
		redact.Known.Remember(filler(i))
	}
	if !redact.Known.Knows(tok) {
		t.Fatal("the accepted token is not known, or was forgotten")
	}
}

// filler is a distinct value of MaxKnownLen bytes, i below 17576.
func filler(i int) string {
	return string([]byte{byte('a' + i%26), byte('a' + i/26%26), byte('a' + i/676%26), '0'}) + strings.Repeat("Q", redact.MaxKnownLen-4)
}

// Codex round 4, #5: a sign-in control refuses adds nothing to the known
// values, so a caller with no token cannot grow them.
func TestRefusedLoginRemembersNothing(t *testing.T) {
	srv, _, _ := loginEnv(t, filepath.Join(t.TempDir(), "jobs.db"), newClock())
	for range queue.MaxPendingLogins {
		startLogin(t, srv)
	}
	before := redact.Known.Bytes()
	for range 50 {
		if code := send(t, srv, "", "POST", "/api/v0/runner/login", EnrollRequest{Name: "x", Capacity: 1, Protocol: ProtocolVersion}, nil); code != 429 {
			t.Fatalf("%d, want 429", code)
		}
	}
	if after := redact.Known.Bytes(); after != before {
		t.Fatalf("refused sign-ins added %d bytes", after-before)
	}
}

// runningAttempt is a server, and a runner's attempt it has started.
func runningAttempt(t *testing.T) (*Server, queue.Runner, queue.Attempt) {
	t.Helper()
	q, err := openQueue(filepath.Join(t.TempDir(), "jobs.db"), nil, "own_0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { q.Close() })
	s, err := New(Config{Queue: q, TurnKeys: TurnKeysOf(mainTok), EnrollToken: enrollTok})
	if err != nil {
		t.Fatal(err)
	}
	rn, err := q.RegisterRunner(queue.DefaultTeam, "r", nil, queue.HashToken("abr_"+queue.NewID("")), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := q.Create(queue.DefaultTeam, queue.KindTurn, "", queue.Spec{Harness: "claude", AgentID: "claude", AgentBox: "asker", Folder: "/x", Prompt: "hi"}, queue.Links{}); err != nil {
		t.Fatal(err)
	}
	_, a, ok, err := q.Take(rn.ID, 30*time.Second, queue.LaneInteractive)
	if err != nil || !ok {
		t.Fatalf("take: %v %v", ok, err)
	}
	if _, _, err := q.Start(rn.ID, a.ID, a.Number, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	return s, rn, a
}

// crowd remembers newer values past the set's bound, so whatever was only
// remembered, not pinned, is forgotten.
func crowd() {
	for i := range 2 * redact.MaxKnownBytes / redact.MaxKnownLen {
		redact.Known.Remember(filler(i))
	}
}

// Codex round 6, P2 #1: a turn token or stand-in control accepts is known from
// then on and never forgotten, though this process did not mint it (a turn
// that ran across a control restart). Both are made here as control signs
// them, without mint or standIn, which would make them known already.
func TestAcceptedTurnTokenIsPinned(t *testing.T) {
	s, rn, a := runningAttempt(t)
	msg := rn.ID + "." + a.ID + "." + strconv.Itoa(a.Number)
	tok := TokenPrefix + msg + "." + s.sign(msg)
	nonce := make([]byte, s.sealer.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}
	stand := StandInPrefix + hex.EncodeToString(s.sealer.Seal(nonce, nonce, []byte(msg), []byte(StandInPrefix)))
	for _, v := range []string{tok, stand} {
		if redact.Known.Knows(v) {
			t.Fatal("known before any use: the test would prove nothing")
		}
	}
	if _, ok := s.TurnGrant(tok); !ok {
		t.Fatal("the turn token was refused")
	}
	if _, ok := s.standInJob(stand); !ok {
		t.Fatal("the stand-in was refused")
	}
	crowd()
	if !redact.Known.Knows(tok) {
		t.Error("the accepted turn token is not known, or was forgotten")
	}
	if !redact.Known.Knows(stand) {
		t.Error("the accepted stand-in is not known, or was forgotten")
	}
}

// Codex round 6, P2 #2: the tokens control mints for a turn are kept until
// the process stops, however many newer values come after them.
func TestMintedTokensArePinned(t *testing.T) {
	s, rn, a := runningAttempt(t)
	tok := s.mint(rn.ID, a.ID, a.Number)
	stand := s.standIn(rn.ID, a.ID, a.Number)
	crowd()
	for what, v := range map[string]string{"a turn token": tok, "a stand-in": stand} {
		if !redact.Known.Knows(v) {
			t.Errorf("%s was forgotten", what)
		}
	}
}

// Codex round 7, P2 #2: a pending sign-in's token control accepts is a known
// value, though this process did not start the sign-in (a control restart).
// It is remembered, not pinned: anyone can start a sign-in (SECURITY.md).
func TestAcceptedSigninTokenIsKnown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	srv, _, q := loginEnv(t, path, newClock())
	l := startLogin(t, srv)
	srv.Close()
	q.Close()
	crowd() // a pending sign-in's token is only remembered, so this forgets it, as a restart would
	if redact.Known.Knows(l.Token) {
		t.Fatal("known before any use: the test would prove nothing")
	}
	again, _, _ := loginEnv(t, path, newClock())
	if st := loginState(t, again, l.Token); st != queue.LoginPending {
		t.Fatalf("state %q, want pending", st)
	}
	if !redact.Known.Knows(l.Token) {
		t.Fatal("the accepted sign-in token is not known")
	}
}
