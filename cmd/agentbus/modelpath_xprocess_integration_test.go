//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/harness"
)

// Control serves no model path, in server mode as in up: its agents call
// their runner's gateway, and control takes a model call only at its relay,
// with the stand-in of a turn running now. A model call sent to control's own
// address, as any web page can send one with a text/plain POST and a foreign
// Host, goes to no vendor and adds nothing to the record: no turn, no event.
func TestXProcServerServesNoModelPath(t *testing.T) {
	t.Parallel()
	ownEnv(t).Setenv(newFolderEnv, "1")
	var hits atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, claudeReply)
	}))
	defer vendor.Close()
	x := startServerUpstream(t, vendor.URL, "claude")

	seq := func() int64 {
		code, b := x.get("/api/v0/turns")
		var page struct {
			Seq   int64             `json:"seq"`
			Turns []json.RawMessage `json:"turns"`
		}
		if code != 200 || json.Unmarshal(b, &page) != nil {
			t.Fatalf("turns: %d %s", code, b)
		}
		if len(page.Turns) != 0 {
			t.Fatalf("control lists turns %s, want none", page.Turns)
		}
		return page.Seq
	}
	before := seq()

	port := x.base[strings.LastIndex(x.base, ":")+1:]
	const forged = `{"model":"claude-x","max_tokens":1,"messages":[{"role":"user","content":"FORGED"}]}`
	paths := []string{"/s/default/v1/messages", "/v1/messages", "/s/default/t/t_0123456789abcdef/v1/messages",
		"/openrouter/v1/messages", "/openrouter/v1/responses", "/openrouter/v1/chat/completions",
		"/s/default/backend-api/codex/responses", "/backend-api/codex/responses",
		"/s/default/v1internal:streamGenerateContent", "/s/default/key/claude/v1/messages"}
	for _, p := range harness.Providers {
		paths = append(paths, "/s/default"+harness.ProviderPrefix(p.Name)+"/v1/chat/completions")
	}
	for _, path := range paths {
		req, _ := http.NewRequest("POST", x.base+path, strings.NewReader(forged))
		req.Host = "evil.example:" + port
		req.Header.Set("Content-Type", "text/plain")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("POST %s: %d, want 404", path, resp.StatusCode)
		}
	}

	if n := hits.Load(); n != 0 {
		t.Errorf("the vendor got %d calls, want none", n)
	}
	code, b := x.get("/api/v0/turns?session=default")
	if code != 200 || strings.Contains(string(b), `"id"`) {
		t.Errorf("session default: %d %s, want no turn", code, b)
	}
	if after := seq(); after != before {
		t.Errorf("the record went from seq %d to %d, want nothing recorded", before, after)
	}
}
