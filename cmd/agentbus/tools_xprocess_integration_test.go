//go:build integration

package main

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/staysup/agentbus/harness"
	"github.com/staysup/agentbus/testwait"
)

// 0.6.12, agents use tools only, across processes: control and a separate
// runner process. A Copy turn's environment holds its own key
// (harness.ToolsKeyEnv), as every agent's CLI does, never the main token the
// runner's environment held, and control's address as its runner reaches it
// (harness.URLEnv, since 2026-12-21), never the AGENTBUS_URL the runner's
// environment held, and nothing else of AgentBus (no word of who asked, no
// AgentBus program on its PATH). That key reaches
// control's call_api: a read runs, a route the key may not call is refused
// as over HTTP, and once the turn ends the key is refused.
func TestXProcAgentUsesToolsOnly(t *testing.T) {
	t.Parallel()
	folder := t.TempDir()
	x := startServer(t, "claude")
	report := filepath.Join(t.TempDir(), "report")
	release := filepath.Join(t.TempDir(), "go")
	x.setAgentEnv("ABTEST_FAKE_OUT="+report, "ABTEST_FAKE_WAIT="+release,
		"ABTEST_FAKE_STDOUT=done", "AGENTBUS_TOKEN=abr_exported_by_the_person", "AGENTBUS_URL=http://127.0.0.1:2")
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": saveAgentOf(t, x, "Copier", "boxed"), "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "hello"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	testwait.Until(t, "the agent's report", func() bool { _, err := os.Stat(report); return err == nil })
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	var rep fakeReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	var url string
	for _, kv := range rep.Env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case k == harness.URLEnv:
			url = v
		case strings.HasPrefix(k, "AGENTBUS_ASKED_BY"):
			t.Errorf("the turn's environment holds %s", k)
		case k == harness.ToolsKeyEnv && v == "abr_exported_by_the_person":
			t.Error("the turn's key is the person's exported main token")
		case k == "PATH":
			// No folder on the turn's PATH that the test did not give
			// the runner holds an AgentBus program: before 0.6.12 a folder
			// with agentbus-api went first. A folder on this test's own
			// PATH is the developer's, which may hold an installed
			// AgentBus; the one the test adds holds the fake agents.
			own := filepath.SplitList(os.Getenv("PATH"))
			for _, d := range filepath.SplitList(v) {
				if slices.Contains(own, d) {
					continue
				}
				for _, prog := range []string{"agentbus", "agentbus-api"} {
					if _, err := os.Lstat(filepath.Join(d, prog)); err == nil {
						t.Errorf("the turn's PATH holds %s, in %s", prog, d)
					}
				}
			}
		}
	}
	if url != x.base {
		t.Errorf("the turn's %s is %q, want control's address %q", harness.URLEnv, url, x.base)
	}
	tok := rep.ToolsToken
	if !strings.HasPrefix(tok, "abr_") || tok == "abr_exported_by_the_person" || rep.ToolsBase != x.base {
		t.Fatalf("the tool server the turn was handed: %q, a token of %d bytes", rep.ToolsBase, len(tok))
	}
	for _, a := range rep.Args {
		if strings.Contains(a, tok) {
			t.Fatalf("an argument holds the turn's token: %q", a)
		}
	}
	// call_api through control's tool server, with that token.
	callAPI := func(method, path string) (int, bool, string) {
		args, _ := json.Marshal(map[string]any{"method": method, "path": path})
		req, _ := http.NewRequest("POST", rep.ToolsBase+"/api/v0/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"call_api","arguments":`+string(args)+`}}`))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, false, ""
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return resp.StatusCode, false, ""
		}
		// A 200 counts only as a JSON-RPC result with text: a reply that
		// does not decode, or a JSON-RPC error, reads as status 0.
		var v struct {
			Error  json.RawMessage `json:"error"`
			Result *struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.Error != nil || v.Result == nil || len(v.Result.Content) == 0 {
			return 0, false, "not a tool result"
		}
		return resp.StatusCode, v.Result.IsError, v.Result.Content[0].Text
	}
	if c, isErr, text := callAPI("GET", "/api/v0/sessions/"+st.Session+"/events"); c != 200 || isErr {
		t.Fatalf("call_api GET of its own session: %d %v %s", c, isErr, text)
	}
	if c, isErr, text := callAPI("GET", "/api/v0/subscriptions"); c != 200 || !isErr || !strings.HasPrefix(text, "HTTP 403") {
		t.Fatalf("call_api GET of the subscriptions: %d %v %s, want refused 403", c, isErr, text)
	}
	// The agent exits; its token ends with it.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "the token refused after the turn", func() bool {
		c, _, _ := callAPI("GET", "/api/v0/turns")
		return c == http.StatusUnauthorized
	})
}
