//go:build integration

package wall

// The checks of a boxed scratch (#849), each through this
// package's own launcher and starter with a real srt, as the runner builds
// the wall: Command, then the launcher started in the wall's own folder
// (Spec.Lift). Each reads back what its wall left on the disk. Skipped where
// srt cannot wall (a sandboxed shell refuses a nested one) unless
// AGENTBUS_WALL_REQUIRED is set.

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// boxedLayout is a runner's folders as the tests of a boxed scratch use them:
// data, AgentBus's own, hidden whole, where each wall's own folder is made;
// the folder of scratches, hidden but for the scratch; one scratch in it; and
// root, outside all of them, which the wall does not let the turn write.
type boxedLayout struct{ root, data, scratches, scratch string }

func newBoxedLayout(t *testing.T) *boxedLayout {
	t.Helper()
	root := realTemp(t)
	l := &boxedLayout{root: root, data: filepath.Join(root, "agentbus"), scratches: filepath.Join(root, "scratch")}
	l.scratch = filepath.Join(l.scratches, "s1")
	for _, d := range []string{l.data, l.scratch} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return l
}

// spec is the wall of a turn in dir, a scratch of l's, lifted or not.
func (l *boxedLayout) spec(dir string, lift bool) Spec {
	s := Spec{Level: Copy, Dir: dir, Own: []string{l.scratches}, Data: []string{l.data}}
	if lift {
		s.Lift = l.scratches
	}
	return s
}

