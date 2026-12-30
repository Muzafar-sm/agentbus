//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/staysup/agentbus/event"
)

// The life of a session's files (jobs/lifecycle.go), with control and each
// runner a process of its own.

// lifeRunner is one machine: its process and its runner's folder.
type lifeRunner struct {
	x      *xproc
	name   string
	root   string // links resolved
	folder string
	cmd    *exec.Cmd // its process now, once started
}

// start signs the machine in and starts its runner. again starts it once more,
// on the sign-in it has.
func (r *lifeRunner) start() { r.cmd = r.x.startRunnerAt(r.x.base, r.name, r.root, r.folder) }
func (r *lifeRunner) again() { r.cmd = r.x.runRunnerAt(r.x.base, r.name, r.root, r.folder) }

// startLife starts control, whose clock the test moves with clock.
func startLife(t *testing.T) (x *xproc, clock string) {
	t.Helper()
	clock = filepath.Join(t.TempDir(), "clock")
	x = startServerEnv(t, []string{"AGENTBUS_TEST_PROBE_MS=500", "AGENTBUS_TEST_CLOCK_SKEW_FILE=" + clock})
	x.setAgentEnv("ABTEST_FAKE_STDOUT=done", "CLAUDE_CONFIG_DIR=", "ABTEST_FAKE_HOME=1", "ABTEST_FAKE_WRITE=made.txt=made by the turn\n")
	x.setModelKey("gemini", "AIzaFakeKeyForTheTest0123456789abcdef")
	return x, clock
}

func addLifeRunner(t *testing.T, x *xproc, name string) *lifeRunner {
	t.Helper()
	root := t.TempDir()
	t.Cleanup(func() { waitRunnerGoneAt(t, root) })
	real, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	return &lifeRunner{x: x, name: name, root: real, folder: folderWith(t)}
}

// agyOnKey is a saved agent of agy on control's key: its turns run in the
// session's own home (harness.Info.WallHome), and continue by agy's own resume.
func agyOnKey(t *testing.T, x *xproc) string {
	t.Helper()
	agentBody := map[string]any{"mode": "direct", "name": "agy on its key", "harness": "agy", "access": "api"}
	code, raw := x.post("/api/v0/agents", agentBody)
	var ag struct{ ID string }
	if code != http.StatusCreated || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("the agy agent: %d %s", code, raw)
	}
	return ag.ID
}

