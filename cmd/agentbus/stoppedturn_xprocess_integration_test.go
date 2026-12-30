//go:build integration

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/staysup/agentbus/event"
	"github.com/staysup/agentbus/jobs"
	"github.com/staysup/agentbus/testwait"
)

// A person starts two turns and stops one, with no automation anywhere. Its runner
// has not heard, since its heartbeats are held, and its agent still works: no call
// of an integration, no git and no relayed model call of it leaves control, and the
// turn beside it goes on. Once the runner hears, the stopped turn ends canceled,
// and its record arrives.
func TestXProcAStoppedTurnSendsNothingAndStillEnds(t *testing.T) {
	t.Parallel()
	turnSendsNothing(t, "")
}

// So it is with a turn whose key ends while it works, but that it is not stopped: it
// completes, and its record arrives.
func TestXProcATurnOfAnEndedKeySendsNothingAndCompletes(t *testing.T) {
	t.Parallel()
	turnSendsNothing(t, "asks")
}

// A's turn asks B, and B's asks C. A's agent is removed: B's turn and C's send nothing
// more, and complete. With B's removed it is C's alone, and A's goes on. Each works
// in a scratch of its own, as an asked agent does.
func TestXProcAnEndedKeyReachesAllBelowItInAChain(t *testing.T) {
	t.Parallel()
	for _, ends := range []string{"A", "B"} {
		t.Run(ends, func(t *testing.T) {
			t.Parallel()
			turnSendsNothing(t, ends)
		})
	}
}

