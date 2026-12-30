//go:build integration

package main

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// An upgrade from 0.7.0, across two processes: control, and a runner of its
// own holding the person's folder. Found 2026-12-20: after the upgrade every
// turn of the machine's sessions waited for a runner, while the runner's take
// answered nothing.
//
// What 0.7.0 left, read from its code (tag v0.7.0):
//   - control's runner row names the machine under connector only
//     (runner/caps.go sets Capabilities.Connector, never Machine); the
//     runners and copies tables are otherwise the same as now;
//   - the runner kept folders.json (its machine id) and runner.json (its
//     sign-in) at the top of its data folder, AGENTBUS_HOME, and its copies
//     beside it, in <AGENTBUS_HOME>-copies (cmd/agentbus/main.go,
//     copiesSuffix).
//
// The upgrade moves the machine id, as up's refusal tells the person to
// (v070Left). With the sign-in moved too, the runner goes on as the same
// sign-in: the session's next turn is taken (it then ends failed, as its
// copy did not move: the release note says to apply or close copies first).
// Signed in again instead (the person's own case on 2026-12-20), the 0.7.0
// row keeps the session's copy, and control's log says so the moment the
// new sign-in is let in. Either way a new session on the folder runs, on
// the same machine.
func TestXProcUpgradeFromV070KeepsTheMachine(t *testing.T) {
	t.Parallel()
	for _, signIn := range []string{"kept", "made again"} {
		t.Run(signIn, func(t *testing.T) {
			t.Parallel()
			upgradeFromV070(t, signIn == "kept")
		})
	}
}

func upgradeFromV070(t *testing.T, keepSignIn bool) {
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv(`ABTEST_FAKE_STDOUT={"type":"result","session_id":"v070","result":"done"}`)
	home := t.TempDir()
	first := x.startRunnerAt(x.base, "box", home, folder)
	f := x.folders()[0]
	machine := f.Machine
	code, one := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": f.Ref, "machine": machine,
		"prompt": "one"})
	if code/100 != 2 || one.Turn == "" {
		t.Fatalf("turn one: %d %+v", code, one)
	}
	waitFor(t, "turn one to complete", func() bool { return x.turnState(one.Turn) == "completed" })
	_ = first.Process.Signal(syscall.SIGTERM)
	_, _ = first.Process.Wait()

	// Lay out what 0.7.0 left, then the upgrade: the person moved the
	// machine id into the new runner's folder, and the runner signs in again.
	old := t.TempDir() // the 0.7.0 runner's AGENTBUS_HOME
	root := filepath.Join(t.TempDir(), "agentbus-runner")
	x.whileStopped(func() {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		res, err := db.Exec(`UPDATE runners SET caps = json_remove(json_set(caps, '$.connector', json_extract(caps, '$.machine')), '$.machine')
			WHERE json_extract(caps, '$.machine') = ?`, machine)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("runner rows of %s: %d, want 1", machine, n)
		}
	})
	for _, f := range []string{"folders.json", runnerState} {
		if err := os.Rename(filepath.Join(stateOf(home), f), filepath.Join(old, f)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Rename(newCopies(home), old+copiesSuffix070); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(stateOf(root), 0o700); err != nil {
		t.Fatal(err)
	}
	moved := []string{"folders.json"}
	if keepSignIn {
		moved = append(moved, runnerState)
	}
	for _, f := range moved {
		if err := os.Rename(filepath.Join(old, f), filepath.Join(stateOf(root), f)); err != nil {
			t.Fatal(err)
		}
	}
	if keepSignIn {
		x.runRunnerAt(x.base, "box", root, folder)
	} else {
		x.startRunnerAt(x.base, "box", root, folder)
	}

	if keepSignIn {
		// The session's next turn is taken, and works in the folder.
		code, two := x.startTurnX(map[string]any{"session": one.Session, "agent": "claude", "prompt": "two"})
		if code/100 != 2 || two.Turn == "" {
			t.Fatalf("turn two: %d %+v", code, two)
		}
		x.waitTurnEnd(two.Turn, "completed")
	} else {
		want := "runner.copies_held_elsewhere machine=" + machine + " copies=1:"
		waitFor(t, "control's log to say the old sign-in holds the session's copy", func() bool {
			b, _ := os.ReadFile(filepath.Join(x.serverHome, "logs", "service.log"))
			return strings.Contains(string(b), want)
		})
	}

	// A new session on the machine's folder runs.
	f = x.folders()[0]
	if f.Machine != machine {
		t.Fatalf("the folder's machine after the upgrade: %s, want %s", f.Machine, machine)
	}
	code, three := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": f.Ref, "machine": machine,
		"prompt": "three"})
	if code/100 != 2 || three.Turn == "" {
		t.Fatalf("turn three: %d %+v", code, three)
	}
	waitFor(t, "a new session's turn on the machine to complete", func() bool { return x.turnState(three.Turn) == "completed" })

	// One machine, by its id.
	_, b := x.get("/api/v0/runners")
	var l struct {
		Runners []struct {
			ID string `json:"id"`
		} `json:"runners"`
	}
	if json.Unmarshal(b, &l) != nil || len(l.Runners) != 1 || l.Runners[0].ID != machine {
		t.Fatalf("machines after the upgrade: %s, want %s alone", b, machine)
	}
}

// copiesSuffix070 named, beside 0.7.0's data folder, the folder of its
// runner's copies (0.7.0's cmd/agentbus/main.go, copiesSuffix).
const copiesSuffix070 = "-copies"