// first runs a first turn of agent with no folder, leaves a file in its
// scratch that no turn makes, and answers its session, home and that file.
func (r *lifeRunner) first(t *testing.T, agent string) (session, home, mark string) {
	t.Helper()
	code, st := r.x.startTurnX(map[string]any{"agent": agent, "prompt": "hi"})
	if code/100 != 2 {
		t.Fatalf("the turn: %d %+v", code, st)
	}
	r.x.waitTurnEnd(st.Turn, "completed")
	home = filepath.Join(r.root, "work", "homes", "sessions", st.Session)
	mark = filepath.Join(scratchIn(workOf(r.root)), st.Session, "of-the-old-scratch")
	// The turn's own file is beside it, so the mark is in the scratch itself.
	if _, err := os.Stat(filepath.Join(filepath.Dir(mark), "made.txt")); err != nil {
		t.Fatalf("the first turn's file in its scratch: %v", err)
	}
	if err := os.WriteFile(mark, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// As a vendor's own conversation in the home the runner made.
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("the session's home after its first turn: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".gemini"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".gemini", "conversation.json"), make([]byte, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	return st.Session, home, mark
}

// patch archives session, or brings it back.
func lifeArchive(t *testing.T, x *xproc, session string, on bool) {
	t.Helper()
	if code, raw := x.do("PATCH", "/api/v0/sessions/"+session, map[string]any{"archived": on}); code != 200 {
		t.Fatalf("archived %v: %d %s", on, code, raw)
	}
}

// lifeEvents is the session's record.
func lifeEvents(t *testing.T, x *xproc, session string) []event.Event {
	t.Helper()
	code, raw := x.get("/api/v0/sessions/" + session + "/events")
	var page struct{ Events []event.Event }
	if code != 200 || json.Unmarshal(raw, &page) != nil {
		t.Fatalf("session %s events: %d %s", session, code, raw)
	}
	return page.Events
}

func ofKind(evs []event.Event, kind event.Kind) []event.Event {
	var out []event.Event
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// waitRemoved waits for the session's files.removed, checks it against its
// latest archive, and that home and mark are gone.
func (r *lifeRunner) waitRemoved(t *testing.T, session, why, home, mark string) {
	t.Helper()
	x := r.x
	var evs []event.Event
	waitFor(t, "the machine to say what it removed", func() bool {
		evs = lifeEvents(t, x, session)
		return len(ofKind(evs, event.FilesRemoved)) == 1
	})
	e, arch := ofKind(evs, event.FilesRemoved)[0], ofKind(evs, event.SessionArchived)[0]
	if m := e.Removed; m == nil || !m.Home || m.HomeBytes == 0 || !m.Scratch || m.ScratchBytes == 0 || m.Copy || m.Why != why || m.Event != arch.ID || m.Kept != "" || m.Error != "" || e.Machine == "" {
		t.Fatalf("files.removed %+v %+v, want the home and the scratch, by %s", e, e.Removed, arch.ID)
	}
	if arch.ArchiveWhy != why || (why == event.ArchivePerson) != (arch.By != nil) {
		t.Errorf("session.archived %q by %+v, want %s", arch.ArchiveWhy, arch.By, why)
	}
	for _, p := range []string{home, filepath.Dir(mark)} {
		if _, err := os.Lstat(p); !os.IsNotExist(err) {
			t.Errorf("%s after the archive: %v, want it gone", p, err)
		}
	}
}

func lifeTurn(t *testing.T, x *xproc, session, agent, prompt string) turnStart {
	t.Helper()
	code, st := x.startTurnX(map[string]any{"session": session, "agent": agent, "prompt": prompt})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("the turn %q: %d %+v", prompt, code, st)
	}
	return st
}

// wantFresh checks that turn, the session's next after its scratch was removed,
// ran in a fresh one: what the turn makes is there, and nothing of the old one.
func (r *lifeRunner) wantFresh(t *testing.T, turn, mark string) {
	t.Helper()
	r.x.waitTurnEnd(turn, "completed")
	if _, err := os.Lstat(mark); !os.IsNotExist(err) {
		t.Errorf("a file of the old scratch after the next turn: %v, want none", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(mark), "made.txt")); err != nil {
		t.Errorf("the next turn's file in its fresh scratch: %v", err)
	}
}

// Archiving by hand removes the session's home and scratch on its machine, and
// the record names both. A turn that runs then keeps them until it ends. A
// message brings the session back: its turn runs in a fresh scratch.
func TestXProcArchiveRemovesHomeAndScratch(t *testing.T) {
	t.Parallel()
	x, _ := startLife(t)
	hold := filepath.Join(t.TempDir(), "hold")
	x.setAgentEnv("ABTEST_FAKE_WAIT="+hold, "ABTEST_FAKE_WAIT_PROMPT=wait here")
	r := addLifeRunner(t, x, "far")
	r.start()
	agy := agyOnKey(t, x)
	session, home, mark := r.first(t, agy)

	running := lifeTurn(t, x, session, agy, "wait here")
	waitFor(t, "the turn to run", func() bool { return len(ofKind(lifeEvents(t, x, session), event.RunStarted)) == 2 })
	lifeArchive(t, x, session, true)
	if s := x.turnState(running.Turn); s != "working" {
		t.Fatalf("the turn is %s after the archive, want it still working", s)
	}
	for _, p := range []string{home, mark} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s while a turn runs: %v, want it kept", p, err)
		}
	}
	if err := os.WriteFile(hold, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(running.Turn, "completed")
	r.waitRemoved(t, session, event.ArchivePerson, home, mark)

	again := lifeTurn(t, x, session, agy, "again")
	r.wantFresh(t, again.Turn, mark)
	if a := ofKind(lifeEvents(t, x, session), event.SessionArchived); len(a) != 2 || a[1].Archived || a[1].ArchiveWhy != event.ArchiveMessage {
		t.Errorf("the session's archives: %+v, want it brought back by the message", a)
	}
	if b, err := os.ReadFile(filepath.Join(r.folder, "a.txt")); err != nil || string(b) != "one\n" {
		t.Errorf("the person's folder: %q %v", b, err)
	}
}

// A machine that is off when a session is archived does the removal when it is
// back, before the turn sent meanwhile: the session that was brought back starts
// in a fresh home, and keeps its scratch and what that turn makes.
func TestXProcOfflineMachineRemovesFirstWhenBack(t *testing.T) {
	t.Parallel()
	x, _ := startLife(t)
	r := addLifeRunner(t, x, "far")
	r.start()
	agy := agyOnKey(t, x)
	session, _, mark := r.first(t, agy)
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitRunnerGoneAt(t, r.root)
	lifeArchive(t, x, session, true)
	lifeArchive(t, x, session, false)
	next := lifeTurn(t, x, session, agy, "while it is off")
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("the scratch while its machine is off: %v", err)
	}
	r.again()
	x.waitTurnEnd(next.Turn, "completed")
	// Its session is open again, so the scratch it works in stays.
	if _, err := os.Stat(mark); err != nil {
		t.Errorf("the scratch of a session that was brought back: %v, want it kept", err)
	}
	removed := false
	for _, e := range lifeEvents(t, x, session) {
		switch {
		case e.Kind == event.FilesRemoved:
			removed = true
			if !e.Removed.Home || e.Removed.Scratch || e.Removed.Kept == "" {
				t.Errorf("files.removed: %+v, want the home, and why the scratch stays", e.Removed)
			}
		case e.Kind == event.TurnStarted && e.Turn == next.Turn && !removed:
			t.Error("the turn sent since started before the removal")
		}
	}
	if !removed {
		t.Error("the machine recorded no removal")
	}
}

