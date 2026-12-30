//go:build integration

package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A session's copy belongs to its machine, never to a sign-in (queue/
// machines.go, copyMachine; his decision, 2026-12-20). Across processes:
// control, the runner of the machine that holds the folder, and a runner of
// another machine. The copy is made under the first sign-in; the machine
// signs in again (a new run_ id), and the session's next turn is taken by
// the new sign-in, never by the other machine.
//
// The copy row is left naming the older sign-in, as adopt left it on
// 2026-12-20 when it matched nothing (and as adopt now leaves every copy):
// before this change Take compared copies.runner with the taker's id, and the
// turn waited for a runner for good.
func TestXProcNewSignInTakesTheMachinesSession(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	x := startServerEnv(t, nil, "claude")
	x.setAgentEnv(`ABTEST_FAKE_STDOUT={"type":"result","session_id":"mc","result":"done"}`)
	home := t.TempDir()
	first := x.startRunnerAt(x.base, "box", home, folder)
	f := x.folders()[0]
	machine := f.Machine
	// Another machine's runner, up for the whole test: it never takes the
	// session's turns.
	x.startRunnerAt(x.base, "far", t.TempDir())

	code, one := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": f.Ref, "machine": machine,
		"prompt": "one"})
	if code/100 != 2 || one.Turn == "" {
		t.Fatalf("turn one: %d %+v", code, one)
	}
	waitFor(t, "turn one to complete", func() bool { return x.turnState(one.Turn) == "completed" })
	_ = first.Process.Signal(syscall.SIGTERM)
	_, _ = first.Process.Wait()

	// The machine signs in again: its sign-in goes (the machine id stays in
	// folders.json), then agentbus join, approved, a new sign-in of the same
	// machine id; the older one is retired.
	if err := os.Remove(filepath.Join(stateOf(home), runnerState)); err != nil {
		t.Fatal(err)
	}
	signInRunner(t, x.base, x.tok, home, "box")
	var older, newer string
	x.whileStopped(func() {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		const ofMachine = `json_extract(caps, '$.machine') = ? AND COALESCE(json_extract(caps, '$.role'), '') = ''`
		if err := db.QueryRow(`SELECT id FROM runners WHERE removed IS NOT NULL AND `+ofMachine, machine).Scan(&older); err != nil {
			t.Fatalf("the older sign-in of %s: %v", machine, err)
		}
		if err := db.QueryRow(`SELECT id FROM runners WHERE removed IS NULL AND `+ofMachine, machine).Scan(&newer); err != nil {
			t.Fatalf("the new sign-in of %s: %v", machine, err)
		}
		res, err := db.Exec(`UPDATE copies SET runner = ? WHERE id = (SELECT COALESCE(NULLIF(json_extract(spec, '$.workspace'), ''), session)
			FROM jobs WHERE turn = ?)`, older, one.Turn)
		if err != nil {
			t.Fatal(err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("copy rows of turn one's workspace: %d, want 1", n)
		}
	})
	if older == newer {
		t.Fatalf("one sign-in %s, want a new one", older)
	}
	x.runRunnerAt(x.base, "box", home, folder)

	code, two := x.startTurnX(map[string]any{"session": one.Session, "agent": "claude", "prompt": "two"})
	if code/100 != 2 || two.Turn == "" {
		t.Fatalf("turn two: %d %+v", code, two)
	}
	// Completed, not failed: it ran in the session's copy, which only the
	// machine holds (another machine's runner would find no copy).
	waitFor(t, "the session's next turn to be taken and end", func() bool {
		s := x.turnState(two.Turn)
		return s == "completed" || s == "failed"
	})
	if s := x.turnState(two.Turn); s != "completed" {
		_, raw := x.get("/api/v0/turns/" + two.Turn)
		t.Fatalf("turn two: %s, want completed: %s", s, raw)
	}
	x.whileStopped(func() {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(x.serverHome, "jobs.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var by string
		if err := db.QueryRow(`SELECT a.runner FROM attempts a JOIN jobs j ON j.id = a.job WHERE j.turn = ? ORDER BY a.number DESC LIMIT 1`,
			two.Turn).Scan(&by); err != nil {
			t.Fatal(err)
		}
		if by != newer {
			t.Fatalf("turn two ran under %s, want the machine's new sign-in %s", by, newer)
		}
	})
}
