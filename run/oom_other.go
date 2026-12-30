//go:build !linux

package run

// raiseOOM does nothing here: only Linux has oom_score_adj.
func raiseOOM(int) bool { return true }

// memoryKills is unknown here: only Linux's cgroups count them.
func memoryKills() (int64, bool) { return 0, false }