// Control archives no session by itself, by its own clock, though its store
// still holds the idle days 0.7.3 kept: the session's home and scratch stay.
func TestXProcIdleSessionIsNotArchived(t *testing.T) {
	t.Parallel()
	x, clock := startLife(t)
	x.whileStopped(func() { seed073(t, x.serverHome) })
	r := addLifeRunner(t, x, "far")
	r.start()
	agent := agyOnKey(t, x)
	session, home, mark := r.first(t, agent)
	moveClockOn(t, clock, 8*24*time.Hour)
	moveClockOn(t, clock, 30*24*time.Hour)
	// A turn made since shows control's loop went on under that clock.
	code, st := x.startTurnX(map[string]any{"session": session, "prompt": "again"})
	if code/100 != 2 {
		t.Fatalf("the turn since: %d %+v", code, st)
	}
	x.waitTurnEnd(st.Turn, "completed")
	for _, e := range lifeEvents(t, x, session) {
		if e.Kind == event.SessionArchived || e.Kind == event.FilesRemoved {
			t.Errorf("an idle session: %s", e.Kind)
		}
	}
	for _, p := range []string{home, mark} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("an idle session's file: %v", err)
		}
	}
}

// Removing a saved agent removes its own home on each machine it ran on, and
// leaves another agent's.
func TestXProcRemovedAgentsHomeGoesOnEachMachine(t *testing.T) {
	t.Parallel()
	x, _ := startLife(t)
	near, far := addLifeRunner(t, x, "near"), addLifeRunner(t, x, "far")
	own, other := newAgent(t, x, "Own", "direct", "agent"), newAgent(t, x, "Other", "direct", "agent")
	homeOn := func(r *lifeRunner, agent string) string {
		return filepath.Join(r.root, "work", "homes", "agents", agent)
	}
	for i, r := range []*lifeRunner{near, far} {
		r.start()
		x.waitFolders(i + 1)
	}
	machine := map[string]string{}
	for _, f := range x.folders() {
		machine[f.Name] = f.Machine
	}
	for _, r := range []*lifeRunner{near, far} {
		for _, ag := range []string{own, other} {
			body := map[string]any{"folder": r.folder, "machine": machine[filepath.Base(r.folder)], "agent": ag, "prompt": "hi", "mode": "direct"}
			signInHome(t, x, r.name, ag, body)
			code, st := x.startTurnX(body)
			if code/100 != 2 {
				t.Fatalf("the turn on %s: %d %+v", r.name, code, st)
			}
			x.waitTurnEnd(st.Turn, "completed")
			if _, err := os.Stat(homeOn(r, ag)); err != nil {
				t.Fatalf("the agent's home on %s: %v", r.name, err)
			}
		}
	}
	if code, raw := x.do("DELETE", "/api/v0/agents/"+own, nil); code != 204 {
		t.Fatalf("remove the agent: %d %s", code, raw)
	}
	for _, r := range []*lifeRunner{near, far} {
		waitFor(t, "the removed agent's home to go on "+r.name, func() bool {
			_, err := os.Lstat(homeOn(r, own))
			_, rec := os.Lstat(filepath.Join(r.root, "state", "homes-made", "agents", own))
			return os.IsNotExist(err) && os.IsNotExist(rec)
		})
		if _, err := os.Stat(homeOn(r, other)); err != nil {
			t.Errorf("another agent's home on %s: %v, want it kept", r.name, err)
		}
	}
}

// A turn is told its runner by the name control has for it, so the name works
// as on. A machine that joined under a name is started without it later, and
// goes by the same name still.
func TestXProcTurnIsToldItsRunnersNameOnControl(t *testing.T) {
	t.Parallel()
	x, _ := startLife(t)
	r := addLifeRunner(t, x, "far")
	r.start()
	told := func(prompt string) {
		t.Helper()
		code, st := x.startTurnX(map[string]any{"folder": r.folder, "agent": "claude", "prompt": prompt, "mode": "direct"})
		if code/100 != 2 {
			t.Fatalf("the turn: %d %+v", code, st)
		}
		x.waitTurnEnd(st.Turn, "completed")
		text := ""
		for _, e := range ofKind(lifeEvents(t, x, st.Session), event.ContextAdded) {
			for _, a := range e.Added {
				text += a.Text + "\n"
			}
		}
		if !strings.Contains(text, " on the runner far. ") {
			t.Errorf("%s: the turn is told:\n%s\nwant the runner far", prompt, text)
		}
	}
	told("one")
	if err := r.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitRunnerGoneAt(t, r.root)
	r.name = "another"
	r.again()
	told("two")
}
