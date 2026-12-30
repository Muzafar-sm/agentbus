//go:build integration

package main

// A turn that runs when the key that asked for it is revoked finishes, and its model
// calls are refused from then on, across processes: control (agentbus server) and a
// runner in its own process. The turn's stand-in draws the stored vendor key at
// control's relay before the revoke, and nothing after it.

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/queue"
)

func TestXProcRevokedTurnDrawsNoRelayedKey(t *testing.T) {
	t.Parallel()
	const (
		orKey   = "sk-or-v1-CONTROL-KEY-FAKE-REVOKE-0123456789"
		reqBody = `{"model":"anthropic/claude-haiku-5-5","messages":[{"role":"user","content":"fake turn"}]}`
		reply   = `{"type":"message","model":"claude-haiku-5-5","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`
	)
	var mu sync.Mutex
	var keyed int // calls the vendor got with control's stored key
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		mu.Lock()
		if r.Header.Get("Authorization") == "Bearer "+orKey {
			keyed++
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(vendor.Close)
	seen := func() int { mu.Lock(); defer mu.Unlock(); return keyed }

	folder := t.TempDir()
	x := startServerEnv(t, []string{"AGENTBUS_TEST_UPSTREAM=" + vendor.URL,
		"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, "claude")
	x.setModelKey("openrouter", orKey)
	dir := t.TempDir()
	report, release := filepath.Join(dir, "report.json"), filepath.Join(dir, "release")
	// The agent makes one call, reports its environment, then waits.
	x.setAgentEnv("ABTEST_FAKE_BODY="+reqBody, "ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release)
	x.startRunner(x.base, "r", folder)
	fs := x.folders()

	code, b := x.post("/api/v0/agents", map[string]any{"mode": "direct", "box": "none", "name": "OR", "harness": "claude",
		"access": "openrouter", "model": "anthropic/claude-haiku-5-5", "key_env": "AB_TEST_OR_KEY"})
	var ag struct {
		ID string `json:"id"`
	}
	if code != http.StatusCreated || json.Unmarshal(b, &ag) != nil || ag.ID == "" {
		t.Fatalf("create the OpenRouter agent: %d %s", code, b)
	}
	// A key of its own starts the turn, so revoking it revokes the turn's
	// tree and leaves control's first key working.
	code, b = x.post("/api/v0/keys", map[string]any{"name": "leaked"})
	var child struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if code != http.StatusCreated || json.Unmarshal(b, &child) != nil || child.ID == "" || child.Key == "" {
		t.Fatalf("create a key: %d", code)
	}
	first := x.tok
	x.tok = child.Key
	code, st := x.startTurnX(map[string]any{"agent": ag.ID, "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hi"})
	x.tok = first
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start the turn: %d %+v", code, st)
	}
	waitFor(t, "the agent's report", func() bool {
		_, err := os.Stat(report)
		return err == nil
	})
	if n := seen(); n != 1 {
		t.Fatalf("the vendor got %d calls with control's key, want the turn's one", n)
	}
	standIn := settingsEnvOf(t, report)["ANTHROPIC_AUTH_TOKEN"]
	if !strings.HasPrefix(standIn, jobs.StandInPrefix) {
		t.Fatal("the agent holds no stand-in")
	}

	relayCall := func() int {
		t.Helper()
		req, _ := http.NewRequest("POST", x.base+jobs.RelayPrefix+"openrouter/v1/messages", strings.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+standIn)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp.StatusCode
	}
	// Before the revoke, the stand-in still draws the key at the relay.
	if code := relayCall(); code != http.StatusOK || seen() != 2 {
		t.Fatalf("the stand-in before the revoke: %d, %d keyed calls, want 200 and 2", code, seen())
	}
	if code, b := x.do("DELETE", "/api/v0/keys/"+child.ID, nil); code/100 != 2 {
		t.Fatalf("revoke: %d %s", code, b)
	}
	if code := relayCall(); code != http.StatusForbidden || seen() != 2 {
		t.Errorf("the stand-in after the revoke: %d, %d keyed calls, want 403 and 2", code, seen())
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn to end", func() bool { return x.turnState(st.Turn) == queue.TurnCompleted })
	ofTurn := seen()
	if code := relayCall(); code != http.StatusUnauthorized || seen() != ofTurn {
		t.Errorf("the stand-in after the turn ended: %d, %d keyed calls, want 401 and %d", code, seen(), ofTurn)
	}
}
