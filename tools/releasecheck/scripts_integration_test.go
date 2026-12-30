//go:build integration

package releasecheck

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func script(t *testing.T, name string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join("..", name))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func run(t *testing.T, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.invalid",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.invalid")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := run(t, dir, append([]string{"-c", `git "$@"`, "git"}, args...)...); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// The tag check: a plain vX.Y.Z, on main, with its notes. A prerelease tag
// would become the Latest release that install.sh and Homebrew take.
func TestReleaseCheckTag(t *testing.T) {
	check := script(t, "release-check-tag.sh")
	repo := t.TempDir()
	git(t, repo, "init", "-q", "-b", "main")
	for _, tag := range []string{"v0.6.11", "v0.6.10", "v1.2.3-rc.1", "v0.6", "v0.6.11.1", "v0..1", "0.6.11", "v0.6.11\nv1"} {
		write(t, filepath.Join(repo, "release-notes", tag+".md"), "notes\n")
	}
	write(t, filepath.Join(repo, "CHANGELOG.md"), "# Changelog\n\n## 0.6.11 (2026-12-05)\n\n- one\n")
	write(t, filepath.Join(repo, "changes", "README.md"), "how\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "one")
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")

	for _, c := range []struct {
		tag string
		ok  bool
	}{
		{"v0.6.11", true},
		{"v1.2.3-rc.1", false},
		{"v0.6", false},
		{"v0.6.11.1", false},
		{"v0..1", false},
		{"0.6.11", false},
		{"v0.6.11\nv1", false},
		{"v0.6.12", false}, // no notes file
		{"v0.6.10", false}, // not in CHANGELOG.md
	} {
		out, err := run(t, repo, check, c.tag)
		if (err == nil) != c.ok {
			t.Errorf("tag %q: ok=%v, want %v\n%s", c.tag, err == nil, c.ok, out)
		}
	}

	// A change file left in changes/: the join was not run.
	write(t, filepath.Join(repo, "changes", "late.fixed.md"), "- late\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "late")
	git(t, repo, "update-ref", "refs/remotes/origin/main", "HEAD")
	if out, err := run(t, repo, check, "v0.6.11"); err == nil || !strings.Contains(out, "changes/late.fixed.md was not joined") {
		t.Errorf("a change file left in changes/ passed: %v\n%s", err, out)
	}

	// A commit that is not on main.
	git(t, repo, "checkout", "-q", "-b", "side")
	write(t, filepath.Join(repo, "x"), "x\n")
	git(t, repo, "add", "-A")
	git(t, repo, "commit", "-q", "-m", "side")
	if out, err := run(t, repo, check, "v0.6.11"); err == nil || !strings.Contains(out, "not on main") {
		t.Errorf("a commit off main passed: %v\n%s", err, out)
	}
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// fakeRelease makes a dist and a tools-source as goreleaser and pack-tools.sh
// leave them, and returns the two folders and the notes file.
func fakeRelease(t *testing.T, lines func(map[string]string) string) (dist, src, notes string) {
	t.Helper()
	root := t.TempDir()
	dist = filepath.Join(root, "dist")
	src = filepath.Join(root, "tools-source")
	notes = filepath.Join(root, "notes.md")
	files := map[string]string{
		"agentbus_0.6.11_darwin_arm64.tar.gz": "archive",
		"agentbus_0.6.11_tools-build.tar.gz":  "scripts",
		"socat-1.8.1.3.tar.gz":                "socat source",
	}
	write(t, filepath.Join(dist, "agentbus_0.6.11_darwin_arm64.tar.gz"), files["agentbus_0.6.11_darwin_arm64.tar.gz"])
	write(t, filepath.Join(src, "agentbus-tools-build.tar.gz"), files["agentbus_0.6.11_tools-build.tar.gz"])
	write(t, filepath.Join(src, "upstream", "socat-1.8.1.3.tar.gz"), files["socat-1.8.1.3.tar.gz"])
	// In dist, but not named by checksums.txt: never published.
	write(t, filepath.Join(dist, "config.yaml"), "goreleaser's own")
	write(t, filepath.Join(dist, "homebrew", "Formula", "agentbus.rb"), "class Agentbus < Formula\nend\n")
	write(t, notes, "The notes.\n")
	write(t, filepath.Join(dist, "checksums.txt"), lines(files))
	return dist, src, notes
}

func checksums(files map[string]string) string {
	var b strings.Builder
	for _, n := range []string{"agentbus_0.6.11_darwin_arm64.tar.gz", "agentbus_0.6.11_tools-build.tar.gz", "socat-1.8.1.3.tar.gz"} {
		fmt.Fprintf(&b, "%s  %s\n", sum(files[n]), n)
	}
	return b.String()
}

// release-files.sh publishes exactly what checksums.txt names, each file
// checked against its sum, and nothing else.
func TestReleaseFiles(t *testing.T) {
	gather := script(t, "release-files.sh")

	t.Run("gathers what checksums.txt names", func(t *testing.T) {
		dist, src, notes := fakeRelease(t, checksums)
		out := filepath.Join(t.TempDir(), "out")
		if o, err := run(t, ".", gather, dist, src, notes, out); err != nil {
			t.Fatalf("%v\n%s", err, o)
		}
		entries, err := os.ReadDir(filepath.Join(out, "release"))
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		want := "agentbus_0.6.11_darwin_arm64.tar.gz agentbus_0.6.11_tools-build.tar.gz checksums.txt socat-1.8.1.3.tar.gz"
		if got := strings.Join(names, " "); got != want {
			t.Errorf("release holds %s, want %s", got, want)
		}
		for _, f := range []string{"agentbus.rb", "notes.md"} {
			if _, err := os.Stat(filepath.Join(out, f)); err != nil {
				t.Errorf("no %s: %v", f, err)
			}
		}
	})

	for name, lines := range map[string]func(map[string]string) string{
		"a file that does not match its sum": func(f map[string]string) string {
			return strings.Replace(checksums(f), sum(f["socat-1.8.1.3.tar.gz"]), sum("other"), 1)
		},
		"a name with a folder": func(f map[string]string) string {
			return checksums(f) + sum("x") + "  ../x\n"
		},
		"a name with no file": func(f map[string]string) string {
			return checksums(f) + sum("x") + "  missing.tar.gz\n"
		},
		"a name given twice": func(f map[string]string) string {
			return checksums(f) + sum(f["socat-1.8.1.3.tar.gz"]) + "  socat-1.8.1.3.tar.gz\n"
		},
		"a sum that is not a sha256 beside good lines": func(f map[string]string) string {
			return strings.Replace(checksums(f), sum(f["socat-1.8.1.3.tar.gz"]), "invalid", 1)
		},
		"a line that is not SUM NAME": func(f map[string]string) string {
			return checksums(f) + "only\n"
		},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			dist, src, notes := fakeRelease(t, lines)
			out := filepath.Join(t.TempDir(), "out")
			if o, err := run(t, ".", gather, dist, src, notes, out); err == nil {
				t.Errorf("it passed\n%s", o)
			}
		})
	}

	t.Run("refuses empty notes", func(t *testing.T) {
		dist, src, notes := fakeRelease(t, checksums)
		write(t, notes, "")
		if o, err := run(t, ".", gather, dist, src, notes, filepath.Join(t.TempDir(), "out")); err == nil {
			t.Errorf("it passed\n%s", o)
		}
	})
}

// fakeGh puts a gh on PATH that serves a release run's files from dir and
// records every PUT in dir/put. Reading the latest release changes the tap's
// sha, as a newer release landing at that moment would, so a PUT with
// sha=0123abcd shows the sha was read first.
func fakeGh(t *testing.T, dir string) []string {
	t.Helper()
	bin := filepath.Join(dir, "bin")
	// Every call must be the exact one the script makes: a wrong tag, path or
	// flag would read or write something else with the real gh.
	write(t, filepath.Join(bin, "gh"), `#!/bin/sh
f=`+dir+`
refuse() { echo "fake gh: $*" >&2; exit 2; }
tap=repos/staysup/homebrew-tap/contents/Formula/agentbus.rb
case "$*" in
"run download 12345 -R staysup/agentbus -n release -D "*)
	out=$9
	mkdir -p "$out"
	[ ! -e "$f/formula" ] || cp "$f/formula" "$out/agentbus.rb"
	# A download that stops part way still leaves files behind.
	[ ! -e "$f/download-fails" ] || exit 1
	;;
"release download v0.6.11 -R staysup/agentbus -p checksums.txt -O -") cat "$f/checksums" ;;
"release view -R staysup/agentbus --json tagName --jq .tagName")
	[ ! -e "$f/view-fails" ] || exit 1
	cat "$f/latest"
	echo 4567ef01 >"$f/sha"
	;;
"api $tap --jq .sha")
	[ ! -e "$f/sha-empty" ] || exit 0
	if [ -e "$f/sha" ]; then cat "$f/sha"; else echo 0123abcd; fi
	;;
"api -X PUT $tap "*)
	[ ! -e "$f/put-fails" ] || exit 1
	echo "$@" >>"$f/put"
	;;
*) refuse "$*" ;;
esac
`)
	if err := os.Chmod(filepath.Join(bin, "gh"), 0o755); err != nil {
		t.Fatal(err)
	}
	return []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH")}
}

// release-formula.sh writes the tap only with a formula of the asked version,
// and only when that version is the latest release. The review of 2026-12-02
// found the pasted steps it replaced would write an empty formula when the
// download failed.
func TestReleaseFormula(t *testing.T) {
	put := script(t, "release-formula.sh")
	sumA, sumB := sum("darwin_arm64"), sum("linux_amd64")
	good := "class Agentbus < Formula\n  version \"0.6.11\"\n      sha256 \"" + sumA + "\"\n      sha256 \"" + sumB + "\"\nend\n"
	published := sumA + "  agentbus_0.6.11_darwin_arm64.tar.gz\n" + sumB + "  agentbus_0.6.11_linux_amd64.tar.gz\n"
	for _, c := range []struct {
		name    string
		formula string // "" for none
		latest  string
		fails   bool // the download fails
		ok      bool
		mark    string // a file that makes one fake call fail
		tag     string // the tag asked for; v0.6.11 when empty
	}{
		{"the PUT fails", good, "v0.6.11", false, false, "put-fails", ""},
		{"the latest release cannot be read", good, "v0.6.11", false, false, "view-fails", ""},
		{"the tap's sha is empty", good, "v0.6.11", false, false, "sha-empty", ""},
		{"a tag that is not a version", good, "v0.6.11", false, false, "", "0.6.11"},
		{"a tag that is a pattern", strings.Replace(good, "0.6.11", "0x6y11", 1), "v0.6.11", false, false, "", "v0.6.11"},
		{"a sum the release did not publish", strings.Replace(good, sumB, sum("other build"), 1), "v0.6.11", false, false, "", ""},
		{"no sum at all", "class Agentbus < Formula\n  version \"0.6.11\"\nend\n", "v0.6.11", false, false, "", ""},
		{"writes the formula", good, "v0.6.11", false, true, "", ""},
		{"the download fails", good, "v0.6.11", true, false, "", ""},
		{"the run has no formula", "", "v0.6.11", false, false, "", ""},
		{"the formula is empty", "\n", "v0.6.11", false, false, "", ""},
		{"the formula is another version", strings.Replace(good, "0.6.11", "0.6.10", 1), "v0.6.11", false, false, "", ""},
		{"a newer release is out", good, "v0.6.12", false, false, "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			env := fakeGh(t, dir)
			if c.formula != "" {
				write(t, filepath.Join(dir, "formula"), c.formula)
			}
			if c.fails {
				write(t, filepath.Join(dir, "download-fails"), "")
			}
			if c.mark != "" {
				write(t, filepath.Join(dir, c.mark), "")
			}
			tag := c.tag
			if tag == "" {
				tag = "v0.6.11"
			}
			write(t, filepath.Join(dir, "latest"), c.latest+"\n")
			write(t, filepath.Join(dir, "checksums"), published)
			cmd := exec.Command("sh", put, tag, "12345")
			cmd.Env = append(os.Environ(), env...)
			out, err := cmd.CombinedOutput()
			if (err == nil) != c.ok {
				t.Fatalf("ok=%v, want %v\n%s", err == nil, c.ok, out)
			}
			b, perr := os.ReadFile(filepath.Join(dir, "put"))
			if !c.ok {
				if perr == nil {
					t.Errorf("it wrote the tap: %s", b)
				}
				return
			}
			want := base64.StdEncoding.EncodeToString([]byte(good))
			if perr != nil || !strings.HasPrefix(string(b), "api -X PUT repos/staysup/homebrew-tap/contents/Formula/agentbus.rb ") ||
				!strings.Contains(string(b), "content="+want) || !strings.Contains(string(b), "sha=0123abcd") {
				t.Errorf("the PUT was %q, want the formula and the tap's sha", b)
			}
		})
	}
}

