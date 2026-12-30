package run

// The settings a turn runs under come from the settings store
// (settings.Store), read at the start of every turn, so an edit applies to
// the next turn without a restart. A turn of control's takes them as control
// read them when the turn's attempt started (Request.Settings). Settings that
// cannot be used stop the turn.
//
// They limit no agent. What a turn may do on AgentBus is its key's lines, which
// control decides (policy.Decide), and what its commands can touch is its box's
// (package wall). The harness is started with its own checks off in the box, and
// with every command and tool allowed outside it (harness.Harness.Args). Each
// turn's flags are in its header line in logs/runs/<session>.log.

import (
	"os"
	"path/filepath"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/settings"
)

// settingsFor is the settings turn t runs under: the ones control took for it
// when its attempt started, or, for a turn whose token this engine mints,
// its own settings read now. No store gives every default, at version 0.
func (e *Engine) settingsFor(t turn) (settings.Snapshot, error) {
	switch {
	case t.rulesErr != nil:
		return settings.Snapshot{}, t.rulesErr
	case t.settings != nil:
		return settings.FromRunner(*t.settings)
	case e.cfg.Settings == nil:
		return settings.Snapshot{Policy: settings.DefaultPolicy(), HistoryBudget: settings.DefaultHistoryBudget}, nil
	}
	return settings.Read(e.cfg.Settings)
}

// Writes is what one turn may change (harness.Writes).
type Writes = harness.Writes

// writesFor is what a turn of h may change in folder. The harness
// decides which edit folders its flags can hold (harness.Harness.Edit): a
// folder Claude Code's rules cannot hold gets no edit rule, and codex, which
// cannot keep one file of its folder out of its sandbox, runs read-only in a
// folder holding a protected file. why says, for the service log, why edits
// were left out.
func writesFor(h harness.Harness, folder string, protect []string) (w Writes, why string) {
	for _, p := range protect {
		w.Protect = appendReal(w.Protect, p)
	}
	w.Edit, why = h.Edit(appendReal(nil, folder), w.Protect)
	return w, why
}

// appendReal appends p, absolute and clean, and its real path when that
// differs, as a folder reached through a symlink (/tmp on macOS) has two
// names. A file that does not exist yet gets its folder's real path.
func appendReal(list []string, p string) []string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	list = append(list, p)
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		if d, derr := filepath.EvalSymlinks(filepath.Dir(p)); derr == nil {
			r, err = filepath.Join(d, filepath.Base(p)), nil
		}
	}
	if err == nil && r != p {
		list = append(list, r)
	}
	return list
}

// UserHome is the person's home folder on this machine: Config.UserHome, or
// the process's own when that is empty (or e is nil). "" when neither is
// known. The API and the runner read it here, so the engine is its one owner.
func (e *Engine) UserHome() string {
	if e != nil && e.cfg.UserHome != "" {
		return e.cfg.UserHome
	}
	h, _ := os.UserHomeDir()
	return h
}
