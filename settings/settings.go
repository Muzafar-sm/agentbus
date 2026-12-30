// Package settings is where the person's settings live: the policy,
// and the list of the data folder's own files, which no turn may edit. The rest of
// the code reads them through Store only. Nothing in the service changes one.
//
// DB is control's store: settings.db in the data folder, with the defaults in code under a version (defaults.go).
// Remote is a runner's: the server's settings, read through the runner
// protocol with the runner's token, so every runner follows the one policy.
// Files keeps the policy as a file (permissions.toml) in one folder. No service uses it: tests do, as a store that needs no
// database.
//
// The package imports nothing of the module, so every package may use it.
package settings

import (
	"path/filepath"
	"strings"
	"time"
)

// Store keeps the settings. Each read is fresh: a store never hands back a
// copy older than the call.
type Store interface {
	// Policy is the policy as written, every value filled (Policy). its
	// paths are as written, for the machine that runs the turn. A policy that cannot be used is an
	// *Error.
	Policy() (Policy, Version, error)
	// Protected are files no turn may edit with its edit tools: the data
	// folder's settings, saved agents, tokens and stores.
	Protected() []string
}

// Snapshot is the settings a turn starts under, read at one moment: the
// policy and the settings version (Revision), which the turn records on its
// turn.started.
type Snapshot struct {
	Policy        Policy
	PolicyVersion Version
	// Revision is the settings version: it moves up by one with every
	// change of the settings. 0 for a store that keeps none, such as files.
	Revision int64
	// HistoryBudget is the history budget own replay keeps the turn's
	// history within, a share of the model's window, read at the same
	// moment: the policy's context.history_budget, or what a runner's
	// server sent on its own (RunnerSettings.Budget). The turn records it
	// on its turn.started, and own replay fits by that record.
	HistoryBudget float64
}

// snapshotter is a store that reads every setting at one moment.
type snapshotter interface {
	Snapshot() (Snapshot, error)
}

// Read is s's settings at one moment: its own Snapshot when it has one,
// else its policy, at version 0.
func Read(s Store) (Snapshot, error) {
	if sn, ok := s.(snapshotter); ok {
		return sn.Snapshot()
	}
	var out Snapshot
	var err error
	if out.Policy, out.PolicyVersion, err = s.Policy(); err != nil {
		return Snapshot{}, err
	}
	out.HistoryBudget = out.Policy.HistoryBudget()
	return out, nil
}

// FromRunner is the snapshot rs carries, checked as a runner checks what the
// server sent it: a policy it refuses is an *Error.
func FromRunner(rs RunnerSettings) (Snapshot, error) {
	p := rs.Permissions
	p.fill() // first: a retired value an older server sends reads as the one that holds now
	if err := p.Check(); err != nil {
		return Snapshot{}, &Error{Setting: "permissions", Where: remoteWhere, Why: "the server sent a policy this runner refuses: " + err.Error(), Fix: remoteFix}
	}
	// The budget the server sent on its own first: a server from 0.6.7 to
	// 0.6.10 sends it there only, and its policy reads as the default.
	budget := rs.Budget
	if budget <= 0 || budget > 1 {
		budget = p.HistoryBudget()
	}
	return Snapshot{Policy: p, PolicyVersion: rs.PermissionsVersion, Revision: rs.SettingsVersion, HistoryBudget: budget}, nil
}

// Version names one state of a setting: it changes whenever the setting does.
type Version string

// Error is a setting that cannot be used. A turn's refusal reads
// "<Where> cannot be used, so the turn did not start: <Why>. <Fix>, and send
// the turn again."
type Error struct {
	Setting string // "permissions", or "settings" for the whole store
	Where   string // such as "the permissions file permissions.toml in the data folder"
	Why     string // what is wrong, in words of its own
	Fix     string // such as "Fix the file, or remove it for the defaults"
}

func (e *Error) Error() string { return e.Where + " cannot be used: " + e.Why }

// The data folder's files.
const (
	PolicyFile = "permissions.toml"
	AgentsFile = "agents.json"
	// ToolsFile is the tool registry's overlay (package toolreg): the tools
	// the person added and the built-ins they removed. A turn that could edit
	// it would change the tools served, so it is a protected file.
	ToolsFile = "tools.json"
)

// dataFiles are control's data folder's own files, which no turn may edit: a
// turn that could would raise its own limits, or read a token, or point
// agentbus open at a listener of its own (address).
var dataFiles = []string{PolicyFile, AgentsFile, ToolsFile, "token", "turn_keys", "ab.sock", "turns_token",
	"enroll_token", "events.db", "jobs.db", DBFile, "address"}

// runnerFiles are a runner's own files in its state folder, which no turn
// may edit: a turn that edited them could rewrite a turn's record, take the
// runner's identity, change its folders or retire up's built-in runner
// (build).
var runnerFiles = []string{"runner.json", "events.db", "folders.json", "build"}

// DataFiles are control's own files in its data folder dir: a runner that
// hides that folder from its turns (up's built-in one) protects them too.
func DataFiles(dir string) []string { return protectedOf(dir, dataFiles) }

// protected is dataFiles under dir.
func protected(dir string) []string { return protectedOf(dir, dataFiles) }

// protectedOf is each of files under dir.
func protectedOf(dir string, files []string) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		out = append(out, filepath.Join(dir, f))
	}
	return out
}

// CopySuffix ends the name of a copy of the data folder that the settings
// upgrade of a release before 0.7.1 made (cmd/agentbus moveCopiesIn).
const CopySuffix = "before-settings-db"

// IsCopy says name is such a copy of a data folder named base, whole or
// .partial: its name, the date and CopySuffix, such as
// .agentbus-2026-11-12-before-settings-db. It holds the data folder's token,
// so the start moves one found beside the folder into it.
func IsCopy(base, name string) bool {
	name = strings.TrimSuffix(name, ".partial")
	date, ok := strings.CutPrefix(name, base+"-")
	if !ok {
		return false
	}
	date, ok = strings.CutSuffix(date, "-"+CopySuffix)
	if !ok {
		return false
	}
	_, err := time.Parse("2006-01-02", date)
	return err == nil
}
