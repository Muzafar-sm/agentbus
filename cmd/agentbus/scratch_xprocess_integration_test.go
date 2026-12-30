//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// Sessions with no working folder, with control and each runner a process of its
// own.

// scratchOn is session's scratch on runner name, and whether it is there.
func scratchOn(x *xproc, name, session string) (string, bool) {
	p := filepath.Join(scratchIn(workOf(x.runnerHomes[name])), session)
	_, err := os.Stat(p)
	return p, err == nil
}

// firstOf starts a first turn of agent with no folder and waits for its end.
func firstOf(t *testing.T, x *xproc, agent, prompt string) turnStart {
	t.Helper()
	code, raw := x.post("/api/v0/turns", map[string]any{"agent": agent, "prompt": prompt})
	var st turnStart
	if code != 202 || json.Unmarshal(raw, &st) != nil || st.Session == "" || st.Turn == "" {
		t.Fatalf("a first turn with no folder: %d %s", code, raw)
	}
	if state, why := waitEndedState(t, x, st.Turn); state != queue.TurnCompleted {
		t.Fatalf("the first turn: %s %q", state, why)
	}
	return st
}

// One call starts work on either of two runners that hold no folder. The turn
// runs in its session's scratch, boxed unless its agent asks otherwise, and the
// session stays on that runner. The record names no folder of it.
func TestXProcAFirstTurnWithNoFolder(t *testing.T) {
	t.Parallel()
	for box, wall := range map[string]string{"": "copy", "none": "direct"} {
		t.Run("box="+box, func(t *testing.T) {
			t.Parallel()
			x := startServerEnv(t, nil, "claude")
			x.setAgentEnv("ABTEST_FAKE_MARK=made.txt")
			x.addRunner("one")
			x.addRunner("two")
			agent := boxAgent(t, x, "Writer", box)
			st := firstOf(t, x, agent, "hi")
			if l := wallLevelOf(t, x, st.Session, st.Turn); l != wall {
				t.Errorf("its wall is %q, want %q", l, wall)
			}
			on, off := "one", "two"
			if _, there := scratchOn(x, on, st.Session); !there {
				on, off = off, on
			}
			dir, there := scratchOn(x, on, st.Session)
			if _, err := os.Stat(filepath.Join(dir, "made.txt")); !there || err != nil {
				t.Fatalf("what the turn wrote is in no runner's scratch: %v", err)
			}
			kept := filepath.Join(dir, "kept.txt")
			if err := os.WriteFile(kept, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			for i := range 3 {
				next := startAs(t, x, x.tok, st.Session, agent, "more")
				if state, why := waitEndedState(t, x, next.Turn); state != queue.TurnCompleted {
					t.Fatalf("turn %d: %s %q", i+2, state, why)
				}
			}
			if _, err := os.Stat(kept); err != nil {
				t.Errorf("the scratch did not last: %v", err)
			}
			if _, there := scratchOn(x, off, st.Session); there {
				t.Errorf("a later turn ran on %s, away from the session's files", off)
			}
			_, raw := x.get("/api/v0/sessions/" + st.Session + "/events")
			if strings.Contains(string(raw), dir) || strings.Contains(string(raw), workOf(x.runnerHomes[on])) {
				t.Error("the record names the scratch's path on its machine")
			}
			if !strings.Contains(string(raw), "You have no working folder of the person's. You work in the session's scratch folder") {
				t.Error("the turn is not told that it has no folder")
			}
			for _, e := range x.sessionEvents(st.Session) {
				if e.FolderRef != "" || e.Kind == event.WorkspaceCreated {
					t.Errorf("%s says a folder: %q", e.Kind, e.FolderRef)
				}
			}
		})
	}
}

// An agent asked from a session with no folder with scratch asker, and a
// command it hands over, work in the same scratch. One asked with no place
// works in a scratch of its own, on the same machine. Every result comes back
// to the asker.
func TestXProcAskedFromScratch(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"ask_agent", "ask_agent asker", "run_command"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			x := startServerEnv(t, nil, "claude")
			lead := boxAgent(t, x, "Lead", "")
			helper := boxAgent(t, x, "Helper", "")
			tool, in := "ask_agent", map[string]any{"agent": helper, "prompt": "help"}
			switch name {
			case "ask_agent asker":
				in["scratch"] = "asker"
			case "run_command":
				tool, in = "run_command", map[string]any{"command": "echo made > by-command.txt"}
			}
			args, _ := json.Marshal(map[string]any{"name": tool, "arguments": in})
			out := filepath.Join(t.TempDir(), "mcp-out")
			x.setAgentEnv("ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_MCP_PROMPT=ask it", "ABTEST_FAKE_MCP="+string(args), "ABTEST_FAKE_MCP_OUT="+out)
			x.addRunner("one")
			st := firstOf(t, x, lead, "ask it")
			var asked, askedSession string
			if tool == "run_command" {
				asked = commandOf(t, out)
			} else {
				b, err := os.ReadFile(out)
				if err != nil {
					t.Fatal(err)
				}
				_, body, _ := strings.Cut(string(b), " ")
				isErr, text := mcpReply(t, 200, []byte(body))
				if isErr {
					t.Fatalf("ask_agent: %s", text)
				}
				a := askedTurn(t, text)
				asked, askedSession = a.Turn, a.Session
			}
			if state, why := waitEndedState(t, x, asked); state != queue.TurnCompleted {
				t.Fatalf("the asked turn: %s %q", state, why)
			}
			want := []string{st.Session}
			if name == "ask_agent" {
				want = append(want, askedSession)
			}
			dirs, err := os.ReadDir(scratchIn(workOf(x.runnerHomes["one"])))
			var got []string
			for _, d := range dirs {
				got = append(got, d.Name())
			}
			slices.Sort(got)
			slices.Sort(want)
			if err != nil || !slices.Equal(got, want) {
				t.Fatalf("scratch folders: %v (%v), want %v", got, err, want)
			}
			if dir, _ := scratchOn(x, "one", st.Session); tool == "run_command" {
				if _, err := os.Stat(filepath.Join(dir, "by-command.txt")); err != nil {
					t.Errorf("the command did not run in the scratch: %v", err)
				}
			}
			waitFor(t, "the result as the asker's next turn", func() bool {
				n := 0
				for _, h := range x.turnsIn(st.Session) {
					if h.State == queue.TurnCompleted {
						n++
					}
				}
				return n >= 2
			})
		})
	}
}

