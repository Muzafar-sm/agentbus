//go:build integration

package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/logfile"
	"github.com/staysup/agentbus/testwait"
)

// Just after up comes back from another build, the built-in runner's last
// agent can end before any call to control has been answered. Then control
// still reads away (the takes that failed while up was gone) and a new build
// is on disk, both at once. The runner retires for the new build: that is
// the fact. Away is only what the failed takes left. (CI, 2026-12-12: it
// logged control_away, and TestRestartUpNewBuild waited for new_build until
// the binary's timeout.)
func TestRetireNamesTheNewBuildWhileControlStillReadsAway(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, buildFile), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(home, "runner.log")
	lg, err := logfile.Open(logPath, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lg.Close()
	retire := make(chan struct{})
	none := func() int { return 0 }
	s := &service{log: lg, retire: retire, giveUp: make(chan struct{}), busy: none}
	c := config{home: home, builtin: &builtinRunner{build: "old", process: true}}
	// Away for a second, then for a whole lease.
	var gone, asked atomic.Int64
	gone.Store(int64(time.Second))
	away := func() time.Duration { asked.Add(1); return time.Duration(gone.Load()) }
	go s.watchRetire(c, none, away)
	testwait.Recv2(t, "the runner retires", retire)
	// Retired, it gives up on control only once a whole lease went by with no
	// answer (Codex on #845: a control that stopped after the runner retired
	// was never noticed, and the runner stayed for good).
	was := asked.Load()
	gaveUp := func() bool {
		select {
		case <-s.giveUp:
			return true
		default:
			return false
		}
	}
	testwait.Until(t, "two more looks at control", func() bool { return asked.Load() > was+2 || gaveUp() })
	if gaveUp() {
		t.Fatal("the retired runner gave up on a control away for a second")
	}
	gone.Store(int64(jobs.Lease))
	testwait.Recv2(t, "the retired runner gives up", s.giveUp)
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "runner.retiring why=new_build") {
		t.Fatalf("the runner retired, but not for the new build:\n%s", b)
	}
}
