package run

import (
	"strings"
	"testing"
)

// A turn's processes sit above the runner's own oom_score_adj, never below
// 0, and never past the kernel's highest.
func TestTurnOOMScore(t *testing.T) {
	for own, want := range map[int]int{0: 500, 100: 600, -900: 500, 700: 1000, 1000: 1000} {
		if got := turnOOMScore(own); got != want {
			t.Errorf("turnOOMScore(%d) = %d, want %d", own, got, want)
		}
	}
}

// The note says how many the memory killer stopped in the runner's cgroup,
// in fixed words, and never whose: it says nothing when the count did not
// rise or either count could not be read.
func TestMemoryNote(t *testing.T) {
	const tail = " to free memory in the group of processes this runner is in (its turns, itself, or another program there); which is not known"
	for _, c := range []struct {
		before, after int64
		ok            bool
		want          string
	}{
		{3, 4, true, "while this turn ran, the kernel stopped 1 process" + tail},
		{0, 2, true, "while this turn ran, the kernel stopped 2 processes" + tail},
		{4, 4, true, ""},
		{5, 0, true, ""}, // a cgroup made again since: no rise to tell
		{0, 9, false, ""},
	} {
		if got := memoryNote(c.before, c.after, c.ok); got != c.want {
			t.Errorf("memoryNote(%d, %d, %t) = %q, want %q", c.before, c.after, c.ok, got, c.want)
		}
	}
	why := "the agent exited with code 137 and wrote no reason to its error output"
	if got := withMemoryNote(why, memoryNote(1, 2, true)); !strings.HasPrefix(got, why+"; while this turn ran") {
		t.Errorf("withMemoryNote = %q, want the reason first and the note after it", got)
	}
	if got := withMemoryNote(why, ""); got != why {
		t.Errorf("withMemoryNote with no note = %q, want %q", got, why)
	}
}
