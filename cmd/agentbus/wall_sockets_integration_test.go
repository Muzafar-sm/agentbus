//go:build integration

package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/wall"
)

// A runner whose wall probe found that its walls must close Unix sockets
// (wall.Result.NoSockets) builds each Copy turn's wall in that shape, says
// so once where it was started and in its log, and control lists it (GET /api/v0/runners,
// wall.no_sockets). A runner whose probe did not builds the open shape and
// lists nothing. The probe itself is package wall's.
func TestRunnerWallsWithSocketsClosed(t *testing.T) {
	// Not parallel: it swaps probeWall, which every runner in this process calls.
	was := probeWall
	t.Cleanup(func() { probeWall = was })
	for _, closed := range []bool{true, false} {
		probeWall = func(context.Context, func(string) (string, error), []string) wall.Result {
			return wall.Result{Version: wall.Version, Levels: wall.Levels, NoSockets: closed}
		}
		home := t.TempDir()
		log := filepath.Join(t.TempDir(), "walls.jsonl")
		ownEnv(t).Setenv("ABTEST_FAKE_WALL_LOG", log)
		svc := runService(t, home, nil, 0)
		tok := readToken(t, home)
		var listed struct {
			Runners []struct {
				Wall map[string]any `json:"wall"`
			} `json:"runners"`
		}
		waitFor(t, "the wall report", func() bool {
			code, raw := getAPI(t, svc, tok, "/api/v0/runners")
			return code == 200 && json.Unmarshal([]byte(raw), &listed) == nil && len(listed.Runners) == 1 && listed.Runners[0].Wall != nil
		})
		if got, _ := listed.Runners[0].Wall["no_sockets"].(bool); got != closed {
			t.Errorf("closed %v: the runner lists wall %v", closed, listed.Runners[0].Wall)
		}
		made, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "name": "Boxed", "harness": "claude", "access": "subscription"})
		if made != 201 {
			t.Fatalf("save the agent: %d %v", made, ag)
		}
		code, j := startTurn(t, svc, tok, map[string]any{"agent": ag["id"], "folder": t.TempDir(), "prompt": "hi"})
		if code/100 != 2 {
			t.Fatalf("start: %d", code)
		}
		if j = waitJob(t, svc, tok, j.ID); j.State != queue.Finished {
			t.Fatalf("closed %v: the boxed turn: %s %s", closed, j.State, j.Result)
		}
		lines := wallLines(t, log)
		if len(lines) != 1 {
			t.Fatalf("closed %v: the boxed turn built %d walls, want 1", closed, len(lines))
		}
		if open := lines[0].Settings.Network["allowAllUnixSockets"]; (open == true) == closed {
			t.Errorf("closed %v: the turn's wall has network %v", closed, lines[0].Settings.Network)
		}
		var logged strings.Builder
		// The runner says it in its own log, in its state folder.
		names, _ := filepath.Glob(filepath.Join(home, "logs", "*.log"))
		more, _ := filepath.Glob(filepath.Join(upRunnerState(home), "logs", "*.log"))
		names = append(names, more...)
		for _, n := range names {
			b, _ := os.ReadFile(n)
			logged.Write(b)
		}
		if said := strings.Contains(logged.String(), "runner.wall sockets=closed"); said != closed {
			t.Errorf("closed %v: the runner's log says it %v:\n%s", closed, said, logged.String())
		}
		svc.stop()
	}
}
