//go:build integration

package main

import (
	"database/sql"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/staysup/agentbus/queue"
)

// keepDefaults makes home a data folder whose agents claude, codex and agy are
// the person's, as a folder from before new folders started blank still has them:
// each a saved agent whose id is its harness's name.
func keepDefaults(t *testing.T, home string) {
	t.Helper()
	saveGeneral(t, home)
	db, err := sql.Open("sqlite", filepath.Join(home, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	res, err := db.Exec(`UPDATE agents SET data = json_remove(json_set(data, '$.name', 'Default ' || id, '$.mode', 'copy'), '$.box')`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 3 {
		t.Fatalf("%d agents to make the person's, want 3", n)
	}
}

// startersService is up (or mode) on home with only the harnesses in found
// on its PATH, each the fake agent.
func startersService(t *testing.T, mode, home string, found ...string) *service {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_AGENT", "1")
	ownEnv(t).Setenv("CODEX_HOME", t.TempDir())
	ownEnv(t).Setenv("ANTHROPIC_BASE_URL", "")
	ownEnv(t).Setenv("OPENAI_BASE_URL", "")
	look := func(name string) (string, error) {
		if slices.Contains(found, name) {
			return self, nil
		}
		return "", errors.New("not found")
	}
	loginFake(t)
	ownEnv(t).Setenv(newFolderEnv, "1")
	svc, err := startT(t, config{mode: mode, listen: "127.0.0.1:0", home: home, upstream: mustURL("http://127.0.0.1:1"),
		chatgpt: mustURL("http://127.0.0.1:1"), logf: t.Logf, lookPath: look, noReplay: true,
		heartbeat: 100 * time.Millisecond, turnWait: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func agentIDs(t *testing.T, svc *service, tok string) []string {
	t.Helper()
	code, out := sendAPI(t, svc, tok, "GET", "/api/v0/agents", nil)
	if code != http.StatusOK {
		t.Fatalf("list agents: %d %v", code, out)
	}
	ids := []string{}
	list, _ := out["agents"].([]any)
	for _, a := range list {
		ids = append(ids, a.(map[string]any)["id"].(string))
	}
	return ids
}

// A new data folder of up starts with no agents, whatever its machine has
// (his call, 2026-11-13): the person adds each one. The folder keeps the
// agents the person added on the next start. A turn that names a harness and no
// agent is refused, and says which package makes one; once that is added, the
// same turn runs. A command runs with nothing added.
func TestUpStartsWithNoAgents(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := startersService(t, modeUp, home, "claude", "codex", "agy")
	tok := readToken(t, home)
	if got := agentIDs(t, svc, tok); len(got) != 0 {
		t.Fatalf("agents of a new up folder with every harness found: %v, want none", got)
	}
	code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "Claude Code", "harness": "claude",
		"access": "subscription"})
	if code != http.StatusCreated {
		t.Fatalf("add an agent: %d %v", code, ag)
	}
	id := ag["id"].(string)
	svc.stop()

	svc = startersService(t, modeUp, home, "claude", "codex", "agy")
	t.Cleanup(svc.stop)
	if got := agentIDs(t, svc, tok); !slices.Equal(got, []string{id}) {
		t.Fatalf("agents of the same folder on the next start: %v, want [%s]", got, id)
	}
	ownEnv(t).Setenv("ABTEST_FAKE_EXIT", "0")
	code, out, raw := postTurn(t, svc, tok, map[string]any{"agent": "shell", "prompt": "true"})
	if code != http.StatusAccepted {
		t.Fatalf("a command on a new folder: %d %s", code, raw)
	}
	if job := waitEnded(t, svc, out["turn"].(string)); job.State != queue.Finished || job.Spec.AgentID != "" || job.Spec.AgentKey == "" {
		t.Fatalf("the command: %s, %+v; want it done, on no agent and its caller's key", job.State, job.Spec)
	}
	code, out, raw = postTurn(t, svc, tok, map[string]any{"agent": "codex", "prompt": "hi"})
	if code != http.StatusBadRequest || !strings.Contains(raw, "The package codex makes one") {
		t.Fatalf("a turn naming codex with no agent: %d %s, want 400 naming the package", code, raw)
	}
	if code, ag := sendAPI(t, svc, tok, "POST", "/api/v0/agents", map[string]any{"from": map[string]any{"package": "codex"}}); code != http.StatusCreated {
		t.Fatalf("add the package codex: %d %v", code, ag)
	}
	code, out, raw = postRun(t, svc, tok, map[string]any{"agent": "codex", "folder": t.TempDir(), "prompt": "hi"})
	if code != http.StatusAccepted {
		t.Fatalf("a turn naming codex: %d %s", code, raw)
	}
	if c := waitClosed(t, svc.store, out["session"].(string)); c.ExitCode == nil || *c.ExitCode != 0 {
		t.Fatalf("run.ended %+v, want exit_code 0", c)
	}
	job := waitEnded(t, svc, out["turn"].(string))
	if job.Spec.Harness != "codex" || job.Spec.Access != "subscription" {
		t.Fatalf("the turn ran on %q with %q, want codex on its subscription", job.Spec.Harness, job.Spec.Access)
	}
}

// A new data folder of server starts with no agents, whatever its machine
// has: it runs no turns itself.
func TestServerStartsWithNoAgents(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	svc := startersService(t, modeServer, home, "claude", "codex", "agy")
	t.Cleanup(svc.stop)
	if got := agentIDs(t, svc, readToken(t, home)); len(got) != 0 {
		t.Fatalf("agents of a new server folder: %v, want none", got)
	}
}
