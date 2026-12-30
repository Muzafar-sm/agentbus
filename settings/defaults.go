package settings

// The defaults live in code: one set per build. A settings database holds
// only what the person changed from them (DB). A build that changes a
// default changes it for every install that never set the key; the release
// notes say so. A key a build retires is refused like any unknown key: no
// code converts or carries a stored value from an older release (his rule,
// 2026-12-17).

// defaultPolicy is the policy of a person who changed nothing, written out
// in full, so a change of fill() cannot change it.
func defaultPolicy() Policy {
	budget := DefaultHistoryBudget
	return Policy{
		HomeFiles: []string{},
		Context:   Context{HistoryBudget: &budget},
	}
}