// changelog-join.sh moves every change file into CHANGELOG.md under the new
// version, sections in a fixed order, and removes them. It writes nothing
// when one file is wrong, or when the version is there already.
func TestChangelogJoin(t *testing.T) {
	join := script(t, "changelog-join.sh")
	const old = "# Changelog\n\nIntro.\n\n## 0.6.12 (2026-12-07)\n\n- old\n"
	setup := func(t *testing.T, files map[string]string) string {
		dir := t.TempDir()
		write(t, filepath.Join(dir, "CHANGELOG.md"), old)
		write(t, filepath.Join(dir, "changes", "README.md"), "how\n")
		for n, c := range files {
			write(t, filepath.Join(dir, "changes", n), c)
		}
		return dir
	}
	read := func(t *testing.T, p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}

	t.Run("joins in section order and removes the files", func(t *testing.T) {
		dir := setup(t, map[string]string{
			"b.added.md":    "- **B.** Two lines,\n  wrapped.\n\n",
			"a.added.md":    "- A.", // no final newline
			"x.fixed.md":    "- X.\n",
			"s.security.md": "- S.\n",
		})
		if out, err := run(t, dir, join, "0.6.14", "2026-12-09"); err != nil {
			t.Fatalf("join: %v\n%s", err, out)
		}
		want := "# Changelog\n\nIntro.\n\n## 0.6.14 (2026-12-09)\n\n" +
			"[Release notes](https://github.com/StaysUp/agentbus/releases/tag/v0.6.14)\n\n" +
			"### Security\n\n- S.\n\n" +
			"### Added\n\n- A.\n- **B.** Two lines,\n  wrapped.\n\n" +
			"### Fixed\n\n- X.\n\n" + "## 0.6.12 (2026-12-07)\n\n- old\n"
		if got := read(t, filepath.Join(dir, "CHANGELOG.md")); got != want {
			t.Errorf("CHANGELOG.md:\n%s\nwant:\n%s", got, want)
		}
		left, _ := filepath.Glob(filepath.Join(dir, "changes", "*"))
		if len(left) != 1 || filepath.Base(left[0]) != "README.md" {
			t.Errorf("changes/ after the join: %v, want README.md only", left)
		}
		// The same version again is refused.
		write(t, filepath.Join(dir, "changes", "c.fixed.md"), "- C.\n")
		if out, err := run(t, dir, join, "0.6.14"); err == nil || !strings.Contains(out, "already has 0.6.14") {
			t.Errorf("a second join of 0.6.14: %v\n%s", err, out)
		}
	})

	for name, c := range map[string]struct {
		file, content, msg string
	}{
		"an unknown section":   {"a.misc.md", "- A.\n", "'misc' is not a section"},
		"no section":           {"a.md", "- A.\n", "name it changes/<name>.<section>.md"},
		"not a list item":      {"a.added.md", "A.\n", `start it with "- "`},
		"an empty change file": {"a.added.md", "", "is empty"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := setup(t, map[string]string{"ok.added.md": "- Fine.\n", c.file: c.content})
			out, err := run(t, dir, join, "0.6.14")
			if err == nil || !strings.Contains(out, c.msg) {
				t.Errorf("join: %v, want %q\n%s", err, c.msg, out)
			}
			if got := read(t, filepath.Join(dir, "CHANGELOG.md")); got != old {
				t.Errorf("CHANGELOG.md changed:\n%s", got)
			}
			if _, err := os.Stat(filepath.Join(dir, "changes", "ok.added.md")); err != nil {
				t.Errorf("a good change file went: %v", err)
			}
		})
	}

	t.Run("a version the tag check would refuse", func(t *testing.T) {
		for _, v := range []string{"0.6", "0.6.14.1", "v0.6.14", "0..1", ""} {
			dir := setup(t, map[string]string{"ok.added.md": "- Fine.\n"})
			if out, err := run(t, dir, join, v); err == nil || !strings.Contains(out, "is not a version") {
				t.Errorf("join %q: %v\n%s", v, err, out)
			}
			if got := read(t, filepath.Join(dir, "CHANGELOG.md")); got != old {
				t.Errorf("join %q changed CHANGELOG.md:\n%s", v, got)
			}
		}
	})

	t.Run("nothing to join", func(t *testing.T) {
		dir := setup(t, nil)
		if out, err := run(t, dir, join, "0.6.14"); err == nil || !strings.Contains(out, "nothing to join") {
			t.Errorf("join: %v\n%s", err, out)
		}
	})
}
