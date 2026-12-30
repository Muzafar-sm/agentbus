package runner

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/testwait"
)

// The one rule of a copy's line (copyHolder.waitsFor), with a command control
// declared lost whose process is still stopping, so it still holds the copy:
// a turn passes it, as control lets a turn run beside a command; everything
// else waits until it lets go. (Review t_e820610203a4480d P1: jobs that change
// the files passed it. A removal waits too, by a line of its own: waitForCopy.)
func TestOnlyATurnPassesACommandInItsCopy(t *testing.T) {
	of := func(kind, harness, session string) queue.Job {
		return queue.Job{ID: "job_" + session, Kind: kind, Session: session, Spec: queue.Spec{Workspace: "ws_1", Harness: harness}}
	}
	old, line := of(queue.KindExec, "claude", ""), of(queue.KindTurn, harness.Shell, "s_command")
	command := line
	command.Links.Chain = &queue.Chain{Root: "t_1", By: "t_1", BySession: "s_1"}
	scratched, inScratch := command, of(queue.KindTurn, "claude", "s_1")
	scratched.Spec.Scratch, inScratch.Spec.Scratch = "s_1", "s_1"
	for _, c := range []struct {
		name          string
		command, next queue.Job
		passes        bool
	}{
		{"a turn, an old command", old, of(queue.KindTurn, "claude", "s_1"), true},
		{"a turn, a command", command, of(queue.KindTurn, "claude", "s_1"), true},
		{"a turn of the command's own session", command, of(queue.KindTurn, "claude", "s_command"), false},
		{"a turn in a scratch", scratched, inScratch, false},
		{"a second command", command, of(queue.KindTurn, harness.Shell, "s_2"), false},
		{"a turn, a person's line", line, of(queue.KindTurn, "claude", "s_1"), false},
		{"a second command, an old one", old, of(queue.KindTurn, harness.Shell, "s_2"), false},
		{"an old second command", command, old, false},
		{"a kind added later", command, of("a kind added later", "", ""), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The runner says when an attempt waits for the ones before it:
			// the test reads that, not a pause.
			waiting := make(chan struct{}, 1)
			r := &Runner{cfg: Config{Logf: func(f string, a ...any) {
				t.Logf(f, a...)
				if strings.Contains(f, "waits for") {
					waiting <- struct{}{}
				}
			}}}
			attempt := func(j queue.Job) *attempt { return &attempt{r: r, job: j, stale: make(chan struct{})} }
			ctx := context.Background()
			stopCommand, ok := r.holdCopy(ctx, attempt(c.command)) // the lost command, still stopping
			if !ok {
				t.Fatal("the command did not get its copy")
			}
			// let is set as the command lets go; the attempt reads it the
			// moment it gets the copy, so an entry before that is seen
			// however the goroutines are scheduled.
			var let atomic.Bool
			type entry struct {
				release func()
				early   bool
			}
			got := make(chan entry, 1)
			go func() {
				release, ok := r.holdCopy(ctx, attempt(c.next))
				if ok {
					got <- entry{release, !let.Load()}
				}
			}()
			if c.passes {
				testwait.Recv(t, c.name+" to enter the copy beside the command", got).release()
				if len(waiting) != 0 {
					t.Fatalf("%s waited for a command; a turn runs beside one", c.name)
				}
				stopCommand()
				return
			}
			testwait.Recv(t, c.name+" to wait for the command", waiting)
			let.Store(true)
			stopCommand()
			e := testwait.Recv(t, c.name+" to enter the copy once the command let go", got)
			e.release()
			if e.early {
				t.Fatalf("%s entered the copy while the command before it still ran", c.name)
			}
		})
	}
}