// Two sessions in one scratch: archiving the one that was asked leaves it to its
// asker, archiving the asker takes both and the scratch, and no other session's,
// and the asker, brought back by a message, runs again on its runner.
func TestXProcScratchGoesWithItsLastSession(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	lead, helper := boxAgent(t, x, "Lead", ""), boxAgent(t, x, "Helper", "")
	// The child shares the parent's scratch (scratch asker), so the scratch has two sessions.
	args, _ := json.Marshal(map[string]any{"name": "ask_agent", "arguments": map[string]any{"agent": helper, "prompt": "help", "scratch": "asker"}})
	out := filepath.Join(t.TempDir(), "mcp-out")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt", "ABTEST_FAKE_MCP_PROMPT=ask it", "ABTEST_FAKE_MCP="+string(args), "ABTEST_FAKE_MCP_OUT="+out)
	x.addRunner("one")
	x.addRunner("two")
	stays, parent := firstOf(t, x, lead, "hi"), firstOf(t, x, lead, "ask it")
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	_, body, _ := strings.Cut(string(b), " ")
	isErr, text := mcpReply(t, 200, []byte(body))
	if isErr {
		t.Fatalf("ask_agent: %s", text)
	}
	child := askedTurn(t, text)
	ran := func(turn string) {
		t.Helper()
		if state, why := waitEndedState(t, x, turn); state != queue.TurnCompleted {
			t.Fatalf("turn %s: %s %q", turn, state, why)
		}
	}
	ran(child.Turn)
	waitFor(t, "the result as the parent's next turn", func() bool {
		turns := x.turnsIn(parent.Session)
		return len(turns) == 2 && !slices.ContainsFunc(turns, func(h hearTurn) bool { return h.State != queue.TurnCompleted })
	})
	on := "one"
	dir, there := scratchOn(x, on, parent.Session)
	if !there {
		on = "two"
		dir, there = scratchOn(x, on, parent.Session)
	}
	if !there {
		t.Fatal("the scratch is on no runner")
	}
	mark := filepath.Join(dir, "mark")
	if err := os.WriteFile(mark, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	removed := func(session string) *event.Removed {
		t.Helper()
		var got []event.Event
		waitFor(t, "files.removed of "+session, func() bool { got = ofKind(lifeEvents(t, x, session), event.FilesRemoved); return len(got) > 0 })
		return got[len(got)-1].Removed
	}
	lifeArchive(t, x, child.Session, true)
	if m := removed(child.Session); m.Scratch || m.Kept == "" {
		t.Errorf("the child's archive: %+v", m)
	}
	ran(startAs(t, x, x.tok, parent.Session, lead, "more").Turn)
	if _, err := os.Stat(mark); err != nil {
		t.Fatalf("the open parent lost its scratch: %v", err)
	}
	// With the child brought back, the parent's archive takes both, and so the
	// scratch, by whichever removal comes first.
	lifeArchive(t, x, child.Session, false)
	lifeArchive(t, x, parent.Session, true)
	removed(parent.Session)
	waitFor(t, "the scratch to go", func() bool { _, there := scratchOn(x, on, parent.Session); return !there })
	if a := ofKind(lifeEvents(t, x, child.Session), event.SessionArchived); len(a) != 3 || !a[2].Archived || a[2].ArchivedWith != parent.Session {
		t.Errorf("the child's archives: %+v, want the last one with its parent", a)
	}
	if _, there := scratchOn(x, on, parent.Session); there {
		t.Error("the scratch stays with no open session")
	}
	ran(startAs(t, x, x.tok, parent.Session, lead, "again").Turn)
	if _, there := scratchOn(x, on, parent.Session); !there {
		t.Error("the session brought back did not run on its runner")
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("the scratch brought back is not a fresh one")
	}
	_, one := scratchOn(x, "one", stays.Session)
	if _, two := scratchOn(x, "two", stays.Session); !one && !two {
		t.Error("another session's scratch went too")
	}
}

// A scratch that is gone from its machine stops the session's next turn, with
// the reason in the record, and is not made again. Archived and opened again,
// the session runs in a new one, as the reason says.
func TestXProcAScratchThatIsGoneIsSaid(t *testing.T) {
	t.Parallel()
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv("ABTEST_FAKE_MARK=made.txt")
	x.addRunner("one")
	agent := boxAgent(t, x, "Writer", "")
	st := firstOf(t, x, agent, "hi")
	dir, there := scratchOn(x, "one", st.Session)
	if !there {
		t.Fatal("the first turn has no scratch")
	}
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	next := startAs(t, x, x.tok, st.Session, agent, "more")
	state, why := waitEndedState(t, x, next.Turn)
	if state != queue.TurnFailed || !strings.Contains(why, "scratch folder and the files in it are gone") || !strings.Contains(why, "start a new session, or archive this one") {
		t.Fatalf("the next turn: %s %q", state, why)
	}
	if _, there := scratchOn(x, "one", st.Session); there {
		t.Fatal("an empty scratch was made in its place")
	}
	lifeArchive(t, x, st.Session, true)
	waitFor(t, "files.removed", func() bool { return len(ofKind(lifeEvents(t, x, st.Session), event.FilesRemoved)) > 0 })
	again := startAs(t, x, x.tok, st.Session, agent, "again")
	if state, why := waitEndedState(t, x, again.Turn); state != queue.TurnCompleted {
		t.Fatalf("the session opened again: %s %q", state, why)
	}
	if _, err := os.Stat(filepath.Join(dir, "made.txt")); err != nil {
		t.Errorf("it did not run in a new scratch: %v", err)
	}
}
