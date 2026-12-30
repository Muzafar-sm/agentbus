//go:build integration

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/tokenshape"
)

// A vendor that refuses a call and quotes the key it was sent, across
// processes: the turn runs on a separate runner, its model call goes through
// the runner's gateway and control's relay, and the record read back over
// control's API holds the refusal's reason with no part of the key, nor of
// the credential control's relay sent. Both are made up.
func TestXProcRefusalQuotingAKeyReachesNoRecord(t *testing.T) {
	t.Parallel()
	const key = "sk-ant-api03-FAKEfake0123456789FAKEfake0123456789FAKExprocKEY"
	// It also echoes the credential it got, control's subscription, which
	// has no prefix a shape would know. Only its model path counts: under
	// the gate's load another test's runner, whose control had stopped,
	// polled that control's port after this vendor was given it, with its
	// runner token (0.6.14 gate: "abr_" and 64 hex, on no model path).
	var mu sync.Mutex
	var got []string
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		sent := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") + r.Header.Get("X-Api-Key")
		mu.Lock()
		got = append(got, sent)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key `+key+`; you sent `+sent+`"}}`)
	}))
	defer vendor.Close()

	folder := t.TempDir()
	x := startServerUpstream(t, vendor.URL, "claude")
	x.setAgentEnv("ABTEST_FAKE_CALL=1") // the agent makes one model call
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "claude", "folder_ref": fs[0].Ref,
		"machine": fs[0].Machine, "prompt": "say hi"})
	if code/100 != 2 || st.Session == "" || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	waitFor(t, "the turn to end", func() bool {
		_, b := x.get("/api/v0/turns/" + st.Turn)
		return strings.Contains(string(b), `"state":"completed"`) || strings.Contains(string(b), `"state":"failed"`)
	})
	var record string
	waitFor(t, "the refused call in control's record", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		record = string(b)
		return strings.Contains(record, `"status":401`)
	})
	_, turn := x.get("/api/v0/turns/" + st.Turn)
	var page struct {
		Store string `json:"store"`
	}
	if err := json.Unmarshal([]byte(record), &page); err != nil || page.Store == "" {
		t.Fatalf("the session's events name no store: %v %s", err, record)
	}
	all := x.streamFor("/api/v0/events?store=" + page.Store + "&after=0")
	mu.Lock()
	sent := append([]string(nil), got...)
	mu.Unlock()
	if len(sent) == 0 || sent[0] != fakeSubscription {
		t.Fatalf("the vendor got %q, want control's subscription", sent)
	}
	// No model call carried a token of AgentBus, the first or a later one.
	for _, s := range sent {
		if tokenshape.Is(s) {
			t.Fatalf("a model call carried a token of AgentBus: %q", sent)
		}
	}
	for _, where := range []struct{ name, body string }{
		{"the session's events", record}, {"the turn", string(turn)}, {"every event", all},
	} {
		for _, part := range []string{key[:8], key[len(key)-8:], "FAKEfake0123456789", fakeSubscription} {
			if strings.Contains(where.body, part) {
				t.Errorf("%s holds %q of the key:\n%s", where.name, part, where.body)
			}
		}
	}
	if !strings.Contains(record, "invalid x-api-key [hidden]; you sent [hidden]") {
		t.Errorf("the refusal's reason is not kept with the key hidden:\n%s", record)
	}
}

