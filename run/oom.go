package run

import "strconv"

// A turn's processes and the kernel's memory killer (2026-12-23: on a 4 GB
// runner with no swap, a test a turn started grew to 2.9 GB; the kernel
// stopped it, and the runner's systemd unit, on its default OOMPolicy=stop,
// stopped the runner and every turn with it).
//
// Two things follow, on Linux only:
//
//   - Every process of a turn or a command gets an oom_score_adj above the
//     runner's own (raiseOOM, oom_linux.go), so the kernel picks one of
//     them before the runner or control. It is set once, on the process
//     the runner started, and its descendants inherit it, as systemd's
//     OOMScoreAdjust= and Kubernetes' per-pod oom_score_adj are inherited.
//     Raising one's own child's value needs no privilege (proc(5)). The
//     runner's own value is never written.
//   - A turn that failed says when the kernel stopped a process for memory
//     while it ran (memoryNote): the count of oom_kill in memory.events of
//     the runner's own cgroup, read without root, before and after the
//     turn. That cgroup holds the runner, every turn it runs, and, for a
//     runner started from a terminal, the other programs of that login, so
//     the note says how many and where, never whose process it was.

// oomRaise is how far above the runner's own oom_score_adj a turn's
// processes are set, up to the kernel's highest, 1000.
const oomRaise = 500

// turnOOMScore is the oom_score_adj of a turn's processes for a runner whose
// own is own: above it, and never below 0, so a runner a unit set lower than
// 0 still has its turns picked before anything left at 0.
func turnOOMScore(own int) int {
	return min(max(own, 0)+oomRaise, 1000)
}

// memoryNote is what a failed turn's error adds when its runner's cgroup
// counted more oom_kill events after it than before it: fixed words and the
// number. "" when either count could not be read, or none was added.
func memoryNote(before, after int64, ok bool) string {
	if !ok || after <= before {
		return ""
	}
	n := after - before
	what := "1 process"
	if n > 1 {
		what = strconv.FormatInt(n, 10) + " processes"
	}
	return "while this turn ran, the kernel stopped " + what +
		" to free memory in the group of processes this runner is in (its turns, itself, or another program there); which is not known"
}

// withMemoryNote is why with note after it, or why alone when note is "".
func withMemoryNote(why, note string) string {
	if note == "" {
		return why
	}
	if why == "" {
		return note
	}
	return why + "; " + note
}
