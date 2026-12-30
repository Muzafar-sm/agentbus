//go:build integration

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// xTimer is a timer as GET /api/v0/ons lists it.
type xTimer struct {
	ID      string
	Event   string
	At      string
	Session string
	Due     time.Time
	Skipped *struct{ Reason string }
}

func (x *xproc) hasTimer(id string) bool {
	x.t.Helper()
	code, raw := x.get("/api/v0/ons")
	var l struct{ Ons []xTimer }
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		x.t.Fatalf("GET /api/v0/ons: %d %s", code, raw)
	}
	for _, o := range l.Ons {
		if o.ID == id {
			return true
		}
	}
	return false
}

func (x *xproc) timer(id string) xTimer {
	x.t.Helper()
	code, raw := x.get("/api/v0/ons")
	var l struct{ Ons []xTimer }
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		x.t.Fatalf("GET /api/v0/ons: %d %s", code, raw)
	}
	for _, o := range l.Ons {
		if o.ID == id {
			return o
		}
	}
	x.t.Fatalf("no timer %s: %s", id, raw)
	return xTimer{}
}

// timerTurns are the turns timer id started, as GET /api/v0/turns lists them.
func (x *xproc) timerTurns(id string) (out []string) {
	x.t.Helper()
	code, raw := x.get("/api/v0/turns")
	var l struct {
		Turns []struct {
			ID     string
			Origin *event.Origin
		}
	}
	if code != 200 || json.Unmarshal(raw, &l) != nil {
		x.t.Fatalf("GET /api/v0/turns: %d %s", code, raw)
	}
	for _, turn := range l.Turns {
		if o := turn.Origin; o != nil && o.Kind == event.OriginOn && o.On == id {
			out = append(out, turn.ID)
		}
	}
	return out
}

// A timer, across control and a runner process of its own. It fires with no
// runner there and control is stopped before one takes the turn: the turn runs
// once, after. Control is stopped across the next due time: no turn starts, and
// the record says it was missed. The one after starts a turn again.
func TestXProcATimer(t *testing.T) {
	t.Parallel()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	boxAgent(t, x, "Writer", "")
	x.setAgentEnv("ABTEST_FAKE_STDOUT=done")
	code, raw := x.get("/api/v0/keys")
	var keys struct {
		Keys []struct {
			ID     string
			Agent  string
			MadeBy string `json:"made_by"`
		}
	}
	if code != 200 || json.Unmarshal(raw, &keys) != nil {
		t.Fatalf("keys: %d %s", code, raw)
	}
	root := ""
	for _, k := range keys.Keys {
		if k.MadeBy == "" && k.Agent == "" {
			root = k.ID
		}
	}
	code, raw = x.post("/api/v0/ons", map[string]any{"every": "2h", "key": root, "turn": map[string]any{"agent": "Writer", "prompt": "look"}})
	var made xTimer
	if code != 201 || json.Unmarshal(raw, &made) != nil || made.Event != queue.OnTimer {
		t.Fatalf("make a timer: %d %s", code, raw)
	}
	// to moves control's clock to at.
	to := func(at time.Time) { moveClockOn(t, clock, at.Sub(time.Now())) }

	to(made.Due)
	waitFor(t, "the due timer starts a turn", func() bool { return len(x.timerTurns(made.ID)) == 1 })
	x.whileStopped(func() {})
	x.addRunner("far")
	first := x.timerTurns(made.ID)
	if len(first) != 1 {
		t.Fatalf("after a restart the timer has started %v", first)
	}
	if state, why := waitEndedState(t, x, first[0]); state != queue.TurnCompleted {
		t.Fatalf("its turn ended %s %q", state, why)
	}
	for _, e := range x.onControl(event.TurnStarted) {
		if e.Turn == first[0] && (e.Origin == nil || e.Origin.Kind != event.OriginOn || e.Origin.Due == nil || !e.Origin.Due.Equal(made.Due)) {
			t.Errorf("turn.started's origin: %+v", e.Origin)
		}
	}

	second := x.timer(made.ID).Due
	x.whileStopped(func() { to(second.Add(5 * time.Minute)) })
	// The queue keeps the skip first, and the record's event is written from it.
	waitFor(t, "the missed due time is skipped", func() bool { return len(x.onControl(event.OnSkipped)) > 0 })
	skips := x.onControl(event.OnSkipped)
	if s := x.timer(made.ID).Skipped; s == nil || s.Reason != queue.SkipMissed || len(skips) != 1 || skips[0].On == nil || skips[0].On.Reason != queue.SkipMissed || !skips[0].On.Due.Equal(second) {
		t.Fatalf("on.skipped: %+v", skips)
	}
	if n := len(x.timerTurns(made.ID)); n != 1 {
		t.Fatalf("%d turns after a missed due time, want the first alone", n)
	}

	third := x.timer(made.ID).Due
	if !third.Equal(second.Add(2 * time.Hour)) {
		t.Errorf("next due %s, want %s", third, second.Add(2*time.Hour))
	}
	to(third)
	waitFor(t, "the timer goes on", func() bool { return len(x.timerTurns(made.ID)) == 2 })
	for _, turn := range x.timerTurns(made.ID) {
		if state, why := waitEndedState(t, x, turn); state != queue.TurnCompleted {
			t.Errorf("turn %s ended %s %q", turn, state, why)
		}
	}
}

