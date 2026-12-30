//go:build integration

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/staysup/agentbus/event"
)

// follow reads control's event stream from the record's start until the test
// ends, as a cockpit does, and answers what it has heard so far.
func (x *xproc) follow() func() []event.Event {
	x.t.Helper()
	code, b := x.get("/api/v0/sessions")
	var head struct {
		Store string `json:"store"`
	}
	if code != 200 || json.Unmarshal(b, &head) != nil || head.Store == "" {
		x.t.Fatalf("GET /api/v0/sessions: %d %s", code, b)
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, "GET", x.base+"/api/v0/events?store="+head.Store+"&after=0", nil)
	req.Header.Set("Authorization", "Bearer "+x.tok)
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != 200 {
		cancel()
		x.t.Fatalf("GET /api/v0/events: %v %v", resp, err)
	}
	var mu sync.Mutex
	var heard []event.Event
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64<<10), 16<<20)
		for sc.Scan() {
			data, ok := strings.CutPrefix(sc.Text(), "data: ")
			var e event.Event
			if !ok || json.Unmarshal([]byte(data), &e) != nil {
				continue
			}
			mu.Lock()
			heard = append(heard, e)
			mu.Unlock()
		}
	}()
	x.t.Cleanup(func() { cancel(); <-done; resp.Body.Close() })
	return func() []event.Event {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(heard)
	}
}

