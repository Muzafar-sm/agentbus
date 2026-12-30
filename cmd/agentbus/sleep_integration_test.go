//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
)

// A machine that sleeps stops control and its built-in runner together, and
// the clock goes on. Nobody is lost: when it wakes, the same processes run on,
// and the running turn must still end as its agent ended it. What control finds
// on waking is its clock moved on (queue.ExtendLeasesWhenAway), which the test
// does with AGENTBUS_TEST_CLOCK_SKEW_FILE while the agent, held by a file,
// goes on running.
func TestTurnSurvivesControlBeingAway(t *testing.T) {
	t.Parallel() // each case has its own up, runner, clock file and data folder
	for _, tc := range []struct {
		name string
		away time.Duration
	}{
		{"10s, inside the lease", 10 * time.Second},
		{"past the lease", jobs.Lease + 5*time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel() // its own up, runner and data folder
			ran, clock := filepath.Join(t.TempDir(), "ran"), filepath.Join(t.TempDir(), "clock")
			f := newUpFixture(t, "ABTEST_FAKE_MARK="+ran, "AGENTBUS_TEST_CLOCK_SKEW_FILE="+clock)
			_, x := f.up(t, "up")
			code, st := x.startTurnX(map[string]any{"agent": "claude", "folder": t.TempDir(), "prompt": "hello"})
			if code/100 != 2 || st.Turn == "" {
				t.Fatalf("start: %d %+v", code, st)
			}
			waitFor(t, "the turn's agent runs", func() bool { _, err := os.Stat(ran); return err == nil })
			moveClockOn(t, clock, tc.away)
			if err := os.WriteFile(f.release, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			if state, why := waitEndedState(t, x, st.Turn); state != "completed" {
				t.Fatalf("the turn ended %s (%s) after control was away %s, want completed", state, why, tc.away)
			}
		})
	}
}

// moveClockOn sets control's clock span ahead of the machine's, through the
// file it reads (AGENTBUS_TEST_CLOCK_SKEW_FILE): control has been away that
// long, as it sees it, while everything else ran on.
func moveClockOn(t *testing.T, file string, span time.Duration) {
	t.Helper()
	// Written whole, then renamed into place: control never reads half a number.
	if err := os.WriteFile(file+".new", []byte(strconv.FormatInt(span.Milliseconds(), 10)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(file+".new", file); err != nil {
		t.Fatal(err)
	}
}