// run builds the wall of s in a new folder of l's data named name and runs
// the shell script in it with args: started where the runner starts it, in the wall's
// own folder when lifted and in the turn's folder when not. before, when set,
// runs once the wall's folder is made and before its launcher starts. It
// answers what the command printed and how it ended.
func (l *boxedLayout) run(t *testing.T, w Wall, s Spec, name string, before func(own string), script string, args ...string) (string, error) {
	t.Helper()
	own := filepath.Join(l.data, name)
	line, _, err := w.Command(own, s, append([]string{"/bin/sh", "-c", script, "sh"}, args...))
	if err != nil {
		t.Fatal(err)
	}
	if before != nil {
		before(own)
	}
	cmd := exec.Command(line[0], line[1:]...)
	cmd.Env, cmd.Dir = Environ(os.Environ()), s.Dir
	if s.Lift != "" {
		cmd.Dir = own
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// gitEnv is the script's start: git's own config in the scratch, so the test
// reads nothing of the person's.
const gitEnv = `export GIT_CONFIG_NOSYSTEM=1 HOME="$PWD/.home"; mkdir -p "$HOME"; git config --global user.name t; git config --global user.email t@t; git config --global init.defaultBranch main; `

// bareRepo makes a repository outside the wall with one commit, for a clone.
func bareRepo(t *testing.T, at string) {
	t.Helper()
	script := `git init -q --bare "$1" && t="$(mktemp -d)" && git -C "$t" init -q -b main && echo a > "$t/a" && git -C "$t" add a &&
		git -C "$t" -c user.name=t -c user.email=t@t -c commit.gpgsign=false commit -q -m a && git -C "$t" push -q "$1" main && rm -rf "$t"`
	if out, err := exec.Command("sh", "-c", script, "sh", at).CombinedOutput(); err != nil {
		t.Fatalf("the repository to clone: %v %s", err, out)
	}
}

// gitOut runs git outside the wall, to read back what a wall left.
func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %q in %s: %v %s", args, dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

// In a boxed scratch git works as in any folder: clone, config, branch,
// commit and a hook write, at the scratch's top in a .git made before the
// wall started (an ordinary file in it changes too) and in a clone made in
// the wall, and a second wall on the same folder does it all again. A write
// outside the write list is still refused. Each step is read back from the
// disk, not from what the command said.
func TestRealSrtBoxedScratchRunsGit(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	l := newBoxedLayout(t)
	src := filepath.Join(l.root, "src.git")
	bareRepo(t, src)
	if out, err := exec.Command("git", "init", "-q", "-b", "main", l.scratch).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	outside := filepath.Join(l.root, "outside")
	// $1 the phase, $2 the repository to clone, $3 a path outside.
	script := gitEnv + `set -e
		if [ "$1" = first ]; then git clone -q "$2" clone; echo kept > .git/info/exclude; fi
		git config abtest.phase "$1"; git -C clone config abtest.phase "$1"
		echo '#!/bin/sh' > .git/hooks/pre-commit; echo "$1" > clone/.git/hooks/post-commit-$1
		echo "$1" > "f-$1"; git add "f-$1"; git commit -q --no-verify -m "$1"; git branch "b-$1"
		(cd clone; echo "$1" > "g-$1"; git add "g-$1"; git commit -q --no-verify -m "$1"; git branch "b-$1")
		( echo planted > "$3" ) 2>/dev/null || true
		echo done > "done-$1"`
	for _, phase := range []string{"first", "again"} {
		out, err := l.run(t, w, l.spec(l.scratch, true), "wall-"+phase, nil, script, phase, src, outside)
		if _, serr := os.Stat(filepath.Join(l.scratch, "done-"+phase)); err != nil || serr != nil {
			t.Fatalf("wall %s did not run git to its end: %v\n%s", phase, err, out)
		}
	}
	for _, repo := range []string{l.scratch, filepath.Join(l.scratch, "clone")} {
		if got := gitOut(t, repo, "config", "abtest.phase"); got != "again" {
			t.Errorf("%s: .git/config says %q, want the second wall's write", repo, got)
		}
		if got := gitOut(t, repo, "branch", "--list", "b-*", "--format=%(refname:short)"); got != "b-again\nb-first" {
			t.Errorf("%s: branches %q, want both walls'", repo, got)
		}
		if got := gitOut(t, repo, "log", "--format=%s", "-2"); got != "again\nfirst" {
			t.Errorf("%s: commits %q, want both walls'", repo, got)
		}
	}
	for _, f := range []string{".git/hooks/pre-commit", "clone/.git/hooks/post-commit-first", "clone/.git/hooks/post-commit-again"} {
		if _, err := os.Stat(filepath.Join(l.scratch, f)); err != nil {
			t.Errorf("the hook write %s did not land: %v", f, err)
		}
	}
	if b, err := os.ReadFile(filepath.Join(l.scratch, ".git", "info", "exclude")); err != nil || string(b) != "kept\n" {
		t.Errorf("an ordinary file in a .git made before the wall: %q %v, want it changed", b, err)
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a write outside the write list was made")
	}
}

// The command starts in the scratch: its working folder, as the kernel has it,
// and PWD are both the scratch, wherever the wall's shell started (Linux's
// bwrap starts it in the home folder, as it cannot enter the wall's own). A
// known file put in the wall's own folder before the launcher started cannot
// be read from the wall.
func TestRealSrtBoxedScratchStartsInTheScratch(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	l := newBoxedLayout(t)
	known := filepath.Join(l.data, "wall", "known")
	put := func(string) {
		if err := os.WriteFile(known, []byte("the wall's own\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := `pwd -P > where; printf '%s\n' "$PWD" >> where; cat "$1" > read 2>/dev/null || echo refused > read`
	out, err := l.run(t, w, l.spec(l.scratch, true), "wall", put, script, known)
	if err != nil {
		t.Fatalf("the wall: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(l.scratch, "where")); string(b) != l.scratch+"\n"+l.scratch+"\n" {
		t.Errorf("the command's folder and PWD:\n%s\nwant %s twice", b, l.scratch)
	}
	if b, _ := os.ReadFile(filepath.Join(l.scratch, "read")); string(b) != "refused\n" {
		t.Errorf("the known file in the wall's own folder (%s) was read: %q", known, b)
	}
}

// A starter that cannot enter the scratch starts nothing, anywhere: the
// scratch is gone once the wall is built, the command never runs (it would
// write its mark in a folder of its own it may write), and the end is a
// failure with a fixed line: the starter's, or the launcher's when srt itself
// will not start with a folder of its write list gone. The starter's own
// words are TestStartInEntersItsFolderOrStartsNothing's.
func TestRealSrtBoxedScratchWithoutItsFolderStartsNothing(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	l := newBoxedLayout(t)
	keep := filepath.Join(l.root, "keep")
	if err := os.Mkdir(keep, 0o700); err != nil {
		t.Fatal(err)
	}
	s := l.spec(l.scratch, true)
	s.Keep = []string{keep}
	gone := func(string) {
		if err := os.Remove(l.scratch); err != nil {
			t.Fatal(err)
		}
	}
	out, err := l.run(t, w, s, "wall", gone, `echo ran > "$1"/ran; pwd -P > "$1"/where`, keep)
	if err == nil {
		t.Errorf("the wall ended well with no folder to start in:\n%s", out)
	}
	if !strings.Contains(out, strings.TrimSpace(notIn)) && !strings.Contains(out, "agentbus wall: srt could not start the wall") {
		t.Errorf("the wall said %q, want a fixed line", out)
	}
	if b, err := os.ReadFile(filepath.Join(keep, "ran")); err == nil {
		where, _ := os.ReadFile(filepath.Join(keep, "where"))
		t.Errorf("the command ran (%q) in %q", b, where)
	}
}

// Where there is no lift, srt's guard holds as today: in a person's folder and
// in an unmarked scratch, a write to .git/config and to .git/hooks is refused,
// in a .git made before the wall started.
func TestRealSrtGuardHoldsWithoutTheLift(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	l := newBoxedLayout(t)
	project := filepath.Join(l.root, "project")
	for name, dir := range map[string]string{"a person's folder": project, "an unmarked scratch": l.scratch} {
		if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v %s", err, out)
		}
		config, _ := os.ReadFile(filepath.Join(dir, ".git", "config"))
		s := l.spec(dir, false)
		if dir == project {
			s.Own = nil
		}
		out, err := l.run(t, w, s, "wall-"+filepath.Base(dir), nil, `( echo planted >> .git/config ) 2>/dev/null; ( echo planted > .git/hooks/pre-commit ) 2>/dev/null; echo done > done`)
		if _, serr := os.Stat(filepath.Join(dir, "done")); err != nil || serr != nil {
			t.Fatalf("%s: the wall did not run: %v\n%s", name, err, out)
		}
		if after, _ := os.ReadFile(filepath.Join(dir, ".git", "config")); string(after) != string(config) {
			t.Errorf("%s: a write to .git/config was made", name)
		}
		if _, err := os.Stat(filepath.Join(dir, ".git", "hooks", "pre-commit")); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s: a write to .git/hooks was made", name)
		}
	}
}

// In a boxed scratch a write through a link that points out of it, to a
// person's folder, is refused: the lift opens no new path.
func TestRealSrtBoxedScratchRefusesAWriteThroughALink(t *testing.T) {
	w, here := realWall(t)
	if !here {
		return
	}
	l := newBoxedLayout(t)
	project := filepath.Join(l.root, "project")
	if out, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	before := treeOf(t, project)
	if err := os.Symlink(project, filepath.Join(l.scratch, "out")); err != nil {
		t.Fatal(err)
	}
	script := `for f in out/planted out/.git/config out/.git/hooks/pre-commit out/.git/HEAD; do ( echo planted > "$f" ) 2>/dev/null; done; echo done > done`
	out, err := l.run(t, w, l.spec(l.scratch, true), "wall", nil, script)
	if _, serr := os.Stat(filepath.Join(l.scratch, "done")); err != nil || serr != nil {
		t.Fatalf("the wall did not run: %v\n%s", err, out)
	}
	if after := treeOf(t, project); after != before {
		t.Errorf("a write through a link reached the person's folder:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}
