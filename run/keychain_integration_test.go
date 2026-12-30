//go:build integration

package run

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/staysup/agentbus/wall"
)

// A walled turn whose HOME moves to the session's home (agy's, on its own
// login) finds an item of the person's login Keychain, in a real srt wall,
// and the wall still refuses a file write through the home's Keychains link.
// The item is one this test adds and removes, with a random name and a
// random value, so no real login is read; the turn only reads security's
// exit code. Before the Keychains link, security found nothing (exit 44)
// with HOME at the session's home, and agy 1.5.29 waited on a sign-in
// prompt (2026-12-11). The runner's start check (Config.KeychainHas) finds
// the item from the same home, and nothing from a home with no link.
//
// It uses the person's real HOME and login Keychain, so it needs a Keychain
// that is unlocked, and skips where srt cannot build a wall (needRealWall).
// It runs in CI only (CI is set there), whose machine holds nobody's logins:
// no test writes a person's own login Keychain.
func TestRealSrtWalledHomeReachesTheLoginKeychain(t *testing.T) {
	if os.Getenv("CI") == "" {
		t.Skip("CI only: it writes the login Keychain")
	}
	needRealWall(t)
	realHome := os.Getenv("HOME")
	keychains := filepath.Join(realHome, "Library", "Keychains")
	if fi, err := os.Stat(keychains); err != nil || !fi.IsDir() {
		t.Skipf("no login Keychain folder at %s", keychains)
	}
	item, value, probe := "agentbus-test-"+randomHex(8), randomHex(8), "agentbus-test-write-"+randomHex(8)
	add := exec.Command("/usr/bin/security", "add-generic-password", "-s", item, "-a", "agentbus-test", "-w", value)
	if out, err := add.CombinedOutput(); err != nil {
		t.Skipf("cannot add a test item to the login Keychain (locked?): %v %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/usr/bin/security", "delete-generic-password", "-s", item).CombinedOutput(); err != nil {
			t.Errorf("the test item %s could not be removed: %v %s", item, err, out)
		}
		// Only if the wall let the write through, which the test fails on.
		_ = os.Remove(filepath.Join(keychains, probe))
	})

	// The runner's own check, outside any wall.
	if found, known := KeychainHas(realHome, item); !found || !known {
		t.Fatalf("the test item from the real home: found %v, known %v", found, known)
	}
	if found, known := KeychainHas(realDir(t), item); found || !known {
		t.Fatalf("the test item from a home with no Keychains link: found %v, known %v; want not found", found, known)
	}

	script := `/usr/bin/security find-generic-password -s ` + item + ` > /dev/null 2>&1; echo $? > found-code; ` +
		`echo planted > "$HOME/Library/Keychains/` + probe + `" 2> /dev/null; echo $? > write-code; ` +
		`echo "$HOME" > home; echo done > done`
	// The runner's layout (wallHomeEngine): the sessions' homes in the
	// copies folder, which the wall lets a turn read only its own of.
	data, copies := realDir(t), realDir(t)
	homes := filepath.Join(copies, ".homes")
	var asked []string
	build, env := realSrt(t)
	e, st := wallEngineEnv(t, script, build, env, func(c *Config) {
		c.WallRefused = wallRefusals
		c.WallPath = wall.MachinePath()
		c.Personal, c.Homes, c.HomesMade = true, homes, filepath.Join(data, "homes-made")
		c.WallFolders = func() ([]string, []string) { return []string{copies}, []string{data} }
		c.WallFiles = filepath.Join(data, "walls")
		c.KeychainHas = func(home, name string) (bool, bool) {
			asked = append(asked, home)
			// agy 1.6.1's marker (harness.Info.KeychainNeeds) is linked
			// from the person's home only when they have it. The test
			// puts its own in the session's home where none was linked,
			// so the start check passes without a personal agy sign-in.
			marker := filepath.Join(home, ".gemini", "antigravity-unified-session")
			if _, err := os.Lstat(marker); err != nil {
				if os.MkdirAll(filepath.Dir(marker), 0o700) != nil || os.WriteFile(marker, nil, 0o600) != nil {
					t.Errorf("the test's marker in %s could not be made", home)
				}
			}
			return KeychainHas(home, item)
		}
	})
	folder := realDir(t)
	turn, err := e.Start(Request{Harness: "agy", Folder: folder, Boxed: true, Prompt: "hi", OwnLogin: true})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-turn.Done()
	if readIn(folder, "done") != "done" {
		t.Fatalf("the turn did not run to its end in the wall\n%s", turnRecord(t, st, turn.ID))
	}
	home := readIn(folder, "home")
	if filepath.Dir(home) != homes {
		t.Fatalf("the turn's HOME is %s, want a session's home in %s", home, homes)
	}
	if len(asked) != 1 || asked[0] != home {
		t.Errorf("the start check asked from %v, want once from the turn's home %s", asked, home)
	}
	if to, err := os.Readlink(filepath.Join(home, "Library", "Keychains")); err != nil || to != keychains {
		t.Errorf("the session's home Keychains: %q %v, want a link to %s", to, err, keychains)
	}
	if code := readIn(folder, "found-code"); code != "0" {
		t.Errorf("security in the wall with HOME moved exited %s, want 0 (found)", code)
	}
	if code := readIn(folder, "write-code"); code == "0" {
		t.Errorf("a write through the Keychains link exited 0")
	}
	if _, err := os.Lstat(filepath.Join(keychains, probe)); err == nil {
		t.Errorf("a write through the session's Keychains link reached %s", keychains)
	}
}
