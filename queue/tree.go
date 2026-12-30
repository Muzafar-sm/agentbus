package queue

// treeOf is the request tree a new job of kind belongs to: for a turn, the
// root its chain names, or, for a turn of no tree yet (the person's own, or a
// reply to the person's own session from its own turn), its session, which it
// roots. Other jobs (folder checks, removals) belong to none. It is recorded on the
// job when the job is made (jobs.tree) and never changed. The lanes read it
// (lanes.go).
func treeOf(kind string, links Links, session string) string {
	if kind == KindExec && links.Chain != nil {
		return links.Chain.Root // a command is in the tree of the turn that asked for it
	}
	if kind != KindTurn {
		return ""
	}
	if links.Chain != nil && links.Chain.Root != "" {
		return links.Chain.Root
	}
	return session
}
