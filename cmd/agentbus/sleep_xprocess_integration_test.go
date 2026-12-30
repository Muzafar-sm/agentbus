//go:build integration

package main

// Control's lease on a running turn counts the time control was running, not
// the time it was away (queue.ExtendLeasesWhenAway), across processes: control
// and a runner of their own, control's clock moved on past the 30 s lease while
// the runner and its agent go on, as a machine that sleeps or a control that
// stalls leaves it. The turn ends as its agent ended it, and the runner never
// stopped the agent. A runner that stays away is another matter: it loses its
// turn a lease after it should have answered (queue.TestControlAwayDoesNotKeepADeadRunner).

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
)

func TestXProcTurnSurvivesControlBeingAwayPastTheLease(t *testing.T) {
	t.Parallel() // its own control, runner and data folder
	folder := t.TempDir()
	clock := filepath.Join(t.TempDir(), "clock")
	x := startServerEnv(t, []string{"AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock}, "claude")
	mark := filepath.Join(t.TempDir(), "stopped")
	ran := filepath.Join(t.TempDir(), "ran")
	release := filepath.Join(t.TempDir(), "go")
	x.setAgentEnv("ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_TERM_MARK="+mark, "ABTEST_FAKE_MARK="+ran, "ABTEST_FAKE_STDOUT=done")
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })

	away := jobs.Lease + 5*time.Second
	moveClockOn(t, clock, away)
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
		t.Fatalf("the turn ended %s (%s) after control was away %s, want completed", state, why, away)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("the runner stopped the agent of a turn control still held")
	}
}
