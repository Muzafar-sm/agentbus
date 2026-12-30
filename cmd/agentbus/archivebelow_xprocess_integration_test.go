//go:build integration

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

// Archiving a session whose agent asked another, or handed over a command, that
// still works: the one below is archived with it and works on to its end. Then
// its files go, and its result brings neither back. A message brings back the
// one it is sent to.
func TestXProcArchiveTakesTheSessionBelow(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"ask_agent", "run_command"} {
		t.Run(tool, func(t *testing.T) {
			t.Parallel()
			x := startServerEnv(t, nil, "claude")
			lead, helper := boxAgent(t, x, "Lead", ""), boxAgent(t, x, "Helper", "")
			folder := realTemp(t)
			hold := filepath.Join(t.TempDir(), "hold")
			in := map[string]any{"agent": helper, "prompt": "help"}
			if tool == "run_command" {
				hold = filepath.Join(folder, "hold")
				in = map[string]any{"command": "until [ -e hold ]; do sleep 0.05; done"}
			}
			args, _ := json.Marshal(map[string]any{"name": tool, "arguments": in})
			out := filepath.Join(t.TempDir(), "mcp-out")
			x.setAgentEnv("ABTEST_FAKE_MCP_PROMPT=ask it", "ABTEST_FAKE_MCP="+string(args), "ABTEST_FAKE_MCP_OUT="+out,
				"ABTEST_FAKE_WAIT="+hold, "ABTEST_FAKE_WAIT_PROMPT=help")
			x.addRunner("far", folder)
			parent, _ := sessionIn(t, x, x.folders()[0])
			first := startAs(t, x, x.tok, parent, lead, "ask it")
			if state, why := waitEndedState(t, x, first.Turn); state != queue.TurnCompleted {
				t.Fatalf("the asking turn: %s %q", state, why)
			}
			var work string
			if tool == "run_command" {
				work = commandOf(t, out)
			} else {
				work, _, _ = askedWork(t, out)
			}
			_, raw := x.get("/api/v0/turns/" + work)
			var v struct{ Turn struct{ Session string } }
			if err := json.Unmarshal(raw, &v); err != nil || v.Turn.Session == "" || v.Turn.Session == parent {
				t.Fatalf("the work's session: %v %s", err, raw)
			}
			child := v.Turn.Session
			waitFor(t, "the work to run", func() bool { return x.turnState(work) == "working" })

			lifeArchive(t, x, parent, true)
			archives := func(session string) []event.Event { return ofKind(lifeEvents(t, x, session), event.SessionArchived) }
			p, c := archives(parent), archives(child)
			if len(p) != 1 || p[0].ArchivedWith != "" || len(c) != 1 || !c[0].Archived || c[0].ArchivedWith != parent || c[0].By == nil {
				t.Fatalf("archived: parent %+v, child %+v", p, c)
			}
			if s := x.turnState(work); s != "working" {
				t.Fatalf("the work is %s after the archive, want it still working", s)
			}
			if err := os.WriteFile(hold, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			x.waitTurnEnd(work, "completed")
			waitFor(t, "the result to be refused", func() bool {
				r := ofKind(lifeEvents(t, x, parent), event.DeliveryRefused)
				return len(r) == 1 && r[0].Origin != nil && r[0].Origin.Turn == work
			})
			waitFor(t, "the machine to say what it removed of each", func() bool {
				for _, s := range []string{parent, child} {
					r := ofKind(lifeEvents(t, x, s), event.FilesRemoved)
					if len(r) != 1 || r[0].Removed.Error != "" {
						return false
					}
				}
				return true
			})
			if len(archives(parent)) != 1 || len(archives(child)) != 1 || len(x.turnsIn(parent)) != 1 {
				t.Errorf("after the result: parent %+v, child %+v, %d turns in the parent", archives(parent), archives(child), len(x.turnsIn(parent)))
			}

			again := startAs(t, x, x.tok, parent, lead, "again")
			if state, why := waitEndedState(t, x, again.Turn); state != queue.TurnCompleted {
				t.Fatalf("the message: %s %q", state, why)
			}
			if a := archives(parent); len(a) != 2 || a[1].Archived || len(archives(child)) != 1 {
				t.Errorf("after a message: parent %+v, child %+v", a, archives(child))
			}
			if n := len(x.turnsIn(parent)); n != 2 {
				t.Errorf("%d turns in the parent, want no result among them", n)
			}
		})
	}
}
