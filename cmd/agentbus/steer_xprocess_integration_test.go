//go:build integration

package main

// A message sent to a busy session (a steer, queue/notes.go) across real
// processes, for each API format: control makes it a queued turn and a note,
// the runner, a process of its own, hears of the note on a heartbeat, its
// gateway gives it to the running turn's next main-thread call, naming the
// person as its sender, and the message's own turn ends without running,
// naming the turn that was given it.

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

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/queue"
)

const steerX = "also update the README when the tests pass"

// withdrawnX is a second message the person withdraws before turn 1's next
// call: it never reaches the model, though the runner may have heard of it.
const withdrawnX = "never mind the changelog"

// steerXRun is one case of TestXProcSteer: a format, in the
// folder or in a scratch.
type steerXRun struct {
	noteXCase
	scratch bool
}

func steerXRuns() []steerXRun {
	var out []steerXRun
	for _, c := range noteXCases() {
		out = append(out, steerXRun{c, false})
		c.name += "/scratch"
		out = append(out, steerXRun{c, true})
	}
	return out
}

// Each format in a scratch too: the live check that found opencode's
// steer never delivered (2026-12-09, opencode 2.1.1) ran in Copy, and Claude
// had passed only in Direct.
func TestXProcSteer(t *testing.T) {
	t.Parallel()
	for _, c := range steerXRuns() {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			gate, stop := filepath.Join(dir, "go"), filepath.Join(dir, "stop")
			var mu sync.Mutex
			var calls []string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if r.Method != http.MethodPost || len(b) == 0 {
					return
				}
				mu.Lock()
				calls = append(calls, string(b))
				mu.Unlock()
				if strings.Contains(string(b), steerX) {
					os.WriteFile(stop, []byte("seen"), 0o600)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, c.reply)
			}))
			t.Cleanup(upstream.Close)
			seen := func() []string {
				mu.Lock()
				defer mu.Unlock()
				return append([]string{}, calls...)
			}

			x := startServerEnv(t, []string{c.upstreamVar + "=" + upstream.URL}, c.harness)
			x.setModelKey("openrouter", testORKey)
			x.setAgentEnv(c.firstVar+"="+c.first, "ABTEST_FAKE_WAIT="+gate,
				c.afterVar+"=["+c.step1+","+c.step2+"]", "ABTEST_FAKE_AFTER_UNTIL="+stop, "ABTEST_FAKE_AFTER_PROMPT=one")
			x.addRunner("far", t.TempDir())
			fs := x.folders()
			agent := c.harness
			if c.agent != nil {
				agent = c.agent(x)
			}
			body := map[string]any{"agent": agent, "prompt": "one"}
			if !c.scratch {
				body["folder_ref"], body["machine"] = fs[0].Ref, fs[0].Machine
			}
			code, st := x.startTurnX(body)
			if code/100 != 2 || st.Session == "" || st.Turn == "" {
				t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
			}
			waitFor(t, "the turn's first call", func() bool { return len(seen()) >= 1 })
			mode := "direct"
			if c.scratch {
				mode = "" // with no folder it has none
			}
			var sv struct {
				Session struct {
					Mode string `json:"mode"`
				} `json:"session"`
			}
			if code, raw := x.get("/api/v0/sessions/" + st.Session); code != 200 || json.Unmarshal(raw, &sv) != nil || sv.Session.Mode != mode {
				t.Fatalf("the session, want mode %s: %d %s", mode, code, raw)
			}

			// The person sends a message while the turn works.
			code, raw := x.post("/api/v0/turns", map[string]any{"session": st.Session, "prompt": steerX})
			var msg struct {
				Turn    string `json:"turn"`
				State   string `json:"state"`
				Message string `json:"message"`
				Steer   string `json:"steer"`
			}
			if code != http.StatusAccepted || json.Unmarshal(raw, &msg) != nil || msg.State != queue.MessagePending || msg.Steer != queue.SteerOffered {
				t.Fatalf("the message: %d %s", code, raw)
			}
			// Pending: no turn of its own shows yet. The gate holds turn 1
			// before its next call, so nothing has taken the note.
			code, raw = x.get("/api/v0/sessions/" + st.Session + "/messages/" + msg.Message)
			if code != 200 || !strings.Contains(string(raw), `"state":"pending"`) {
				t.Fatalf("the message before turn 1 takes it: %d %s", code, raw)
			}
			if code, _ := x.get("/api/v0/turns/" + msg.Turn); code != http.StatusNotFound {
				t.Fatalf("GET the pending message's turn: %d, want 404", code)
			}
			// A second message, withdrawn while pending: never given, never run,
			// and no turn of it shows.
			code, raw = x.post("/api/v0/turns", map[string]any{"session": st.Session, "prompt": withdrawnX})
			var second struct {
				Turn    string `json:"turn"`
				Message string `json:"message"`
				State   string `json:"state"`
			}
			if code != http.StatusAccepted || json.Unmarshal(raw, &second) != nil || second.State != queue.MessagePending {
				t.Fatalf("the second message: %d %s", code, raw)
			}
			code, raw = x.do(http.MethodDelete, "/api/v0/sessions/"+st.Session+"/messages/"+second.Message, nil)
			if code != 200 || !strings.Contains(string(raw), `"state":"withdrawn"`) {
				t.Fatalf("withdraw the second message: %d %s", code, raw)
			}
			if code, _ := x.do(http.MethodDelete, "/api/v0/sessions/"+st.Session+"/messages/"+second.Message, nil); code != http.StatusConflict {
				t.Fatalf("withdraw it again: %d, want 409", code)
			}
			if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "turn 1 ended", func() bool { return x.turnState(st.Turn) == queue.TurnCompleted })
			// The message stays a message: delivered to turn 1, and no turn of
			// its own shows, in the turn list or by its id.
			var m struct {
				ID          string `json:"id"`
				State       string `json:"state"`
				Turn        string `json:"turn"`
				DeliveredTo string `json:"delivered_to"`
			}
			waitFor(t, "the message delivered", func() bool {
				code, raw := x.get("/api/v0/sessions/" + st.Session + "/messages/" + msg.Message)
				return code == 200 && json.Unmarshal(raw, &m) == nil && m.State != queue.MessagePending
			})
			if m.State != queue.MessageDelivered || m.DeliveredTo != st.Turn || m.Turn != "" || m.ID != msg.Message {
				t.Fatalf("the message: %+v", m)
			}
			if code, _ := x.get("/api/v0/turns/" + msg.Turn); code != http.StatusNotFound {
				t.Fatalf("GET the delivered message's turn: %d, want 404", code)
			}
			code, raw = x.get("/api/v0/turns?session=" + st.Session)
			var list struct {
				Turns []struct {
					ID string `json:"id"`
				} `json:"turns"`
			}
			if code != 200 || json.Unmarshal(raw, &list) != nil || len(list.Turns) != 1 || list.Turns[0].ID != st.Turn || second.Turn == st.Turn {
				t.Fatalf("the session's turns: %d %s", code, raw)
			}

			// The running turn got it as a note naming the person, at the end
			// of a call; no turn ran the message as its own prompt.
			wantStart := "[AgentBus notice: note, from AgentBus]\n\nA message from the person, sent to this session while you work (message " + msg.Message + ")."
			carried, own := 0, strings.Replace(c.first, "@PROMPT@", steerX, 1)
			for _, b := range seen() {
				if b == own {
					t.Fatal("the message also ran as its own turn")
				}
				if strings.Contains(b, withdrawnX) {
					t.Fatalf("a call carries the withdrawn message:\n%s", b)
				}
				if strings.Contains(b, steerX) {
					carried++
					if !strings.Contains(b, jsonQuoteX(wantStart)[1:len(jsonQuoteX(wantStart))-1]) {
						t.Fatalf("a call carries the message without naming its sender:\n%s", b)
					}
				}
			}
			if carried == 0 {
				t.Fatal("no call carried the message")
			}
			var evs []event.Event
			waitFor(t, "the note's context.added on control", func() bool {
				evs = x.noteEvents(st.Session)
				return len(evs) > 0
			})
			a := evs[0].Added
			if len(evs) != 1 || evs[0].Turn != st.Turn || len(a) != 1 || string(a[0].Message) != msg.Message ||
				a[0].From == nil || a[0].From.Kind != event.ByPerson || !strings.HasPrefix(a[0].Text, wantStart) {
				t.Fatalf("note events %+v", evs)
			}
		})
	}
}

// jsonQuoteX is s as a JSON string, quotes included.
func jsonQuoteX(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
