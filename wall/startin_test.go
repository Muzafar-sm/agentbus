package wall

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// With --in, the starter changes into the folder the runner named, sets PWD
// to it, and only then becomes the command. A folder it cannot enter, or one
// it is not in once it entered it, starts nothing anywhere: bwrap starts the
// wall's shell in the home folder when it cannot enter the wall's own (seen
// on Linux, 2026-12-28), so a command that went on from where it was would
// run there.
func TestStartInEntersItsFolderOrStartsNothing(t *testing.T) {
	var calls [][]string
	var gotEnv []string
	execve := func(path string, argv, env []string) error {
		calls = append(calls, append([]string{path}, argv...))
		gotEnv = env
		return syscall.ENOEXEC
	}
	take := func() error { return nil }
	env := []string{"PATH=/usr/bin:/bin", "PWD=/home/someone", "AGENTBUS_WALL_ENV_A=1"}
	var entered []string
	into := func(ok bool) func(string) bool {
		return func(dir string) bool { entered = append(entered, dir); return ok }
	}

	start([]string{InArg, "/work/scratch/s1", "/bin/git", "status"}, env, take, into(true), execve)
	if !slices.Equal(entered, []string{"/work/scratch/s1"}) || len(calls) != 1 || !slices.Equal(calls[0], []string{"/bin/git", "/bin/git", "status"}) {
		t.Fatalf("entered %q, execve calls %q", entered, calls)
	}
	if !slices.Equal(gotEnv, []string{"PATH=/usr/bin:/bin", "A=1", "PWD=/work/scratch/s1"}) {
		t.Errorf("the command's environment %q: PWD must name the folder it starts in, once", gotEnv)
	}

	calls, entered = nil, nil
	if code := start([]string{InArg, "/work/scratch/gone", "/bin/git"}, env, take, into(false), execve); code != 126 || len(calls) != 0 {
		t.Errorf("a folder it cannot enter: exit %d, execve calls %q, want 126 and none", code, calls)
	}
	for _, args := range [][]string{{InArg}, {InArg, "/work/scratch/s1"}, {InArg, "relative", "/bin/git"}} {
		entered = nil
		if code := start(args, env, take, into(true), execve); code != 126 || len(calls) != 0 || len(entered) != 0 {
			t.Errorf("%q: exit %d, entered %q, execve calls %q, want 126 and nothing", args, code, entered, calls)
		}
	}
}

// enter is the kernel's: a folder that is not there is not entered, and one
// that is leaves the process in it, by its real path.
func TestEnterReadsTheFolderBack(t *testing.T) {
	t.Chdir(".") // the test's own folder comes back after it
	dir := realTemp(t)
	if enter(filepath.Join(dir, "gone")) {
		t.Error("entered a folder that is not there")
	}
	if !enter(dir) {
		t.Fatalf("did not enter %s", dir)
	}
	if at, _ := os.Getwd(); at != dir {
		t.Errorf("in %q after entering %q", at, dir)
	}
	// By a link, the folder it is in is not the one named: not entered.
	link := filepath.Join(realTemp(t), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if enter(link) {
		t.Errorf("entered %q, which is a link to %q", link, dir)
	}
}