// streamFor is what a stream of control's API sent of the record from its
// start up to the test's one turn's turn.ended, as an export reads it.
// turn.ended is control's last word on a turn, and it has no session, so the
// stream is the place to wait for it. The stream never ends by itself: it
// is read until that event's message, then closed.
func (x *xproc) streamFor(path string) string {
	x.t.Helper()
	req, _ := http.NewRequest("GET", x.base+path, nil)
	req.Header.Set("Authorization", "Bearer "+x.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		x.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	var out strings.Builder
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
	if resp.StatusCode != 200 {
		x.t.Fatalf("GET %s: %d", path, resp.StatusCode)
	}
	seen, whole := false, false
	for !whole && sc.Scan() {
		out.WriteString(sc.Text() + "\n")
		if strings.HasPrefix(sc.Text(), "data: ") && strings.Contains(sc.Text(), `"kind":"turn.ended"`) {
			seen = true
		}
		whole = seen && sc.Text() == "" // turn.ended's whole message
	}
	if !whole {
		x.t.Fatalf("GET %s: the stream ended before turn.ended (%v) in:\n%s", path, sc.Err(), out.String())
	}
	return out.String()
}

// An AgentBus API key no process ever handled -- one a Direct agent made
// with control's API reaches the runner only inside the agent's tool output
// -- is hidden by its prefix in control's record and in every file of the
// runner's data folder, its own record included (found in review,
// 2026-12-09: the runner hid only values it had handled). The key is made
// up and never sent to any API.
func TestXProcUnseenAPIKeyReachesNoRecord(t *testing.T) {
	t.Parallel()
	const key = "abp_0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0"
	folder := t.TempDir()
	x := startServerUpstream(t, "http://127.0.0.1:9", "claude")
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "shell", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": "echo 'made: " + key + "'"})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	var record string
	waitFor(t, "the turn's end in control's record", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		record = string(b)
		return strings.Contains(record, `"kind":"run.ended"`)
	})
	if !strings.Contains(record, `"output":"made: [hidden]`) {
		t.Fatalf("the turn's output is not in control's record with the key hidden:\n%s", record)
	}
	if strings.Contains(record, key[4:20]) {
		t.Errorf("control's record holds the key:\n%s", record)
	}
	home := x.runnerHomes["far"]
	err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Type()&os.ModeSocket != 0 {
			return nil
		}
		if b, err := os.ReadFile(path); err == nil && strings.Contains(string(b), key[4:20]) {
			t.Errorf("the runner's %s holds the key", strings.TrimPrefix(path, home))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// r2#2: a credential only the runner handled -- a key in its environment,
// which its turns get -- never reaches control, which never learns it. A
// shell turn prints it: its output, tool text, reaches control's record with
// the key hidden. The key is made up.
func TestXProcRunnerOnlyKeyReachesNoRecord(t *testing.T) {
	t.Parallel()
	const key = "FAKErunnerOnly0123456789abcdef"
	folder := t.TempDir()
	x := startServerUpstream(t, "http://127.0.0.1:9", "claude")
	x.setAgentEnv("FAKE_SERVICE_API_KEY=" + key)
	x.addRunner("far", folder)
	fs := x.folders()
	code, st := x.startTurnX(map[string]any{"agent": "shell", "folder_ref": fs[0].Ref, "machine": fs[0].Machine,
		"prompt": `echo "the key is $FAKE_SERVICE_API_KEY"`})
	if code/100 != 2 || st.Turn == "" {
		t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
	}
	var record string
	waitFor(t, "the turn's end in control's record", func() bool {
		_, b := x.get("/api/v0/sessions/" + st.Session + "/events")
		record = string(b)
		return strings.Contains(record, `"kind":"run.ended"`)
	})
	if !strings.Contains(record, `"output":"the key is [hidden]`) {
		t.Errorf("the turn's output is not in the record with the key hidden:\n%s", record)
	}
	var page struct {
		Store string `json:"store"`
	}
	json.Unmarshal([]byte(record), &page)
	all := x.streamFor("/api/v0/events?store=" + page.Store + "&after=0")
	_, turn := x.get("/api/v0/turns/" + st.Turn)
	for name, b := range map[string]string{"the session's events": record, "every event": all, "the turn": string(turn)} {
		if strings.Contains(b, "FAKErunnerOnly") {
			t.Errorf("%s holds the key:\n%s", name, b)
		}
	}
}