// turnSendsNothing ends the key ends, that of the person's ask or of agent A or B in a
// chain, or, for "", stops a turn.
func turnSendsNothing(t *testing.T, ends string) {
	t.Helper()
	keyEnds, chain := ends != "", ends == "A" || ends == "B"
	const reqBody = `{"model":"anthropic/claude-haiku-5-5","messages":[{"role":"user","content":"fake turn"}]}`
	var model atomic.Int64
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		model.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"type":"message","model":"claude-haiku-5-5","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
	}))
	t.Cleanup(vendor.Close)
	var p *deskProxy
	f := edgeFixtureVia(t, []string{"AGENTBUS_TEST_OPENROUTER_UPSTREAM=" + vendor.URL}, func(base string) string {
		p = newDeskProxy(t, base)
		return p.srv.URL
	}, "ABTEST_FAKE_WRITE=made.txt=by the turn")
	x := f.x
	x.saveSecret(t, "integration/github", ghMarked)
	x.setModelKey("openrouter", "sk-or-v1-CONTROL-KEY-FAKE-STOP-0123456789")
	agents := map[string]string{}
	for _, name := range []string{"OR", "A", "B", "C"} {
		agents[name] = boxedAgent(t, x, map[string]any{"name": name, "harness": "claude",
			"access": "openrouter", "model": "anthropic/claude-haiku-5-5", "key_env": "AB_TEST_OR_KEY"})
	}
	type caller struct {
		st           turnStart
		tok, standIn string
	}
	first := x.tok
	start := func(agent, asks string) caller {
		x.tok = asks
		defer func() { x.tok = first }()
		var st turnStart
		var rep fakeReport
		if chain {
			st, rep = f.started(t, map[string]any{"agent": agents[agent], "scratch": "own", "prompt": "work"})
		} else {
			st, rep = f.turnOf(t, agents[agent], "direct")
		}
		c := caller{st, rep.ToolsToken, settingsEnvOf(t, f.report)["ANTHROPIC_AUTH_TOKEN"]}
		if !strings.HasPrefix(c.standIn, jobs.StandInPrefix) {
			t.Fatal("the agent holds no stand-in")
		}
		return c
	}
	reached := func() [3]int64 {
		f.gh.mu.Lock()
		defer f.gh.mu.Unlock()
		return [3]int64{int64(f.gh.mcp), int64(len(f.gh.headers)), model.Load()}
	}
	// sends makes one call of each kind as c, and says whether each was answered.
	sends := func(c caller) (tool, git, llm bool, said string) {
		t.Helper()
		text, isErr := callText(mcpCall(t, x.base, c.tok, "tools/call", map[string]any{"name": "github_get_me", "arguments": map[string]any{}}))
		out, gitOK := edgeGit(t, t.TempDir(), "-c", "http.extraHeader=Authorization: Bearer "+c.tok, "ls-remote", x.base+"/api/v0/integrations/github/git/o/r.git")
		req, _ := http.NewRequest("POST", x.base+jobs.RelayPrefix+"openrouter/v1/messages", strings.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+c.standIn)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		return !isErr, gitOK, resp.StatusCode == http.StatusOK, text + "\n" + out + "\n" + string(b)
	}
	goesOn := func(what string, c caller) {
		t.Helper()
		if tool, git, llm, said := sends(c); !tool || !git || !llm {
			t.Fatalf("%s: tool %v, git %v, model %v: %s", what, tool, git, llm, said)
		}
	}
	var asks struct{ ID, Key string }
	if code, raw := x.post("/api/v0/keys", map[string]any{"name": "asks"}); code != http.StatusCreated || json.Unmarshal(raw, &asks) != nil {
		t.Fatalf("make a key: %d", code)
	}
	// The turns that send nothing after it, the last in a chain first, and one that does.
	var cut []caller
	var beside caller
	if chain {
		a := start("A", first)
		b := start("B", a.tok)
		c := start("C", b.tok)
		if cut, beside = []caller{c}, a; ends == "A" {
			cut, beside = append(cut, b), start("OR", first)
		}
	} else {
		cut, beside = []caller{start("OR", asks.Key)}, start("OR", first)
	}
	for _, c := range cut {
		goesOn("before the stop", c)
	}

	hold := make(chan struct{})
	p.beats.Store(&hold)
	// Every running attempt has a heartbeat that waits here, so none is on its way.
	held := map[string]bool{}
	for len(held) < len(cut)+1 {
		held[testwait.Recv(t, "a held heartbeat", p.beating)] = true
	}
	why, state := "this turn was stopped", "canceled"
	if keyEnds {
		why, state = "a key this needs has ended", "completed"
		path := "/api/v0/keys/" + asks.ID
		if id := agents[ends]; id != "" {
			path = "/api/v0/agents/" + id
		}
		if code, raw := x.do("DELETE", path, nil); code != http.StatusNoContent {
			t.Fatalf("end the key: %d %s", code, raw)
		}
	} else if code, raw := x.post("/api/v0/turns/"+cut[0].st.Turn+"/stop", nil); code != http.StatusAccepted {
		t.Fatalf("stop: %d %s", code, raw)
	}
	for _, stopped := range cut {
		was := reached()
		tool, git, llm, said := sends(stopped)
		if now := reached(); tool || git || llm || now != was {
			t.Errorf("after the stop: tool %v, git %v, model %v; the services had %v requests, and now %v", tool, git, llm, was, now)
		}
		if !strings.Contains(said, why+", so nothing was sent") || !strings.Contains(said, why+", so its model call was not sent") {
			t.Errorf("the stopped turn is told %s", said)
		}
	}
	goesOn("the turn beside it", beside)
	p.beats.Store(nil)
	close(hold)

	if keyEnds { // both agents wait for it
		goesOn("the turn beside it, later", beside)
		if err := os.WriteFile(f.release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, stopped := range cut {
		x.waitTurnEnd(stopped.st.Turn, state)
		var ended, refused bool
		for _, e := range x.sessionEvents(stopped.st.Session) {
			ended = ended || e.Kind == event.RunEnded && e.Turn == stopped.st.Turn
			refused = refused || e.Kind == event.ModelResponded && e.Status == http.StatusForbidden
		}
		if !ended || !refused {
			t.Errorf("the record has the turn's end: %v, and its refused model call: %v", ended, refused)
		}
	}
	if !keyEnds {
		goesOn("the turn beside it, later", beside)
		if err := os.WriteFile(f.release, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	x.waitTurnEnd(beside.st.Turn, "completed")
}
