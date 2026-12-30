//go:build integration

package api

import (
	"testing"

	"github.com/staysup/agentbus/ids"
	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/run"
	"github.com/staysup/agentbus/testwait"
)

// diffEnv starts an API whose turns run a shell that edits its folder by
// prompt: edit1 and edit2 change files, hold writes its environment to
// <dir>/env-hold and waits for <dir>/release-hold. Every turn prints a
// resume id, so the session continues.
func diffEnv(t *testing.T, perm string) (*env, string) {
	t.Helper()
	return diffStack(t, stack{permissions: perm})
}

// diffStack is diffEnv on the stack s, whose wire it sets.
func diffStack(t *testing.T, s stack) (*env, string) {
	t.Helper()
	dir := t.TempDir()
	script := `p=$(cat); echo '{"type":"result","session_id":"sid-'$$'"}'; ` +
		`case "$p" in ` +
		`edit1) printf 'one\nTWO\n' > a.txt; echo new > b.txt; rm -f gone.txt;; ` +
		`edit2) printf 'one\nthree\n' > a.txt;; ` +
		`hold) ` + copyTools("tools-hold") + `env > "$D/env-hold.tmp"; mv "$D/env-hold.tmp" "$D/env-hold"; ` +
		holdUntil(`$D/release-hold`) + `;; ` +
		`esac`
	wire := func(agent, baseURL string, _ run.Access) (run.Launch, error) {
		return run.Launch{Path: "/bin/sh", Args: []string{"-c", script, "sh"},
			Env: []string{"PATH=/usr/bin:/bin", "D=" + dir, "ANTHROPIC_BASE_URL=" + baseURL}}, nil
	}
	s.wire = wire
	e := stackEnv(t, s)
	releaseAllAtEnd(t, dir)
	return e, dir
}

// waitEnded waits for the turn's job to end.
func waitEnded(t *testing.T, e *env, turn string) queue.Job {
	t.Helper()
	var j queue.Job
	testwait.Until(t, "turn "+turn+" to end", func() bool {
		var err error
		j, err = e.q.JobByTurn(queue.DefaultTeam, turn)
		if err != nil {
			t.Fatal(err)
		}
		return j.Ended != nil
	})
	return j
}

// wsOfTurn is the workspace a turn runs in, from the record.
func wsOfTurn(t *testing.T, e *env, turn string) string {
	t.Helper()
	j, err := e.q.JobByTurn(queue.DefaultTeam, turn)
	if err != nil {
		t.Fatalf("job of %s: %v", turn, err)
	}
	ws, found, err := e.store.WorkspaceOf(ids.SessionID(j.Session))
	if err != nil || !found {
		t.Fatalf("workspace of %s: found=%v err=%v", turn, found, err)
	}
	return string(ws)
}
