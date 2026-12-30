package run

// A command an agent handed to AgentBus (H1): one shell line run by /bin/sh -c
// in the workspace's folder, on the runner that holds it, with no agent and no
// model call. It is the runner half of an exec job (queue.KindExec); the
// asking turn has ended by the time it starts, and its end is delivered to the
// asking session as a later turn.
//
// Its process tree is tracked as a turn's is (procTree), so a stop, a time
// limit or the runner stopping reaches what it started, and what is left once
// it exits is ended too. Stopping follows Buildkite's agent (job_runner.go
// Cancel): a signal, a grace period, then a kill; SIGTERM, then SIGKILL after
// the grace, as a stopped turn gets.

import (
	"context"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/staysup/agentbus/clock"
	"github.com/staysup/agentbus/logfile"
	"github.com/staysup/agentbus/proctag"
	"github.com/staysup/agentbus/redact"
)

// Command is one command to run.
type Command struct {
	// Line is the shell command line, run by /bin/sh -c.
	Line string
	// Dir is the folder it runs in: the workspace's copy, or its folder.
	Dir string
	// Timeout is the most it may run; it is then stopped and TimedOut.
	Timeout time.Duration
	// Grace is how long a stopped command has between SIGTERM and SIGKILL.
	Grace time.Duration
	// OutputMax bounds the end of its output that is kept.
	OutputMax int
	// Turn and Workspace tag every process the command starts (proctag): the
	// command's own id (c_ and 16 hex digits) and its workspace. Its end
	// stops every process that still carries Turn.
	Turn, Workspace string
	// Trees is the folder its process tree is saved in (Engine.TreeDir).
	// Empty saves none.
	Trees string
	// Logf, when set, gets the log lines of its end (ending).
	Logf func(format string, args ...any)
}

// CommandEnd is how a command ended.
type CommandEnd struct {
	// Started is false when the shell could not be started at all.
	Started bool
	// ExitCode is its exit code, or 128 plus the signal that ended it.
	ExitCode int
	// Output is the end of stdout and stderr together, at most OutputMax
	// bytes; OutputBytes is all it wrote.
	Output      string
	OutputBytes int64
	// TimedOut: it ran past Timeout and was stopped. Stopped: stop closed.
	// Interrupted: ctx ended (the runner is stopping).
	TimedOut, Stopped, Interrupted bool
	Duration                       time.Duration
}

// counted is a Tail that also counts every byte written to it.
type counted struct {
	tail logfile.Tail
	n    atomic.Int64
}

func (c *counted) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return c.tail.Write(p)
}

// RunCommand runs c until it exits, is stopped (stop closes), passes its time
// limit, or ctx ends, and says how it ended. It returns once the command has
// exited and what it left running has been ended.
func RunCommand(ctx context.Context, c Command, stop <-chan struct{}) CommandEnd {
	out := &counted{tail: logfile.Tail{Max: max(c.OutputMax, 1)}}
	cmd := exec.Command("/bin/sh", "-c", c.Line)
	cmd.Dir = c.Dir
	cmd.Env = append(append(commandEnv(os.Environ(), c.Dir), proctag.Env(c.Turn, c.Workspace)...), proctag.Nested(os.Environ())...)
	// Every key the command's environment carries is this process's known
	// value before it starts: what it prints is hidden where it is written.
	redact.Known.Remember(secretValues(cmd.Env)...)
	// Its output comes through a pipe of our own, so cmd.Wait returns when the
	// shell exits. With a writer it also waits for every process that holds the
	// output, and the end of the command began only after that wait: one the
	// shell left behind got a grace period there and another in its end.
	outR, outW, err := os.Pipe()
	if err != nil {
		return CommandEnd{ExitCode: -1}
	}
	defer outR.Close()
	cmd.Stdout, cmd.Stderr = outW, outW
	// Its own session, and so its own process group, as a turn's child: a stop
	// reaches what it started (procTree).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	began := clock.Now()
	err = cmd.Start()
	outW.Close() // the shell holds its own
	if err != nil {
		return CommandEnd{ExitCode: -1}
	}
	raiseOOM(cmd.Process.Pid) // the kernel's memory killer picks it before the runner (oom.go)
	copied := make(chan struct{})
	go func() { _, _ = io.Copy(out, outR); close(copied) }()
	tree := newProcTree(cmd.Process.Pid, nil, func(root int, start int64) *treeFile { return newTreeFile(c.Trees, c.Turn, c.Workspace, root, start) })
	done, exited := make(chan error, 1), make(chan struct{})
	go func() {
		err := cmd.Wait()
		close(exited)
		done <- err
	}()
	ends := newEnding(tree, c.Turn, "turn="+c.Turn, c.Grace, c.Logf, exited)

	end := CommandEnd{Started: true}
	var limit <-chan time.Time
	if c.Timeout > 0 {
		t := time.NewTimer(c.Timeout)
		defer t.Stop()
		limit = t.C
	}
	quit := ctx.Done()
wait:
	for {
		select {
		case err = <-done:
			break wait
		case <-stop:
			stop, end.Stopped = nil, true
			ends.begin(endStop)
		case <-limit:
			limit, end.TimedOut = nil, true
			ends.begin(endTimeout)
		case <-quit:
			quit, end.Interrupted = nil, true
			ends.begin(endInterrupt)
		}
	}
	// What it left goes too, its tree and what only its tag finds: a command
	// lives as long as its turn, and nothing it started outlives it.
	ends.finish()
	// The output ends with the last process that holds it. One that neither
	// the tree nor the tag found may hold it still: its output is given up on
	// at the deadline, or a moment from now when that has passed, so what is
	// in the pipe is read.
	killAt, _ := ends.deadline()
	select {
	case <-copied:
	case <-time.After(max(time.Until(killAt), proctag.KillWait)):
		outR.Close() // the copy then ends with an error
		<-copied
	}
	end.ExitCode = ExitCode(cmd.ProcessState, err)
	end.Duration = clock.Since(began)
	// A start cut inside a line may be the end of a key: its first word goes.
	b, cut := out.tail.Lines()
	end.Output, end.OutputBytes = redact.CutStart(strings.ToValidUTF8(string(b), ""), cut), out.n.Load()
	return end
}

// commandEnv is the runner's environment for a command, without AgentBus's own
// variables: a command runs after its asking turn ended, so it carries no turn
// token. RunCommand adds its own tag after (proctag). PWD names the folder it starts in, as a shell sets it. No GIT_*
// variable passes (gitVar).
func commandEnv(parent []string, dir string) []string {
	out := make([]string, 0, len(parent)+1)
	for _, kv := range parent {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "AGENTBUS_") || k == "PWD" || gitVar(k) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "PWD="+dir)
}

// gitVar says whether k is one of git's own variables, which no turn or
// command inherits from the runner: git reads its repository, work tree,
// index, objects and config from them before the folder it runs in
// (GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR, GIT_INDEX_FILE,
// GIT_OBJECT_DIRECTORY, GIT_ALTERNATE_OBJECT_DIRECTORIES, GIT_NAMESPACE,
// GIT_CEILING_DIRECTORIES, GIT_CONFIG_GLOBAL, GIT_CONFIG_SYSTEM,
// GIT_CONFIG_PARAMETERS, GIT_CONFIG_COUNT and its keys and values,
// GIT_EXEC_PATH, GIT_SSH_COMMAND and the rest in git(1)). Set in the
// runner's environment, one would point git in a copy at the person's own
// repository. Every GIT_ name goes, as the copy's private git strips them
// (isolation's sealedGitEnv), so one git adds later goes too.
func gitVar(k string) bool { return strings.HasPrefix(k, "GIT_") }
