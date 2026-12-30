package main

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Only up and runner start themselves again in a namespace; AGENTBUS_USERNS
// =off keeps them out.
func TestUsernsOnlyWhereItShould(t *testing.T) {
	t.Parallel()
	env := func(k string) string {
		if k == usernsEnv {
			return usernsOff
		}
		return ""
	}
	for _, args := range [][]string{nil, {"server"}, {"version"}, {"api", "GET", "/api/v0/turns"}, {"up"}, {"runner", "-server", "http://x"}} {
		if code, done := userns(args, env, io.Discard); done || code != 0 {
			t.Fatalf("%v: done %v, code %d", args, done, code)
		}
	}
}

// The probe for an overlay writes nothing where old copies are, and leaves
// nothing in the work folder, whatever it answers. With no copies folder there,
// it makes none.
func TestTheOverlayProbeLeavesNoTrace(t *testing.T) {
	t.Parallel()
	work := filepath.Join(t.TempDir(), "work")
	names := func() string {
		t.Helper()
		var all []string
		err := filepath.WalkDir(work, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			fi, err := d.Info()
			if err == nil && p != work {
				all = append(all, p+" "+fi.ModTime().String())
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(all, "\n")
	}
	overlayIn(work)
	if left := names(); left != "" {
		t.Errorf("a probe in a new work folder left:\n%s", left)
	}
	if err := os.MkdirAll(filepath.Join(copiesIn(work), ".isolation", "ws_0123456789abcdef"), 0o700); err != nil {
		t.Fatal(err)
	}
	was := names()
	overlayIn(work)
	if now := names(); now != was {
		t.Errorf("a probe changed the work folder:\n%s\nwas:\n%s", now, was)
	}
}

// Issue #146: when AppArmor is why there is no namespace, up says in one
// plain line that turns in the box cannot run, why, and the command that lifts
// it. Any other reason keeps the full line.
func TestOutsideLine(t *testing.T) {
	t.Parallel()
	advice := "; AppArmor (Ubuntu 24.04) gives user namespaces only to a program with a profile, and agentbus has none" +
		"; add it, once: curl -fsSL https://example/install.sh | sudo sh -s apparmor /usr/local/bin/agentbus"
	why := "the namespace was made but cannot mount (make-rslave: permission denied)" + advice
	got := outsideLine(why, advice)
	if want := "Turns in the box cannot run on this machine; turns with no box still run" + advice; got != want {
		t.Fatalf("AppArmor: %q, want %q", got, want)
	}
	if strings.Contains(got, "\n") || strings.Contains(got, "make-rslave") {
		t.Fatalf("not one plain line: %q", got)
	}
	other := "a pipe to the child could not be made"
	if got := outsideLine(other, advice); !strings.HasSuffix(got, ": "+other) || strings.Contains(got, "in the box") {
		t.Fatalf("other reason: %q", got)
	}
	if got := outsideLine(other, ""); !strings.HasSuffix(got, ": "+other) {
		t.Fatalf("no advice: %q", got)
	}
}
