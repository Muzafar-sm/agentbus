//go:build integration

package main

// The OpenRouter key, the secret model/openrouter of control's secret store
// (0.7.1): set once over PUT /api/v0/secrets, added by the relay to an
// OpenRouter agent's calls, and never in a reply, the service log, the
// record or the agent's environment. The variable the agent names (key_env)
// holds only its placeholder: a key there, where control runs, is not read.
// Every key here is fake.

import (
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/staysup/agentbus/queue"
	"github.com/staysup/agentbus/store"
)

func TestRunnerUsesKeySetInSettings(t *testing.T) {
	t.Parallel()
	const settingsKey = "sk-or-v1-fake-settings-key-0000111122223333"
	const envKey = "sk-or-v1-ENVkeyNeverRead0000111122"
	ns := startNoSecrets(t)
	ownEnv(t).Setenv("AB_TEST_OR_KEY", envKey)
	ownEnv(t).Setenv("ABTEST_FAKE_STDOUT", `{"type":"result","subtype":"success","result":"done","session_id":"fake-resume-k"}`+"\n")
	var replies []string
	keep := func(s string) { replies = append(replies, s) }

	// Nothing set yet: the list says so, and lists no variables.
	code, raw := getAPI(t, ns.server, ns.tok, "/api/v0/subscriptions")
	keep(raw)
	if code != 200 || !strings.Contains(raw, `"openrouter":{"set":false}`) || strings.Contains(raw, "env_keys") {
		t.Fatalf("before: %d %s", code, raw)
	}
	// A key that cannot be one is refused, and its words quote nothing.
	code, out := putSecret(t, ns.server, ns.tok, "model/openrouter", "has space "+settingsKey)
	if code != http.StatusBadRequest || strings.Contains(out["error"].(string), settingsKey) {
		t.Fatalf("a bad key: %d %v", code, out)
	}
	// A wrong token cannot set it.
	if code, _ = putSecret(t, ns.server, "abt_not-a-token", "model/openrouter", settingsKey); code != http.StatusUnauthorized {
		t.Fatalf("a wrong token set the key: %d", code)
	}
	code, out = putSecret(t, ns.server, ns.tok, "model/openrouter", " "+settingsKey+"\n")
	if code != http.StatusOK || out["set"] != true {
		t.Fatalf("set: %d %v", code, out)
	}
	code, raw = getAPI(t, ns.server, ns.tok, "/api/v0/subscriptions")
	keep(raw)
	if code != 200 || !strings.Contains(raw, `"openrouter":{"set":true,"set_at":`) {
		t.Fatalf("after: %d %s", code, raw)
	}
	// An agent whose variable is not set anywhere has its key.
	code, ag := sendAPI(t, ns.server, ns.tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_UNSET_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ag)
	}
	code, raw = getAPI(t, ns.server, ns.tok, "/api/v0/harnesses")
	keep(raw)
	if code != 200 || strings.Contains(raw, `"key_set"`) || !strings.Contains(raw, `"key_env"`) {
		t.Fatalf("harnesses: %d %s", code, raw)
	}
	j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": ag["id"], "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	if jj := waitJob(t, ns.server, ns.tok, j.ID); jj.State != queue.Finished {
		t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
	}
	if got := ns.or.seen(); len(got) != 1 || got[0] != "/v1/messages Bearer "+settingsKey {
		t.Fatalf("OpenRouter saw %v", got)
	}

	// The agent that names AB_TEST_OR_KEY, which holds a key where control
	// runs, gets the store's key too: the variable is never read.
	code, envAg := sendAPI(t, ns.server, ns.tok, "POST", "/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "DeepSeek env", "harness": "claude",
		"access": "openrouter", "model": "deepseek/deepseek-v4.1-flash", "key_env": "AB_TEST_OR_KEY"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, envAg)
	}
	j2 := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": envAg["id"], "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
	if jj := waitJob(t, ns.server, ns.tok, j2.ID); jj.State != queue.Finished {
		t.Fatalf("job %s %s %s", jj.State, jj.Reason, jj.Result)
	}
	if got := ns.or.seen(); len(got) != 2 || got[1] != "/v1/messages Bearer "+settingsKey {
		t.Fatalf("OpenRouter saw %v", got)
	}

	// Removed: every OpenRouter agent is refused, in words that name the
	// secret and where to set it, the one whose variable holds a key too.
	if code, _ := deleteSecret(t, ns.server, ns.tok, "model/openrouter"); code != http.StatusNoContent {
		t.Fatalf("remove: %d", code)
	}
	code, raw = getAPI(t, ns.server, ns.tok, "/api/v0/subscriptions")
	keep(raw)
	if !strings.Contains(raw, `"openrouter":{"set":false}`) {
		t.Fatalf("after remove: %s", raw)
	}
	for _, id := range []any{envAg["id"], ag["id"]} {
		j := queueTurn(t, ns.server, ns.tok, map[string]any{"agent": id, "folder_ref": ns.ref, "machine": ns.connector, "prompt": "hello"})
		if jj := waitJob(t, ns.server, ns.tok, j.ID); jj.State != queue.Failed || !strings.Contains(string(jj.Result),
			`no OpenRouter key is set on control: set it as the secret model/openrouter (PUT /api/v0/secrets/model/openrouter`) {
			t.Fatalf("with no key: job %s %s", jj.State, jj.Result)
		}
	}
	if len(ns.or.seen()) != 2 {
		t.Fatalf("a call went out with no key: %v", ns.or.seen())
	}

	// The key is in no reply, no log, no record and no agent's environment.
	for _, r := range replies {
		if strings.Contains(r, settingsKey) {
			t.Fatalf("a reply holds the key: %s", r)
		}
	}
	for _, svc := range []*service{ns.server, ns.runner} {
		recs, _ := svc.store.After(0, store.Filter{}, 100000)
		for _, r := range recs {
			if strings.Contains(string(r.Data), settingsKey) || strings.Contains(string(r.Data), envKey) {
				t.Fatalf("the record holds the key: %s", r.Data)
			}
		}
	}
	// The logs' last lines are written once the services have stopped.
	ns.runner.stop()
	ns.server.stop()
	for _, home := range []string{ns.runnerHome, filepath.Dir(ns.report)} {
		filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if b, _ := os.ReadFile(p); strings.Contains(string(b), settingsKey) {
					t.Fatalf("%s holds the key", p)
				}
			}
			return nil
		})
	}
	// Removed, no file on control holds it: not the service log, not a
	// database, not the secrets folder.
	filepath.WalkDir(ns.serverHome, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), settingsKey) {
			t.Fatalf("%s holds the key", p)
		}
		return nil
	})
}