// A one-time timer, across control and a runner process of its own:
//   - a turn sets a timer that wakes its own session at a given time, and no
//     runner place is held while it waits;
//   - a restart before the time gives one turn at the time, never two and never none;
//   - a restart across the time (control away past due) gives one turn once
//     control is back, never skipped and never two.
func TestXProcOneTimeTimer(t *testing.T) {
	t.Parallel()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	boxAgent(t, x, "Writer", "")

	// Find Writer's own key and the root key.
	code, raw := x.get("/api/v0/keys")
	var keys struct {
		Keys []struct {
			ID     string
			Agent  string
			MadeBy string `json:"made_by"`
		}
	}
	if code != 200 || json.Unmarshal(raw, &keys) != nil {
		t.Fatalf("keys: %d %s", code, raw)
	}
	var rootKey, writerKey string
	for _, k := range keys.Keys {
		if k.MadeBy == "" && k.Agent == "" {
			rootKey = k.ID
		}
		if k.Agent != "" {
			writerKey = k.ID
		}
	}
	if rootKey == "" || writerKey == "" {
		t.Fatalf("keys missing root=%q writer=%q: %s", rootKey, writerKey, raw)
	}

	// Open a session so the first turn can name its own session when it posts
	// POST /api/v0/ons with its own turn token.
	code, raw = x.post("/api/v0/sessions", map[string]any{"agent": "Writer"})
	var opened struct{ Session string }
	if code != 201 || json.Unmarshal(raw, &opened) != nil || opened.Session == "" {
		t.Fatalf("open session: %d %s", code, raw)
	}
	at1 := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)
	postOut := filepath.Join(t.TempDir(), "post.out")
	onBody := fmt.Sprintf(`{"at":%q,"key":%q,"turn":{"session":%q,"prompt":"resume"}}`,
		at1.Format(time.RFC3339), writerKey, opened.Session)
	x.setAgentEnv("ABTEST_FAKE_STDOUT=done",
		"ABTEST_FAKE_POST_PROMPT=first",
		"ABTEST_FAKE_POST=/api/v0/ons "+onBody,
		"ABTEST_FAKE_POST_OUT="+postOut)
	x.addRunner("far")

	// 1. A turn sets a one-time timer waking its own session, then ends.
	code, raw = x.post("/api/v0/turns", map[string]any{"session": opened.Session, "prompt": "first"})
	var first struct{ Turn string }
	if code != 202 || json.Unmarshal(raw, &first) != nil {
		t.Fatalf("start first turn: %d %s", code, raw)
	}
	if state, why := waitEndedState(t, x, first.Turn); state != queue.TurnCompleted {
		t.Fatalf("first turn ended %s %q", state, why)
	}
	outBytes, err := os.ReadFile(postOut)
	if err != nil {
		t.Fatalf("read turn's POST /api/v0/ons reply: %v", err)
	}
	statusStr, jsonStr, ok := strings.Cut(string(outBytes), " ")
	var t1 xTimer
	if !ok || statusStr != "201" || json.Unmarshal([]byte(jsonStr), &t1) != nil || t1.Event != queue.OnTimer || t1.At != at1.Format(time.RFC3339) || t1.Session != opened.Session {
		t.Fatalf("turn's POST /api/v0/ons: %s", outBytes)
	}
	to := func(at time.Time) { moveClockOn(t, clock, at.Sub(time.Now())) }

	// While waiting: no turn is queued or running, and no runner place is in use.
	code, raw = x.get("/api/v0/turns")
	var turnsList struct {
		Turns []struct {
			ID    string
			State string
		}
	}
	if code != 200 || json.Unmarshal(raw, &turnsList) != nil {
		t.Fatalf("GET /api/v0/turns: %d %s", code, raw)
	}
	for _, turn := range turnsList.Turns {
		if turn.State != queue.TurnCompleted {
			t.Fatalf("turn %s in state %q while waiting for timer", turn.ID, turn.State)
		}
	}
	code, raw = x.get("/api/v0/runners")
	var runnersList struct {
		Delegated struct {
			Busy    int
			Waiting int
		}
		Runners []struct {
			Delegated struct {
				Busy    int
				Waiting int
			}
		}
	}
	if code != 200 || json.Unmarshal(raw, &runnersList) != nil {
		t.Fatalf("GET /api/v0/runners: %d %s", code, raw)
	}
	if runnersList.Delegated.Busy != 0 || runnersList.Delegated.Waiting != 0 {
		t.Fatalf("delegated places in use while waiting: %+v", runnersList.Delegated)
	}
	for _, rn := range runnersList.Runners {
		if rn.Delegated.Busy != 0 || rn.Delegated.Waiting != 0 {
			t.Fatalf("runner place in use while waiting: %+v", rn.Delegated)
		}
	}
	if len(x.timerTurns(t1.ID)) != 0 {
		t.Fatalf("timer fired before due: %v", x.timerTurns(t1.ID))
	}

	// Restart control before due time: still waiting, then fires once at due time.
	x.whileStopped(func() {})
	if !x.hasTimer(t1.ID) || len(x.timerTurns(t1.ID)) != 0 {
		t.Fatalf("after early restart: has=%v turns=%v", x.hasTimer(t1.ID), x.timerTurns(t1.ID))
	}
	to(at1)
	var t1Turns []string
	waitFor(t, "one-time timer starts its turn", func() bool {
		t1Turns = x.timerTurns(t1.ID)
		return len(t1Turns) == 1
	})
	if state, why := waitEndedState(t, x, t1Turns[0]); state != queue.TurnCompleted {
		t.Fatalf("t1 turn ended %s %q", state, why)
	}
	if x.hasTimer(t1.ID) {
		t.Fatal("one-time timer still listed after firing")
	}
	// Restart after firing: never a second turn.
	x.whileStopped(func() {})
	if got := x.timerTurns(t1.ID); len(got) != 1 {
		t.Fatalf("after post-fire restart: %v", got)
	}

	// 2. Restart across the due time (control stopped from before at2 until
	// well past at2 + timerLate): starts once when control is back, never skipped.
	at2 := at1.Add(30 * time.Minute)
	code, raw = x.post("/api/v0/ons", map[string]any{
		"at":   at2.Format(time.RFC3339),
		"key":  rootKey,
		"turn": map[string]any{"session": opened.Session, "prompt": "after-downtime"},
	})
	var t2 xTimer
	if code != 201 || json.Unmarshal(raw, &t2) != nil {
		t.Fatalf("make second one-time timer: %d %s", code, raw)
	}
	x.whileStopped(func() { to(at2.Add(10 * time.Minute)) })
	var t2Turns []string
	waitFor(t, "one-time timer starts when back after downtime", func() bool {
		t2Turns = x.timerTurns(t2.ID)
		return len(t2Turns) == 1
	})
	if state, why := waitEndedState(t, x, t2Turns[0]); state != queue.TurnCompleted {
		t.Fatalf("t2 turn ended %s %q", state, why)
	}
	if x.hasTimer(t2.ID) {
		t.Fatal("t2 still listed after firing")
	}
	if skips := x.onControl(event.OnSkipped); len(skips) != 0 {
		t.Errorf("one-time timer wrote on.skipped: %+v", skips)
	}
	if got := x.timerTurns(t2.ID); len(got) != 1 {
		t.Fatalf("t2 started %v, want one", got)
	}
}
