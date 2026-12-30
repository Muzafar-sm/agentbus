package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/staysup/agentbus/runner"
)

// The runner's own folder (DESIGN_packages 16.12). Everything a runner keeps
// on its machine is in it, up's built-in runner's too, and nothing of it is
// in control's data folder or beside it:
//
//	<runner folder>/
//	  state/   the runner's own: its store, identity, folders.json, outbox,
//	           finishes, home records, wall files, blob cache and logs.
//	           Hidden whole from every walled turn (wall.Spec.Data).
//	  work/    what turns use: copies/ (what a release before 0.7.7 left), scratch/,
//	           caches/ (one per agent) and homes/ (agents/ and
//	           sessions/). A walled turn sees only its own part
//	           (wall.Spec.Own).
//
// AGENTBUS_HOME names control's data folder only, and a runner never reads it.
const runnerHomeEnv = "AGENTBUS_RUNNER_HOME"

// The two halves of the runner's folder, and what is in work/.
const (
	runnerStateDir   = "state"
	runnerWorkDir    = "work"
	workCopiesDir    = "copies"
	workScratchDir   = "scratch" // each session's scratch, for a session with no folder
	workCachesDir    = "caches"  // each agent's build and package cache
	workHomesDir     = "homes"
	agentHomesDir    = "agents"
	sessionHomesDir  = "sessions"
	runnerFolderName = "agentbus-runner"
)

// runnerFolder is the runner's own folder: $AGENTBUS_RUNNER_HOME, else
// $XDG_DATA_HOME/agentbus-runner, else ~/.local/share/agentbus-runner. The
// same rule for up's built-in runner, agentbus runner and agentbus join, on
// every machine. A relative AGENTBUS_RUNNER_HOME is refused, as a relative
// AGENTBUS_HOME is (dataFolder).
func runnerFolder(getenv func(string) string) (string, error) {
	if h := getenv(runnerHomeEnv); h != "" {
		if !filepath.IsAbs(h) {
			return "", fmt.Errorf("%s must be an absolute path, and %q is not (a shell expands ~ only outside quotes): set it to the absolute path of the runner's folder, such as \"$HOME/agentbus-runner\"", runnerHomeEnv, h)
		}
		return filepath.Clean(h), nil
	}
	if x := getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, runnerFolderName), nil
	}
	h := getenv("HOME")
	if h == "" {
		var err error
		if h, err = os.UserHomeDir(); err != nil {
			return "", errors.New("no runner folder: set " + runnerHomeEnv)
		}
	}
	return filepath.Join(h, ".local", "share", runnerFolderName), nil
}

// realRunnerFolder makes the runner's folder, private, and answers its real
// path: links in it are resolved once, at start, and the real path is used
// from then on.
func realRunnerFolder(root string) (string, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", fmt.Errorf("the runner's folder %s could not be made", root)
	}
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("the runner's folder %s could not be found", root)
	}
	if err := os.Chmod(real, 0o700); err != nil {
		return "", fmt.Errorf("the runner's folder %s could not be made private", real)
	}
	return real, nil
}

// stateOf and workOf are the two halves of the runner's folder root.
func stateOf(root string) string { return filepath.Join(root, runnerStateDir) }
func workOf(root string) string  { return filepath.Join(root, runnerWorkDir) }

// copiesIn is where the runner with work folder work makes its copies.
func copiesIn(work string) string { return filepath.Join(work, workCopiesDir) }

// scratchIn is where the runner with work folder work keeps the scratch folder of
// each session with no working folder.
func scratchIn(work string) string { return filepath.Join(work, workScratchDir) }

// cachesIn is where the runner with work folder work keeps each agent's build
// and package cache.
func cachesIn(work string) string { return filepath.Join(work, workCachesDir) }

// sessionHomesIn and agentHomesIn are where the runner with work folder work
// keeps session homes and agent homes, a folder each, so what cleans session
// homes never walks an agent home.
func sessionHomesIn(work string) string {
	return filepath.Join(work, workHomesDir, sessionHomesDir)
}
func agentHomesIn(work string) string { return filepath.Join(work, workHomesDir, agentHomesDir) }

// makeWork makes work/ and its folders before any turn runs, and answers
// where session homes are.
func makeWork(work string) (string, error) {
	for _, dir := range []string{work, copiesIn(work), scratchIn(work), cachesIn(work), filepath.Join(work, workHomesDir), sessionHomesIn(work), agentHomesIn(work)} {
		if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%s could not be made", dir)
		}
		if fi, err := os.Lstat(dir); err != nil || !fi.IsDir() {
			return "", fmt.Errorf("%s is not a folder", dir)
		}
	}
	return sessionHomesIn(work), nil
}

