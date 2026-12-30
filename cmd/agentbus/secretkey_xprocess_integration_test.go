//go:build integration

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Step 2 of the secret store (0.7.1), across processes, control and a
// separate runner: a model key is the secret model/<name>, set through PUT
// /api/v0/secrets, and control's relay sends a runner's relayed call with it.
// With none set, the turn ends failed before any call, saying which secret
// to set and where. A key in the variable the agent names, where control
// runs, is not read. The call's model.requested names the secret. The key
// is in no reply, no event, no log line and no
// file of either machine but the secret's own. Every key here is made up.
func TestXProcModelKeyFromTheSecretStore(t *testing.T) {
	t.Parallel()
	const envKey = "sk-or-v1-ENVkeyNeverRead0000111122"
	folder := t.TempDir()
	var mu sync.Mutex
	var auths []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		mu.Lock()
		auths = append(auths, r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, opencodeStreamedReply)
	}))
	t.Cleanup(upstream.Close)
	seen := func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), auths...) }
	x := startServerEnv(t, []string{"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + upstream.URL, "AB_TEST_OR_KEY=" + envKey})
	var replies [][]byte
	keep := func(_ int, b []byte) { replies = append(replies, b) }

	code, raw := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "GLM", "harness": "opencode",
		"access": "openrouter", "model": "z-ai/glm-5.3-flash", "key_env": "AB_TEST_OR_KEY"})
	keep(code, raw)
	var ag struct{ ID string }
	if code != http.StatusCreated || json.Unmarshal(raw, &ag) != nil || ag.ID == "" {
		t.Fatalf("create the agent: %d %s", code, raw)
	}
	x.setAgentEnv("ABTEST_FAKE_OPENCODE_BODY=" + freshOpencodeBody("@PROMPT@"))
	x.addRunner("far", folder)
	x.waitFolders(1)
	f := x.folders()[0]

	// No key set: refused with the secret to set and where, before any call.
	s1, _ := sessionIn(t, x, f)
	one := startAs(t, x, x.tok, s1, ag.ID, "one")
	x.waitTurnEnd(one.Turn, "failed")
	if _, why := x.turnOf(one.Turn); !strings.Contains(why, "the secret model/openrouter (PUT /api/v0/secrets/model/openrouter") {
		t.Fatalf("no key: %q", why)
	}
	if got := seen(); len(got) != 0 {
		t.Fatalf("a call went out with no key: %v", got)
	}

	// Set through the secret store: the relayed call carries it, and only
	// it, in place of the agent's stand-in.
	x.setModelKey("openrouter", testORKey)
	code, raw = x.get("/api/v0/secrets")
	keep(code, raw)
	if code != 200 || !strings.Contains(string(raw), `"name":"model/openrouter","set":true`) {
		t.Fatalf("secrets: %d %s", code, raw)
	}
	code, raw = x.get("/api/v0/subscriptions")
	keep(code, raw)
	if code != 200 || !strings.Contains(string(raw), `"openrouter":{"set":true`) {
		t.Fatalf("subscriptions: %d %s", code, raw)
	}
	s2, _ := sessionIn(t, x, f)
	two := startAs(t, x, x.tok, s2, ag.ID, "two")
	x.waitTurnEnd(two.Turn, "completed")
	if got := seen(); len(got) != 1 || got[0] != "Bearer "+testORKey {
		t.Fatalf("the vendor saw %d calls, the key on them: %v", len(got), len(got) == 1 && got[0] == "Bearer "+testORKey)
	}
	for _, s := range []string{s1, s2} {
		code, raw = x.get("/api/v0/sessions/" + s + "/events")
		keep(code, raw)
	}
	// The call's model.requested names the secret it was sent with, never
	// its value.
	named := false
	for _, e := range x.sessionEvents(s2) {
		named = named || (e.Kind == "model.requested" && e.Secret == "model/openrouter")
	}
	if !named {
		t.Fatal("no model.requested names secret model/openrouter")
	}
	code, raw = x.get("/api/v0/turns/" + two.Turn + "/calls")
	keep(code, raw)
	for _, r := range replies {
		for _, k := range []string{testORKey, envKey} {
			if bytes.Contains(r, []byte(k)) {
				t.Fatalf("a reply holds a key: %s", r)
			}
		}
	}

	// No file of control's or the runner's holds the key but the secret's
	// own, in control's secrets folder: not the record, not a log line, not
	// a kept body.
	x.whileStopped(func() {
		secrets := filepath.Join(x.serverHome, secretsDir)
		for _, home := range []string{x.serverHome, x.runnerHomes["far"]} {
			_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || strings.HasPrefix(p, secrets+string(filepath.Separator)) {
					return nil
				}
				if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, []byte(testORKey)) {
					t.Errorf("%s holds the key", p)
				}
				return nil
			})
		}
	})
}
