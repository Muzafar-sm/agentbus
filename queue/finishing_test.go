package queue

import (
	"testing"
	"time"
)

// What a runner reported of its finishing is read while it is online only: a
// runner that left is finishing nothing, and one that reports nothing of it
// reads as today (#851).
func TestFinishingNowIsReadWhileTheRunnerIsOnline(t *testing.T) {
	now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
	rn := Runner{Seen: now.Add(-RunnerFresh), Caps: &Capabilities{Finishing: &Finishing{Turns: 2}}}
	if f := rn.FinishingNow(now); f == nil || f.Turns != 2 {
		t.Fatalf("an online finishing runner reads %+v, want 2 turns", f)
	}
	if f := rn.FinishingNow(now.Add(time.Nanosecond)); f != nil {
		t.Fatalf("a finishing runner gone offline reads %+v, want none", f)
	}
	for _, c := range []*Capabilities{nil, {}} {
		if f := (Runner{Seen: now, Caps: c}).FinishingNow(now); f != nil {
			t.Fatalf("a runner that reports nothing of it reads %+v", f)
		}
	}
	if !(&Capabilities{}).TakesJobs() || !(*Capabilities)(nil).TakesJobs() || rn.Caps.TakesJobs() {
		t.Fatal("TakesJobs: only a finishing runner takes no jobs")
	}
}