// v070Left says what up does about what 0.7.0's built-in runner kept at the
// top of up's data folder home: its machine id (folders.json) and its
// sign-in (runner.json). Started without them, the runner would be a new
// machine, and no turn of the old machine's sessions would be taken (found
// 2026-12-20). AgentBus moves and removes neither set before 1.0; the
// person does. Up itself never writes either file in home now.
//
// refuse, when not empty, is why up does not start, in fixed wording:
//   - the runner's state folder under root has no machine id yet: it prints
//     the lines that move the two files there, with mv -n, which never
//     replaces a file;
//   - it has one, and the two sets are not one machine and one sign-in (see
//     note): only the person can say which to keep, so no line that moves a
//     file is printed (review t_5eaae7eafd1cc224 P1: such lines would
//     replace the live state of a machine already running the new layout).
//
// note, when not empty, says up starts and what is left behind: the state
// folder holds the same machine id (ids are random, so the same one means
// the files were moved or copied there), and either home holds no sign-in
// or both runner.json files name the same sign-in, read by its runner id
// alone (runner.SavedID), never its token. A file's date is not read: a
// replaced sign-in copied in today looks newer than the one that works
// (review t_d3a1b29c5ab37f18 P2).
func v070Left(home, root string) (refuse, note string) {
	state := stateOf(root)
	oldIDs, newIDs := filepath.Join(home, "folders.json"), filepath.Join(state, "folders.json")
	oldSign, newSign := filepath.Join(home, runnerState), filepath.Join(state, runnerState)
	var left []string
	for _, p := range []string{oldIDs, oldSign} {
		if _, err := os.Lstat(p); err == nil {
			left = append(left, p)
		}
	}
	if len(left) == 0 {
		return "", ""
	}
	if _, err := os.Lstat(newIDs); errors.Is(err, os.ErrNotExist) {
		lines := []string{"  mkdir -p -m 700 " + shellQuote(state)}
		for _, p := range left {
			lines = append(lines, "  mv -n "+shellQuote(p)+" "+shellQuote(state+"/"))
		}
		return "agentbus up: " + home + " still holds this machine's id or sign-in from AgentBus 0.7.0. " +
			"Started without them, the runner would be a new machine, and no turn of this machine's sessions would be taken. " +
			"Move them into the runner's folder, then start again:\n" + strings.Join(lines, "\n") + "\n" +
			"To start as a new machine instead, remove them; the old machine's sessions then take no turns.", ""
	}
	// One machine: home's id is gone, or both name the same one. One
	// sign-in: home's is gone, or both name the same runner id.
	newM := machineIn(newIDs)
	_, oldIDsErr := os.Lstat(oldIDs)
	sameMachine := newM != "" && (errors.Is(oldIDsErr, os.ErrNotExist) || machineIn(oldIDs) == newM)
	newR := runner.SavedID(newSign)
	_, oldSignErr := os.Lstat(oldSign)
	sameSignIn := errors.Is(oldSignErr, os.ErrNotExist) || (newR != "" && runner.SavedID(oldSign) == newR)
	if sameMachine && sameSignIn {
		return "", "agentbus up: the runner's folder " + state + " holds this machine's runner files, and " + home +
			" still holds the ones AgentBus 0.7.0 left there (" + strings.Join(names(left), ", ") +
			"). The runner uses its own folder's; 0.7.0's are left as they are, and you may remove them by hand."
	}
	return "agentbus up: two sets of this machine's runner files are here, and they are not one machine and one sign-in. " +
		home + " holds AgentBus 0.7.0's (" + describe(oldIDs, oldSign) + "), and the runner's folder " + state +
		" holds the new layout's (" + describe(newIDs, newSign) + "). " +
		"AgentBus moves or removes neither, and prints no line that would. " +
		"Choose one set: to keep the runner's folder's, move 0.7.0's out of " + home +
		"; to keep 0.7.0's, move the runner's folder's out of " + state + " first, then start again for the lines that move 0.7.0's in.", ""
}

// machineIn is the machine id in the folders.json at p, or "" when it
// cannot be read. Only the id is read: it is no secret.
func machineIn(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	var f struct {
		Machine string `json:"machine"`
	}
	if json.Unmarshal(b, &f) != nil {
		return ""
	}
	return f.Machine
}

// describe names a set of runner files for v070Left's refusal: its machine
// id and its sign-in's runner id, never the sign-in's token.
func describe(ids, sign string) string {
	out := "machine " + machineIn(ids)
	if out == "machine " {
		out = "no machine id that can be read"
	}
	if _, err := os.Lstat(sign); errors.Is(err, os.ErrNotExist) {
		return out + ", no sign-in"
	}
	if r := runner.SavedID(sign); r != "" {
		return out + ", sign-in " + r
	}
	return out + ", a sign-in that cannot be read"
}

// names is the file names of paths.
func names(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.Base(p)
	}
	return out
}
