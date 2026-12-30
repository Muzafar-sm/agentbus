package wall

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// StartArg is the first argument that makes a program the wall's starter:
// agentbus started as "agentbus wall-start <command> [args...]" runs Start.
// Inside the wall the launcher's shell starts it, and it starts the turn's
// command.
const StartArg = "wall-start"

// InArg, first after StartArg, names the folder the command starts in: the
// starter changes into it before it becomes the command (InArg, Start), as
// "agentbus wall-start --in <folder> <command> [args...]". The runner names it,
// for a boxed scratch, whose wall is started in its own folder (Spec.Lift).
// No command starts with it: a command line is a program's path.
const InArg = "--in"

// notStarted is the starter's one line when the command cannot be started.
const notStarted = "agentbus wall: the command could not start in the wall\n"

// notIn is its line when the command's folder could not be entered.
const notIn = "agentbus wall: the command could not start in its folder\n"

// The descriptors the launcher (launch.mjs) starts the starter with, beside
// its stdout and stderr, which go nowhere: the runner's own stdout and
// stderr, and a pipe the starter writes one byte to when it has them.
const (
	outFD    = 3
	errFD    = 4
	statusFD = 5
)

// self is the program that is the starter: this one, as it was started. Read
// once, so a binary replaced on disk since keeps its path.
var self, selfErr = os.Executable()

// Start is the wall's starter: with args the command, it puts the runner's
// stdout and stderr on its own and becomes the command, by execve and
// nothing else. It does not return.
//
// Everything the wall prints as it starts (sandbox-exec, bwrap, the wall's
// shell and its start-up files) goes nowhere: those words can name paths.
// The command's own output goes straight to the runner, through no process
// of the wall's. So what starts the command must never print words of its
// own when the command cannot be started, and must start nothing in its
// place. A shell does both: it prints its own message, naming the command's
// path, and it runs a file execve refuses (ENOEXEC) as a script of its own.
// So does every program that starts a command through the C library's
// execvp, Node.js among them: on Linux, glibc's execvp hands such a file to
// /bin/sh, whose words then reach the record (seen live 2026-11-29, Ubuntu
// 22.04: "…/harness: 1: …: not found" from a file that is not a program,
// started by Node's spawn). No Node.js before 22.15 has a plain execve, so
// the starter is this program: whatever execve refuses is one fixed line,
// and nothing runs.
//
// The variables held while the wall's own Node.js started (Environ) are
// given back to the command as they were set (CommandEnv).
//
// With InArg and a folder first (InArg, Start), it changes into that folder, and
// sets PWD to it, before it becomes the command. A folder it cannot enter, or
// one it finds itself somewhere else in once it did, starts nothing: the
// wall's shell may have started anywhere (bwrap, which cannot enter a folder
// the wall hides, starts it in the home folder on Linux), and the command
// never runs anywhere but where the runner said.
func Start(args []string) {
	os.Exit(start(args, os.Environ(), takeOutput, enter, syscall.Exec))
}

// enter changes into dir and says whether the kernel's own working folder is
// dir then: a path is read again as it is entered.
func enter(dir string) bool {
	if syscall.Chdir(dir) != nil {
		return false
	}
	at, err := unix.Getwd()
	return err == nil && at == dir
}

// takeOutput puts the runner's stdout and stderr (outFD, errFD) on 1 and 2,
// closes the spare ones, and tells the launcher so (statusFD). It fails when
// the starter was not handed them: then nothing was said, and the launcher
// says its fixed line.
func takeOutput() error {
	return moveOutput(outFD, errFD, statusFD, 1, 2)
}

// errNotHanded is moveOutput's answer when a descriptor did not come through
// the exec that started this program.
var errNotHanded = errors.New("not handed")

// moveOutput puts out and errOut on stdout and stderr, closes them, and
// writes one byte to status. It touches nothing unless all three were
// handed (handed). An open number alone proves nothing: Go's runtime may
// already hold 3 and 4 when main starts. Its poller opens them on the first
// timer, which the garbage collector can set during package init. Taking
// those put the poller's epoll and eventfd on 1 and 2 and closed the
// poller's own numbers. The runtime then stopped with exit 2, and its words
// went into the eventfd (seen once on Linux CI, 2026-12-09).
func moveOutput(out, errOut, status, stdout, stderr int) error {
	for _, fd := range []int{out, errOut, status} {
		if !handed(fd) {
			return errNotHanded
		}
	}
	if err := dup(out, stdout); err != nil {
		return err
	}
	if err := dup(errOut, stderr); err != nil {
		return err
	}
	syscall.Close(out)
	syscall.Close(errOut)
	_, err := syscall.Write(status, []byte{1})
	syscall.Close(status)
	return err
}

// handed reports whether fd came through the exec that started this
// program: it is open and not close-on-exec. Every descriptor Go opens
// itself is close-on-exec, the runtime's poller among them, so none of
// this program's own can pass for one the launcher handed.
func handed(fd int) bool {
	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	return err == nil && flags&unix.FD_CLOEXEC == 0
}

func start(args, env []string, take func() error, into func(string) bool, execve func(string, []string, []string) error) int {
	dir := ""
	if len(args) > 0 && args[0] == InArg {
		if len(args) < 2 || !filepath.IsAbs(args[1]) {
			return 126
		}
		dir, args = args[1], args[2:]
	}
	if len(args) < 1 {
		return 126
	}
	if take() != nil {
		return 126
	}
	if dir != "" && !into(dir) {
		os.Stderr.WriteString(notIn)
		return 126
	}
	command := args[0]
	path := command
	if !strings.Contains(command, "/") {
		found, err := exec.LookPath(command)
		if err != nil {
			os.Stderr.WriteString(notStarted)
			return 127
		}
		path = found
	}
	env = CommandEnv(env)
	if dir != "" {
		env = append(slices.DeleteFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "PWD=") }), "PWD="+dir)
	}
	err := execve(path, args, env)
	os.Stderr.WriteString(notStarted)
	if errors.Is(err, syscall.ENOENT) {
		return 127
	}
	return 126
}