// A client that only follows the stream learns of a turn that waits in GET
// /api/v0/turns (behind another session's, in one workspace), an on
// registered, one withdrawn, and the turn an on's firing asks for: each once,
// in the order they happened, across control and a separate runner. Before,
// the record held nothing for any of them until a turn started. A restart of
// control adds none.
func TestXProcStreamTellsOfTurnsAskedAndOns(t *testing.T) {
	t.Parallel()
	release := filepath.Join(t.TempDir(), "release")
	x := startServer(t, "claude")
	x.setAgentEnv("ABTEST_FAKE_WAIT="+release, "ABTEST_FAKE_WAIT_PROMPT=hold",
		`ABTEST_FAKE_STDOUT={"type":"result","subtype":"success","result":"done","session_id":"fake-resume-1"}`)
	heard := x.follow()
	folder := t.TempDir()
	x.addRunner("far", folder)
	f := x.folders()[0]
	start := func(body map[string]any) turnStart {
		t.Helper()
		code, st := x.startTurnX(body)
		if code/100 != 2 || st.Turn == "" {
			t.Fatalf("POST /api/v0/turns: %d %+v", code, st)
		}
		return st
	}
	register := func(body map[string]any) string {
		t.Helper()
		code, b := x.post("/api/v0/ons", body)
		var on struct {
			ID string `json:"id"`
		}
		if code != 201 || json.Unmarshal(b, &on) != nil || on.ID == "" {
			t.Fatalf("POST /api/v0/ons: %d %s", code, b)
		}
		return on.ID
	}

	// The session the ons deliver to, and a turn that runs until released.
	hears := start(map[string]any{"agent": "claude", "folder_ref": f.Ref, "machine": f.Machine, "prompt": "listen"})
	x.waitTurnEnd(hears.Turn, "completed")
	holds, ws := sessionIn(t, x, f)
	running := start(map[string]any{"session": holds, "agent": "claude", "prompt": "hold"})
	waitFor(t, "the first turn to start", func() bool {
		return slices.ContainsFunc(heard(), func(e event.Event) bool { return e.Kind == event.TurnStarted && e.Turn == running.Turn })
	})
	// A turn behind it, in another session of its workspace, sent twice: it
	// is no message to the running turn, so the turn views show it.
	code, b := x.post("/api/v0/sessions", map[string]any{"workspace": ws})
	var second struct {
		Session string `json:"session"`
	}
	if code != 201 || json.Unmarshal(b, &second) != nil {
		t.Fatalf("a second session: %d %s", code, b)
	}
	ask := map[string]any{"session": second.Session, "agent": "claude", "prompt": "behind it", "idempotency_key": "behind"}
	behind := start(ask)
	if again := start(ask); again.Turn != behind.Turn {
		t.Fatalf("the request again made turn %s, want %s", again.Turn, behind.Turn)
	}
	if s := x.turnState(behind.Turn); s != "submitted" {
		t.Fatalf("GET the turn behind: %q, want it waiting", s)
	}
	over := func(key string) map[string]any {
		return map[string]any{"event": "turn.completed", "filter": map[string]any{"session": behind.Session}, "session": hears.Session, "idempotency_key": key}
	}
	gone := register(over("one"))
	if again := register(over("one")); again != gone {
		t.Fatalf("the on again is %s, want %s", again, gone)
	}
	for range 2 {
		if code, b := x.do("DELETE", "/api/v0/ons/"+gone, nil); code != 204 {
			t.Fatalf("DELETE the on: %d %s", code, b)
		}
	}
	fires := register(over("two"))

	// told is what the stream said of the three kinds, and of turns starting.
	told := func() []string {
		var out []string
		for _, e := range heard() {
			switch {
			case e.Kind == event.TurnAsked || e.Kind == event.TurnTaken || e.Kind == event.TurnStarted:
				out = append(out, string(e.Kind)+" "+e.Turn)
			case e.Kind == event.OnRegistered || e.Kind == event.OnRemoved:
				if e.On == nil || e.JobSession != hears.Session || e.On.Watches != behind.Session {
					t.Errorf("%s: job_session %q, on %+v", e.Kind, e.JobSession, e.On)
					continue
				}
				out = append(out, strings.TrimSpace(string(e.Kind)+" "+e.On.ID+" "+e.On.Reason))
			}
		}
		return out
	}
	want := []string{"turn.asked " + hears.Turn, "turn.taken " + hears.Turn, "turn.started " + hears.Turn, "turn.asked " + running.Turn, "turn.taken " + running.Turn, "turn.started " + running.Turn,
		"turn.asked " + behind.Turn, "on.registered " + gone, "on.removed " + gone + " withdrawn", "on.registered " + fires}
	waitFor(t, "the stream to tell of the turn that waits and the ons", func() bool { return len(told()) >= len(want) })
	if got := told(); !slices.Equal(got, want) {
		t.Fatalf("while the turn waits, the stream said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	// Released, both turns run, the on fires, and its delivery is asked.
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	x.waitTurnEnd(behind.Turn, "completed")
	var result string
	waitFor(t, "the on to fire", func() bool {
		for _, h := range x.heard(hears.Session, behind.Turn) {
			result = h.ID
		}
		return result != ""
	})
	x.waitTurnEnd(result, "completed")
	want = append(want, "turn.taken "+behind.Turn, "turn.started "+behind.Turn, "turn.asked "+result, "turn.taken "+result, "turn.started "+result)
	waitFor(t, "the stream to tell of the result's turn", func() bool { return len(told()) >= len(want) })

	// Control starts again: what it told of before is not told again. A
	// stream from the start hears the same, then the next turn asked.
	x.whileStopped(func() {})
	heard = x.follow()
	last := start(map[string]any{"session": hears.Session, "agent": "claude", "prompt": "after"})
	x.waitTurnEnd(last.Turn, "completed")
	want = append(want, "turn.asked "+last.Turn, "turn.taken "+last.Turn, "turn.started "+last.Turn)
	waitFor(t, "the stream to tell of the turn after the restart", func() bool { return len(told()) >= len(want) })
	if got := told(); !slices.Equal(got, want) {
		t.Fatalf("the stream said\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for _, e := range heard() {
		b, _ := json.Marshal(e)
		if e.Kind == event.TurnAsked && (strings.Contains(string(b), "behind it") || e.Session != "" || e.JobSession == "") {
			t.Errorf("turn.asked: %s", b)
		}
	}
}
