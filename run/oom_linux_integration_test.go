//go:build integration && linux

package run

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/staysup/agentbus/testwait"
)

// oomScript writes its pid, waits on a fifo, then writes the oom_score_adj
// of a grandchild it starts and its own. No memory is used up: the values
// set are read back.
func oomScript(t *testing.T) (script, pidFile, fifo, out string) {
	t.Helper()
	dir := t.TempDir()
	pidFile, fifo, out = filepath.Join(dir, "pid"), filepath.Join(dir, "go"), filepath.Join(dir, "out")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	script = `echo $$ > ` + pidFile + `.new && mv ` + pidFile + `.new ` + pidFile + `
read x < ` + fifo + `
sh -c "sh -c 'cat /proc/self/oom_score_adj'" > ` + out + `
read v < /proc/$$/oom_score_adj; echo $v >> ` + out
	return
}

// releaseOnceRaised waits until the process the script names has the
// turn's value, then lets the script go on.
func releaseOnceRaised(t *testing.T, pidFile, fifo string, want int) {
	t.Helper()
	testwait.Until(t, "the started process raised", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		v, ok := readOOMScore("/proc/" + strings.TrimSpace(string(b)) + "/oom_score_adj")
		return ok && v == want
	})
	if err := os.WriteFile(fifo, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func checkRaised(t *testing.T, out string, own, want int) {
	t.Helper()
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	w := strconv.Itoa(want)
	if got := strings.Fields(string(b)); len(got) != 2 || got[0] != w || got[1] != w {
		t.Errorf("grandchild and root read %q, want %s for both", got, w)
	}
	if now, _ := readOOMScore("/proc/self/oom_score_adj"); now != own {
		t.Errorf("the runner's own value is %d now, want %d as it was", now, own)
	}
}

// A turn's process and what it starts get a value above the runner's, and
// the runner keeps its own.
func TestTurnProcessesRaisedForOOM(t *testing.T) {
	own := runnerOOMScore()
	want := turnOOMScore(own)
	script, pidFile, fifo, out := oomScript(t)
	e, _ := sandboxEngine(t, "", true, script)
	turn, err := e.Start(Request{Harness: "agy", Folder: t.TempDir(), Prompt: "hi"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	releaseOnceRaised(t, pidFile, fifo, want)
	<-turn.Done()
	checkRaised(t, out, own, want)
}

// A command run_command starts is raised as a turn is.
func TestCommandProcessesRaisedForOOM(t *testing.T) {
	own := runnerOOMScore()
	want := turnOOMScore(own)
	script, pidFile, fifo, out := oomScript(t)
	done := make(chan CommandEnd, 1)
	go func() {
		done <- RunCommand(t.Context(), Command{Line: script, Dir: t.TempDir(), OutputMax: 1 << 10, Turn: "c_00000000000000aa"}, nil)
	}()
	releaseOnceRaised(t, pidFile, fifo, want)
	if end := testwait.Recv(t, "the command's end", done); end.ExitCode != 0 {
		t.Fatalf("command exit %d: %s", end.ExitCode, end.Output)
	}
	checkRaised(t, out, own, want)
}
