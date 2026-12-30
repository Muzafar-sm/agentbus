//go:build integration

package releasecheck

import (
	"os"
	"path/filepath"
	"testing"
)

// pack-cockpit.sh packs a release's tag even beside a branch of the same
// name, which git takes first when the name is short (found in review,
// 2026-12-24), and a branch for any other name.
func TestPackCockpitTakesTheTag(t *testing.T) {
	bin := t.TempDir()
	// npm run build, for a cockpit whose build is its one source file.
	write(t, filepath.Join(bin, "npm"), "#!/bin/sh\nmkdir -p dist && cp page dist/index.html\n")
	if err := os.Chmod(filepath.Join(bin, "npm"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	repo := t.TempDir()
	commit := func(page string) {
		t.Helper()
		write(t, filepath.Join(repo, "page"), page)
		git(t, repo, "add", ".")
		git(t, repo, "commit", "-q", "-m", page)
	}
	git(t, repo, "init", "-q")
	git(t, repo, "checkout", "-q", "-b", "main")
	commit("the release")
	git(t, repo, "tag", "v9.9.9")
	git(t, repo, "checkout", "-q", "-b", "v9.9.9")
	commit("a branch named as the release")
	git(t, repo, "checkout", "-q", "main")
	commit("main")
	t.Setenv("COCKPIT_REPO", repo)

	for ref, want := range map[string]string{"v9.9.9": "the release", "main": "main"} {
		root := t.TempDir()
		write(t, filepath.Join(root, "tools", "pack-cockpit.sh"), string(repoFile(t, "tools/pack-cockpit.sh")))
		write(t, filepath.Join(root, "cockpit", "dist", ".keep"), "")
		out, err := run(t, root, filepath.Join(root, "tools", "pack-cockpit.sh"), ref)
		if err != nil {
			t.Fatalf("%s: %v\n%s", ref, err, out)
		}
		got, err := os.ReadFile(filepath.Join(root, "cockpit", "dist", "index.html"))
		if err != nil || string(got) != want {
			t.Errorf("packed %s: %q %v, want %q", ref, got, err, want)
		}
	}
	// A release whose tag is not there packs nothing, whatever the branches.
	git(t, repo, "tag", "-d", "v9.9.9")
	root := t.TempDir()
	write(t, filepath.Join(root, "tools", "pack-cockpit.sh"), string(repoFile(t, "tools/pack-cockpit.sh")))
	write(t, filepath.Join(root, "cockpit", "dist", ".keep"), "")
	if out, err := run(t, root, filepath.Join(root, "tools", "pack-cockpit.sh"), "v9.9.9"); err == nil {
		t.Errorf("a release with no tag was packed:\n%s", out)
	}
}
